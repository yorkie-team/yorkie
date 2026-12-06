/*
 * Copyright 2026 The Yorkie Authors. All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package crdt

// FlatTree is the CRDT element of the token-line Tree (Tree v3): the
// document kept as one RGATreeSplit of tokens, characters and open markers
// (type, level, LWW attributes). The Yorkie Tree is a view of the live
// tokens (see flat_view.go). The element stores and replays token insertion
// and deletion, marker attribute writes (plain and range writes),
// identity-preserving undo and redo with the removal ledger, GC and
// snapshots.

import (
	"fmt"
	"slices"
	"strings"

	"github.com/yorkie-team/yorkie/pkg/document/resource"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// FlatRestoreSpan is a token run of one insertion [Start, End) for
// identity-preserving undo and redo.
type FlatRestoreSpan struct {
	CreatedAt *time.Ticket
	Start     int
	End       int
	Value     *FlatTokens
}

// FlatStyleRegion is a range style write in GC: the pending range kept on
// the marker it starts at (MarkerID). Every marker of the same type and
// level between that marker and Last in the token order gets the write too
// (LWW, at the write's ticket), so a node someone split off concurrently
// keeps the style written on what it was split from.
//
// The markers between the two when the write arrives get it then. A marker
// that arrives later gets it if it is concurrent with the write (its change
// does not know the write). So the write stays pending until every replica
// knows it: it is a GC child whose removal time is its ticket.
type FlatStyleRegion struct {
	MarkerID *RGATreeSplitNodeID
	Type     string
	Last     *RGATreeSplitNodeID
	Writes   []FlatAttrWrite
	Ticket   *time.Ticket
}

// IDString returns a string that identifies this write.
func (r *FlatStyleRegion) IDString() string {
	return r.MarkerID.key() + "#" + r.Ticket.Key()
}

// RemovedAt returns when this write may be dropped: once it is known
// everywhere, no marker concurrent with it can arrive.
func (r *FlatStyleRegion) RemovedAt() *time.Ticket { return r.Ticket }

// DataSize returns nothing: the pending range is part of the marker, whose
// size PurgeSized reports.
func (r *FlatStyleRegion) DataSize() resource.DataSize { return resource.DataSize{} }

// InitialFlatTreeNode creates the head node of a FlatTree.
func InitialFlatTreeNode() *RGATreeSplitNode[*FlatTokens] {
	return NewRGATreeSplitNode(initialNodeID, &FlatTokens{})
}

// FlatTree is the CRDT element of the token-line Tree.
type FlatTree struct {
	rgaTreeSplit *RGATreeSplit[*FlatTokens]
	createdAt    *time.Ticket
	movedAt      *time.Ticket
	removedAt    *time.Ticket

	// rootType is the type of the root element of the view.
	rootType string

	// pending is the range style writes still pending, by ticket key, read
	// from the markers that keep them the first time it is needed.
	pending map[string]*FlatStyleRegion

	// sizeDelta is how much the markers grew since TakeSizeDelta, in live
	// and in gc as their nodes are: a marker changes in place, under no
	// insertion or removal that would count it.
	sizeDelta PurgeResult
}

// NewFlatTree creates a FlatTree holding the given tokens as one insertion
// of createdAt (the tree's creation).
func NewFlatTree(createdAt *time.Ticket, tokens []FlatToken, rootType string) *FlatTree {
	rga := NewRGATreeSplit(InitialFlatTreeNode())
	if len(tokens) > 0 {
		node := NewRGATreeSplitNode(NewRGATreeSplitNodeID(createdAt, 0), NewFlatTokens(tokens, nil))
		rga.InsertAfter(rga.InitialHead(), node)
	}
	return NewFlatTreeFromRGA(rga, createdAt, rootType)
}

// NewFlatTreeFromRGA creates a FlatTree over the given token line (a
// snapshot, a copy). It turns ghost purging on: GC keeps a removed run as a
// ghost, so an undo after GC revives it in place.
func NewFlatTreeFromRGA(elements *RGATreeSplit[*FlatTokens], createdAt *time.Ticket, rootType string) *FlatTree {
	elements.SetGhostPurge(true)
	return &FlatTree{rgaTreeSplit: elements, createdAt: createdAt, rootType: rootType}
}

// RootType is the type of the root element, as the tree was made with.
func (t *FlatTree) RootType() string {
	if t.rootType != "" {
		return t.rootType
	}
	return "root"
}

// RGATreeSplit returns the underlying RGATreeSplit.
func (t *FlatTree) RGATreeSplit() *RGATreeSplit[*FlatTokens] {
	return t.rgaTreeSplit
}

// Nodes returns the nodes, tombstones included.
func (t *FlatTree) Nodes() []*RGATreeSplitNode[*FlatTokens] {
	return t.rgaTreeSplit.nodes()
}

// String returns the live tokens.
func (t *FlatTree) String() string {
	var b strings.Builder
	for _, node := range t.Nodes() {
		if node.removedAt == nil {
			b.WriteString(node.String())
		}
	}
	return b.String()
}

// Marshal returns the JSON of the view, in the format of Tree.Marshal:
// {"type", "children", "attributes"?} and {"type":"text","value"}.
func (t *FlatTree) Marshal() string {
	var b strings.Builder
	var walk func(n *FlatNode)
	walk = func(n *FlatNode) {
		if n.IsText() {
			fmt.Fprintf(&b, `{"type":"%s","value":"%s"}`, EscapeString(n.Type), EscapeString(n.Value()))
			return
		}
		fmt.Fprintf(&b, `{"type":"%s","children":[`, EscapeString(n.Type))
		for i, c := range n.Children {
			if i > 0 {
				b.WriteString(",")
			}
			walk(c)
		}
		b.WriteString("]")
		if attrs := n.Attrs(); len(attrs) > 0 {
			keys := make([]string, 0, len(attrs))
			for k := range attrs {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			b.WriteString(`,"attributes":{`)
			for i, k := range keys {
				if i > 0 {
					b.WriteString(",")
				}
				fmt.Fprintf(&b, `"%s":"%s"`, EscapeString(k), EscapeString(attrs[k]))
			}
			b.WriteString("}")
		}
		b.WriteString("}")
	}
	walk(t.View().Root)
	return b.String()
}

// ToXML returns the XML of the view, in the format of Tree.ToXML.
func (t *FlatTree) ToXML() string {
	return t.View().ToXML()
}

// MarshalTokens returns the live tokens as JSON.
func (t *FlatTree) MarshalTokens() string {
	var parts []string
	for _, node := range t.Nodes() {
		if node.removedAt == nil && node.value.Len() > 0 {
			parts = append(parts, node.Marshal())
		}
	}
	return fmt.Sprintf(`{"flatTree":[%s]}`, strings.Join(parts, ","))
}

// MetaSize returns the size of the metadata of this element.
func (t *FlatTree) MetaSize() int {
	size := 0
	for _, ticket := range []*time.Ticket{t.createdAt, t.movedAt, t.removedAt} {
		if ticket != nil {
			size += time.TicketSize
		}
	}
	return size
}

// DataSize returns the data usage of the live nodes.
func (t *FlatTree) DataSize() resource.DataSize {
	size := resource.DataSize{}
	for _, node := range t.Nodes() {
		// A ghost stays until an undo revives it, so it counts in live.
		if node.removedAt == nil || (node.value != nil && node.value.Ghost) {
			s := node.DataSize()
			size.Data += s.Data
			size.Meta += s.Meta
		}
	}
	size.Meta += t.MetaSize()
	return size
}

// DeepCopy copies itself deeply, removal ledgers included.
func (t *FlatTree) DeepCopy() (Element, error) {
	rga := NewRGATreeSplit(InitialFlatTreeNode())
	current := rga.InitialHead()
	for _, node := range t.Nodes() {
		current = rga.InsertAfter(current, node.DeepCopy())
		if insPrevID := node.InsPrevID(); insPrevID != nil {
			insPrev := rga.FindNode(insPrevID)
			if insPrev == nil {
				return nil, fmt.Errorf("insPrevNode should be presence")
			}
			current.SetInsPrev(insPrev)
		}
	}
	tree := NewFlatTreeFromRGA(rga, t.createdAt, t.rootType)
	tree.movedAt = t.movedAt
	tree.removedAt = t.removedAt
	return tree, nil
}

// GCPairs returns the tombstoned nodes and the pending range writes.
func (t *FlatTree) GCPairs() []GCPair {
	var pairs []GCPair
	for _, node := range t.Nodes() {
		// A ghost is what GC already left behind, not garbage.
		if node.removedAt != nil && (node.value == nil || !node.value.Ghost) {
			gcSize := node.DataSize()
			pairs = append(pairs, GCPair{Parent: t.rgaTreeSplit, Child: node, GCOnlySize: &gcSize})
		}
	}
	for _, region := range t.pendingRegions() {
		size := region.DataSize()
		pairs = append(pairs, GCPair{Parent: t, Child: region, GCOnlySize: &size})
	}
	return pairs
}

// CreatedAt returns the creation time.
func (t *FlatTree) CreatedAt() *time.Ticket { return t.createdAt }

// SetCreatedAt sets the creation time.
func (t *FlatTree) SetCreatedAt(createdAt *time.Ticket) { t.createdAt = createdAt }

// MovedAt returns the move time.
func (t *FlatTree) MovedAt() *time.Ticket { return t.movedAt }

// SetMovedAt sets the move time.
func (t *FlatTree) SetMovedAt(movedAt *time.Ticket) { t.movedAt = movedAt }

// RemovedAt returns the removal time.
func (t *FlatTree) RemovedAt() *time.Ticket { return t.removedAt }

// SetRemovedAt sets the removal time.
func (t *FlatTree) SetRemovedAt(removedAt *time.Ticket) { t.removedAt = removedAt }

// Remove removes this element.
func (t *FlatTree) Remove(removedAt *time.Ticket) bool {
	if (removedAt != nil && removedAt.After(t.createdAt)) &&
		(t.removedAt == nil || removedAt.After(t.removedAt)) {
		t.removedAt = removedAt
		return true
	}
	return false
}

// Edit deletes [from, to) and inserts content (if any) at from. The removed
// spans carry their own copy of the removed tokens: a ghost purge strips the
// removed nodes in place later, and a reverse operation must still hold
// what they were.
func (t *FlatTree) Edit(
	from, to *RGATreeSplitNodePos,
	content *FlatTokens,
	executedAt *time.Ticket,
	versionVector time.VersionVector,
) ([]GCPair, resource.DataSize, []*FlatRestoreSpan, error) {
	if content == nil {
		content = &FlatTokens{}
	}
	_, pairs, diff, removed, err := t.rgaTreeSplit.edit(from, to, content, executedAt, versionVector)
	if err != nil {
		return pairs, diff, nil, err
	}
	if len(content.Tokens) > 0 {
		t.applyPending(executedAt, versionVector)
	}
	spans := make([]*FlatRestoreSpan, 0, len(removed))
	for _, span := range removed {
		spans = append(spans, &FlatRestoreSpan{
			CreatedAt: span.createdAt,
			Start:     span.start,
			End:       span.end,
			Value:     span.value.DeepCopy().(*FlatTokens),
		})
	}
	return pairs, diff, spans, nil
}

func toFlatRestoreSpanValues(spans []*FlatRestoreSpan) []restoreSpanValue[*FlatTokens] {
	internal := make([]restoreSpanValue[*FlatTokens], 0, len(spans))
	for _, s := range spans {
		internal = append(internal, restoreSpanValue[*FlatTokens]{
			createdAt: s.CreatedAt,
			start:     s.Start,
			end:       s.End,
			value:     s.Value,
		})
	}
	return internal
}

// Restore revives the spans under their original identities (undo). It
// returns the nodes it revived, the nodes it recreated, the born-tombstoned
// remainders its splits left and how much reviving ghosts changed live by.
func (t *FlatTree) Restore(
	spans []*FlatRestoreSpan,
	executedAt *time.Ticket,
	from *RGATreeSplitNodePos,
) (
	untombstoned, recreated []*RGATreeSplitNode[*FlatTokens],
	stillTombstoned []GCPair, ghostDiff resource.DataSize, err error,
) {
	untombstoned, recreated, stillTombstoned, ghostDiff, err = t.rgaTreeSplit.restore(
		toFlatRestoreSpanValues(spans), from, executedAt)
	// The caller counts the revived nodes at their sizes, markers included.
	t.sizeDelta = PurgeResult{}
	return untombstoned, recreated, stillTombstoned, ghostDiff, err
}

// resize applies change to marker of node and books how much the marker grew
// (see sizeDelta). A ghost counts in live.
func (t *FlatTree) resize(node *RGATreeSplitNode[*FlatTokens], marker *FlatMarker, change func(*FlatMarker)) {
	before := marker.dataSize()
	change(marker)
	after := marker.dataSize()
	bucket := &t.sizeDelta.Live
	if node != nil && node.removedAt != nil && (node.value == nil || !node.value.Ghost) {
		bucket = &t.sizeDelta.GC
	}
	bucket.Add(after)
	bucket.Sub(before)
}

// TakeSizeDelta returns how much the markers grew since the last call (see
// sizeDelta), for the root to book.
func (t *FlatTree) TakeSizeDelta() PurgeResult {
	delta := t.sizeDelta
	t.sizeDelta = PurgeResult{}
	return delta
}

// Retombstone re-removes the spans under their original identities (redo).
// Like Text.Retombstone, it also reports whether a live piece was tombstoned
// and returns the spans the removal was recorded on, which a reverse names.
func (t *FlatTree) Retombstone(
	spans []*FlatRestoreSpan,
	executedAt *time.Ticket,
	versionVector time.VersionVector,
) ([]GCPair, bool, resource.DataSize, []*FlatRestoreSpan, error) {
	pairs, tombstoned, diff, recorded, err := t.rgaTreeSplit.retombstone(
		toFlatRestoreSpanValues(spans), executedAt, versionVector)
	if err != nil {
		return nil, false, diff, nil, err
	}
	out := make([]*FlatRestoreSpan, 0, len(recorded))
	for _, r := range recorded {
		// retombstone cuts each recorded value out of a copy of the span's.
		out = append(out, &FlatRestoreSpan{
			CreatedAt: r.createdAt,
			Start:     r.start,
			End:       r.end,
			Value:     r.value,
		})
	}
	return pairs, tombstoned, diff, out, nil
}

// HasCancelledRemovals reports whether any piece's removal ledger holds a
// cancel that PruneLedgers may drop later.
func (t *FlatTree) HasCancelledRemovals() bool {
	return t.rgaTreeSplit.HasCancelledRemovals()
}

// PruneLedgers drops the removals whose cancels the given vector covers from
// the pieces' ledgers, and returns how many pieces still hold a cancel.
func (t *FlatTree) PruneLedgers(vector time.VersionVector) int {
	return t.rgaTreeSplit.PruneLedgers(vector)
}

// NormalizePos converts the position into a single absolute offset.
func (t *FlatTree) NormalizePos(pos *RGATreeSplitNodePos) (*RGATreeSplitNodePos, error) {
	return t.rgaTreeSplit.normalizePos(pos)
}

// FindMarker returns the marker of the given absolute id, live or not.
func (t *FlatTree) FindMarker(id *RGATreeSplitNodeID) *FlatMarker {
	node := t.rgaTreeSplit.FindNode(id)
	if node == nil {
		return nil
	}
	idx := id.offset - node.id.offset
	if idx < 0 || idx >= len(node.value.Tokens) {
		return nil
	}
	return node.value.Tokens[idx].Marker
}

// SetAttrs writes attributes on the marker of the given id, each a plain LWW
// register. It returns the previous values of the writes that applied (an
// undo writes them back) and the GC pairs of a range write. A non-nil last
// makes the write a range up to last (see FlatStyleRegion).
func (t *FlatTree) SetAttrs(
	markerID *RGATreeSplitNodeID,
	writes []FlatAttrWrite,
	executedAt *time.Ticket,
	last *RGATreeSplitNodeID,
) ([]FlatAttrWrite, []GCPair) {
	marker := t.FindMarker(markerID)
	if marker == nil || len(writes) == 0 {
		return nil, nil
	}
	var prev []FlatAttrWrite
	var pairs []GCPair
	var region *FlatStyleRegion
	if last != nil {
		region = &FlatStyleRegion{
			MarkerID: markerID,
			Type:     marker.Type,
			Last:     last,
			Writes:   writes,
			Ticket:   executedAt,
		}
	}
	t.resize(t.rgaTreeSplit.FindNode(markerID), marker, func(m *FlatMarker) {
		for _, w := range writes {
			old, applied := m.Set(w.Key, w.Value, w.Removed, executedAt)
			if !applied {
				continue
			}
			before := FlatAttrWrite{Key: w.Key, Removed: true}
			if old != nil {
				before = FlatAttrWrite{Key: w.Key, Value: old.Value, Removed: old.Removed}
			}
			prev = append(prev, before)
		}
		if region != nil {
			m.addPending(&FlatPendingRange{Ticket: executedAt, Last: last, Writes: writes})
		}
	})
	if region != nil {
		t.pendingRegions()[executedAt.Key()] = region
		t.applyRegion(region, nil)
		size := region.DataSize()
		pairs = append(pairs, GCPair{Parent: t, Child: region, GCOnlySize: &size})
	}
	return prev, pairs
}

// pendingRegions returns the range writes still pending, read from the
// markers that keep them the first time (a snapshot, a copy).
func (t *FlatTree) pendingRegions() map[string]*FlatStyleRegion {
	if t.pending != nil {
		return t.pending
	}
	t.pending = make(map[string]*FlatStyleRegion)
	for _, node := range t.Nodes() {
		if node.value == nil {
			continue
		}
		for i, tok := range node.value.Tokens {
			if tok.Marker == nil {
				continue
			}
			for _, r := range tok.Marker.Pending {
				t.pending[r.Ticket.Key()] = &FlatStyleRegion{
					MarkerID: NewRGATreeSplitNodeID(node.id.createdAt, node.id.offset+i),
					Type:     tok.Marker.Type,
					Last:     r.Last,
					Writes:   r.Writes,
					Ticket:   r.Ticket,
				}
			}
		}
	}
	return t.pending
}

// applyRegion writes a range write on the markers of its type and of its
// marker's level between its marker and Last, removed ones included (an
// undo may bring them back), or only on target when it is given. It returns
// whether it reached target.
func (t *FlatTree) applyRegion(region *FlatStyleRegion, target *FlatMarker) bool {
	node := t.rgaTreeSplit.FindNode(region.MarkerID)
	if node == nil {
		return false
	}
	until := region.Last
	origin := t.FindMarker(region.MarkerID)
	i := region.MarkerID.offset - node.id.offset + 1
	for ; node != nil; node = node.next {
		if node.value != nil {
			last := until != nil && node.id.createdAt.Compare(until.createdAt) == 0
			for ; i < len(node.value.Tokens); i++ {
				if last && node.id.offset+i == until.offset {
					return false
				}
				m := node.value.Tokens[i].Marker
				if m == nil || m.Type != region.Type || (origin != nil && m.level.Compare(origin.level) != 0) {
					continue
				}
				if target == nil || m == target {
					t.resize(node, m, func(m *FlatMarker) {
						for _, w := range region.Writes {
							m.Set(w.Key, w.Value, w.Removed, region.Ticket)
						}
					})
					if target != nil {
						return true
					}
				}
			}
		}
		i = 0
	}
	return false
}

// applyPending gives the markers of a run inserted by a change that did not
// know a pending range write the write, when they fall in its range.
func (t *FlatTree) applyPending(executedAt *time.Ticket, versionVector time.VersionVector) {
	if len(versionVector) == 0 {
		return
	}
	pending := t.pendingRegions()
	if len(pending) == 0 {
		return
	}
	var regions []*FlatStyleRegion
	for _, region := range pending {
		if !versionVector.EqualToOrAfter(region.Ticket) {
			regions = append(regions, region)
		}
	}
	if len(regions) == 0 {
		return
	}
	// In ticket order: LWW makes the result independent of it, but the
	// order a marker first gets its keys in is part of its encoding.
	slices.SortStableFunc(regions, func(a, b *FlatStyleRegion) int {
		return a.Ticket.Compare(b.Ticket)
	})
	node := t.rgaTreeSplit.FindNode(NewRGATreeSplitNodeID(executedAt, 0))
	if node == nil || node.value == nil {
		return
	}
	for _, tok := range node.value.Tokens {
		if tok.Marker == nil {
			continue
		}
		for _, region := range regions {
			if region.Type == tok.Marker.Type {
				t.applyRegion(region, tok.Marker)
			}
		}
	}
}

// Purge drops a range write once every replica knows it.
func (t *FlatTree) Purge(child GCChild) error {
	_, err := t.PurgeSized(child)
	return err
}

// PurgeSized purges like Purge and reports how much the marker of a range
// write shrank (see GCSizedParent).
func (t *FlatTree) PurgeSized(child GCChild) (PurgeResult, error) {
	region, ok := child.(*FlatStyleRegion)
	if !ok {
		return PurgeResult{}, nil
	}
	delete(t.pendingRegions(), region.Ticket.Key())
	if marker := t.FindMarker(region.MarkerID); marker != nil {
		t.resize(t.rgaTreeSplit.FindNode(region.MarkerID), marker, func(m *FlatMarker) {
			m.removePending(region.Ticket)
		})
	}
	return t.TakeSizeDelta(), nil
}

// ToTestString shows every node, tombstones included.
func (t *FlatTree) ToTestString() string {
	return t.rgaTreeSplit.ToTestString()
}

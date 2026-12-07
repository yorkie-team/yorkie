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
// the marker it starts at (MarkerID). Every piece of that marker's element
// between it and Last in the token order gets the write too (LWW, at the
// write's ticket; see applyRegion), so a node someone split off
// concurrently keeps the style written on what it was split from.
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

	// rules is the view schema as it was given (nil: none), and schema what
	// NewFlatSchema derives of it, the view is corrected with.
	rules  []FlatTreeRule
	schema *FlatSchema

	// pending is the range style writes still pending, by ticket key, read
	// from the markers that keep them the first time it is needed.
	pending map[string]*FlatStyleRegion

	// deepens tells whether a deepening marker is in the line, once
	// deepensKnown (see walkDeepening). It never goes back to false:
	// removed markers stay and keep deepening.
	deepens, deepensKnown bool

	// view is the view the tree last gave, kept by the block index (see
	// flat_index.go); dirty the ids of the tokens changes touched since,
	// and dirtyAll asks for a whole rebuild.
	view     *flatViewCache
	dirty    []*RGATreeSplitNodeID
	dirtyAll bool

	// hints has an entry per change recorded in dirty: what a
	// characters-only edit did, for the view's fast path, nil for any
	// other change.
	hints []*flatTextHint

	// deepenEnds are the ids of the deepening markers by the key of the
	// DeepenEnd they name, read by the last whole walk and kept with the
	// changes since (nil: none known).
	deepenEnds map[string][]*RGATreeSplitNodeID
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

// SetRules sets the view schema of the tree. The rules must make a schema
// (see NewFlatSchema); nil or none clears it.
func (t *FlatTree) SetRules(rules []FlatTreeRule) error {
	schema, err := NewFlatSchema(rules)
	if err != nil {
		return err
	}
	if len(rules) == 0 {
		t.rules, t.schema = nil, nil
		return nil
	}
	t.rules, t.schema = slices.Clone(rules), schema
	return nil
}

// Rules returns the rules of the view schema (nil: none). The caller must
// not change them.
func (t *FlatTree) Rules() []FlatTreeRule {
	return t.rules
}

// Schema returns the view schema derived from the rules (nil: none).
func (t *FlatTree) Schema() *FlatSchema {
	return t.schema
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
	size.Add(flatRulesDataSize(t.rules))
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
	// The schema is never changed once derived, so the copy shares it.
	tree.rules, tree.schema = t.rules, t.schema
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
	caret, pairs, diff, removed, err := t.rgaTreeSplit.edit(from, to, content, executedAt, versionVector)
	if err != nil {
		return pairs, diff, nil, err
	}
	defer t.noteEdit(content, caret, removed, executedAt)
	if t.view != nil {
		// the edit's ends and what it put in
		fromID, toID := from.getAbsoluteID(), to.getAbsoluteID()
		t.markDirty(fromID, toID)
		for _, id := range []*RGATreeSplitNodeID{fromID, toID} {
			if id.offset > 0 {
				t.markTouched(NewRGATreeSplitNodeID(id.createdAt, id.offset-1))
			}
		}
		if n := len(content.Tokens); n > 0 {
			t.markDirty(NewRGATreeSplitNodeID(executedAt, 0), NewRGATreeSplitNodeID(executedAt, n-1))
		}
		for _, span := range removed {
			t.markDeepening(NewRGATreeSplitNodeID(span.createdAt, span.start), span.value.Tokens, false)
		}
	}
	if len(content.Tokens) > 0 {
		t.noteDeepening(content)
		t.markDeepening(NewRGATreeSplitNodeID(executedAt, 0), content.Tokens, true)
		// range writes reach only the markers it put in, which are live
		var grew PurgeResult
		t.applyPending(&grew, executedAt, versionVector)
		diff.Add(grew.Live)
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
// Spans that cannot be restored are refused before anything changes
// (ErrInvalidRestoreValue, and only then are the results empty); any other
// error, ErrBrokenRestore among them, comes with what was done before it,
// which the caller still accounts.
func (t *FlatTree) Restore(
	spans []*FlatRestoreSpan,
	executedAt *time.Ticket,
	from *RGATreeSplitNodePos,
) (
	untombstoned, recreated []*RGATreeSplitNode[*FlatTokens],
	stillTombstoned []GCPair, ghostDiff resource.DataSize, err error,
) {
	if err := t.ValidateRestore(spans); err != nil {
		return nil, nil, nil, resource.DataSize{}, err
	}
	return t.RestoreValidated(spans, executedAt, from)
}

// RestoreValidated is Restore for spans ValidateRestore has passed, which it
// does not check again.
func (t *FlatTree) RestoreValidated(
	spans []*FlatRestoreSpan,
	executedAt *time.Ticket,
	from *RGATreeSplitNodePos,
) (
	untombstoned, recreated []*RGATreeSplitNode[*FlatTokens],
	stillTombstoned []GCPair, ghostDiff resource.DataSize, err error,
) {
	untombstoned, recreated, stillTombstoned, ghostDiff, err = t.rgaTreeSplit.restoreValidated(
		toFlatRestoreSpanValues(spans), from, executedAt)
	for _, node := range recreated {
		t.noteDeepening(node.value)
	}
	t.markSpans(spans)
	t.noteChange(nil)
	if err != nil {
		// Some of the spans were restored: the view is rebuilt whole, and
		// the caller accounts what the results name.
		t.dirty, t.dirtyAll, t.hints = nil, true, nil
	}
	return untombstoned, recreated, stillTombstoned, ghostDiff, err
}

// ValidateRestore checks that Restore can revive every span, so an undo
// that re-removes some runs and revives others can be refused before it
// changes anything (see RGATreeSplit.validateRestore).
func (t *FlatTree) ValidateRestore(spans []*FlatRestoreSpan) error {
	return t.rgaTreeSplit.validateRestore(toFlatRestoreSpanValues(spans))
}

// resize applies change to marker of node and adds how much the marker grew
// to grew, in live or in gc as the node is: a marker changes in place, under
// no insertion or removal that would count it. A ghost counts in live.
func resize(grew *PurgeResult, node *RGATreeSplitNode[*FlatTokens], marker *FlatMarker, change func(*FlatMarker)) {
	before := marker.dataSize()
	change(marker)
	after := marker.dataSize()
	bucket := &grew.Live
	if node != nil && node.removedAt != nil && (node.value == nil || !node.value.Ghost) {
		bucket = &grew.GC
	}
	bucket.Add(after)
	bucket.Sub(before)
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
	t.markSpans(spans)
	t.noteChange(nil)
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

// markSpans records the spans an undo or redo brought back or removed
// again, for the block index.
func (t *FlatTree) markSpans(spans []*FlatRestoreSpan) {
	for _, sp := range spans {
		t.markDirty(NewRGATreeSplitNodeID(sp.CreatedAt, sp.Start),
			NewRGATreeSplitNodeID(sp.CreatedAt, max(sp.Start, sp.End-1)))
		if sp.Value != nil {
			t.markDeepening(NewRGATreeSplitNodeID(sp.CreatedAt, sp.Start), sp.Value.Tokens, true)
		}
	}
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

// FlatMarkerPrev is what a style write changed on one marker: the values the
// writes that applied replaced, which an undo writes back on that marker.
type FlatMarkerPrev struct {
	MarkerID *RGATreeSplitNodeID
	Writes   []FlatAttrWrite
}

// prevOf returns the value a write replaced, old being the register before
// it (nil: none).
func prevOf(key string, old *FlatAttr) FlatAttrWrite {
	if old == nil {
		return FlatAttrWrite{Key: key, Removed: true}
	}
	return FlatAttrWrite{Key: key, Value: old.Value, Removed: old.Removed}
}

// SetAttrs writes attributes on the marker of the given id, each a plain LWW
// register. A non-nil last makes the write a range up to last (see
// FlatStyleRegion). It returns, per marker it changed (the marker first,
// then the pieces the range reached in token order), the previous values of
// the writes that applied, which an undo writes back marker by marker; the
// GC pairs of a range write; and how much the markers it wrote grew, in live
// and in gc.
func (t *FlatTree) SetAttrs(
	markerID *RGATreeSplitNodeID,
	writes []FlatAttrWrite,
	executedAt *time.Ticket,
	last *RGATreeSplitNodeID,
) ([]FlatMarkerPrev, []GCPair, PurgeResult) {
	var grew PurgeResult
	marker := t.FindMarker(markerID)
	if marker == nil || len(writes) == 0 {
		return nil, nil, grew
	}
	t.markDirty(markerID)
	if last != nil {
		t.markDirty(last)
	}
	t.noteChange(nil)
	var prevs []FlatMarkerPrev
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
	resize(&grew, t.rgaTreeSplit.FindNode(markerID), marker, func(m *FlatMarker) {
		for _, w := range writes {
			if old, applied := m.Set(w.Key, w.Value, w.Removed, executedAt); applied {
				prev = append(prev, prevOf(w.Key, old))
			}
		}
		if region != nil {
			m.addPending(&FlatPendingRange{Ticket: executedAt, Last: last, Writes: writes})
		}
	})
	if len(prev) > 0 {
		prevs = append(prevs, FlatMarkerPrev{MarkerID: markerID, Writes: prev})
	}
	if region != nil {
		t.pendingRegions()[executedAt.Key()] = region
		t.applyRegion(&grew, region, nil, &prevs)
		size := region.DataSize()
		pairs = append(pairs, GCPair{Parent: t, Child: region, GCOnlySize: &size})
	}
	return prevs, pairs, grew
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

// applyRegion writes a range write on the markers of its type between its
// marker and Last that pieceOf accepts, removed ones included (an undo may
// bring them back), or only on target when it is given. It returns whether
// it reached target. How much the markers grew is added to grew, and, when
// prevs is not nil, what it changed on each marker to prevs.
//
// A marker in the range other than the write's was split off by a change
// that did not know the write, or inserted there by one (a pasted
// paragraph, which takes the rest of the text). Which markers get the write
// depends only on what never changes: positions, types, stored levels and
// SplitOf. A level in the tree does not do: it is a stored level plus the
// deepening around it, which depends on deepening markers that may arrive
// before or after the write, and replicas must give the write to the same
// markers whatever arrived first.
func (t *FlatTree) applyRegion(
	grew *PurgeResult, region *FlatStyleRegion, target *FlatMarker, prevs *[]FlatMarkerPrev,
) bool {
	reached := false
	t.eachPiece(region.MarkerID, region.Last, region.Type, func(
		id *RGATreeSplitNodeID, node *RGATreeSplitNode[*FlatTokens], m *FlatMarker,
	) bool {
		if target != nil && m != target {
			return true
		}
		if node.removedAt == nil {
			// the view rebuilds the block of every marker written
			t.markDirty(id)
		}
		var prev []FlatAttrWrite
		resize(grew, node, m, func(m *FlatMarker) {
			for _, w := range region.Writes {
				if old, applied := m.Set(w.Key, w.Value, w.Removed, region.Ticket); applied {
					prev = append(prev, prevOf(w.Key, old))
				}
			}
		})
		if prevs != nil && len(prev) > 0 {
			*prevs = append(*prevs, FlatMarkerPrev{MarkerID: id, Writes: prev})
		}
		if target != nil {
			reached = true
			return false
		}
		return true
	})
	return reached
}

// eachPiece calls fn, in token order, on the markers of the given type
// after the marker of markerID and before last (nil: the end) that pieceOf
// accepts, removed ones included, until fn returns false.
func (t *FlatTree) eachPiece(
	markerID, until *RGATreeSplitNodeID, typ string,
	fn func(id *RGATreeSplitNodeID, node *RGATreeSplitNode[*FlatTokens], m *FlatMarker) bool,
) {
	node := t.rgaTreeSplit.FindNode(markerID)
	if node == nil {
		return
	}
	origin := t.FindMarker(markerID)
	i := markerID.offset - node.id.offset + 1
	for ; node != nil; node = node.next {
		if node.value != nil {
			last := until != nil && node.id.createdAt.Compare(until.createdAt) == 0
			for ; i < len(node.value.Tokens); i++ {
				if last && node.id.offset+i == until.offset {
					return
				}
				m := node.value.Tokens[i].Marker
				if m == nil || m.Type != typ || !t.pieceOf(m, origin) {
					continue
				}
				if !fn(NewRGATreeSplitNodeID(node.id.createdAt, node.id.offset+i), node, m) {
					return
				}
			}
		}
		i = 0
	}
}

// FlatStyleUndo is what the undo of a range style needs beyond its writes:
// the style's ticket and, per marker it changed, the values it replaced. It
// is kept on the reverse by the replica that made the style and never
// encoded; the undo is sent as the writes UndoTargets returns.
type FlatStyleUndo struct {
	Ticket *time.Ticket
	Prevs  []FlatMarkerPrev
}

// FlatUndoWrite is one write of the undo of a range style: Writes on the
// marker of MarkerID, as a range up to Last (nil: on the marker alone).
type FlatUndoWrite struct {
	MarkerID *RGATreeSplitNodeID
	Writes   []FlatAttrWrite
	Last     *RGATreeSplitNodeID
}

// UndoTargets returns the writes that undo the range style that started at
// markerID and ran up to last. Which pieces of the marker there are in the
// range is read now, not when the style ran, so a split made since is
// undone too. In token order, the marker first:
//
//   - a marker the style changed gets back the values it replaced, whatever
//     it holds now, as Tree's undo writes back what it recorded;
//   - any other piece -- a split the style reached later, or a copy a split
//     made of a marker that held it -- gets the values the last marker the
//     style changed before it replaced, for each key that still holds the
//     style's ticket; a key another write set since keeps its value.
//
// Each write is a range up to the next piece (the last one up to last), so
// a copy a concurrent split makes of the piece gets it too, as it got the
// style; a piece that gets nothing bounds the write before it all the same,
// so its copies keep their values. A marker the style changed that the walk
// does not meet gets a write of its own, on it alone.
func (t *FlatTree) UndoTargets(markerID, last *RGATreeSplitNodeID, undo *FlatStyleUndo) []FlatUndoWrite {
	recorded := make(map[string][]FlatAttrWrite, len(undo.Prevs))
	for _, p := range undo.Prevs {
		recorded[p.MarkerID.key()] = p.Writes
	}
	type piece struct {
		id     *RGATreeSplitNodeID
		writes []FlatAttrWrite
	}
	var pieces []piece
	var cur []FlatAttrWrite
	met := make(map[string]bool, len(undo.Prevs))
	visit := func(id *RGATreeSplitNodeID, m *FlatMarker) {
		if prev, ok := recorded[id.key()]; ok {
			met[id.key()] = true
			cur = prev
			pieces = append(pieces, piece{id: id, writes: prev})
			return
		}
		var writes []FlatAttrWrite
		for _, w := range cur {
			for _, attr := range m.Attrs {
				if attr.Key == w.Key && attr.UpdatedAt.Compare(undo.Ticket) == 0 {
					writes = append(writes, w)
					break
				}
			}
		}
		pieces = append(pieces, piece{id: id, writes: writes})
	}
	if origin := t.FindMarker(markerID); origin != nil {
		visit(markerID, origin)
		t.eachPiece(markerID, last, origin.Type, func(
			id *RGATreeSplitNodeID, _ *RGATreeSplitNode[*FlatTokens], m *FlatMarker,
		) bool {
			visit(id, m)
			return true
		})
	}
	var targets []FlatUndoWrite
	for i, p := range pieces {
		if len(p.writes) == 0 {
			continue
		}
		end := last
		if i+1 < len(pieces) {
			end = pieces[i+1].id
		}
		targets = append(targets, FlatUndoWrite{MarkerID: p.id, Writes: p.writes, Last: end})
	}
	for _, p := range undo.Prevs {
		if !met[p.MarkerID.key()] {
			targets = append(targets, FlatUndoWrite{MarkerID: p.MarkerID, Writes: p.Writes})
		}
	}
	return targets
}

// pieceOf tells whether m, of origin's type, gets a range write that
// starts at origin: their elements (see elementOf) have the same stored
// level, or were made for the same virtual node.
func (t *FlatTree) pieceOf(m, origin *FlatMarker) bool {
	if origin == nil {
		return true
	}
	a, b := t.elementOf(m), t.elementOf(origin)
	return a.level.Compare(b.level) == 0 || sameFlatNode(a, b)
}

// elementOf is the first marker of the element m is a piece of: the marker
// its SplitOf names, or m itself. A split copy names it unless the copy's
// stored level is the element's (json.FlatTree's split), where the copy
// answers for it, so a range write reaches the same markers as if every
// copy named its element.
//
// A stored level is the level a marker was written at less the deepening
// its writer knew where it went in, so two markers written as siblings by
// replicas that knew different deepening markers have the same stored
// level; their levels in the tree depend on what has arrived. Two markers
// made for one virtual node lie in the same extents, so they have the same
// stored level too, but are matched by identity as well. A copy of a copy
// names the element its source names, so this is one lookup.
func (t *FlatTree) elementOf(m *FlatMarker) *FlatMarker {
	if m.SplitOf != nil {
		if e := t.FindMarker(m.SplitOf); e != nil {
			return e
		}
	}
	return m
}

// sameFlatNode tells whether two materialized markers were made for the
// same virtual node: the same type, anchor and column.
func sameFlatNode(a, b *FlatMarker) bool {
	return a.Materialized != nil && b.Materialized != nil && a.Type == b.Type &&
		a.Materialized.key() == b.Materialized.key() && a.ColKey == b.ColKey
}

// applyPending gives the markers of a run inserted by a change that did not
// know a pending range write the write, when they fall in its range.
func (t *FlatTree) applyPending(grew *PurgeResult, executedAt *time.Ticket, versionVector time.VersionVector) {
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
				t.applyRegion(grew, region, tok.Marker, nil)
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
	var shrank PurgeResult
	if marker := t.FindMarker(region.MarkerID); marker != nil {
		resize(&shrank, t.rgaTreeSplit.FindNode(region.MarkerID), marker, func(m *FlatMarker) {
			m.removePending(region.Ticket)
		})
	}
	return shrank, nil
}

// ToTestString shows every node, tombstones included.
func (t *FlatTree) ToTestString() string {
	return t.rgaTreeSplit.ToTestString()
}

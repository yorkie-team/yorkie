/*
 * Copyright 2020 The Yorkie Authors. All rights reserved.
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

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/yorkie-team/yorkie/pkg/document/resource"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/llrb"
	"github.com/yorkie-team/yorkie/pkg/splay"
)

// RestoreMode selects the identity-preserving path for reviving or
// re-removing a run of Text characters under their original identities.
//
// This is a server-side CRDT primitive, not a server-side undo/redo
// implementation: the server only applies whichever mode the wire
// operation already specifies. Deciding *when* to revive or re-remove
// content (history stacks, position reconciliation, etc.) is entirely a
// client responsibility, per docs/design/undo-redo.md's stated
// non-goal of server-side undo/redo.
type RestoreMode int

const (
	// RestoreModeNone means an ordinary edit (no restore semantics).
	RestoreModeNone RestoreMode = iota
	// RestoreModeRestore re-establishes removed characters under their
	// original identities.
	RestoreModeRestore
	// RestoreModeRetombstone re-removes previously restored characters
	// under their original identities.
	RestoreModeRetombstone
)

// RestoreSpan carries a run of characters from a single original text
// insertion, addressed by split-invariant absolute offsets [Start, End),
// with a deep copy of the removed value so restore is independent of GC
// state. This is the operation-layer form built from protobuf; the RGA
// primitive slices Content per gap when recreating purged nodes.
type RestoreSpan struct {
	CreatedAt  *time.Ticket
	Start      int
	End        int
	Content    string
	Attributes map[string]string
}

// restoreSpanValue is the internal form of a RestoreSpan carrying a real
// value V so recreation can reuse the value's own Split for sub-slicing.
type restoreSpanValue[V RGATreeSplitValue] struct {
	createdAt *time.Ticket
	start     int
	end       int
	value     V
}

// LedgerCancel is an undo that cancelled one deletion of a node.
type LedgerCancel struct {
	Deletion    *time.Ticket
	CancelledAt *time.Ticket
}

var (
	initialNodeID = NewRGATreeSplitNodeID(time.InitialTicket, 0)
)

// RGATreeSplitValue is a value of RGATreeSplitNode.
// gcAttrSource is implemented by a split value that carries attributes of its
// own. Splitting deep-copies them, so the copy of a TOMBSTONED attribute is new
// garbage sitting under a new parent, with no registration of its own -- the
// original's pair names the original's parent. Without this the copy can never
// be collected (#2002).
type gcAttrSource interface {
	GCParent
	removedAttrs() []*RHTNode
}

type RGATreeSplitValue interface {
	Split(offset int) RGATreeSplitValue
	Len() int
	DeepCopy() RGATreeSplitValue
	String() string
	Marshal() string
	toTestString() string
	DataSize() resource.DataSize
}

// RGATreeSplitNodeID is an ID of RGATreeSplitNode. It is immutable and safe
// for concurrent use: key caches its string atomically on the first call.
type RGATreeSplitNodeID struct {
	createdAt *time.Ticket
	offset    int

	// cachedKey is the cache of the string representation of the ID. It holds
	// a string rather than a *string so that reflect.DeepEqual keeps
	// comparing two IDs by their key, not by the address of a box. See the
	// note on time.Ticket.cachedKey.
	cachedKey atomic.Value
}

// NewRGATreeSplitNodeID creates a new instance of RGATreeSplitNodeID.
func NewRGATreeSplitNodeID(createdAt *time.Ticket, offset int) *RGATreeSplitNodeID {
	return &RGATreeSplitNodeID{
		createdAt: createdAt,
		offset:    offset,
	}
}

// Compare returns an integer comparing two ID. The result will be 0 if
// id==other, -1 if id < other, and +1 if id > other. If the receiver or
// argument is nil, it would panic at runtime. This method is following
// golang standard interface.
func (id *RGATreeSplitNodeID) Compare(other llrb.Key) int {
	if id == nil || other == nil {
		panic("RGATreeSplitNodeID cannot be null")
	}

	o := other.(*RGATreeSplitNodeID)
	compare := id.createdAt.Compare(o.createdAt)
	if compare != 0 {
		return compare
	}

	if id.offset > o.offset {
		return 1
	} else if id.offset < o.offset {
		return -1
	}

	return 0
}

// Equal returns whether the given ID equals or not.
func (id *RGATreeSplitNodeID) Equal(other llrb.Key) bool {
	return id.Compare(other) == 0
}

// CreatedAt returns the creation time of this ID.
func (id *RGATreeSplitNodeID) CreatedAt() *time.Ticket {
	return id.createdAt
}

// Offset returns the offset of this ID.
func (id *RGATreeSplitNodeID) Offset() int {
	return id.offset
}

// Split creates a new ID with an offset from this ID.
func (id *RGATreeSplitNodeID) Split(offset int) *RGATreeSplitNodeID {
	return NewRGATreeSplitNodeID(id.createdAt, id.offset+offset)
}

// ToTestString returns a String containing the metadata of the node id
// for debugging purpose.
func (id *RGATreeSplitNodeID) ToTestString() string {
	return fmt.Sprintf("%s:%d", id.createdAt.ToTestString(), id.offset)
}

func (id *RGATreeSplitNodeID) hasSameCreatedAt(other *RGATreeSplitNodeID) bool {
	return id.createdAt.Compare(other.createdAt) == 0
}

// key returns a string representation of the ID. The result is cached in
// cachedKey, atomically, so the string is built once per ID.
func (id *RGATreeSplitNodeID) key() string {
	if key, ok := id.cachedKey.Load().(string); ok {
		return key
	}

	key := id.createdAt.Key() + ":" + strconv.FormatUint(uint64(id.offset), 10)
	id.cachedKey.Store(key)
	return key
}

// RGATreeSplitNodePos is the position of the text inside the node.
type RGATreeSplitNodePos struct {
	id             *RGATreeSplitNodeID
	relativeOffset int
}

// NewRGATreeSplitNodePos creates a new instance of RGATreeSplitNodePos.
func NewRGATreeSplitNodePos(id *RGATreeSplitNodeID, offset int) *RGATreeSplitNodePos {
	return &RGATreeSplitNodePos{id, offset}
}

func (pos *RGATreeSplitNodePos) getAbsoluteID() *RGATreeSplitNodeID {
	return NewRGATreeSplitNodeID(pos.id.createdAt, pos.id.offset+pos.relativeOffset)
}

// ToTestString returns a String containing the metadata of the position
// for debugging purpose.
func (pos *RGATreeSplitNodePos) ToTestString() string {
	return fmt.Sprintf("%s:%d", pos.id.ToTestString(), pos.relativeOffset)
}

// ID returns the ID of this RGATreeSplitNodePos.
func (pos *RGATreeSplitNodePos) ID() *RGATreeSplitNodeID {
	return pos.id
}

// RelativeOffset returns the relative offset of this RGATreeSplitNodePos.
func (pos *RGATreeSplitNodePos) RelativeOffset() int {
	return pos.relativeOffset
}

// Equal returns whether the given pos equals or not.
func (pos *RGATreeSplitNodePos) Equal(other *RGATreeSplitNodePos) bool {
	if !pos.id.Equal(other.id) {
		return false
	}
	return pos.relativeOffset == other.relativeOffset
}

// RGATreeSplitNode is a node of RGATreeSplit.
type RGATreeSplitNode[V RGATreeSplitValue] struct {
	id        *RGATreeSplitNodeID
	indexNode *splay.Node[*RGATreeSplitNode[V]]
	value     V
	removedAt *time.Ticket

	// The removal ledger. dels are the deletions that removed this node while
	// it was live in the deleter's view; cancels are the deletions undo
	// cancelled. removedAt is the latest uncancelled deletion. !ledgered means
	// the ledger is just removedAt.
	ledgered bool
	dels     []*time.Ticket
	cancels  []LedgerCancel

	prev    *RGATreeSplitNode[V]
	next    *RGATreeSplitNode[V]
	insPrev *RGATreeSplitNode[V]
	insNext *RGATreeSplitNode[V]
}

// NewRGATreeSplitNode creates a new instance of RGATreeSplit.
func NewRGATreeSplitNode[V RGATreeSplitValue](id *RGATreeSplitNodeID, value V) *RGATreeSplitNode[V] {
	node := &RGATreeSplitNode[V]{
		id:    id,
		value: value,
	}
	node.indexNode = splay.NewNode(node)

	return node
}

// ID returns the ID of this RGATreeSplitNode.
func (s *RGATreeSplitNode[V]) ID() *RGATreeSplitNodeID {
	return s.id
}

// IDString returns the string representation of the ID.
func (s *RGATreeSplitNode[V]) IDString() string {
	return s.id.key()
}

// InsPrevID returns previous node ID at the time of this node insertion.
func (s *RGATreeSplitNode[V]) InsPrevID() *RGATreeSplitNodeID {
	if s.insPrev == nil {
		return nil
	}

	return s.insPrev.id
}

func (s *RGATreeSplitNode[V]) contentLen() int {
	return s.value.Len()
}

// Len returns the length of this node.
func (s *RGATreeSplitNode[V]) Len() int {
	if s.removedAt != nil {
		return 0
	}
	return s.contentLen()
}

// RemovedAt return the remove time of this node.
func (s *RGATreeSplitNode[V]) RemovedAt() *time.Ticket {
	return s.removedAt
}

// SetRemovedAt sets the removal time of this node. It drops the ledger.
func (s *RGATreeSplitNode[V]) SetRemovedAt(removedAt *time.Ticket) {
	s.removedAt = removedAt
	s.ledgered, s.dels, s.cancels = false, nil, nil
}

// Ledger returns the removal ledger: whether there is one, the deletions and
// the cancels.
func (s *RGATreeSplitNode[V]) Ledger() (bool, []*time.Ticket, []LedgerCancel) {
	return s.ledgered, s.dels, s.cancels
}

// RemovalEvents returns the ledger as one list: every removal and every
// cancel's ticket except removedAt, in ticket order. Nil when removedAt says
// it all. An actor's events alternate in ticket order -- it removes a piece
// only while the piece is live in its view, and its undo cancels its one
// uncancelled removal -- so SetRemovalEvents can tell them apart by place.
func (s *RGATreeSplitNode[V]) RemovalEvents() []*time.Ticket {
	if !s.ledgered {
		return nil
	}
	var events []*time.Ticket
	for _, d := range s.dels {
		if s.removedAt == nil || d.Compare(s.removedAt) != 0 {
			events = append(events, d)
		}
	}
	for _, c := range s.cancels {
		events = append(events, c.CancelledAt)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Compare(events[j]) < 0 })
	return events
}

// SetRemovalEvents rebuilds the ledger from removedAt and the events
// RemovalEvents returned: per actor, in ticket order, a removal then the
// cancel of it. It fails on a repeated ticket, which would pair a cancel
// with a removal that is not older, and when the result does not reproduce
// removedAt, and leaves the node as it was.
func (s *RGATreeSplitNode[V]) SetRemovalEvents(events []*time.Ticket) error {
	if len(events) == 0 {
		return nil
	}
	if err := s.setRemovalEvents(events); err != nil {
		s.ledgered, s.dels, s.cancels = false, nil, nil
		return err
	}
	return nil
}

func (s *RGATreeSplitNode[V]) setRemovalEvents(events []*time.Ticket) error {
	all := append([]*time.Ticket(nil), events...)
	if s.removedAt != nil {
		all = append(all, s.removedAt)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Compare(all[j]) < 0 })
	for i := 1; i < len(all); i++ {
		if all[i].Compare(all[i-1]) == 0 {
			return fmt.Errorf("removal events repeat a ticket")
		}
	}

	var dels []*time.Ticket
	var cancels []LedgerCancel
	open := map[time.ActorID]*time.Ticket{}
	for _, t := range all {
		if d, ok := open[t.ActorID()]; ok {
			cancels = append(cancels, LedgerCancel{Deletion: d, CancelledAt: t})
			delete(open, t.ActorID())
			continue
		}
		dels = append(dels, t)
		open[t.ActorID()] = t
	}

	removedAt := s.removedAt
	s.ledgered, s.dels, s.cancels = true, dels, cancels
	s.recompute()
	if (removedAt == nil) != (s.removedAt == nil) ||
		(removedAt != nil && removedAt.Compare(s.removedAt) != 0) {
		s.removedAt = removedAt
		return fmt.Errorf("removal events do not reproduce removed_at")
	}
	return nil
}

func (s *RGATreeSplitNode[V]) copyLedger(other *RGATreeSplitNode[V]) {
	s.ledgered = other.ledgered
	s.dels = append([]*time.Ticket(nil), other.dels...)
	s.cancels = append([]LedgerCancel(nil), other.cancels...)
}

// removals returns the deletions in the ledger without building one: a node
// without a ledger was removed by removedAt alone, if at all.
func (s *RGATreeSplitNode[V]) removals() []*time.Ticket {
	if s.ledgered {
		return s.dels
	}
	if s.removedAt != nil {
		return []*time.Ticket{s.removedAt}
	}
	return nil
}

func (s *RGATreeSplitNode[V]) ledger() []*time.Ticket {
	if !s.ledgered {
		s.ledgered = true
		s.dels = nil
		if s.removedAt != nil {
			s.dels = []*time.Ticket{s.removedAt}
		}
	}
	return s.dels
}

func (s *RGATreeSplitNode[V]) isCancelled(d *time.Ticket) bool {
	for _, c := range s.cancels {
		if c.Deletion.Compare(d) == 0 {
			return true
		}
	}
	return false
}

// cancelsByDeletion indexes the ledger's cancels by the deletion each one
// cancels. Ticket.Key is lamport:delimiter:actor, so two tickets share a key
// exactly when Compare says they are equal, and a deletion is cancelled at
// most once (cancelRemoval and setRemovalEvents both pair one to one).
//
// Every walk of the ledger takes this index rather than scanning the cancels
// per deletion: the ledger of a decoded node is as long as whoever sent it
// made it, and a scan per deletion would make reading one quadratic in that
// length.
func (s *RGATreeSplitNode[V]) cancelsByDeletion() map[string]*time.Ticket {
	if len(s.cancels) == 0 {
		return nil
	}
	index := make(map[string]*time.Ticket, len(s.cancels))
	for _, c := range s.cancels {
		index[c.Deletion.Key()] = c.CancelledAt
	}
	return index
}

func (s *RGATreeSplitNode[V]) recompute() {
	cancels := s.cancelsByDeletion()
	var latest *time.Ticket
	for _, d := range s.ledger() {
		if _, ok := cancels[d.Key()]; ok {
			continue
		}
		if latest == nil || d.After(latest) {
			latest = d
		}
	}
	s.removedAt = latest
}

// recordRemoval adds a deletion to the ledger. A node's first removal is
// just removedAt; the ledger is built only when a second removal or a cancel
// needs it.
func (s *RGATreeSplitNode[V]) recordRemoval(removedAt *time.Ticket) {
	if !s.ledgered && s.removedAt == nil {
		s.removedAt = removedAt
		return
	}
	found := false
	cancels := s.cancelsByDeletion()
	for _, d := range s.ledger() {
		if d.Compare(removedAt) == 0 {
			found = true
			break
		}
		// An actor removes a piece only while it is live in its view, so it
		// never holds two uncancelled removals; a change whose vector leaves
		// out its own earlier removal is not honest, and recording it would
		// break the pairing removal_events relies on and grow the ledger.
		if _, cancelled := cancels[d.Key()]; d.ActorID() == removedAt.ActorID() && !cancelled {
			return
		}
	}
	if !found {
		s.dels = append(s.dels, removedAt)
	}
	s.recompute()
}

// cancelRemoval cancels one deletion (an undo of it). Returns whether the
// node is live afterwards.
func (s *RGATreeSplitNode[V]) cancelRemoval(deletion, at *time.Ticket) bool {
	s.ledger()
	if !s.isCancelled(deletion) {
		s.cancels = append(s.cancels, LedgerCancel{Deletion: deletion, CancelledAt: at})
	}
	s.recompute()
	return s.removedAt == nil
}

// pruneStable drops each removal whose cancel is known to every replica, with
// that cancel. A change that arrives later knows both, so the pair never
// decides isRemovedInView again, and dropping it keeps an undo-heavy text
// from carrying every removal it ever had. A removal is older than its
// cancel by the same actor, so the cancel being known is enough. What is
// left is the default ledger once removedAt alone says it.
func (s *RGATreeSplitNode[V]) pruneStable(vector time.VersionVector) {
	var cancels []LedgerCancel
	var dropped map[string]struct{}
	for _, c := range s.cancels {
		if !vector.EqualToOrAfter(c.CancelledAt) {
			cancels = append(cancels, c)
			continue
		}
		if dropped == nil {
			dropped = make(map[string]struct{}, len(s.cancels))
		}
		dropped[c.Deletion.Key()] = struct{}{}
	}
	dels := s.dels
	if len(dropped) > 0 {
		kept := dels[:0:0]
		for _, d := range dels {
			if _, ok := dropped[d.Key()]; !ok {
				kept = append(kept, d)
			}
		}
		dels = kept
	}
	s.dels, s.cancels = dels, cancels
	if len(cancels) == 0 && (len(dels) == 0 ||
		(len(dels) == 1 && s.removedAt != nil && dels[0].Compare(s.removedAt) == 0)) {
		s.ledgered, s.dels = false, nil
	}
}

// uncancelledRemovalBy returns the removal by actor no undo cancelled, if any.
func (s *RGATreeSplitNode[V]) uncancelledRemovalBy(actor time.ActorID) *time.Ticket {
	cancels := s.cancelsByDeletion()
	for _, d := range s.removals() {
		if _, cancelled := cancels[d.Key()]; d.ActorID() == actor && !cancelled {
			return d
		}
	}
	return nil
}

// HeldFromPurge tells whether GC must keep this tombstone under vector, the
// versions every replica has seen. A node removed by two or more deletions
// no undo cancelled stays: an undo of one of them must find it still held by
// the others, and a purged node could not say so. A node whose ledger is not
// yet stable stays too: every deletion and every cancel in it must be known
// to all replicas, so any change that arrives after the purge already knew
// them, and a node a restore recreates with only the removal it cancels
// answers isRemovedInView as the full ledger would. Once that holds and a
// single removal is left, a restore that finds the piece gone can only be
// cancelling that removal, and recreates it.
func (s *RGATreeSplitNode[V]) HeldFromPurge(vector time.VersionVector) bool {
	if !s.ledgered {
		return false
	}
	// A cancelled deletion is older than its cancel by the same actor, so a
	// stable cancel makes it stable too; an uncancelled one is removedAt,
	// which GC checks first, or one of two that keep the node anyway.
	n := 0
	cancels := s.cancelsByDeletion()
	for _, d := range s.dels {
		if _, cancelled := cancels[d.Key()]; !cancelled {
			n++
		}
	}
	for _, c := range s.cancels {
		if !vector.EqualToOrAfter(c.CancelledAt) {
			return true
		}
	}
	return n >= 2
}

// isRemovedInView tells whether the node was removed in the view of the
// given version vector: a deletion it knew that no undo it knew cancelled.
func (s *RGATreeSplitNode[V]) isRemovedInView(vector time.VersionVector) bool {
	cancels := s.cancelsByDeletion()
	for _, d := range s.removals() {
		if !time.TicketKnown(vector, d) {
			continue
		}
		if at, ok := cancels[d.Key()]; ok && time.TicketKnown(vector, at) {
			continue
		}
		return true
	}
	return false
}

// canRemove tells whether a deletion at editedAt may remove (or overwrite
// the tombstone of) this node.
func (s *RGATreeSplitNode[V]) canRemove(editedAt *time.Ticket, creationKnown, tombstoneKnown bool) bool {
	if !creationKnown {
		return false
	}
	if s.removedAt == nil {
		return true
	}
	return !tombstoneKnown && editedAt.After(s.removedAt)
}

// Marshal returns the JSON encoding of this node.
func (s *RGATreeSplitNode[V]) Marshal() string {
	return s.value.Marshal()
}

// String returns the string representation of this node.
func (s *RGATreeSplitNode[V]) String() string {
	return s.value.String()
}

// DataSize returns the data of this node.
func (s *RGATreeSplitNode[V]) DataSize() resource.DataSize {
	dataSize := s.value.DataSize()

	if s.id != nil {
		dataSize.Meta += time.TicketSize
	}

	if s.removedAt != nil {
		dataSize.Meta += time.TicketSize
	}

	return dataSize
}

// DeepCopy returns a new instance of this RGATreeSplitNode without structural info.
func (s *RGATreeSplitNode[V]) DeepCopy() *RGATreeSplitNode[V] {
	node := &RGATreeSplitNode[V]{
		id:        s.id,
		value:     s.value.DeepCopy().(V),
		removedAt: s.removedAt,
	}
	node.copyLedger(s)
	node.indexNode = splay.NewNode(node)

	return node
}

// LinkPieces links every piece to the one before it in its insertion. Call it
// on a split whose nodes were just read from another one or from a snapshot.
//
// The link is the nearest lower offset of the same insertion, so the IDs alone
// give it. Looking up a stored link while reading does not: an undo can bring a
// purged piece back behind a later piece of its insertion, so a piece can be
// read before the one it links to.
func (s *RGATreeSplit[V]) LinkPieces() {
	for node := s.initialHead.next; node != nil; node = node.next {
		if node.id.offset == 0 {
			continue
		}
		before := NewRGATreeSplitNodeID(node.createdAt(), node.id.offset-1)
		if prev := s.findFloorNode(before); prev != nil {
			node.SetInsPrev(prev)
		}
	}
}

// SetInsPrev sets previous node of this node insertion.
func (s *RGATreeSplitNode[V]) SetInsPrev(node *RGATreeSplitNode[V]) {
	s.insPrev = node
	node.insNext = s
}

func (s *RGATreeSplitNode[V]) setPrev(node *RGATreeSplitNode[V]) {
	s.prev = node
	node.next = s
}

func (s *RGATreeSplitNode[V]) split(offset int) *RGATreeSplitNode[V] {
	newNode := NewRGATreeSplitNode(
		s.id.Split(offset),
		s.value.Split(offset).(V),
	)
	newNode.removedAt = s.removedAt
	newNode.copyLedger(s)
	return newNode
}

func (s *RGATreeSplitNode[V]) createdAt() *time.Ticket {
	return s.id.createdAt
}

// toTestString returns a String containing the metadata of the node
// for debugging purpose.
func (s *RGATreeSplitNode[V]) toTestString() string {
	return fmt.Sprintf("%s %s", s.id.ToTestString(), s.value.toTestString())
}

// canStyle checks if node is able to set style.
//
// The only question is whether the styling change knew this node existed. It
// deliberately does NOT ask whether the node has since been removed, and that
// is a convergence requirement rather than a preference: a style is applied
// unconditionally on the replica that issues it -- the node is live there, or
// the range would not have reached it -- and can never be retracted
// afterwards. Every other replica has to apply it too.
//
// Any rule that reads removedAt is delivery-order dependent, because
// removedAt is last-writer-wins and MUTABLE: Remove overwrites it when a
// removal the node has not seen arrives with a later ticket, while a style is
// evaluated once, when it arrives. Two clients deleting the same run
// concurrently plus a third styling over it is enough to make replicas
// disagree, and no single stored ticket fixes it -- the replica cannot know
// which of the concurrent removals the styler had seen. The predicate has to
// not depend on removal state at all.
//
// The cost is that a style covers text the same client had already deleted,
// invisibly, so undoing the style and then the deletion brings the text back
// without the attributes it carried. That is the price of the replicas
// agreeing.
func (s *RGATreeSplitNode[V]) canStyle(vector time.VersionVector) bool {
	return time.TicketKnown(vector, s.createdAt())
}

// Value returns the value of this node.
func (s *RGATreeSplitNode[V]) Value() V {
	return s.value
}

// RGATreeSplit is a block-based list with improved index-based lookup in RGA.
// The difference from RGATreeList is that it has data on a block basis to
// reduce the size of CRDT metadata. When an Edit occurs on a block,
// the block is split.
type RGATreeSplit[V RGATreeSplitValue] struct {
	initialHead *RGATreeSplitNode[V]
	treeByIndex *splay.Tree[*RGATreeSplitNode[V]]
	treeByID    *llrb.Tree[*RGATreeSplitNodeID, *RGATreeSplitNode[V]]

	// pendingGCPairs buffers GC pairs for nodes that were created
	// already-tombstoned by splitting a removed node. Such pieces inherit
	// removedAt without ever passing through Remove(), so they would
	// otherwise never be registered for GC. edit, Text.Style and
	// Text.RemoveStyle drain this buffer into the GC pairs they return.
	pendingGCPairs []GCPair

	// cancelled holds the nodes whose ledger has a cancel, the only ones
	// PruneLedgers can drop anything from. Nil until first needed: a tree
	// decoded from a snapshot or deep-copied fills it with one scan.
	cancelled map[*RGATreeSplitNode[V]]struct{}
}

// trackCancelled records that node's ledger has a cancel.
func (s *RGATreeSplit[V]) trackCancelled(node *RGATreeSplitNode[V]) {
	if s.cancelled == nil {
		s.scanCancelled()
	}
	s.cancelled[node] = struct{}{}
}

func (s *RGATreeSplit[V]) scanCancelled() {
	s.cancelled = make(map[*RGATreeSplitNode[V]]struct{})
	for node := s.initialHead; node != nil; node = node.next {
		if len(node.cancels) > 0 {
			s.cancelled[node] = struct{}{}
		}
	}
}

// HasCancelledRemovals reports whether any node's ledger holds a cancel.
func (s *RGATreeSplit[V]) HasCancelledRemovals() bool {
	if s.cancelled == nil {
		s.scanCancelled()
	}
	return len(s.cancelled) > 0
}

// PruneLedgers drops, from every node's ledger, the removals whose cancels
// the given vector covers (see pruneStable). It returns how many nodes still
// hold a cancel.
func (s *RGATreeSplit[V]) PruneLedgers(vector time.VersionVector) int {
	if s.cancelled == nil {
		s.scanCancelled()
	}
	for node := range s.cancelled {
		node.pruneStable(vector)
		if len(node.cancels) == 0 {
			delete(s.cancelled, node)
		}
	}
	return len(s.cancelled)
}

// NewRGATreeSplit creates a new instance of RGATreeSplit.
func NewRGATreeSplit[V RGATreeSplitValue](initialHead *RGATreeSplitNode[V]) *RGATreeSplit[V] {
	treeByIndex := splay.NewTree(initialHead.indexNode)
	treeByID := llrb.NewTree[*RGATreeSplitNodeID, *RGATreeSplitNode[V]]()
	treeByID.Put(initialHead.ID(), initialHead)

	return &RGATreeSplit[V]{
		initialHead: initialHead,
		treeByIndex: treeByIndex,
		treeByID:    treeByID,
	}
}

func (s *RGATreeSplit[V]) createRange(from, to int) (*RGATreeSplitNodePos, *RGATreeSplitNodePos, error) {
	fromPos, err := s.findNodePos(from)
	if err != nil {
		return nil, nil, err
	}
	if from == to {
		return fromPos, fromPos, nil
	}

	toPos, err := s.findNodePos(to)
	if err != nil {
		return nil, nil, err
	}

	return fromPos, toPos, nil
}

func (s *RGATreeSplit[V]) findNodePos(index int) (*RGATreeSplitNodePos, error) {
	splayNode, offset, err := s.treeByIndex.FindForText(index)
	if err != nil {
		return nil, err
	}
	node := splayNode.Value()
	return &RGATreeSplitNodePos{
		id:             node.ID(),
		relativeOffset: offset,
	}, nil
}

func (s *RGATreeSplit[V]) findNodeWithSplit(
	pos *RGATreeSplitNodePos,
	updatedAt *time.Ticket,
) (*RGATreeSplitNode[V], *RGATreeSplitNode[V], resource.DataSize, error) {
	absoluteID := pos.getAbsoluteID()
	node, err := s.findFloorNodePreferToLeft(absoluteID)
	if err != nil {
		return nil, nil, resource.DataSize{}, err
	}

	relativeOffset := absoluteID.offset - node.id.offset

	_, diff, err := s.splitNode(node, relativeOffset)
	if err != nil {
		return nil, nil, resource.DataSize{}, err
	}

	for node.next != nil && node.next.createdAt().After(updatedAt) {
		node = node.next
	}

	return node, node.next, diff, nil
}

func (s *RGATreeSplit[V]) findFloorNodePreferToLeft(id *RGATreeSplitNodeID) (*RGATreeSplitNode[V], error) {
	node := s.findFloorNode(id)
	if node == nil {
		return nil, fmt.Errorf("the node of the given id should be found: %s", s.ToTestString())
	}

	if id.offset > 0 && node.id.offset == id.offset {
		// NOTE: InsPrev may not be present due to GC.
		if node.insPrev == nil {
			return node, nil
		}
		node = node.insPrev
	}

	return node, nil
}

// normalizePos converts a local position (id, relativeOffset) into a single
// absolute offset measured from the head (0:0) of the physical chain, so the
// position keeps meaning the same place regardless of how the chain is split
// later.
//
// JS sums the length of every node on the prev chain. Go reads the same sum
// from treeByIndex instead: every node on the chain is in it, in chain order,
// weighted by its live length (a tombstone stays in with weight zero; only
// Purge takes a node out, and Purge unlinks it from the chain too). A local
// edit normalizes its position to build its reverse operation, so a linear
// walk here makes typing a document quadratic.
func (s *RGATreeSplit[V]) normalizePos(pos *RGATreeSplitNodePos) (*RGATreeSplitNodePos, error) {
	node := s.findFloorNode(pos.id)
	if node == nil {
		return nil, fmt.Errorf("the node of the given id should be found: %s", pos.ToTestString())
	}

	index := s.treeByIndex.IndexOf(node.indexNode)
	if index < 0 {
		return nil, fmt.Errorf("the node of the given id should be indexed: %s", pos.ToTestString())
	}

	return NewRGATreeSplitNodePos(s.initialHead.id, index+pos.relativeOffset), nil
}

// refinePos remaps the given position onto the current split chain.
//
//   - Traverses the physical next chain (not insNext).
//   - Counts only live characters: removed nodes have length 0, so they are
//     stepped over without consuming any of the offset.
//   - If the offset exceeds the length of the current node, it moves forward
//     through next nodes, subtracting lengths, until the offset fits.
//   - If it runs out of nodes, it snaps to the end of the last one.
//
// For example, a position (1:2:0, rel=5) taken before ["12345"](1:2:0) was
// split into ["1"](1:2:0) ["23"](1:2:1) ["45"](1:2:3) refines to (1:2:3,
// rel=2), the same place in the text.
//
// A pure split preserves the place, as above; a deletion does not. The offset
// itself is preserved -- it is only reinterpreted against the live text -- and
// removed runs contribute zero length, so they are skipped without consuming
// any of it. The position therefore ends up naming a character further along
// than the one it originally sat beside. For example, in ["01"]{"23"}["456789"]
// offset 4 named the boundary after "3" before "23" was removed, and names the
// boundary after "5" now.
func (s *RGATreeSplit[V]) refinePos(pos *RGATreeSplitNodePos) (*RGATreeSplitNodePos, error) {
	node := s.findFloorNode(pos.id)
	if node == nil {
		return nil, fmt.Errorf("the node of the given id should be found: %s", pos.ToTestString())
	}

	offsetInPart := pos.relativeOffset
	partLen := node.contentLen()
	for offsetInPart > partLen {
		offsetInPart -= partLen

		next := node.next
		if next == nil {
			return NewRGATreeSplitNodePos(node.id, partLen), nil
		}

		node = next
		partLen = node.Len()
	}

	return NewRGATreeSplitNodePos(node.id, offsetInPart), nil
}

func (s *RGATreeSplit[V]) splitNode(
	node *RGATreeSplitNode[V],
	offset int,
) (*RGATreeSplitNode[V], resource.DataSize, error) {
	var diff resource.DataSize

	if offset < 0 || offset > node.contentLen() {
		return nil, diff, fmt.Errorf("offset should be within the range of length: %s", s.ToTestString())
	}

	if offset == 0 {
		return node, diff, nil
	} else if offset == node.contentLen() {
		return node.next, diff, nil
	}

	prevSize := node.DataSize()

	splitNode := node.split(offset)
	if len(splitNode.cancels) > 0 && s.cancelled != nil {
		s.cancelled[splitNode] = struct{}{}
	}
	s.treeByIndex.UpdateWeight(splitNode.indexNode)
	s.InsertAfter(node, splitNode)

	insNext := node.insNext
	if insNext != nil {
		insNext.SetInsPrev(splitNode)
	}
	splitNode.SetInsPrev(node)

	// NOTE(hackerwins): Calculate data size after node splitting:
	// Take the sum of the two split nodes(left and right) minus the size of
	// the original node. This calculates the net metadata overhead added by
	// the split operation.
	diff.Add(node.DataSize(), splitNode.DataSize())
	diff.Sub(prevSize)

	// A split deep-copies the value's attributes, so every tombstone among
	// them is duplicated under the new node. The copy was never in
	// docSize.Live -- DataSize excludes removed attributes -- so it enters GC
	// only, and purge subtracts the same size back out.
	if src, ok := any(splitNode.value).(gcAttrSource); ok {
		for _, attr := range src.removedAttrs() {
			gcSize := attr.DataSize()
			s.pendingGCPairs = append(s.pendingGCPairs, GCPair{
				Parent:     src,
				Child:      attr,
				GCOnlySize: &gcSize,
			})
		}
	}

	// NOTE: A piece split off an already-tombstoned node inherits
	// removedAt without going through Remove(), so no GC pair is created
	// for it in the normal deletion path. Buffer one here so it can be
	// purged; otherwise it stays in the list forever. The piece was never
	// live, so the net-new size the split created goes straight to
	// docSize.GC when the pair is registered; return a zero diff to the
	// caller (which accounts diffs to docSize.Live).
	if splitNode.removedAt != nil {
		gcSize := diff
		s.pendingGCPairs = append(s.pendingGCPairs, GCPair{
			Parent:     s,
			Child:      splitNode,
			GCOnlySize: &gcSize,
		})
		return splitNode, resource.DataSize{}, nil
	}

	return splitNode, diff, nil
}

// drainPendingGCPairs returns the GC pairs buffered for born-tombstoned
// split pieces and clears the buffer.
func (s *RGATreeSplit[V]) drainPendingGCPairs() []GCPair {
	pairs := s.pendingGCPairs
	s.pendingGCPairs = nil
	return pairs
}

// InsertAfter inserts the given node after the given previous node.
func (s *RGATreeSplit[V]) InsertAfter(prev, node *RGATreeSplitNode[V]) *RGATreeSplitNode[V] {
	next := prev.next
	node.setPrev(prev)
	if next != nil {
		next.setPrev(node)
	}

	s.treeByID.Put(node.id, node)
	s.treeByIndex.InsertAfter(prev.indexNode, node.indexNode)

	return node
}

// InitialHead returns the head node of this RGATreeSplit.
func (s *RGATreeSplit[V]) InitialHead() *RGATreeSplitNode[V] {
	return s.initialHead
}

// FindNode returns the node of the given ID.
func (s *RGATreeSplit[V]) FindNode(id *RGATreeSplitNodeID) *RGATreeSplitNode[V] {
	if id == nil {
		return nil
	}

	return s.findFloorNode(id)
}

// CheckWeight returns false when there is an incorrect weight node.
// for debugging purpose.
func (s *RGATreeSplit[V]) CheckWeight() bool {
	return s.treeByIndex.CheckWeight()
}

func (s *RGATreeSplit[V]) findFloorNode(id *RGATreeSplitNodeID) *RGATreeSplitNode[V] {
	key, value := s.treeByID.Floor(id)
	if key == nil {
		return nil
	}

	if !key.Equal(id) && !key.hasSameCreatedAt(id) {
		return nil
	}

	return value
}

// edit deletes the given range and, if content is non-empty, inserts it in
// place. Besides the GC pairs for deleted nodes, it also reports those nodes
// as restoreSpanValues (identity + value), captured in the same walk that
// builds the GC pairs, so a caller can revive or re-remove them by identity
// later without a second traversal over the removed nodes.
func (s *RGATreeSplit[V]) edit(
	from *RGATreeSplitNodePos,
	to *RGATreeSplitNodePos,
	content V,
	editedAt *time.Ticket,
	versionVector time.VersionVector,
) (*RGATreeSplitNodePos, []GCPair, resource.DataSize, []restoreSpanValue[V], error) {
	var diff resource.DataSize

	// 01. Split nodes with from and to
	toLeft, toRight, diffTo, err := s.findNodeWithSplit(to, editedAt)
	if err != nil {
		return nil, s.drainPendingGCPairs(), diff, nil, err
	}

	fromLeft, fromRight, diffFrom, err := s.findNodeWithSplit(from, editedAt)
	if err != nil {
		diff.Add(diffTo)
		return nil, s.drainPendingGCPairs(), diff, nil, err
	}

	diff.Add(diffTo, diffFrom)

	// 02. delete between from and to
	nodesToDelete := s.findBetween(fromRight, toRight)
	removedNodes := s.deleteNodes(nodesToDelete, editedAt, versionVector)

	var caretID *RGATreeSplitNodeID
	if toRight == nil {
		caretID = toLeft.id
	} else {
		caretID = toRight.id
	}
	caretPos := NewRGATreeSplitNodePos(caretID, 0)

	// 03. insert a new node
	if content.Len() > 0 {
		inserted := s.InsertAfter(fromLeft, NewRGATreeSplitNode(NewRGATreeSplitNodeID(editedAt, 0), content))
		diff.Add(inserted.DataSize())

		caretPos = NewRGATreeSplitNodePos(inserted.id, inserted.contentLen())
	}

	// 04. add removed node
	var pairs []GCPair
	var removedSpans []restoreSpanValue[V]
	// In document order, not the map's: restore anchors each recreated
	// fragment after the one before it, so the spans of the reverse must
	// arrive left to right.
	for _, removedNode := range nodesToDelete {
		if removedNodes[removedNode.id.key()] != removedNode {
			continue
		}
		pairs = append(pairs, GCPair{
			Parent: s,
			Child:  removedNode,
		})
		// NOTE: value aliases the live node's value rather than deep-copying
		// it (unlike JS's rga_tree_split.ts substring(0), which copies
		// specifically because a later split of the tombstone must not
		// mutate already-captured content — some V.Split implementations,
		// e.g. TextValue, mutate their receiver). Safe today only because
		// every caller (Text.Edit) flattens each span's value into plain
		// strings before returning, with no further split of these nodes
		// happening in between. If a future caller holds onto this
		// restoreSpanValue instead of flattening it immediately, it must
		// deep-copy value first.
		removedSpans = append(removedSpans, restoreSpanValue[V]{
			createdAt: removedNode.createdAt(),
			start:     removedNode.ID().Offset(),
			end:       removedNode.ID().Offset() + removedNode.contentLen(),
			value:     removedNode.Value(),
		})
	}

	pairs = append(pairs, s.drainPendingGCPairs()...)

	return caretPos, pairs, diff, removedSpans, nil
}

func (s *RGATreeSplit[V]) findBetween(from, to *RGATreeSplitNode[V]) []*RGATreeSplitNode[V] {
	current := from
	var nodes []*RGATreeSplitNode[V]
	for current != nil && current != to {
		nodes = append(nodes, current)
		current = current.next
	}
	return nodes
}

func (s *RGATreeSplit[V]) deleteNodes(
	candidates []*RGATreeSplitNode[V],
	editedAt *time.Ticket,
	vector time.VersionVector,
) map[string]*RGATreeSplitNode[V] {
	removed := make(map[string]*RGATreeSplitNode[V])
	if len(candidates) == 0 {
		return removed
	}

	var nodesToKeep []*RGATreeSplitNode[V]
	leftEdge, rightEdge := s.findEdgesOfCandidates(candidates)
	nodesToKeep = append(nodesToKeep, leftEdge)

	isLocal := len(vector) == 0
	for _, n := range candidates {
		// NOTE(hackerwins): Determine if the node's creation event was visible.
		creationKnown := false
		if isLocal {
			creationKnown = true
		} else if l, ok := vector.Get(n.createdAt().ActorID()); ok && l >= n.createdAt().Lamport() {
			creationKnown = true
		}

		// NOTE(hackerwins): Determine if existing tombstone was already causally known.
		tombstoneKnown := false
		if n.removedAt != nil {
			if isLocal {
				tombstoneKnown = true
			} else if l, ok := vector.Get(n.removedAt.ActorID()); ok && l >= n.removedAt.Lamport() {
				tombstoneKnown = true
			}
		}

		// Once a tombstone can be cancelled by an undo, "the deleter knew the
		// node" is not enough -- the node has to have been LIVE in the
		// deleter's view, or a deletion removes text its author never saw.
		liveInView := n.removedAt == nil
		if !isLocal {
			liveInView = creationKnown && !n.isRemovedInView(vector)
		}
		if liveInView && n.canRemove(editedAt, creationKnown, tombstoneKnown) {
			wasLive := n.removedAt == nil
			n.recordRemoval(editedAt)
			if wasLive {
				removed[n.id.key()] = n
				continue
			}
		} else if !isLocal && liveInView && n.removedAt != nil {
			// A node this deletion saw live but someone else removed
			// concurrently records the deletion all the same.
			n.recordRemoval(editedAt)
		}
		nodesToKeep = append(nodesToKeep, n)
	}

	nodesToKeep = append(nodesToKeep, rightEdge)
	s.deleteIndexNodes(nodesToKeep)

	return removed
}

// findEdgesOfCandidates finds the edges outside `candidates`,
// (which has not already been deleted, or be undefined but not yet implemented)
// right edge is undefined means `candidates` contains the end of text.
func (s *RGATreeSplit[V]) findEdgesOfCandidates(
	candidates []*RGATreeSplitNode[V],
) (*RGATreeSplitNode[V], *RGATreeSplitNode[V]) {
	return candidates[0].prev, candidates[len(candidates)-1].next
}

// deleteIndexNodes clears the index nodes of the given deletion boundaries.
// The boundaries mean the nodes that will not be deleted in the range.
func (s *RGATreeSplit[V]) deleteIndexNodes(boundaries []*RGATreeSplitNode[V]) {
	for i := 0; i < len(boundaries)-1; i++ {
		leftBoundary := boundaries[i]
		rightBoundary := boundaries[i+1]
		if leftBoundary.next == rightBoundary {
			// If there is no node to delete between boundaries, do notting.
			continue
		} else if rightBoundary == nil {
			s.treeByIndex.DeleteRange(leftBoundary.indexNode, nil)
		} else {
			s.treeByIndex.DeleteRange(leftBoundary.indexNode, rightBoundary.indexNode)
		}
	}
}

// subValue returns a deep copy of full restricted to [from, to). full is
// left unmodified.
func subValue[V RGATreeSplitValue](full V, from, to int) V {
	cp := full.DeepCopy()
	tail := cp.Split(from) // cp=[0,from), tail=[from,len)
	tail.Split(to - from)  // tail=[from,to), discard [to,len)
	return tail.(V)
}

// restore re-establishes the characters in spans under their ORIGINAL
// identities. Per overlapping region:
//   - live piece exists       → skip (idempotent; another restore already revived it)
//   - tombstoned piece exists → clear removedAt (un-tombstone)
//   - no piece exists (GC'd)  → recreate a node with the original ID
//
// Returns (untombstoned, recreated, stillTombstoned, diff):
//   - untombstoned: nodes flipped tombstone→live (caller GC-unregisters the
//     pre-existing ones and moves their size GC→Live)
//   - recreated: brand-new live nodes for purged regions (caller adds their
//     size to Live)
//   - stillTombstoned: born-tombstoned split remainders (drained
//     pendingGCPairs), including split-born targets so the caller can
//     register them before un-registering (keeps GC accounting balanced)
//   - diff: the net docSize diff from splitting live pieces at the operation's
//     anchor (caller adds it to Live)
func (s *RGATreeSplit[V]) restore(
	spans []restoreSpanValue[V],
	fromPos, toPos *RGATreeSplitNodePos,
	executedAt *time.Ticket,
	vector time.VersionVector,
) (
	untombstoned, recreated []*RGATreeSplitNode[V], stillTombstoned []GCPair, diff resource.DataSize, err error,
) {
	// When a recreated fragment has no surviving same-insertion anchor,
	// chaining after the node placed last keeps a purged multi-fragment run in
	// left-to-right order instead of each fragment prepending at the same fixed
	// fallback (initialHead), which would rebuild the run reversed.
	var chain restoreChain[V]
	for _, span := range spans {
		pieces := s.findPiecesOverlapping(span.createdAt, span.start, span.end)

		cursor := span.start
		pieceIdx := 0
		for cursor < span.end {
			var piece *RGATreeSplitNode[V]
			pieceStart, pieceEnd := math.MaxInt, math.MaxInt
			if pieceIdx < len(pieces) {
				piece = pieces[pieceIdx]
				pieceStart = piece.ID().Offset()
				pieceEnd = pieceStart + piece.contentLen()
			}

			if piece != nil && pieceStart <= cursor {
				overlapEnd := min(pieceEnd, span.end)
				if piece.removedAt != nil {
					target, _, isoErr := s.isolateRange(piece, cursor, overlapEnd)
					if isoErr != nil {
						return nil, nil, nil, diff, isoErr
					}
					// An undo reverses its own actor's change, so the removal it
					// cancels is the one uncancelled removal by that actor:
					// one actor cannot remove a piece already removed in its
					// view. No other removal holds it if there is none.
					live := false
					if d := target.uncancelledRemovalBy(executedAt.ActorID()); d != nil {
						live = target.cancelRemoval(d, executedAt)
						s.trackCancelled(target)
					}
					if live {
						s.treeByIndex.Splay(target.indexNode)
						untombstoned = append(untombstoned, target)
					}
					chain.last = target
				} else {
					chain.last = piece
				}
				cursor = overlapEnd
				if overlapEnd >= pieceEnd {
					pieceIdx++
				}
			} else {
				// A purged piece had a single uncancelled removal, stable on
				// every replica (see HeldFromPurge), so this restore can only
				// be cancelling that one: recreate it.
				gapEnd := min(pieceStart, span.end)
				val := subValue(span.value, cursor-span.start, gapEnd-span.start)
				newNode := NewRGATreeSplitNode(
					NewRGATreeSplitNodeID(span.createdAt, cursor), val)
				// The purged removal was known to every replica before the
				// purge, so every change that can arrive later knows it. A
				// stand-in removal by the same actor at lamport 0, which
				// every such change's vector covers, keeps that answer for
				// isRemovedInView, with this cancel. The pair is dropped once
				// the cancel is known everywhere (pruneStable); until then
				// snapshots carry it, and the JS SDK has to record the same.
				stable := time.NewTicket(0, 0, executedAt.ActorID())
				newNode.recordRemoval(stable)
				newNode.cancelRemoval(stable, executedAt)
				s.trackCancelled(newNode)
				prev := s.findRestoreAnchor(
					span.createdAt, cursor, gapEnd, &chain, fromPos, toPos, executedAt, vector, &diff)
				s.InsertAfter(prev, newNode)
				// InsertAfter only maintains the physical prev/next chain.
				// Relink the separate insertion chain (insPrev/insNext) too, the
				// same way splitNode does, so a recreated interior fragment is
				// not skipped by the surviving same-insertion neighbours.
				// Otherwise a later edit whose boundary lands on this fragment
				// resolves through a stale insertion pointer in
				// findFloorNodePreferToLeft and miscomputes its offset
				// (yorkie-team/yorkie-js-sdk#1327).
				// The neighbours are the nearest surviving pieces, not just the
				// ones covering the adjacent offsets: with the piece before the
				// gap purged too, the one before that would keep pointing past
				// the new fragment, and purging it later would hand the piece
				// after the gap an insPrev that skips the fragment.
				if cursor > 0 {
					prevID := NewRGATreeSplitNodeID(span.createdAt, cursor-1)
					if key, insPrev := s.treeByID.Floor(prevID); key != nil && key.hasSameCreatedAt(prevID) {
						newNode.SetInsPrev(insPrev)
					}
				}
				nextID := NewRGATreeSplitNodeID(span.createdAt, gapEnd)
				if key, insNext := s.treeByID.Ceiling(nextID); key != nil && key.hasSameCreatedAt(nextID) {
					insNext.SetInsPrev(newNode)
				}
				recreated = append(recreated, newNode)
				chain.last = newNode
				cursor = gapEnd
			}
		}
	}

	// isolateRange splits of tombstones buffer born-dead remainders into
	// pendingGCPairs. Return them all — including any split-born target that
	// is now un-tombstoned. The caller registers these first, then
	// un-registers the un-tombstoned targets, so the split's GCOnlySize is
	// balanced against the original tombstone's accounting (a bare
	// un-register on a never-registered split piece would leak GC size).
	stillTombstoned = s.drainPendingGCPairs()
	return untombstoned, recreated, stillTombstoned, diff, nil
}

// retombstone re-removes the characters in spans under their original
// identities. Only live pieces are affected; already-removed or purged
// regions are skipped (idempotent). Returns GC pairs for the newly
// tombstoned nodes followed by the born-dead remainders its splits left
// behind, whether any live piece was tombstoned (the rest of the pairs are
// bookkeeping, not an observable change), the net docSize diff from
// splitting live pieces (which the caller accounts to Live), and the pieces
// the removal was recorded on.
func (s *RGATreeSplit[V]) retombstone(
	spans []restoreSpanValue[V],
	executedAt *time.Ticket,
	versionVector time.VersionVector,
) ([]GCPair, bool, resource.DataSize, []restoreSpanValue[V], error) {
	var pairs []GCPair
	var diff resource.DataSize
	var recorded []restoreSpanValue[V]
	record := func(span restoreSpanValue[V], target *RGATreeSplitNode[V]) {
		start := target.ID().Offset()
		end := start + target.contentLen()
		recorded = append(recorded, restoreSpanValue[V]{
			createdAt: span.createdAt,
			start:     start,
			end:       end,
			value:     subValue(span.value, start-span.start, end-span.start),
		})
	}

	for _, span := range spans {
		pieces := s.findPiecesOverlapping(span.createdAt, span.start, span.end)
		for _, piece := range pieces {
			if piece.removedAt != nil {
				// A piece live in the redo's view but removed here by a
				// deletion the redo never saw still records the redo.
				if len(versionVector) > 0 && !piece.isRemovedInView(versionVector) {
					pieceStart := piece.ID().Offset()
					pieceEnd := pieceStart + piece.contentLen()
					target, _, err := s.isolateRange(
						piece, max(pieceStart, span.start), min(pieceEnd, span.end))
					if err != nil {
						return nil, false, diff, nil, err
					}
					target.recordRemoval(executedAt)
					record(span, target)
				}
				continue
			}
			// A piece live here but removed in the redo's view (by a deletion
			// whose undo the redo never saw) is left alone, as the redoing
			// replica left it: like a deletion, a redo removes only what was
			// live in its view.
			if len(versionVector) > 0 && piece.isRemovedInView(versionVector) {
				continue
			}
			pieceStart := piece.ID().Offset()
			pieceEnd := pieceStart + piece.contentLen()
			target, splitDiff, err := s.isolateRange(
				piece, max(pieceStart, span.start), min(pieceEnd, span.end))
			if err != nil {
				return nil, false, diff, nil, err
			}
			diff.Add(splitDiff)
			target.recordRemoval(executedAt)
			record(span, target)
			s.treeByIndex.Splay(target.indexNode)
			pairs = append(pairs, GCPair{Parent: s, Child: target})
		}
	}

	// Isolating a range inside an already-tombstoned piece (and splitting the
	// removed attributes of a live one) buffers born-dead remainders into
	// pendingGCPairs. Hand them to the caller with the rest: unregistered,
	// they would never be purged and their size would stay uncharged.
	tombstoned := len(pairs) > 0
	pairs = append(pairs, s.drainPendingGCPairs()...)
	return pairs, tombstoned, diff, recorded, nil
}

// restoreView is what a restoring change tells about what its client had seen.
type restoreView struct {
	vector     time.VersionVector
	executedAt *time.Ticket
}

// seen tells whether the change had seen createdAt. A client attached with
// DisableGC sends a vector that names only itself, whatever it has seen. Its
// lamport still passes that of everything it saw, so under such a vector a
// ticket counts as unseen only if the change's own lamport is not past it. That
// takes some tickets for seen that were not, among them those a client with GC
// missed before it heard from anyone, whose vector looks the same.
func (v restoreView) seen(createdAt *time.Ticket) bool {
	return time.TicketKnown(v.vector, createdAt) ||
		len(v.vector) == 1 && createdAt.Lamport() < v.executedAt.Lamport()
}

// skipUnseenAfter steps forward from anchor over the nodes the restoring
// change had not seen created and that were created after the piece being
// recreated. Such a node was inserted concurrently with the restore, and a
// replica that still holds the piece's tombstone placed it before the piece:
// its insertion stopped at the older tombstone rather than skipping it.
func (s *RGATreeSplit[V]) skipUnseenAfter(
	anchor *RGATreeSplitNode[V], createdAt *time.Ticket, view restoreView,
) *RGATreeSplitNode[V] {
	for anchor.next != nil && !view.seen(anchor.next.createdAt()) &&
		anchor.next.createdAt().After(createdAt) {
		anchor = anchor.next
	}
	return anchor
}

// restoreCuts returns the offsets inside [start, end) of insertion createdAt
// where the pieces this replica holds stop being contiguous in the chain: a
// boundary between two pieces with another node between them, or the edge of
// a region no piece covers. A replica that purged the region cannot see those
// boundaries, and would recreate the whole range as one run.
func (s *RGATreeSplit[V]) restoreCuts(createdAt *time.Ticket, start, end int) []int {
	pieces := s.findPiecesOverlapping(createdAt, start, end)
	var cuts []int
	add := func(at int) {
		if at <= start || at >= end {
			return
		}
		if n := len(cuts); n > 0 && cuts[n-1] >= at {
			return
		}
		cuts = append(cuts, at)
	}
	for i, piece := range pieces {
		pieceStart := piece.ID().Offset()
		pieceEnd := pieceStart + piece.contentLen()
		if i == 0 {
			add(pieceStart)
		} else {
			prev := pieces[i-1]
			prevEnd := prev.ID().Offset() + prev.contentLen()
			if prevEnd != pieceStart || prev.next != piece {
				add(prevEnd)
				add(pieceStart)
			}
		}
		if i == len(pieces)-1 {
			add(pieceEnd)
		}
	}
	return cuts
}

// restoreAnchorPos returns the position just after the nearest node before the
// piece at offset start of insertion createdAt that no peer can have purged,
// or nil when this replica holds no such piece. The issuer of an undo or redo
// sends it as the operation's from and to, and a replica that purged the piece
// places it from there.
//
// By the time a peer applies the operation it still holds every node the
// issuer saw live, and every dead one whose removal the issuer has not
// reported yet (HistoryContext.Covered). Any other dead node may be gone, and
// released JS and iOS SDKs reject a change whose from or to names a node they
// do not hold. A dead node is worth naming: a peer that holds it but purged the
// piece cannot tell which of the two comes first.
func (s *RGATreeSplit[V]) restoreAnchorPos(
	createdAt *time.Ticket, start int, ctx *HistoryContext,
) *RGATreeSplitNodePos {
	piece := s.findPieceCovering(createdAt, start)
	if piece == nil || piece.prev == nil {
		return nil
	}
	node := piece.prev
	for node != s.initialHead && node.removedAt != nil &&
		(ctx == nil || ctx.covered(node.removedAt)) {
		node = node.prev
	}
	return NewRGATreeSplitNodePos(node.id, node.contentLen())
}

// isIssuerAnchor tells whether pos was written by restoreAnchorPos rather
// than normalized against the head, which every older issuer sends.
func (s *RGATreeSplit[V]) isIssuerAnchor(pos *RGATreeSplitNodePos) bool {
	return pos != nil && pos.id != nil && pos.id.createdAt.Compare(s.initialHead.id.createdAt) != 0
}

// resolveIssuerAnchor returns the node ending at the issuer's anchor, split
// there if this replica holds a longer piece. What such a split adds to the
// docSize of a live piece is added to diff.
func (s *RGATreeSplit[V]) resolveIssuerAnchor(
	pos *RGATreeSplitNodePos, diff *resource.DataSize,
) *RGATreeSplitNode[V] {
	if !s.isIssuerAnchor(pos) {
		return nil
	}
	absoluteID := pos.getAbsoluteID()
	key, node := s.treeByID.Floor(absoluteID)
	if key == nil || !key.hasSameCreatedAt(absoluteID) {
		return nil
	}
	if absoluteID.offset > node.id.offset+node.contentLen() {
		return nil
	}
	if absoluteID.offset > 0 && node.id.offset == absoluteID.offset {
		if node.insPrev == nil {
			return nil
		}
		node = node.insPrev
	}
	_, splitDiff, err := s.splitNode(node, absoluteID.offset-node.id.offset)
	if err != nil {
		return nil
	}
	diff.Add(splitDiff)
	return node
}

// restoreChain is what one restore has placed so far.
type restoreChain[V RGATreeSplitValue] struct {
	// last is the node placed last: found live, un-tombstoned or recreated.
	// Spans arrive in document order, so the next fragment follows it.
	last *RGATreeSplitNode[V]

	// clearTo is the surviving piece the last search for a live node reached
	// without finding one. A later fragment bounded by the same piece starts
	// further right, so it need not walk the same dead nodes again.
	clearTo *RGATreeSplitNode[V]
}

// laterOf returns whichever of a and b comes later in the chain. It walks from
// both at once, so it stops after the distance between them at most.
func (s *RGATreeSplit[V]) laterOf(a, b *RGATreeSplitNode[V]) *RGATreeSplitNode[V] {
	if a == b {
		return a
	}
	for nextA, nextB := a.next, b.next; ; nextA, nextB = nextA.next, nextB.next {
		if nextA == nil || nextB == a {
			return a
		}
		if nextB == nil || nextA == b {
			return b
		}
	}
}

// leftBound returns the node nearest to a recreated fragment at offset of
// insertion createdAt that has to stay in front of it. That is anchor, or the
// insertion's nearest earlier piece if it comes later: pieces of one insertion
// keep their order, whatever sits between them.
func (s *RGATreeSplit[V]) leftBound(
	anchor *RGATreeSplitNode[V], createdAt *time.Ticket, offset int,
) *RGATreeSplitNode[V] {
	if before := s.findPieceBefore(createdAt, offset); before != nil {
		return s.laterOf(anchor, before)
	}
	return anchor
}

// liveInViewBetween tells whether a node the restoring change saw live sits
// between left and right.
func (s *RGATreeSplit[V]) liveInViewBetween(
	left, right *RGATreeSplitNode[V], view restoreView,
) bool {
	for node := left.next; node != nil && node != right; node = node.next {
		if view.seen(node.createdAt()) && !node.isRemovedInView(view.vector) {
			return true
		}
	}
	return false
}

// anchorAfterChain places a later fragment [gapStart, gapEnd) of insertion
// createdAt, which follows chain.last in the issuer's document order: right
// after its left bound. If a node the restoring change saw live comes before
// the insertion's next surviving piece, the fragment may sit on either side of
// it, and goes before that piece instead, as the identity rules do.
func (s *RGATreeSplit[V]) anchorAfterChain(
	chain *restoreChain[V], createdAt *time.Ticket, gapStart, gapEnd int,
	view restoreView,
) *RGATreeSplitNode[V] {
	left := s.leftBound(chain.last, createdAt, gapStart)
	succ := s.findPieceCovering(createdAt, gapEnd)
	if succ == nil {
		succ = s.findPieceAfter(createdAt, gapEnd)
	}
	if succ != nil && succ != chain.clearTo {
		if s.liveInViewBetween(left, succ, view) {
			return succ.prev
		}
		chain.clearTo = succ
	}
	return s.skipUnseenAfter(left, createdAt, view)
}

// findPieceBefore returns the nearest node of insertion createdAt that starts
// before offset, if present.
func (s *RGATreeSplit[V]) findPieceBefore(createdAt *time.Ticket, offset int) *RGATreeSplitNode[V] {
	if offset <= 0 {
		return nil
	}
	return s.findFloorNode(NewRGATreeSplitNodeID(createdAt, offset-1))
}

// findPieceAfter returns the nearest node of insertion createdAt that starts
// at or after offset, if present.
func (s *RGATreeSplit[V]) findPieceAfter(createdAt *time.Ticket, offset int) *RGATreeSplitNode[V] {
	id := NewRGATreeSplitNodeID(createdAt, offset)
	key, node := s.treeByID.Ceiling(id)
	if key == nil || !key.hasSameCreatedAt(id) {
		return nil
	}
	return node
}

// findPiecesOverlapping collects existing nodes (live or tombstoned) of
// insertion createdAt overlapping [start, end), in ascending offset order.
func (s *RGATreeSplit[V]) findPiecesOverlapping(
	createdAt *time.Ticket, start, end int,
) []*RGATreeSplitNode[V] {
	var pieces []*RGATreeSplitNode[V]
	probe := end - 1
	for probe >= 0 {
		id := NewRGATreeSplitNodeID(createdAt, probe)
		key, node := s.treeByID.Floor(id)
		if key == nil || !key.hasSameCreatedAt(id) {
			break
		}
		nodeStart := node.ID().Offset()
		nodeEnd := nodeStart + node.contentLen()
		if nodeEnd <= start {
			break
		}
		if nodeStart < end && nodeEnd > start {
			pieces = append(pieces, node)
		}
		if nodeStart <= start {
			break
		}
		probe = nodeStart - 1
	}
	for i, j := 0, len(pieces)-1; i < j; i, j = i+1, j-1 {
		pieces[i], pieces[j] = pieces[j], pieces[i]
	}
	return pieces
}

// findPieceCovering returns the node of insertion createdAt whose range
// covers offset, if present.
func (s *RGATreeSplit[V]) findPieceCovering(
	createdAt *time.Ticket, offset int,
) *RGATreeSplitNode[V] {
	id := NewRGATreeSplitNodeID(createdAt, offset)
	key, node := s.treeByID.Floor(id)
	if key == nil || !key.hasSameCreatedAt(id) {
		return nil
	}
	nodeStart := node.ID().Offset()
	if nodeStart <= offset && offset < nodeStart+node.contentLen() {
		return node
	}
	return nil
}

// isolateRange splits piece so a node exactly covering [from, to) exists,
// and returns it plus the net docSize diff produced by the splits.
// Requires pieceStart <= from < to <= pieceEnd. A caller that violates that
// gets splitNode's out-of-range error rather than the nil node splitNode
// returns alongside it.
func (s *RGATreeSplit[V]) isolateRange(
	piece *RGATreeSplitNode[V], from, to int,
) (*RGATreeSplitNode[V], resource.DataSize, error) {
	var diff resource.DataSize
	node := piece
	if from > node.ID().Offset() {
		right, d, err := s.splitNode(node, from-node.ID().Offset())
		if err != nil {
			return nil, diff, err
		}
		// splitNode hands back node.next when the offset lands exactly on the
		// end of the node, which the caller's contract (from < to <= pieceEnd)
		// rules out. Guard anyway so a broken contract surfaces as an error
		// instead of a nil dereference below.
		if right == nil {
			return nil, diff, fmt.Errorf("the node to isolate should be found: %s", s.ToTestString())
		}
		diff.Add(d)
		node = right
	}
	newStart := node.ID().Offset()
	if to < newStart+node.contentLen() {
		_, d, err := s.splitNode(node, to-newStart)
		if err != nil {
			return nil, diff, err
		}
		diff.Add(d)
	}
	return node, diff, nil
}

// findRestoreAnchor returns the node to insert a recreated fragment
// [gapStart, gapEnd) of insertion createdAt AFTER. Every rule keys on
// identity (the insertion's own surviving pieces) so all replicas choose
// the same insertion ancestry regardless of GC state:
//
//	(a) piece covering gapEnd → before it (exact original slot)
//	(b) nearest surviving piece left of gapStart → after it
//	(c) nearest surviving piece at or after gapEnd → before it
//	(d) chain anchor: the fragment placed just before this one in the same
//	    restore (document order) → after it, so a purged multi-fragment run is
//	    rebuilt left-to-right rather than reversed
//	(e) the operation's from position (refined) → the surviving left neighbour
//	    of the run, anchoring the first fragment when its whole insertion is
//	    purged; mirrors the JS fallbackAnchor (see design-doc caveat)
//	(f) head (deterministic last resort)
func (s *RGATreeSplit[V]) findRestoreAnchor(
	createdAt *time.Ticket, gapStart, gapEnd int,
	chain *restoreChain[V],
	fromPos, toPos *RGATreeSplitNodePos, executedAt *time.Ticket,
	vector time.VersionVector, diff *resource.DataSize,
) *RGATreeSplitNode[V] {
	view := restoreView{vector: vector, executedAt: executedAt}
	// The first fragment placed by this restore: the issuer's own anchor (see
	// restoreAnchorPos) beats every rule below. Each of those keys on the
	// insertion's surviving pieces and cannot tell on which side of the piece a
	// node between them sat. An issuer sends the same node in from and to. to
	// is read on its own only when from names a node this replica purged: an
	// unreleased form of this rule sent the dead node right before the piece
	// there.
	if chain.last == nil && s.isIssuerAnchor(fromPos) {
		left := s.resolveIssuerAnchor(fromPos, diff)
		if left == nil && toPos != nil && toPos.id != nil {
			if toPos.id.createdAt.Compare(s.initialHead.id.createdAt) == 0 {
				left = s.initialHead
			} else {
				left = s.resolveIssuerAnchor(toPos, diff)
			}
		}
		if left != nil {
			return s.skipUnseenAfter(s.leftBound(left, createdAt, gapStart), createdAt, view)
		}
	}
	// A later fragment follows the piece this restore placed last, which
	// precedes it in the issuer's document order.
	if chain.last != nil && len(vector) > 0 {
		return s.anchorAfterChain(chain, createdAt, gapStart, gapEnd, view)
	}
	if succ := s.findPieceCovering(createdAt, gapEnd); succ != nil {
		return succ.prev
	}
	if before := s.findPieceBefore(createdAt, gapStart); before != nil {
		return s.skipUnseenAfter(before, createdAt, view)
	}
	// The nearest surviving piece of the insertion after the gap, not the
	// rightmost one: anchoring before a later piece would place the gap
	// after the pieces in between, and a deletion that later spans from the
	// gap to one of them would run from its start to the end of the text.
	if after := s.findPieceAfter(createdAt, gapEnd); after != nil {
		return after.prev
	}
	if chain.last != nil {
		return chain.last
	}
	// The operation's from position is normalized -- an absolute offset from
	// the head -- so it must be remapped onto the current chain before it can
	// name a node, exactly as JS does (findRestoreAnchor's fallbackAnchor).
	// Without the remap, findNodeWithSplit rejects every offset past the
	// head's own length and this rung never fires.
	if fromPos != nil && executedAt != nil {
		if refined, err := s.refinePos(fromPos); err == nil {
			if left, _, splitDiff, err := s.findNodeWithSplit(refined, executedAt); err == nil && left != nil {
				diff.Add(splitDiff)
				return left
			}
		}
	}
	return s.initialHead
}

func (s *RGATreeSplit[V]) nodes() []*RGATreeSplitNode[V] {
	var nodes []*RGATreeSplitNode[V]

	node := s.initialHead.next
	for node != nil {
		nodes = append(nodes, node)
		node = node.next
	}

	return nodes
}

// ToTestString returns a String containing the metadata of the nodes
// for debugging purpose.
func (s *RGATreeSplit[V]) ToTestString() string {
	builder := strings.Builder{}

	node := s.initialHead
	for node != nil {
		if node.removedAt != nil {
			fmt.Fprintf(&builder, "{%s}", node.toTestString())
		} else {
			fmt.Fprintf(&builder, "[%s]", node.toTestString())
		}
		node = node.next
	}

	return builder.String()
}

// Purge physically purge the given node from RGATreeSplit.
// PurgeBarrierAt implements GCBarrier[GCChild]. findNodeWithSplit skips forward
// while node.next was created after the incoming edit, so a tombstone whose
// createdAt precedes the edit stops that walk. Unlinking it hands the next node
// the stopping decision, which is only the same decision once that node is
// causally stable.
func (s *RGATreeSplit[V]) PurgeBarrierAt(child GCChild) *time.Ticket {
	node, ok := child.(*RGATreeSplitNode[V])
	if !ok || node.next == nil {
		return nil
	}
	return node.next.createdAt()
}

func (s *RGATreeSplit[V]) Purge(child GCChild) error {
	node := child.(*RGATreeSplitNode[V])
	if s.cancelled != nil {
		delete(s.cancelled, node)
	}

	s.treeByIndex.Delete(node.indexNode)
	s.treeByID.Remove(node.id)

	node.prev.next = node.next
	if node.next != nil {
		node.next.prev = node.prev
	}
	node.prev, node.next = nil, nil

	if node.insPrev != nil {
		node.insPrev.insNext = node.insNext
	}
	if node.insNext != nil {
		node.insNext.insPrev = node.insPrev
	}
	node.insPrev, node.insNext = nil, nil

	return nil
}

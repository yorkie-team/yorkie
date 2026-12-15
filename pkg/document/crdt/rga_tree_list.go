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
	"strings"

	"github.com/yorkie-team/yorkie/pkg/document/resource"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/treelist"
)

// ElementEntry is the stable identity of an element in the RGATreeList.
// It holds the element value and tracks which position node currently owns it.
type ElementEntry struct {
	elem         Element
	positionNode *RGATreeListNode
	posMovedAt   *time.Ticket

	// deadSlots are the still-linked dead position nodes that belong to this
	// element: the slots it was moved off, and the slots of moves that lost
	// the position register to a later one. Together with positionNode they
	// are every slot a producer may have seen the element in, which is what
	// SetAnchor chooses from. A slot leaves this list when it is purged, so
	// the list is bounded by the garbage the array already holds.
	deadSlots []*RGATreeListNode
}

// RGATreeListNode is a position slot in the RGA linked list.
// When elementEntry is nil, it is a dead slot abandoned by a move.
type RGATreeListNode struct {
	indexNode    *treelist.Node[*RGATreeListNode]
	elementEntry *ElementEntry
	createdAt    *time.Ticket
	removedAt    *time.Ticket

	// owner is the element a dead slot belongs to (see
	// ElementEntry.deadSlots), nil for a live slot and for a dead slot whose
	// element could not be determined after a snapshot restore.
	owner *ElementEntry

	prev *RGATreeListNode
	next *RGATreeListNode
}

func newRGATreeListNode(elem Element) *RGATreeListNode {
	entry := &ElementEntry{
		elem: elem,
	}
	node := &RGATreeListNode{
		prev:         nil,
		next:         nil,
		elementEntry: entry,
		createdAt:    elem.CreatedAt(),
	}
	entry.positionNode = node
	node.indexNode = treelist.NewNode(node)

	return node
}

// newBarePositionNode creates a position node without an element (used for move).
func newBarePositionNode(createdAt *time.Ticket) *RGATreeListNode {
	node := &RGATreeListNode{
		prev:      nil,
		next:      nil,
		createdAt: createdAt,
	}
	node.indexNode = treelist.NewNode(node)

	return node
}

func newRGATreeListNodeAfter(prev *RGATreeListNode, elem Element) *RGATreeListNode {
	newNode := newRGATreeListNode(elem)
	prevNext := prev.next

	prev.next = newNode
	newNode.prev = prev
	newNode.next = prevNext
	if prevNext != nil {
		prevNext.prev = newNode
	}

	return prev.next
}

func insertNodeAfter(prev *RGATreeListNode, newNode *RGATreeListNode) {
	prevNext := prev.next

	prev.next = newNode
	newNode.prev = prev
	newNode.next = prevNext
	if prevNext != nil {
		prevNext.prev = newNode
	}
}

// Element returns the element of this node.
func (n *RGATreeListNode) Element() Element {
	if n.elementEntry == nil {
		return nil
	}
	return n.elementEntry.elem
}

// CreatedAt returns the creation time of this node.
// If the node has an element, it returns the element's createdAt for backward
// compatibility with lookups by element ID.
func (n *RGATreeListNode) CreatedAt() *time.Ticket {
	if n.elementEntry != nil {
		return n.elementEntry.elem.CreatedAt()
	}
	return n.createdAt
}

// PositionedAt returns the time this element was positioned.
// For live nodes, the position register (posMovedAt) is the source of truth.
// For dead nodes (no element), the position node's own createdAt is used.
func (n *RGATreeListNode) PositionedAt() *time.Ticket {
	if n.elementEntry != nil {
		if n.elementEntry.posMovedAt != nil {
			return n.elementEntry.posMovedAt
		}
		return n.elementEntry.elem.CreatedAt()
	}
	return n.createdAt
}

// String returns the string representation of this node.
func (n *RGATreeListNode) String() string {
	if n.elementEntry == nil {
		return ""
	}
	return n.elementEntry.elem.Marshal()
}

// IsRemoved returns true if this node is a dead position (no element) or its element was deleted.
func (n *RGATreeListNode) IsRemoved() bool {
	if n.elementEntry == nil {
		return true
	}
	return n.elementEntry.elem.RemovedAt() != nil
}

// PositionCreatedAt returns the position node's own createdAt.
func (n *RGATreeListNode) PositionCreatedAt() *time.Ticket {
	return n.createdAt
}

// PositionMovedAt returns the LWW timestamp of the element's move into this
// position. Nil for insert-created positions.
func (n *RGATreeListNode) PositionMovedAt() *time.Ticket {
	if n.elementEntry == nil {
		return nil
	}
	return n.elementEntry.posMovedAt
}

// IDString returns a unique identifier for this position node (for GC).
func (n *RGATreeListNode) IDString() string {
	return n.createdAt.Key()
}

// RemovedAt returns the time this dead position node was removed (for GC).
func (n *RGATreeListNode) RemovedAt() *time.Ticket {
	return n.removedAt
}

// DataSize returns the size of this position node's metadata (for GC).
func (n *RGATreeListNode) DataSize() resource.DataSize {
	meta := time.TicketSize
	if n.removedAt != nil {
		meta += time.TicketSize
	}
	return resource.DataSize{
		Data: 0,
		Meta: meta,
	}
}

// RGATreeList is a list with improved index-based lookup in RGA. RGA is a
// linked list that has a logical clock and tombstone. Since RGA is composed as
// a linked list, index-based element search is slow, O(n). To optimise for fast
// insertions and removals at any index in the list, RGATreeList has a tree.
type RGATreeList struct {
	dummyHead             *RGATreeListNode
	last                  *RGATreeListNode
	nodeMapByIndex        *treelist.Tree[*RGATreeListNode]
	nodeMapByCreatedAt    map[string]*RGATreeListNode
	elementMapByCreatedAt map[string]*ElementEntry

	// pendingOwners carries the owner createdAt of dead slots appended by
	// AddOwnedDeadPosition until LinkDeadSlots resolves them. Nil otherwise.
	pendingOwners map[*RGATreeListNode]*time.Ticket
}

// NewRGATreeList creates a new instance of RGATreeList.
func NewRGATreeList() *RGATreeList {
	// NOTE(hackerwins): A dummy value can not return an error, so we can ignore
	// the error check.
	dummyValue, _ := NewPrimitive(0, time.InitialTicket)

	dummyValue.SetRemovedAt(time.InitialTicket)
	dummyHead := newRGATreeListNode(dummyValue)
	nodeMapByIndex := treelist.NewTree(dummyHead.indexNode)
	nodeMapByCreatedAt := make(map[string]*RGATreeListNode)
	nodeMapByCreatedAt[dummyHead.CreatedAt().Key()] = dummyHead
	elementMapByCreatedAt := make(map[string]*ElementEntry)

	return &RGATreeList{
		dummyHead:             dummyHead,
		last:                  dummyHead,
		nodeMapByIndex:        nodeMapByIndex,
		nodeMapByCreatedAt:    nodeMapByCreatedAt,
		elementMapByCreatedAt: elementMapByCreatedAt,
	}
}

// Marshal returns the JSON encoding of this RGATreeList.
func (a *RGATreeList) Marshal() string {
	sb := strings.Builder{}
	sb.WriteString("[")

	current := a.dummyHead.next
	isFirst := true
	for current != nil {
		if !current.IsRemoved() {
			if isFirst {
				isFirst = false
			} else {
				sb.WriteString(",")
			}
			sb.WriteString(current.elementEntry.elem.Marshal())
		}

		current = current.next
	}

	sb.WriteString("]")

	return sb.String()
}

// Add adds the given element at the last.
//
// The anchor must be the last node's POSITION identity (LastCreatedAt), not its
// element identity (last.CreatedAt). When the last element was moved here, its
// element createdAt maps in nodeMapByCreatedAt to the element's now-dead
// original position node, so anchoring on element identity would insert after
// that stale dead slot instead of the tail — and the forward-skip in
// insertAfter would then place each successive Add before the previous one,
// reversing the appended run (yorkie#1948, seen only via snapshot restore and
// DeepCopy, which rebuild the list through Add).
func (a *RGATreeList) Add(elem Element) error {
	return a.InsertAfter(a.LastCreatedAt(), elem, nil)
}

// AddDeadPosition appends a dead position node during snapshot restoration.
// Call LinkDeadSlots once the list is complete.
func (a *RGATreeList) AddDeadPosition(posCreatedAt, removedAt *time.Ticket) {
	a.AddOwnedDeadPosition(posCreatedAt, removedAt, nil)
}

// AddOwnedDeadPosition appends a dead position node that belongs to the
// element of the given creation time, when it is known (DeepCopy). The owner
// may be appended later; LinkDeadSlots resolves it.
func (a *RGATreeList) AddOwnedDeadPosition(posCreatedAt, removedAt, ownerCreatedAt *time.Ticket) {
	node := newBarePositionNode(posCreatedAt)
	node.removedAt = removedAt
	if ownerCreatedAt != nil {
		if a.pendingOwners == nil {
			a.pendingOwners = make(map[*RGATreeListNode]*time.Ticket)
		}
		a.pendingOwners[node] = ownerCreatedAt
	}
	prevNode := a.last
	insertNodeAfter(prevNode, node)
	a.last = node
	a.nodeMapByIndex.InsertAfter(prevNode.indexNode, node.indexNode)
	a.nodeMapByCreatedAt[posCreatedAt.Key()] = node
}

// LinkDeadSlots attaches every dead slot appended by AddDeadPosition to the
// element it belongs to, once all elements are in the list. A slot with a known
// owner key is linked to it. Otherwise the owner is inferred: a slot keyed by
// an element's createdAt is that element's first slot, and a dead slot's
// removedAt is the move that took the element off it (or, for a losing move's
// slot, the move that held the register), which is the createdAt of another
// slot of the same element. A slot whose chain reaches a purged slot stays
// unowned; SetAnchor then simply does not consider it.
//
// Every slot on a walked chain resolves to the same owner, so the walk records
// it for each of them and no chain is walked twice: linking is linear in the
// number of slots, and iterative so a long chain does not deepen the stack.
func (a *RGATreeList) LinkDeadSlots() {
	resolved := make(map[*RGATreeListNode]*ElementEntry)
	var path []*RGATreeListNode
	for node := a.dummyHead.next; node != nil; node = node.next {
		if node.elementEntry != nil || node.owner != nil {
			continue
		}
		path = path[:0]
		entry := a.resolveDeadSlotOwner(node, resolved, &path)
		if entry != nil {
			node.owner = entry
			entry.deadSlots = append(entry.deadSlots, node)
		}
	}
	a.pendingOwners = nil
}

// resolveDeadSlotOwner follows the removedAt chain from the given slot until a
// slot whose owner is known, and records the result for every slot it passed
// in resolved. A slot already on the walk is recorded as unowned before the
// walk leaves it, so a cycle ends at the first revisit with no owner.
func (a *RGATreeList) resolveDeadSlotOwner(
	node *RGATreeListNode,
	resolved map[*RGATreeListNode]*ElementEntry,
	path *[]*RGATreeListNode,
) *ElementEntry {
	var entry *ElementEntry
	for {
		if e, ok := resolved[node]; ok {
			entry = e
			break
		}
		if e, known := a.deadSlotOwnerHint(node); known {
			entry = e
			break
		}
		resolved[node] = nil
		*path = append(*path, node)
		next, ok := a.nodeMapByCreatedAt[node.removedAt.Key()]
		if !ok || next == node {
			break
		}
		node = next
	}
	for _, n := range *path {
		resolved[n] = entry
	}
	return entry
}

// deadSlotOwnerHint returns the owner of the given slot when the slot itself
// tells it, without following its removedAt. known is false when the owner
// must be looked up through the slot's removedAt.
func (a *RGATreeList) deadSlotOwnerHint(node *RGATreeListNode) (entry *ElementEntry, known bool) {
	if node.elementEntry != nil {
		return node.elementEntry, true
	}
	if node.owner != nil {
		return node.owner, true
	}
	if key, ok := a.pendingOwners[node]; ok {
		return a.elementMapByCreatedAt[key.Key()], true
	}
	if entry, ok := a.elementMapByCreatedAt[node.createdAt.Key()]; ok {
		return entry, true
	}
	if node.removedAt == nil {
		return nil, true
	}
	return nil, false
}

// AddMovedElement appends an element with explicit position identity during
// snapshot restoration. The position node's createdAt is posCreatedAt, and
// the element is recorded as having been moved at posMovedAt.
func (a *RGATreeList) AddMovedElement(elem Element, posCreatedAt, posMovedAt *time.Ticket) error {
	entry := &ElementEntry{elem: elem, posMovedAt: posMovedAt}

	node := newBarePositionNode(posCreatedAt)
	node.elementEntry = entry
	entry.positionNode = node

	prevNode := a.last
	insertNodeAfter(prevNode, node)
	a.last = node

	a.nodeMapByIndex.InsertAfter(prevNode.indexNode, node.indexNode)
	a.nodeMapByCreatedAt[posCreatedAt.Key()] = node
	a.elementMapByCreatedAt[elem.CreatedAt().Key()] = entry
	return nil
}

// Nodes returns an array of live nodes (with elements) in this RGATreeList.
// Dead position nodes (abandoned by moves) are excluded.
// TODO: If we encounter performance issues, we need to replace this with other solution.
func (a *RGATreeList) Nodes() []*RGATreeListNode {
	var nodes []*RGATreeListNode
	current := a.dummyHead.next
	for current != nil {
		if current.elementEntry != nil {
			nodes = append(nodes, current)
		}
		current = current.next
	}

	return nodes
}

// AllNodes returns all nodes including dead position nodes.
func (a *RGATreeList) AllNodes() []*RGATreeListNode {
	var nodes []*RGATreeListNode
	current := a.dummyHead.next
	for current != nil {
		nodes = append(nodes, current)
		current = current.next
	}

	return nodes
}

// LastCreatedAt returns the position node's createdAt of the last node.
// This is a position identity suitable for use as prevCreatedAt.
func (a *RGATreeList) LastCreatedAt() *time.Ticket {
	return a.last.PositionCreatedAt()
}

// LastLiveCreatedAt returns the position identity of the last slot holding a
// live element, or the dummy head when there is none. Unlike LastCreatedAt it
// never names a slot this replica has seen dead, so it is the anchor an append
// produces: a peer may already have collected a dead tail slot. See "seen
// implies never referenced again" in docs/design/garbage-collection.md.
func (a *RGATreeList) LastLiveCreatedAt() *time.Ticket {
	n := a.nodeMapByIndex.Len()
	if n == 0 {
		return a.dummyHead.createdAt
	}
	node, err := a.nodeMapByIndex.Find(n - 1)
	if err != nil || node == nil {
		return a.dummyHead.createdAt
	}
	return node.Value().createdAt
}

// InsertAfter inserts the given element after the given previous element.
func (a *RGATreeList) InsertAfter(prevCreatedAt *time.Ticket, elem Element, executedAt *time.Ticket) error {
	if executedAt == nil {
		executedAt = elem.CreatedAt()
	}
	_, err := a.insertAfter(prevCreatedAt, elem, executedAt)
	return err
}

// Get returns the element of the given index.
func (a *RGATreeList) Get(idx int) (*RGATreeListNode, error) {
	treelistNode, err := a.nodeMapByIndex.Find(idx)
	if err != nil {
		return nil, err
	}
	return treelistNode.Value(), nil
}

// DeleteByCreatedAt deletes the given element.
func (a *RGATreeList) DeleteByCreatedAt(createdAt *time.Ticket, deletedAt *time.Ticket) (*RGATreeListNode, error) {
	entry, ok := a.elementMapByCreatedAt[createdAt.Key()]
	if !ok {
		return nil, fmt.Errorf("DeleteByCreatedAt %s: %w", createdAt.Key(), ErrChildNotFound)
	}

	node := entry.positionNode

	// A removal that loses to one already recorded on the element changes
	// nothing, and reporting the node anyway invites the caller to register a
	// GC pair for an element this removal did not tombstone. Report only the
	// removal that took: `Remove` returns false when an earlier removal
	// already won, and the caller decides what to do with the nil.
	alreadyRemoved := node.IsRemoved()
	if !entry.elem.Remove(deletedAt) {
		return nil, nil
	}
	if !alreadyRemoved {
		a.nodeMapByIndex.UpdateWeight(node.indexNode)
	}
	return node, nil
}

// Len returns length of this RGATreeList.
func (a *RGATreeList) Len() int {
	return a.nodeMapByIndex.Len()
}

// ToTestString returns a String containing the metadata of the node id
// for debugging purpose.
func (a *RGATreeList) ToTestString() string {
	return a.nodeMapByIndex.ToTestString()
}

// Delete deletes the node of the given index.
func (a *RGATreeList) Delete(idx int, deletedAt *time.Ticket) (*RGATreeListNode, error) {
	target, err := a.Get(idx)
	if err != nil {
		return nil, err
	}
	return a.DeleteByCreatedAt(target.CreatedAt(), deletedAt)
}

// MoveAfter moves the given `createdAt` element after the `prevCreatedAt`
// element using LWW (Last-Writer-Wins) position register semantics.
// Returns the dead position node (if any) for GC registration, and the Live
// diff the move adds.
//
// That diff is the `movedAt` ticket this stamps on the element. Every
// element's MetaSize counts it, so a rebuild from the content charges it, but
// the accumulator never did: Move.Execute registered the dead position node
// and added nothing to Live. Only the FIRST move of an element costs anything
// -- a later one overwrites the ticket -- and the branch that discards this
// move stamps nothing, so it charges nothing.
func (a *RGATreeList) MoveAfter(prevCreatedAt, createdAt, executedAt *time.Ticket) (
	*RGATreeListNode, resource.DataSize, error,
) {
	var diff resource.DataSize

	if _, ok := a.nodeMapByCreatedAt[prevCreatedAt.Key()]; !ok {
		return nil, diff, fmt.Errorf("MoveAfter %s: %w", prevCreatedAt.Key(), ErrChildNotFound)
	}

	entry, ok := a.elementMapByCreatedAt[createdAt.Key()]
	if !ok {
		return nil, diff, fmt.Errorf("MoveAfter %s: %w", createdAt.Key(), ErrChildNotFound)
	}

	// LWW check: if a newer move already won, this move is discarded.
	// But we still create the position node so that operations referencing
	// this move's position (e.g., inserts after it) can find it.
	if entry.posMovedAt != nil && !executedAt.After(entry.posMovedAt) {
		if _, ok := a.nodeMapByCreatedAt[executedAt.Key()]; ok {
			return nil, diff, nil
		}

		deadPosNode, err := a.insertPositionAfter(prevCreatedAt, executedAt)
		if err != nil {
			return nil, diff, err
		}
		// The slot is dead from birth, and its removedAt is the move that
		// beat it, not this move. A replica that applied this move before
		// the winner held the element here until the winner arrived, so only
		// a vector covering the winner certifies that every replica sees the
		// slot dead. Stamping this move's own ticket let a peer collect the
		// slot while a replica that had not seen the winner still anchored
		// on it, and made replicas disagree on the slot's removedAt.
		deadPosNode.removedAt = entry.posMovedAt
		a.adoptDeadSlot(entry, deadPosNode)
		a.nodeMapByIndex.UpdateWeight(deadPosNode.indexNode)
		return deadPosNode, diff, nil
	}

	// Ask the element, not entry.posMovedAt: the ticket about to be stamped is
	// the element's, and a snapshot can restore a position register without one
	// (RGATreeList.AddMovedElement).
	firstStamp := entry.elem.MovedAt() == nil

	// Create a new position node after the target position.
	newPosNode, err := a.insertPositionAfter(prevCreatedAt, executedAt)
	if err != nil {
		return nil, diff, err
	}

	// Mark old position as dead.
	oldPosNode := entry.positionNode
	oldPosNode.elementEntry = nil
	oldPosNode.removedAt = executedAt
	a.adoptDeadSlot(entry, oldPosNode)
	a.nodeMapByIndex.UpdateWeight(oldPosNode.indexNode)

	// NOTE: We do NOT delete/reassign nodeMapByCreatedAt[createdAt] here.
	// The old position node keeps its key in nodeMapByCreatedAt (dead but findable).
	// The new position node is already registered under executedAt.Key() by
	// insertPositionAfter. This makes position references stable for concurrent moves.

	// Attach element to new position.
	newPosNode.elementEntry = entry
	entry.positionNode = newPosNode
	entry.posMovedAt = executedAt
	entry.elem.SetMovedAt(executedAt)
	if firstStamp {
		diff.Meta = time.TicketSize
	}

	a.nodeMapByIndex.UpdateWeight(newPosNode.indexNode)

	return oldPosNode, diff, nil
}

// FindPrevCreatedAt returns the position node's createdAt of the previous
// element of the given element. This returns a position identity suitable
// for use as prevCreatedAt in MoveAfter.
func (a *RGATreeList) FindPrevCreatedAt(createdAt *time.Ticket) (*time.Ticket, error) {
	entry, ok := a.elementMapByCreatedAt[createdAt.Key()]
	if !ok {
		return nil, fmt.Errorf("FindPrevCreatedAt %s: %w", createdAt.Key(), ErrChildNotFound)
	}

	node := entry.positionNode
	for {
		node = node.prev
		// Skip dead position nodes (no element).
		if node.elementEntry == nil {
			continue
		}
		if a.dummyHead == node || !node.IsRemoved() {
			break
		}
	}

	// Return position node's createdAt (stable identity), not element's createdAt.
	return node.createdAt, nil
}

// PosCreatedAt returns the createdAt of the position node currently holding
// the element. This is used to convert element identity to position identity.
func (a *RGATreeList) PosCreatedAt(elemCreatedAt *time.Ticket) (*time.Ticket, error) {
	entry, ok := a.elementMapByCreatedAt[elemCreatedAt.Key()]
	if !ok {
		return nil, fmt.Errorf("PosCreatedAt %s: %w", elemCreatedAt.Key(), ErrChildNotFound)
	}
	return entry.positionNode.createdAt, nil
}

// GetByID returns the node holding the element of the given creation time,
// or nil when this list does not hold it. It mirrors RGATreeList.getByID
// (rga_tree_list.ts:495-501): elementMapByCreatedAt first, so a moved element
// resolves through its current position node, then nodeMapByCreatedAt.
//
// Unlike Root.FindByCreatedAt this is scoped to one list, so it cannot report
// an element that lives in some other container.
func (a *RGATreeList) GetByID(createdAt *time.Ticket) *RGATreeListNode {
	if entry, ok := a.elementMapByCreatedAt[createdAt.Key()]; ok {
		return entry.positionNode
	}
	return a.nodeMapByCreatedAt[createdAt.Key()]
}

// Purge physically removes a dead position node from the list (GCParent).
func (a *RGATreeList) Purge(child GCChild) error {
	node, ok := child.(*RGATreeListNode)
	if !ok {
		return fmt.Errorf("purge: expected *RGATreeListNode, got %T", child)
	}
	a.release(node)
	return nil
}

// PurgeBarrierAt implements GCBarrier[GCChild] for the dead position nodes a
// move leaves behind: the ticket that must be covered before this slot may be
// unlinked is the one findNextBeforeExecutedAt would read in its place.
func (a *RGATreeList) PurgeBarrierAt(child GCChild) *time.Ticket {
	node, ok := child.(*RGATreeListNode)
	if !ok {
		return nil
	}
	return successorBarrierAt(node)
}

// purgeBarrierAt is the same barrier for a removed element, reached through the
// position node currently holding it.
func (a *RGATreeList) purgeBarrierAt(elem Element) *time.Ticket {
	entry, ok := a.elementMapByCreatedAt[elem.CreatedAt().Key()]
	// Same identity guard as purge below: an entry now holding a different
	// element is not this element's position, and purge declines anyway.
	if !ok || entry.elem != elem {
		return nil
	}
	return successorBarrierAt(entry.positionNode)
}

// successorBarrierAt returns the positioning ticket of the node that would take
// over as findNextBeforeExecutedAt's stopping point once the given node is
// unlinked. Nil at the tail: with nothing behind it, unlinking cannot send an
// insert past anything.
func successorBarrierAt(node *RGATreeListNode) *time.Ticket {
	if node == nil || node.next == nil {
		return nil
	}
	return node.next.PositionedAt()
}

// purge physically purge child element.
func (a *RGATreeList) purge(elem Element) error {
	entry, ok := a.elementMapByCreatedAt[elem.CreatedAt().Key()]
	if !ok {
		return fmt.Errorf("purge %s: %w", elem.CreatedAt().Key(), ErrChildNotFound)
	}

	// Same guard as ElementRHT.purge: releasing the position node of an entry
	// that now holds a different element would unlink a live one on a
	// tombstone's behalf.
	if entry.elem != elem {
		return nil
	}

	node := entry.positionNode
	delete(a.elementMapByCreatedAt, elem.CreatedAt().Key())
	a.release(node)

	return nil
}

func (a *RGATreeList) findNextBeforeExecutedAt(
	node *RGATreeListNode,
	executedAt *time.Ticket,
) *RGATreeListNode {
	for node.next != nil && node.next.PositionedAt().After(executedAt) {
		node = node.next
	}

	return node
}

func (a *RGATreeList) release(node *RGATreeListNode) {
	if a.last == node {
		a.last = node.prev
	}

	node.prev.next = node.next
	if node.next != nil {
		node.next.prev = node.prev
	}
	node.prev, node.next = nil, nil

	if owner := node.owner; owner != nil {
		for i, slot := range owner.deadSlots {
			if slot == node {
				last := len(owner.deadSlots) - 1
				owner.deadSlots[i] = owner.deadSlots[last]
				owner.deadSlots[last] = nil
				owner.deadSlots = owner.deadSlots[:last]
				break
			}
		}
		node.owner = nil
	}

	a.nodeMapByIndex.Delete(node.indexNode)

	// nodeMapByCreatedAt is keyed by position node's createdAt.
	delete(a.nodeMapByCreatedAt, node.createdAt.Key())
}

func (a *RGATreeList) insertAfter(
	prevCreatedAt *time.Ticket,
	value Element,
	executedAt *time.Ticket,
) (*RGATreeListNode, error) {
	// prevCreatedAt is a position node identity. Look up in nodeMapByCreatedAt
	// first (covers both live and dead position nodes), then fall back to
	// elementMapByCreatedAt for backward compatibility with element identity.
	var startNode *RGATreeListNode
	if node, ok := a.nodeMapByCreatedAt[prevCreatedAt.Key()]; ok {
		startNode = node
	} else if entry, ok := a.elementMapByCreatedAt[prevCreatedAt.Key()]; ok {
		startNode = entry.positionNode
	} else {
		return nil, fmt.Errorf("insertAfter %s: %w", prevCreatedAt.Key(), ErrChildNotFound)
	}

	prevNode := a.findNextBeforeExecutedAt(startNode, executedAt)

	newNode := newRGATreeListNodeAfter(prevNode, value)
	if prevNode == a.last {
		a.last = newNode
	}

	a.nodeMapByIndex.InsertAfter(prevNode.indexNode, newNode.indexNode)
	a.nodeMapByCreatedAt[value.CreatedAt().Key()] = newNode
	a.elementMapByCreatedAt[value.CreatedAt().Key()] = newNode.elementEntry
	return newNode, nil
}

// insertPositionAfter creates a bare position node after resolving position
// via forward skip (RGA insertion rule). Used by MoveAfter.
// prevCreatedAt here is a POSITION node identity, resolved via nodeMapByCreatedAt.
func (a *RGATreeList) insertPositionAfter(
	prevCreatedAt *time.Ticket,
	executedAt *time.Ticket,
) (*RGATreeListNode, error) {
	startNode, ok := a.nodeMapByCreatedAt[prevCreatedAt.Key()]
	if !ok {
		return nil, fmt.Errorf("insertPositionAfter %s: %w", prevCreatedAt.Key(), ErrChildNotFound)
	}

	prevNode := a.findNextBeforeExecutedAt(startNode, executedAt)

	newNode := newBarePositionNode(executedAt)
	insertNodeAfter(prevNode, newNode)
	if prevNode == a.last {
		a.last = newNode
	}

	a.nodeMapByIndex.InsertAfter(prevNode.indexNode, newNode.indexNode)
	a.nodeMapByCreatedAt[executedAt.Key()] = newNode
	return newNode, nil
}

// adoptDeadSlot records that the given dead slot belongs to the entry.
func (a *RGATreeList) adoptDeadSlot(entry *ElementEntry, node *RGATreeListNode) {
	if node.owner == entry {
		return
	}
	node.owner = entry
	entry.deadSlots = append(entry.deadSlots, node)
}

// SetAnchor returns the position identity a set on the element of the given
// creation time inserts after, given the version vector of the change that
// carries the set: the slot the producer saw the element in.
//
// A set must land where the element was when the set was produced, whatever
// moves arrive concurrently. The element's first slot is that place only if
// the producer had not seen the element move. Once it had, the first slot is a
// slot the producer has seen dead, and naming it breaks "seen implies never
// referenced again": a replica that already collected it resolves the set
// through the element's current slot instead, and the replicas diverge (K2).
//
// The producer's slot is recoverable from the vector alone. Its view of the
// position register is the largest move of the element the vector covers,
// because the register is last-writer-wins on the move ticket, and the slot
// that move created is keyed by that ticket. With no covered move it is the
// first slot. That slot was live to the producer, so the moves that killed it
// are not covered by the vector, and no replica collects it before applying
// this set (I3, I5). Every replica therefore sees the same candidate win, and
// none needs a dead slot kept beyond the usual collection window.
//
// Moves made earlier in the same change as the set (same actor, same lamport
// as executedAt) do not count: a change applies atomically, so the slot such a
// move kills is still linked when the set runs on every replica, and keeping
// it as the anchor preserves main's result for a move and a set in one change,
// whose undo relies on the old value returning to that slot.
//
// An empty vector (a change stored before changes carried one) keeps the
// first-slot resolution.
func (a *RGATreeList) SetAnchor(
	createdAt *time.Ticket,
	vector time.VersionVector,
	executedAt *time.Ticket,
) *time.Ticket {
	entry, ok := a.elementMapByCreatedAt[createdAt.Key()]
	if !ok || len(vector) == 0 || (entry.posMovedAt == nil && len(entry.deadSlots) == 0) {
		return createdAt
	}

	var best *RGATreeListNode
	consider := func(node *RGATreeListNode) {
		if !vector.EqualToOrAfter(node.createdAt) {
			return
		}
		if executedAt != nil && node.createdAt.Lamport() == executedAt.Lamport() &&
			node.createdAt.ActorID().Compare(executedAt.ActorID()) == 0 {
			return
		}
		if best == nil || node.createdAt.After(best.createdAt) {
			best = node
		}
	}
	consider(entry.positionNode)
	for _, node := range entry.deadSlots {
		consider(node)
	}
	if best == nil {
		return createdAt
	}
	return best.createdAt
}

// Set sets the given element at the given creation time. The new element is
// inserted after the slot SetAnchor picks for the given vector.
func (a *RGATreeList) Set(
	createdAt *time.Ticket,
	element Element,
	executedAt *time.Ticket,
	vector time.VersionVector,
) (*RGATreeListNode, error) {
	if _, ok := a.elementMapByCreatedAt[createdAt.Key()]; !ok {
		return nil, fmt.Errorf("set %s: %w", createdAt.Key(), ErrChildNotFound)
	}

	_, err := a.insertAfter(a.SetAnchor(createdAt, vector, executedAt), element, executedAt)
	if err != nil {
		return nil, nil
	}

	removed, err := a.DeleteByCreatedAt(createdAt, executedAt)
	if err != nil {
		return removed, err
	}

	return removed, nil
}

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

import (
	"maps"

	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// SlotForwarding maps an anchor an undo or redo replay can no longer name to
// the slot whose front is the anchor's place, or to nil for the tail. A
// stacked undo or redo operation captures its anchor when it is pushed and
// runs later; by then the anchor may be a slot this replica has seen dead,
// which a peer may already have collected, or one a local collection purged.
// Two kinds of record:
//
//   - When a collection purges a slot, the slot that followed it. Everything
//     inserted between its predecessor and that successor since then was
//     inserted in front of it.
//   - When a replay resolves such an anchor, the slot the replay just placed.
//     An insert after a slot lands right behind it, in front of what earlier
//     inserts after the same slot placed, so the anchor's place is now in
//     front of the newest one.
//   - For every other unnameable slot that resolution walked back over, the
//     same placed slot, unless the slot already has a record. Those slots
//     stand in front of the anchor, so their places are in front of what the
//     replay placed for it, even though it now stands in front of them; an
//     older record names a slot that stands in front of this one already.
//
// Keys are ticket keys, which are unique across a document, so one map serves
// every array. See RGATreeList.ResolveHistoryAnchor.
type SlotForwarding map[string]*time.Ticket

// HistoryContext carries what an undo or redo replay needs from outside the
// operation. A Document installs it on a root for the duration of one replay
// (Root.SetHistoryContext).
type HistoryContext struct {
	// Forward holds the forwarding records; the replay adds to it.
	Forward SlotForwarding

	// Covered reports whether a removal is one a peer may already have
	// collected: one the vector this replica last sent covers. A removal it
	// does not cover cannot be in any minVV yet, because minVV includes this
	// replica's row, and that row only advances with a pack that also carries
	// everything this replica produced before it. Nil means nothing is.
	Covered func(removedAt *time.Ticket) bool

	// underCovered holds every element below a container whose removal is
	// covered. See Root.RemovedInReplay.
	underCovered map[Element]struct{}

	// passed holds the slots the last ResolveHistoryAnchor walked back over,
	// for RecordHistoryPlacement.
	passed []*time.Ticket

	// runFronts maps every slot a resolution in this context walked back over
	// to the front slot of the run of unnameable slots it stands in, so each is
	// walked once however many operations are anchored in the run. The entries
	// stay valid for the whole replay: a replay places slots only behind one
	// that may be named, so never inside a run, and it neither revives nor
	// purges a slot, nor makes one unnameable, since its own removals carry
	// tickets no sent vector covers.
	runFronts map[*RGATreeListNode]*RGATreeListNode
}

// covered reports whether the given removal may already be collected by a
// peer.
func (c *HistoryContext) covered(removedAt *time.Ticket) bool {
	if c == nil || c.Covered == nil {
		return false
	}
	if removedAt == nil {
		return true
	}
	return c.Covered(removedAt)
}

// SetHistoryContext installs, or with nil removes, the context undo and redo
// replays read. See HistoryContext.
func (r *Root) SetHistoryContext(ctx *HistoryContext) {
	r.historyCtx = ctx
}

// HistoryContext returns the context installed by SetHistoryContext, or nil.
func (r *Root) HistoryContext() *HistoryContext {
	return r.historyCtx
}

// SetPurgeObserver installs, or with nil removes, a function GarbageCollect
// calls for every RGATreeList slot it purges, with the slot's position
// identity and the identity of the slot that followed it (nil at the tail).
func (r *Root) SetPurgeObserver(fn func(slot, next *time.Ticket)) {
	r.purgeObserver = fn
}

// observeElementPurge reports the slot of a removed element about to be
// purged from an Array.
func (r *Root) observeElementPurge(parent Container, elem Element) {
	if r.purgeObserver == nil {
		return
	}
	arr, ok := parent.(*Array)
	if !ok {
		return
	}
	entry, ok := arr.elements.elementMapByCreatedAt[elem.CreatedAt().Key()]
	if !ok || entry.elem != elem {
		return
	}
	r.observeSlotPurge(entry.positionNode)
}

// observeNodePurge reports a dead position slot about to be purged.
func (r *Root) observeNodePurge(child GCChild) {
	if r.purgeObserver == nil {
		return
	}
	if node, ok := child.(*RGATreeListNode); ok {
		r.observeSlotPurge(node)
	}
}

func (r *Root) observeSlotPurge(node *RGATreeListNode) {
	var next *time.Ticket
	if node.next != nil {
		next = node.next.createdAt
	}
	r.purgeObserver(node.createdAt, next)
}

// RemovedInReplay reports whether an undo or redo replay must not name elem:
// elem, or one of its ancestors, is removed and a peer may already have
// collected it (HistoryContext.Covered). Removed but not covered is safe to
// name, and the replay names it as it always did.
//
// The ancestors are not walked. A removed container is one the root keeps
// in gcElementPairMap, so the elements below a covered one are gathered once
// per context from those containers alone, not from the whole document. A
// replay cannot add to that set: what it removes carries its own ticket,
// which no vector it has sent covers, and what it restores is a new element.
// The set is keyed by the element itself, not its createdAt: a restored copy
// shares the createdAt of every member with the tombstoned original.
func (r *Root) RemovedInReplay(elem Element) bool {
	ctx := r.historyCtx
	if ctx == nil || ctx.Covered == nil || elem == nil {
		return false
	}
	if at := elem.RemovedAt(); at != nil && ctx.covered(at) {
		return true
	}
	if ctx.underCovered == nil {
		ctx.underCovered = make(map[Element]struct{})
		for _, pair := range r.gcElementPairMap {
			container, ok := pair.elem.(Container)
			if !ok || !ctx.covered(container.RemovedAt()) {
				continue
			}
			container.Descendants(func(child Element, _ Container) bool {
				ctx.underCovered[child] = struct{}{}
				return false
			})
		}
	}
	_, ok := ctx.underCovered[elem]
	return ok
}

// deadAt returns the removal that made this slot dead, or nil when it is live.
func (n *RGATreeListNode) deadAt() *time.Ticket {
	if n.elementEntry == nil {
		if n.removedAt == nil {
			// A dead slot always records its removal; if one ever does not,
			// treat it as the oldest removal there is.
			return time.InitialTicket
		}
		return n.removedAt
	}
	return n.elementEntry.elem.RemovedAt()
}

// slotCovered reports whether a dead slot is one a peer may already have
// collected. A slot left behind by a move, or born dead under a move that beat
// it, is dead on every replica that has seen it and any newer move of the same
// element, but replicas record different moves as its removedAt: the one that
// beat it on arrival there. A peer may purge it once its own record is
// covered, so this replica treats the slot as collectable as soon as any newer
// move of its owner that it still holds is covered, not only the one it
// recorded itself.
func (c *HistoryContext) slotCovered(n *RGATreeListNode) bool {
	if c.covered(n.deadAt()) {
		return true
	}
	owner := n.owner
	if n.elementEntry != nil || owner == nil {
		return false
	}
	if pos := owner.positionNode; pos != nil && pos.createdAt.After(n.createdAt) &&
		c.covered(pos.createdAt) {
		return true
	}
	for _, slot := range owner.deadSlots {
		if slot != n && slot.createdAt.After(n.createdAt) && c.covered(slot.createdAt) {
			return true
		}
	}
	return false
}

// ResolveHistoryAnchor returns the position identity an undo or redo replay
// anchors on in place of prev, the anchor the operation captured when it was
// pushed. ok is false when prev cannot be located at all; rewritten reports
// that the result is not prev, in which case the caller records the slot it
// places with RecordHistoryPlacement.
//
// prev is returned unchanged unless it is a slot a peer may have collected:
// one this replica purged, or one it holds dead under a removal
// HistoryContext.Covered reports. Everything else is named as before, so a
// replica that has sent nothing and collected nothing replays exactly as it
// did. A collected or covered-dead prev resolves to its place: through its
// forwarding record when it has one, else, for a slot still held, the slot
// itself. From there the result is the nearest slot in front that may be
// named, or the head. The replay's ticket is newer than every slot here, so
// "after the nearest nameable slot in front of a dead run" and "after the
// dead slot" are the same visible place.
//
// elementFirst mirrors the operation's own CRDT call for a purged prev:
// insertAfter falls back to an element identity, so an Add (elementFirst)
// lands after the element's current slot as it did before; MoveAfter has no
// fallback, so a Move tries the forwarding record first.
func (a *RGATreeList) ResolveHistoryAnchor(
	prev *time.Ticket,
	ctx *HistoryContext,
	elementFirst bool,
) (resolved *time.Ticket, ok bool, rewritten bool) {
	var forward SlotForwarding
	if ctx != nil {
		forward = ctx.Forward
	}

	var node *RGATreeListNode
	if n, found := a.nodeMapByCreatedAt[prev.Key()]; found {
		if n == a.dummyHead || !n.IsRemoved() || !ctx.slotCovered(n) {
			return prev, true, false
		}
		node = a.forwardedPlace(prev, forward)
		if node == nil {
			node = n
		}
	} else {
		// prev is gone from this replica. insertAfter falls back to an
		// element identity, after the element's current slot; MoveAfter has
		// no fallback. elementFirst keeps an Add's fallback ahead of the
		// forwarding record, so an Add lands where it did before. Either
		// way the element's slot is named by its own identity: a replica
		// still holding the purged slot prev would resolve prev to that slot
		// instead and land somewhere else.
		entry, isElem := a.elementMapByCreatedAt[prev.Key()]
		if isElem && elementFirst {
			node = entry.positionNode
		} else if node = a.forwardedPlace(prev, forward); node == nil {
			if !isElem {
				return nil, false, false
			}
			node = entry.positionNode
		}
	}

	if ctx == nil {
		// Without a context every slot may be named.
		return node.createdAt, true, node.createdAt.Key() != prev.Key()
	}

	// A slot an earlier operation of this replay walked over leads straight to
	// the front of its run. The slots this jumps over are left out of passed:
	// that operation recorded a placement for each of them.
	var walked []*RGATreeListNode
	var front *RGATreeListNode
	for node != a.dummyHead {
		known, ok := ctx.runFronts[node]
		if !ok {
			if !node.IsRemoved() || !ctx.slotCovered(node) {
				break
			}
			walked = append(walked, node)
			known = node
		}
		front = known
		node = front.prev
	}
	if len(walked) > 0 && ctx.runFronts == nil {
		ctx.runFronts = make(map[*RGATreeListNode]*RGATreeListNode)
	}
	ctx.passed = nil
	for _, slot := range walked {
		ctx.runFronts[slot] = front
		ctx.passed = append(ctx.passed, slot.createdAt)
	}
	return node.createdAt, true, node.createdAt.Key() != prev.Key()
}

// RecordHistoryPlacement records that a replay resolved anchor and placed the
// slot placed for it, so the anchor's place is now in front of that slot, and
// so is the place of every slot the resolution walked back over that has no
// record yet. Without the latter, a later replay anchored on one of those
// slots walks back onto placed and lands behind it, although its anchor
// stands in front of this one. See SlotForwarding.
func (c *HistoryContext) RecordHistoryPlacement(anchor, placed *time.Ticket) {
	if c == nil || c.Forward == nil {
		return
	}
	c.Forward[anchor.Key()] = placed
	for _, slot := range c.passed {
		if _, ok := c.Forward[slot.Key()]; !ok {
			c.Forward[slot.Key()] = placed
		}
	}
	c.passed = nil
}

// forwardedPlace returns the node a forwarded anchor's place now follows, or
// nil when there is no forwarding record for it.
func (a *RGATreeList) forwardedPlace(slot *time.Ticket, forward SlotForwarding) *RGATreeListNode {
	if forward == nil {
		return nil
	}
	key := slot.Key()
	for range len(forward) + 1 {
		next, ok := forward[key]
		if !ok {
			return nil
		}
		if next == nil {
			return a.last
		}
		if n, ok := a.nodeMapByCreatedAt[next.Key()]; ok {
			return n.prev
		}
		key = next.Key()
	}
	return nil
}

// ResolveHistoryAnchor is RGATreeList.ResolveHistoryAnchor for this array.
func (a *Array) ResolveHistoryAnchor(
	prev *time.Ticket,
	ctx *HistoryContext,
	elementFirst bool,
) (*time.Ticket, bool, bool) {
	return a.elements.ResolveHistoryAnchor(prev, ctx, elementFirst)
}

// HoldsElement reports whether this array holds the element of the given
// identity, removed or not.
func (a *Array) HoldsElement(createdAt *time.Ticket) bool {
	_, ok := a.elements.elementMapByCreatedAt[createdAt.Key()]
	return ok
}

// Compress rewrites every record a key in keep names so it points straight at
// the end of its chain, and drops every other record. It runs right after a
// collection, while the records that collection added are still present.
// The end of a chain is the first successor that is not itself forwarded (a
// slot still present) or nil (the tail): the same place the chain resolves
// to, since nothing can sit between two slots that were adjacent at purge
// time except what was inserted in front of both.
func (f SlotForwarding) Compress(keep map[string]struct{}) {
	ends := make(map[string]*time.Ticket, len(keep))
	for key := range keep {
		next, ok := f[key]
		if !ok {
			continue
		}
		for range len(f) {
			if next == nil {
				break
			}
			n, ok := f[next.Key()]
			if !ok {
				break
			}
			next = n
		}
		ends[key] = next
	}
	for key := range f {
		delete(f, key)
	}
	maps.Copy(f, ends)
}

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
//
// The named slot can be one that is gone or unnameable itself. Then it has a
// record of its own, and the place is found by following the records. That is
// what keeps the order of such slots: when one of them gets a newer record,
// everything recorded in front of it moves along. So the unnameable slots a
// replay walked back over are recorded one in front of the other, and a purged
// slot in front of the purged ones behind it. The records never form a cycle: a
// new one names a slot that has no record, or one recorded by the same replay
// or collection.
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
	// everything this replica produced before it. A document attached with
	// DisableGC has no such row, so there every removal made by someone else is
	// covered. Nil means nothing is.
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

// RecordPurges makes GarbageCollect add a forwarding record for every
// RGATreeList slot it purges. Nil stops it.
func (r *Root) RecordPurges(forward SlotForwarding) {
	r.purges = nil
	if forward != nil {
		r.purges = &purgeRecorder{forward: forward, front: make(map[*RGATreeListNode]*time.Ticket)}
	}
}

// purgeRecorder records where the slots one collection purges stood.
type purgeRecorder struct {
	forward SlotForwarding

	// front holds, for a slot that is still linked, the first of the slots
	// purged in front of it. A collection purges in no particular order, so a
	// slot is recorded in front of the ones that followed it and are gone
	// already. The dummy head stands for the tail.
	front map[*RGATreeListNode]*time.Ticket
}

// recordElement records the slot of a removed element about to be purged.
func (p *purgeRecorder) recordElement(parent Container, elem Element) {
	if p == nil {
		return
	}
	if arr, ok := parent.(*Array); ok {
		if entry, ok := arr.elements.elementMapByCreatedAt[elem.CreatedAt().Key()]; ok && entry.elem == elem {
			p.record(arr.elements, entry.positionNode)
		}
	}
}

// recordNode records a dead position slot about to be purged.
func (p *purgeRecorder) recordNode(parent GCParent, child GCChild) {
	if p == nil {
		return
	}
	if list, ok := parent.(*RGATreeList); ok {
		if node, ok := child.(*RGATreeListNode); ok {
			p.record(list, node)
		}
	}
}

func (p *purgeRecorder) record(list *RGATreeList, slot *RGATreeListNode) {
	key := slot.createdAt.Key()
	// A record a replay left is more precise: it names the newest slot placed
	// at this anchor, which is where the anchor's place now ends.
	if _, ok := p.forward[key]; ok {
		return
	}

	// A replay places a slot in front of the dead ones it stands for, so a
	// recorded slot that follows this one belongs in front of it. Skip those.
	// The one this slot was placed for has nothing in front of it any more.
	next := slot.next
	for ; next != nil; next = next.next {
		placed, ok := p.forward[next.createdAt.Key()]
		if !ok {
			break
		}
		if placed != nil && placed.Key() == key {
			delete(p.forward, next.createdAt.Key())
		}
	}

	end := list.dummyHead
	p.forward[key] = nil
	if next != nil {
		end = next
		p.forward[key] = next.createdAt
	}
	if first, ok := p.front[end]; ok {
		p.forward[key] = first
	}

	p.front[end] = slot.createdAt
	if first, ok := p.front[slot]; ok {
		p.front[end] = first
		delete(p.front, slot)
	}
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
// slot placed for it, so the anchor's place is now in front of that slot. Every
// slot the resolution walked back over that has no record yet is recorded in
// front of the one behind it, the last one in front of the anchor. Without
// that, a later replay anchored on one of those slots walks back onto placed
// and lands behind it, although its anchor stands in front of this one. See
// SlotForwarding.
func (c *HistoryContext) RecordHistoryPlacement(anchor, placed *time.Ticket) {
	if c == nil || c.Forward == nil {
		return
	}
	c.Forward[anchor.Key()] = placed
	behind := anchor
	for _, slot := range c.passed {
		if _, ok := c.Forward[slot.Key()]; !ok {
			c.Forward[slot.Key()] = behind
			behind = slot
		}
	}
	c.passed = nil
}

// forwardedPlace returns the node a forwarded anchor's place now follows, or
// nil when there is no forwarding record for it. A slot that is still linked
// but has a record is followed too: what a replay placed for it stands in front
// of it, and so does the place of everything recorded in front of it.
func (a *RGATreeList) forwardedPlace(slot *time.Ticket, forward SlotForwarding) *RGATreeListNode {
	next, ok := forward.follow(slot.Key(), nil)
	if !ok {
		return nil
	}
	if next == nil {
		return a.last
	}
	if n, ok := a.nodeMapByCreatedAt[next.Key()]; ok {
		return n.prev
	}
	return nil
}

// follow returns the slot the records lead to from the slot of the given key:
// the first that has no record or that keep holds, or nil for the tail. ok is
// false when the given slot has no record.
func (f SlotForwarding) follow(key string, keep map[string]struct{}) (next *time.Ticket, ok bool) {
	if next, ok = f[key]; !ok {
		return nil, false
	}
	for range len(f) {
		if next == nil {
			break
		}
		if _, kept := keep[next.Key()]; kept {
			break
		}
		following, recorded := f[next.Key()]
		if !recorded {
			break
		}
		next = following
	}
	return next, true
}

// ResolveHistoryAnchor is RGATreeList.ResolveHistoryAnchor for this array.
func (a *Array) ResolveHistoryAnchor(
	prev *time.Ticket,
	ctx *HistoryContext,
	elementFirst bool,
) (*time.Ticket, bool, bool) {
	return a.elements.ResolveHistoryAnchor(prev, ctx, elementFirst)
}

// HoldsSlot reports whether this array holds the slot of the given identity,
// live or dead. An Add or an ArraySet that names a slot this array does not
// hold is placed after the current slot of the element of that identity
// instead, while a replica that still holds the slot places it after that
// slot.
func (a *Array) HoldsSlot(createdAt *time.Ticket) bool {
	_, ok := a.elements.nodeMapByCreatedAt[createdAt.Key()]
	return ok
}

// HoldsElement reports whether this array holds the element of the given
// identity, removed or not.
func (a *Array) HoldsElement(createdAt *time.Ticket) bool {
	_, ok := a.elements.elementMapByCreatedAt[createdAt.Key()]
	return ok
}

// Compress drops every record whose key is not in keep, and points the others
// past the dropped ones. It stops at the next record in keep rather than at the
// end, so that the ones that stay still move along with each other.
func (f SlotForwarding) Compress(keep map[string]struct{}) {
	for key := range keep {
		if next, ok := f.follow(key, keep); ok {
			f[key] = next
		}
	}
	for key := range f {
		if _, ok := keep[key]; !ok {
			delete(f, key)
		}
	}
}

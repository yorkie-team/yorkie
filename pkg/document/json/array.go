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

package json

import (
	"fmt"
	gotime "time"

	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/document/yson"
)

// Array represents an array in the document. As a proxy for the CRDT array,
// it is used when the user manipulate the array from the outside.
type Array struct {
	*crdt.Array
	context *change.Context
}

// NewArray creates a new instance of Array.
func NewArray(ctx *change.Context, array *crdt.Array) *Array {
	return &Array{
		Array:   array,
		context: ctx,
	}
}

// AddNull adds the null at the last.
func (p *Array) AddNull() *Array {
	p.addInternal(func(ticket *time.Ticket) crdt.Element {
		primitive, err := crdt.NewPrimitive(nil, ticket)
		if err != nil {
			panic(err)
		}
		return primitive
	})

	return p
}

// AddBool adds the given boolean at the last.
func (p *Array) AddBool(values ...bool) *Array {
	for _, value := range values {
		p.addInternal(func(ticket *time.Ticket) crdt.Element {
			primitive, err := crdt.NewPrimitive(value, ticket)
			if err != nil {
				panic(err)
			}
			return primitive
		})
	}
	return p
}

// AddInteger adds the given integer at the last.
func (p *Array) AddInteger(values ...int) *Array {
	for _, value := range values {
		p.addInternal(func(ticket *time.Ticket) crdt.Element {
			primitive, err := crdt.NewPrimitive(value, ticket)
			if err != nil {
				panic(err)
			}
			return primitive
		})
	}
	return p
}

// AddLong adds the given long at the last.
func (p *Array) AddLong(values ...int64) *Array {
	for _, value := range values {
		p.addInternal(func(ticket *time.Ticket) crdt.Element {
			primitive, err := crdt.NewPrimitive(value, ticket)
			if err != nil {
				panic(err)
			}
			return primitive
		})
	}
	return p
}

// AddDouble adds the given double at the last.
func (p *Array) AddDouble(values ...float64) *Array {
	for _, value := range values {
		p.addInternal(func(ticket *time.Ticket) crdt.Element {
			primitive, err := crdt.NewPrimitive(value, ticket)
			if err != nil {
				panic(err)
			}
			return primitive
		})
	}
	return p
}

// AddString adds the given string at the last.
func (p *Array) AddString(values ...string) *Array {
	for _, value := range values {
		p.addInternal(func(ticket *time.Ticket) crdt.Element {
			primitive, err := crdt.NewPrimitive(value, ticket)
			if err != nil {
				panic(err)
			}
			return primitive
		})
	}
	return p
}

// AddBytes adds the given bytes at the last.
func (p *Array) AddBytes(values ...[]byte) *Array {
	for _, value := range values {
		p.addInternal(func(ticket *time.Ticket) crdt.Element {
			primitive, err := crdt.NewPrimitive(value, ticket)
			if err != nil {
				panic(err)
			}
			return primitive
		})
	}
	return p
}

// AddDate adds the given date at the last.
func (p *Array) AddDate(values ...gotime.Time) *Array {
	for _, value := range values {
		p.addInternal(func(ticket *time.Ticket) crdt.Element {
			primitive, err := crdt.NewPrimitive(value, ticket)
			if err != nil {
				panic(err)
			}
			return primitive
		})
	}
	return p
}

// AddNewArray adds a new array at the last.
func (p *Array) AddNewArray() *Array {
	elements := crdt.NewRGATreeList()
	v := p.addInternal(func(ticket *time.Ticket) crdt.Element {
		return NewArray(p.context, crdt.NewArray(elements, ticket))
	})

	return v.(*Array)
}

// AddNewCounter adds a new counter at the last.
// If registers is non-nil, the HLL state is restored before the counter is
// stored, so that the operation's deep-copy already carries the correct value.
//
// Like every adder here it panics rather than returning an error, so the
// payload and the value must already be valid: both the YSON text decoder
// and yson.ValidateElement, which client.Attach runs over an initial root
// built in Go, reject what crdt.NewCounter or crdt.ValidateHLLPayload would,
// keeping untrusted input off this path.
func (p *Array) AddNewCounter(valueType crdt.CounterType, value any, registers ...[]byte) *Counter {
	v := p.addInternal(func(ticket *time.Ticket) crdt.Element {
		counter, err := crdt.NewCounter(valueType, value, ticket)
		if err != nil {
			panic(err)
		}

		if len(registers) > 0 && len(registers[0]) > 0 {
			if err := counter.RestoreHLL(registers[0]); err != nil {
				panic(err)
			}
		}

		return NewCounter(value, valueType).Initialize(p.context, counter)
	})
	return v.(*Counter)
}

// AddNewText adds a new text at the last.
func (p *Array) AddNewText() *Text {
	v := p.addInternal(func(ticket *time.Ticket) crdt.Element {
		text := NewText()
		return text.Initialize(p.context, crdt.NewText(crdt.NewRGATreeSplit(crdt.InitialTextNode()), ticket))
	})
	return v.(*Text)
}

// AddNewTree adds a new tree at the last.
func (p *Array) AddNewTree(initialRoot ...TreeNode) *Tree {
	v := p.addInternal(func(ticket *time.Ticket) crdt.Element {
		var root TreeNode
		if len(initialRoot) > 0 {
			root = initialRoot[0]
		}
		tree := NewTree(&root)
		return tree.Initialize(p.context, crdt.NewTree(buildRoot(p.context, &root, ticket), ticket))
	})
	return v.(*Tree)
}

// AddNewObject adds a new object at the last.
func (p *Array) AddNewObject() *Object {
	v := p.addInternal(func(ticket *time.Ticket) crdt.Element {
		return NewObject(p.context, crdt.NewObject(crdt.NewElementRHT(), ticket))
	})
	return v.(*Object)
}

// AddYSON adds the given YSON element to the array.
func (p *Array) AddYSON(value any) *Array {
	switch y := value.(type) {
	case yson.Counter:
		p.AddNewCounter(y.Type, y.Value, y.Registers)
	case yson.Array:
		a := p.AddNewArray()
		for _, elem := range y {
			a.AddYSON(elem)
		}
	case yson.Object:
		o := p.AddNewObject()
		for key, value := range y {
			o.SetYSONElement(key, value)
		}
	case yson.Text:
		t := p.AddNewText()
		t.EditFromYSON(y)
	case yson.Tree:
		p.AddNewTree(y.Root)
	default:
		switch v := y.(type) {
		case nil:
			p.AddNull()
		case bool:
			p.AddBool(v)
		case int32:
			p.AddInteger(int(v))
		case int64:
			p.AddLong(v)
		case float64:
			p.AddDouble(v)
		case string:
			p.AddString(v)
		case []byte:
			p.AddBytes(v)
		case gotime.Time:
			p.AddDate(v)
		default:
			panic(fmt.Errorf("unsupported primitive type: %v", v))
		}
	}

	return p
}

// MoveBefore moves the given element to its new position before the given next element.
//
// The anchor is the nearest live element before next, so a next this replica
// has seen removed still resolves. A target this replica has seen removed is
// left where it is and nothing is produced: a peer may already have collected
// it. See "seen implies never referenced again" in
// docs/design/garbage-collection.md.
func (p *Array) MoveBefore(nextCreatedAt, createdAt *time.Ticket) {
	if p.isRemovedTarget(createdAt) {
		return
	}
	p.moveBeforeInternal(nextCreatedAt, createdAt)
}

// MoveAfterByIndex moves the given element to its new position after the given previous element.
func (p *Array) MoveAfterByIndex(prevIndex, targetIndex int) {
	prev := p.Get(prevIndex)
	target := p.Get(targetIndex)
	if prev == nil || target == nil {
		panic("index out of bound")
	}

	// Convert element identity to position identity for the anchor.
	prevPosCreatedAt, err := p.Array.PosCreatedAt(prev.CreatedAt())
	if err != nil {
		prevPosCreatedAt = prev.CreatedAt()
	}
	p.moveAfterInternal(prevPosCreatedAt, target.CreatedAt())
}

// InsertIntegerAfter inserts the given integer after the given previous
// element.
func (p *Array) InsertIntegerAfter(index int, v int) *Array {
	prev := p.Get(index)
	if prev == nil {
		panic("index out of bound")
	}

	// Convert element identity to position identity for the anchor.
	prevPosCreatedAt, err := p.Array.PosCreatedAt(prev.CreatedAt())
	if err != nil {
		prevPosCreatedAt = prev.CreatedAt()
	}
	p.insertAfterInternal(prevPosCreatedAt, func(ticket *time.Ticket) crdt.Element {
		primitive, err := crdt.NewPrimitive(v, ticket)
		if err != nil {
			panic(err)
		}
		return primitive
	})

	return p
}

// InsertStringAfter inserts the given string after the given previous
// element.
func (p *Array) InsertStringAfter(index int, v string) *Array {
	prev := p.Get(index)
	if prev == nil {
		panic("index out of bound")
	}

	// Convert element identity to position identity for the anchor.
	prevPosCreatedAt, err := p.Array.PosCreatedAt(prev.CreatedAt())
	if err != nil {
		prevPosCreatedAt = prev.CreatedAt()
	}
	p.insertAfterInternal(prevPosCreatedAt, func(ticket *time.Ticket) crdt.Element {
		primitive, err := crdt.NewPrimitive(v, ticket)
		if err != nil {
			panic(err)
		}
		return primitive
	})

	return p
}

// Get element of the given index.
func (p *Array) Get(idx int) crdt.Element {
	if idx < 0 || p.Len() <= idx {
		return nil
	}

	element, err := p.Array.Get(idx)
	if err != nil {
		panic(err)
	}

	return element
}

// GetObject returns Object of the given index.
func (p *Array) GetObject(idx int) *Object {
	element := p.Get(idx)
	if element == nil {
		return nil
	}

	switch elem := element.(type) {
	case *crdt.Object:
		return NewObject(p.context, elem)
	case *Object:
		return elem
	default:
		panic("unsupported type")
	}
}

// GetArray returns Array of the given index.
func (p *Array) GetArray(idx int) *Array {
	element := p.Get(idx)
	if element == nil {
		return nil
	}

	switch elem := element.(type) {
	case *crdt.Array:
		return NewArray(p.context, elem)
	case *Array:
		return elem
	default:
		panic("unsupported type")
	}
}

// GetText returns Text of the given index.
func (p *Array) GetText(idx int) *Text {
	element := p.Get(idx)
	if element == nil {
		return nil
	}

	switch elem := element.(type) {
	case *crdt.Text:
		text := NewText()
		return text.Initialize(p.context, elem)
	case *Text:
		return elem
	default:
		panic("unsupported type")
	}
}

// GetCounter returns Counter of the given index.
func (p *Array) GetCounter(idx int) *Counter {
	element := p.Get(idx)
	if element == nil {
		return nil
	}

	switch elem := element.(type) {
	case *crdt.Counter:
		counter := NewCounter(elem.Value(), elem.ValueType())
		return counter.Initialize(p.context, elem)
	case *Counter:
		return elem
	default:
		panic("unsupported type")
	}
}

// GetTree returns Tree of the given index.
func (p *Array) GetTree(idx int) *Tree {
	element := p.Get(idx)
	if element == nil {
		return nil
	}

	switch elem := element.(type) {
	case *crdt.Tree:
		tree := NewTree()
		return tree.Initialize(p.context, elem)
	case *Tree:
		return elem
	default:
		panic("unsupported type")
	}
}

// SetInteger sets element of the given index.
func (p *Array) SetInteger(idx int, value int) *Array {
	target := p.Get(idx)
	if target == nil {
		panic("index out of bound")
	}

	p.setByIndexInternal(target.CreatedAt(), func(ticket *time.Ticket) crdt.Element {
		primitive, err := crdt.NewPrimitive(value, ticket)
		if err != nil {
			panic(err)
		}
		return primitive
	})
	return p
}

// SetString sets element of the given index.
func (p *Array) SetString(idx int, value string) *Array {
	target := p.Get(idx)
	if target == nil {
		panic("index out of bound")
	}

	p.setByIndexInternal(target.CreatedAt(), func(ticket *time.Ticket) crdt.Element {
		primitive, err := crdt.NewPrimitive(value, ticket)
		if err != nil {
			panic(err)
		}
		return primitive
	})
	return p
}

// Delete deletes the element of the given index.
func (p *Array) Delete(idx int) crdt.Element {
	if idx < 0 || p.Len() <= idx {
		return nil
	}

	ticket := p.context.IssueTimeTicket()
	deleted, err := p.Array.Delete(idx, ticket)
	if err != nil {
		panic(err)
	}
	p.context.Push(operations.NewRemove(
		p.CreatedAt(),
		deleted.CreatedAt(),
		ticket,
	))
	p.context.RegisterRemovedElementPair(p, deleted)
	return deleted
}

// deleteByCreatedAtInternal removes the element of the given creation time
// and records the Remove, as Delete does for an index.
func (p *Array) deleteByCreatedAtInternal(createdAt *time.Ticket) {
	ticket := p.context.IssueTimeTicket()
	deleted, err := p.Array.DeleteByCreatedAt(createdAt, ticket)
	if err != nil {
		panic(err)
	}
	p.context.Push(operations.NewRemove(p.CreatedAt(), createdAt, ticket))
	if deleted != nil {
		p.context.RegisterRemovedElementPair(p, deleted)
	}
}

// Len returns length of this Array.
func (p *Array) Len() int {
	return p.Array.Len()
}

// addInternal appends after the last LIVE slot rather than the last node. A
// removed tail is a slot this replica has seen dead, and a peer whose vector
// covers the removal may already have collected it, so anchoring on it made
// the append unresolvable there (yorkie#2443).
func (p *Array) addInternal(
	creator func(ticket *time.Ticket) crdt.Element,
) crdt.Element {
	return p.insertAfterInternal(p.Array.LastLiveCreatedAt(), creator)
}

// isRemovedTarget reports whether this array holds the element of the given
// creation time as removed. An element it does not hold at all is left to the
// lookup that follows, which reports it as before.
func (p *Array) isRemovedTarget(createdAt *time.Ticket) bool {
	elem := p.Array.GetByID(createdAt)
	return elem != nil && elem.RemovedAt() != nil
}

// diedInThisChange reports whether the slot of the given position identity
// died in the change being built. No peer can have collected such a slot: the
// op that killed it and any op that names it reach every replica together.
func (p *Array) diedInThisChange(posCreatedAt *time.Ticket) bool {
	removedAt := p.Array.SlotRemovedAt(posCreatedAt)
	if removedAt == nil {
		return false
	}
	last := p.context.LastTimeTicket()
	return removedAt.Lamport() == last.Lamport() && removedAt.ActorID().Compare(last.ActorID()) == 0
}

func (p *Array) insertAfterInternal(
	prevCreatedAt *time.Ticket,
	creator func(ticket *time.Ticket) crdt.Element,
) crdt.Element {
	ticket := p.context.IssueTimeTicket()
	elem := creator(ticket)
	value := toOriginal(elem)

	copiedValue, err := value.DeepCopy()
	if err != nil {
		panic(err)
	}
	p.context.Push(operations.NewAdd(
		p.Array.CreatedAt(),
		prevCreatedAt,
		copiedValue,
		ticket,
	))

	if err = p.InsertAfter(prevCreatedAt, value, nil); err != nil {
		panic(err)
	}
	p.context.RegisterElement(value, p)

	return elem
}

func (p *Array) moveBeforeInternal(nextCreatedAt, createdAt *time.Ticket) {
	ticket := p.context.IssueTimeTicket()

	prevCreatedAt, err := p.FindPrevCreatedAt(nextCreatedAt)
	if err != nil {
		panic(err)
	}

	p.context.Push(operations.NewMove(
		p.Array.CreatedAt(),
		prevCreatedAt,
		createdAt,
		ticket,
	))

	deadNode, diff, err := p.MoveAfter(prevCreatedAt, createdAt, ticket)
	if err != nil {
		panic(err)
	}
	// See operations/move.go: the movedAt ticket the move stamps, charged to
	// the ledger holding the moved element.
	p.context.AccMovedElement(p.Array.GetByID(createdAt), diff)
	if deadNode != nil {
		// See operations/move.go: a dead position node was never in Live.
		gcSize := deadNode.DataSize()
		p.context.RegisterGCPair(crdt.GCPair{
			Parent:     p.Array.RGATreeList(),
			Child:      deadNode,
			GCOnlySize: &gcSize,
		})
	}
}

func (p *Array) moveAfterInternal(prevCreatedAt, createdAt *time.Ticket) {
	ticket := p.context.IssueTimeTicket()

	p.context.Push(operations.NewMove(
		p.Array.CreatedAt(),
		prevCreatedAt,
		createdAt,
		ticket,
	))

	deadNode, diff, err := p.MoveAfter(prevCreatedAt, createdAt, ticket)
	if err != nil {
		panic(err)
	}
	// See operations/move.go: the movedAt ticket the move stamps, charged to
	// the ledger holding the moved element.
	p.context.AccMovedElement(p.Array.GetByID(createdAt), diff)
	if deadNode != nil {
		// See operations/move.go: a dead position node was never in Live.
		gcSize := deadNode.DataSize()
		p.context.RegisterGCPair(crdt.GCPair{
			Parent:     p.Array.RGATreeList(),
			Child:      deadNode,
			GCOnlySize: &gcSize,
		})
	}
}

// MoveFront moves the given element to the front. A target this replica has
// seen removed is left where it is, as in MoveBefore.
func (p *Array) MoveFront(createdAt *time.Ticket) {
	if p.isRemovedTarget(createdAt) {
		return
	}
	p.moveBeforeInternal(p.Get(0).CreatedAt(), createdAt)
}

// MoveLast moves the given element after the last live slot, for the reason
// addInternal appends there. A target this replica has seen removed is left
// where it is, as in MoveBefore.
func (p *Array) MoveLast(createdAt *time.Ticket) {
	if p.isRemovedTarget(createdAt) {
		return
	}
	p.moveAfterInternal(p.Array.LastLiveCreatedAt(), createdAt)
}

func (p *Array) setByIndexInternal(
	createdAt *time.Ticket,
	creator func(ticket *time.Ticket) crdt.Element,
) crdt.Element {
	// ArraySet inserts the new value after the slot named by the element's
	// own createdAt, which is the slot the element was first inserted into.
	// Once the element has moved, that slot is one this replica has seen
	// dead and a peer may have collected, so a set on a moved element is a
	// replace at its current slot instead: an Add after that slot, then a
	// Remove of the element. Its reverse is the reverse of those two, so undo
	// restores the old value at the same place.
	//
	// A first slot that died in this very change stays an ArraySet: no peer
	// can have collected it. As Add+Remove, undo re-added the old value under
	// a fresh identity that the reverse of the move made earlier in the same
	// change does not follow, and left the old value at the moved place.
	if pos, err := p.Array.PosCreatedAt(createdAt); err == nil && pos.Compare(createdAt) != 0 &&
		!p.diedInThisChange(createdAt) {
		elem := p.insertAfterInternal(pos, creator)
		p.deleteByCreatedAtInternal(createdAt)
		return elem
	}

	ticket := p.context.IssueTimeTicket()
	elem := creator(ticket)
	value := toOriginal(elem)

	copiedValue, err := value.DeepCopy()
	if err != nil {
		panic(err)
	}
	p.context.Push(operations.NewArraySet(
		p.Array.CreatedAt(),
		createdAt,
		copiedValue,
		ticket,
	))

	removed, err := p.Set(createdAt, value, ticket)
	if err != nil {
		panic(err)
	}
	p.context.RegisterElement(value, p)

	// NOTE(hackerwins): The displaced element has to be registered here too,
	// not only in ArraySet.Execute. This path runs against the clone root that
	// Update builds, and MaxSizeLimit is checked against that clone
	// (document.go:257-258) -- not against the root the operation is later
	// replayed on. Left out, an assignment loop trips the size limit on a
	// document whose real size never moved: with a limit of 140 over a
	// baseline of 100, the second `arr[0] = v` was refused while DocSize()
	// still reported 100.
	//
	// json/object.go's setInternal already registers the value it replaces the
	// same way.
	if removed != nil {
		p.context.RegisterRemovedElementPair(p, removed)
	}
	return elem
}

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

package document_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// Undoing the removal of a container restores a copy whose members keep their
// creation times, so one creation time can name a member of several containers
// at once. Root.FindByCreatedAt answers with the one registered last. A Remove
// has to resolve its target in the container it names instead.

// aliasedMember describes one container kind under test: an array holding one
// container "c" with a single member "x".
type aliasedMember struct {
	name   string
	create func(outer *json.Array)
	add    func(outer *json.Array, i int)
	remove func(outer *json.Array, i int)

	full  string // the container with its member
	empty string // the container without it
	added string // the container after add
}

func aliasedMembers() []aliasedMember {
	return []aliasedMember{{
		name:   "array",
		create: func(outer *json.Array) { outer.AddNewArray().AddString("x") },
		add:    func(outer *json.Array, i int) { outer.GetArray(i).AddString("y") },
		remove: func(outer *json.Array, i int) { outer.GetArray(i).Delete(0) },
		full:   `["x"]`,
		empty:  `[]`,
		added:  `["x","y"]`,
	}, {
		name:   "object",
		create: func(outer *json.Array) { outer.AddNewObject().SetString("x", "x") },
		add:    func(outer *json.Array, i int) { outer.GetObject(i).SetString("y", "y") },
		remove: func(outer *json.Array, i int) { outer.GetObject(i).Delete("x") },
		full:   `{"x":"x"}`,
		empty:  `{}`,
		added:  `{"x":"x","y":"y"}`,
	}}
}

// TestUndoRemoveRestoresMemberOfItsOwnContainer: two clients restore the same
// container, so the document holds two live copies of "x". Undoing the removal
// of "x" from one copy must bring back that copy's member. Taking the value
// from the other copy, where "x" is removed, restores a tombstone on the
// undoing client alone: an operation carries no removedAt for a primitive, so
// every peer restores it live.
func TestUndoRemoveRestoresMemberOfItsOwnContainer(t *testing.T) {
	for _, k := range aliasedMembers() {
		// Which copy Root.FindByCreatedAt answers with depends on the order
		// the copies arrived in, so both orders are removed from.
		for _, order := range [][2]int{{0, 1}, {1, 0}} {
			t.Run(k.name, func(t *testing.T) {
				srv := newAdvServer()
				cs := newAdvClients(t, 2)
				a, b := cs[0], cs[1]

				require.NoError(t, seenUpdate(a, func(r *json.Object) { k.create(r.SetNewArray("arr")) }))
				require.NoError(t, srv.syncAll(2, false, a, b))
				for _, c := range cs {
					require.NoError(t, seenUpdate(c, func(r *json.Object) { r.GetArray("arr").Delete(0) }))
				}
				require.NoError(t, srv.syncAll(2, false, a, b))
				require.NoError(t, a.doc.Undo())
				require.NoError(t, b.doc.Undo())
				require.NoError(t, srv.syncAll(2, false, a, b))
				require.Equal(t, `{"arr":[`+k.full+`,`+k.full+`]}`, a.doc.Marshal())

				for _, i := range order {
					require.NoError(t, seenUpdate(a, func(r *json.Object) { k.remove(r.GetArray("arr"), i) }))
				}
				require.Equal(t, `{"arr":[`+k.empty+`,`+k.empty+`]}`, a.doc.Marshal())
				require.NoError(t, a.doc.Undo())
				require.NoError(t, srv.syncAll(2, false, a, b))

				want := [2]string{k.empty, k.empty}
				want[order[1]] = k.full
				assert.Equal(t, `{"arr":[`+want[0]+`,`+want[1]+`]}`, a.doc.Marshal())
				assert.NoError(t, seenConverged(a, b))
			})
		}
	}
}

// TestUndoSkipsRemoveFromRemovedContainer: A adds "y" to a container that B
// then removes and restores. A's undo names "y" in the removed original, which
// a peer may have collected, so it must be skipped even though a live copy of
// "y" exists in the restored container. Sent, it fails to apply on that peer.
// C's concurrent moves put the original in front of the copy, so that a walk
// over the document meets the live "y" last.
func TestUndoSkipsRemoveFromRemovedContainer(t *testing.T) {
	for _, k := range aliasedMembers() {
		t.Run(k.name, func(t *testing.T) {
			seenPaired(t, func(t *testing.T, gc bool) error {
				srv := newAdvServer()
				cs := newAdvClients(t, 3)
				a, b, c := cs[0], cs[1], cs[2]

				if err := seenUpdate(a, func(r *json.Object) { k.create(r.SetNewArray("arr")) }); err != nil {
					return err
				}
				if err := seenUpdate(a, func(r *json.Object) { k.add(r.GetArray("arr"), 0) }); err != nil {
					return err
				}
				if err := srv.syncAll(2, gc, a, b, c); err != nil {
					return err
				}
				if err := seenUpdate(b, func(r *json.Object) { r.GetArray("arr").Delete(0) }); err != nil {
					return err
				}
				if err := b.doc.Undo(); err != nil {
					return err
				}
				for range 3 {
					if err := seenUpdate(c, func(r *json.Object) {
						arr := r.GetArray("arr")
						arr.MoveFront(arr.Get(0).CreatedAt())
					}); err != nil {
						return err
					}
				}
				// A has seen the removal but still holds the original; B and C
				// have collected it.
				if err := srv.syncAll(1, gc, b, c, a, a, b, c, b, c); err != nil {
					return err
				}
				if gc {
					require.Zero(t, c.doc.GarbageLen())
					require.NotZero(t, a.doc.GarbageLen())
				}

				pushed := len(srv.log)
				if err := a.doc.Undo(); err != nil {
					return err
				}
				if err := srv.syncAll(2, gc, a, b, c); err != nil {
					return err
				}
				assert.Equal(t, pushed, len(srv.log), "the undo must not be sent")
				assert.Equal(t, `{"arr":[`+k.added+`]}`, a.doc.Marshal())
				return seenConverged(a, b, c)
			})
		})
	}
}

// TestRedoSetRestoresLiveValue: B removes the value A set, and A undoes the
// set before it has reported that removal. The undo replaces a removed value,
// so the copy its redo restores was taken from a tombstone. The redo must
// restore it live: peers do, because an operation carries no removedAt for a
// primitive.
func TestRedoSetRestoresLiveValue(t *testing.T) {
	seenPaired(t, func(t *testing.T, gc bool) error {
		srv := newAdvServer()
		cs := newAdvClients(t, 2)
		a, b := cs[0], cs[1]

		if err := seenUpdate(a, func(r *json.Object) { r.SetNewArray("arr").AddString("x") }); err != nil {
			return err
		}
		if err := seenUpdate(a, func(r *json.Object) { r.GetArray("arr").SetString(0, "y") }); err != nil {
			return err
		}
		if err := srv.syncAll(2, gc, a, b); err != nil {
			return err
		}
		if err := seenUpdate(b, func(r *json.Object) { r.GetArray("arr").Delete(0) }); err != nil {
			return err
		}
		if err := srv.syncAll(1, gc, b, a); err != nil {
			return err
		}

		if err := a.doc.Undo(); err != nil {
			return err
		}
		assert.Equal(t, `{"arr":["x"]}`, a.doc.Marshal())
		if err := a.doc.Redo(); err != nil {
			return err
		}
		if err := srv.syncAll(3, gc, a, b); err != nil {
			return err
		}
		assert.Equal(t, `{"arr":["y"]}`, a.doc.Marshal())
		return seenConverged(a, b)
	})
}

// TestUndoRemoveOfMovedElementKeepsDocSize: the copy an undo restores was
// taken from a moved element. Its move ticket does not travel with the
// operation, so the undoing client must not charge it to its size either.
func TestUndoRemoveOfMovedElementKeepsDocSize(t *testing.T) {
	cs := newAdvClients(t, 2)
	a, b := cs[0], cs[1]

	require.NoError(t, seenUpdate(a, func(r *json.Object) { r.SetNewArray("arr").AddString("x", "y") }))
	require.NoError(t, seenUpdate(a, func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(1, 0) }))
	require.NoError(t, seenUpdate(a, func(r *json.Object) { r.GetArray("arr").Delete(1) }))
	require.NoError(t, a.doc.Undo())

	// The changes go through their wire form, which is what drops the ticket.
	pbChanges, err := converter.ToChanges(a.doc.CreateChangePack().Changes)
	require.NoError(t, err)
	changes, err := converter.FromChanges(pbChanges)
	require.NoError(t, err)
	require.NoError(t, b.doc.ApplyChangePack(change.NewPack(
		b.doc.Key(), change.InitialCheckpoint, changes, time.InitialVersionVector, nil,
	)))

	require.NoError(t, seenConverged(a, b))
	assert.Equal(t, b.doc.DocSize(), a.doc.DocSize())
}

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
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
)

// These tests pin the lowering of a set on a moved element
// (operations.ArraySet.Lower): the producer runs an ArraySet, peers run the
// Add and Remove it is sent as, and both must end in the same state.

func opNames(ops []operations.Operation) []string {
	var names []string
	for _, op := range ops {
		names = append(names, fmt.Sprintf("%T", op)[len("*operations."):])
	}
	return names
}

func TestArraySetLoweringBuildsTheSameState(t *testing.T) {
	undo := func(t *testing.T, a *advClient) { require.NoError(t, a.doc.Undo()) }
	redo := func(t *testing.T, a *advClient) { require.NoError(t, a.doc.Redo()) }
	edit := func(fn func(arr *json.Array)) func(*testing.T, *advClient) {
		return func(t *testing.T, a *advClient) { prUpdate(t, a, fn) }
	}
	moveLast := edit(func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
	setLast := edit(func(arr *json.Array) { arr.SetInteger(2, 7) })

	for _, tc := range []struct {
		name  string
		steps []func(*testing.T, *advClient)
		want  string
		ops   []string
	}{
		{"unmoved", []func(*testing.T, *advClient){setLast}, `["a","b",7]`, []string{"ArraySet"}},
		{
			"moved", []func(*testing.T, *advClient){moveLast, setLast},
			`["b","c",7]`, []string{"Move", "Add", "Remove"},
		},
		{
			// The value of the first set never moved.
			"moved, set twice", []func(*testing.T, *advClient){moveLast, setLast, edit(func(arr *json.Array) {
				arr.SetInteger(2, 8)
			})},
			`["b","c",8]`, []string{"Move", "Add", "Remove", "ArraySet"},
		},
		{
			// A move in the same change does not count: the slot it kills is
			// the element's first one here, so the set stays an ArraySet.
			"move and set in one change", []func(*testing.T, *advClient){edit(func(arr *json.Array) {
				arr.MoveAfterByIndex(2, 0)
				arr.SetInteger(2, 7)
			})},
			`[7,"b","c"]`, []string{"Move", "ArraySet"},
		},
		{
			// Here it is the slot of an earlier move.
			"moved before, then move and set in one change", []func(*testing.T, *advClient){
				moveLast, edit(func(arr *json.Array) {
					arr.MoveFront(arr.Get(2).CreatedAt())
					arr.SetInteger(0, 7)
				}),
			},
			`["b","c",7]`, []string{"Move", "Move", "Add", "Remove"},
		},
		{
			"undo", []func(*testing.T, *advClient){moveLast, setLast, undo},
			`["b","c","a"]`, []string{"Move", "Add", "Remove", "ArraySet"},
		},
		{
			"undo and redo", []func(*testing.T, *advClient){moveLast, setLast, undo, redo},
			`["b","c",7]`, []string{"Move", "Add", "Remove", "ArraySet", "ArraySet"},
		},
		{
			// Undoing the later move puts the value on a new slot, so the set
			// the next undo replays targets a moved element.
			"undo past a later move", []func(*testing.T, *advClient){
				moveLast, setLast, edit(func(arr *json.Array) { arr.MoveFront(arr.Get(2).CreatedAt()) }), undo, undo,
			},
			`["b","c","a"]`, []string{"Move", "Add", "Remove", "Move", "Move", "Add", "Remove"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, a, b, c := prTrio(t, prABC)
			for _, step := range tc.steps {
				step(t, a)
			}
			require.Equal(t, tc.want, prArr(a))
			require.Equal(t, tc.ops, opNames(prPendingOps(a)))

			prSync(t, srv, false, a, b, c)
			requireSameState(t, b.doc, snapshotReader(t, b.doc))
			requireSameState(t, a.doc, b.doc)
		})
	}
}

// TestArraySetLoweringRacesWithRemove: the pair and the ArraySet agree on a
// target a peer removed concurrently, whichever removal is newer.
func TestArraySetLoweringRacesWithRemove(t *testing.T) {
	for _, newerRemove := range []bool{false, true} {
		t.Run(fmt.Sprintf("newer remove=%v", newerRemove), func(t *testing.T) {
			srv, a, b, c := prTrio(t, prABC)
			prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
			prSync(t, srv, false, a, b, c, a, b, c)

			later := a
			if newerRemove {
				later = b
			}
			for range 3 {
				require.NoError(t, later.doc.Update(func(r *json.Object, _ *presence.Presence) error {
					r.SetInteger("tick", 1)
					return nil
				}))
			}
			prUpdate(t, a, func(arr *json.Array) { arr.SetInteger(2, 7) })
			prUpdate(t, b, func(arr *json.Array) { arr.Delete(2) })
			// c runs the removal first, then the pair. a ran the set first.
			prSync(t, srv, false, b, a, c, b)
			require.Equal(t, `["b","c",7]`, prArr(c))
			requireSameState(t, a.doc, b.doc)
			requireSameState(t, a.doc, c.doc)

			prDeliver(t, srv, a, b, c)
			for _, x := range []*advClient{a, b, c} {
				require.Zero(t, x.doc.GarbageLen(), x.id.String())
			}
		})
	}
}

// TestArraySetLoweringUndoRedo walks the history of a set between two moves
// back and forth, delivering every step, with collection off and on.
func TestArraySetLoweringUndoRedo(t *testing.T) {
	for _, gc := range []bool{false, true} {
		t.Run(fmt.Sprintf("gc=%v", gc), func(t *testing.T) {
			srv, a, b, c := prTrio(t, prABC)
			require.NoError(t, a.doc.ClearHistory())
			states := []string{`["a","b","c"]`, `["b","c","a"]`, `["b","c",7]`, `[7,"b","c"]`}
			check := func(want string) {
				t.Helper()
				require.Equal(t, want, prArr(a))
				prSync(t, srv, gc, a, b, c, a, b, c)
				for _, x := range []*advClient{a, b, c} {
					require.Equal(t, want, prArr(x), x.id.String())
				}
			}
			prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
			check(states[1])
			prUpdate(t, a, func(arr *json.Array) { arr.SetInteger(2, 7) })
			check(states[2])
			prUpdate(t, a, func(arr *json.Array) { arr.MoveFront(arr.Get(2).CreatedAt()) })
			check(states[3])

			for range 2 {
				for i := 2; i >= 0; i-- {
					require.NoError(t, a.doc.Undo())
					check(states[i])
				}
				for i := 1; i <= 3; i++ {
					require.NoError(t, a.doc.Redo())
					check(states[i])
				}
			}
		})
	}
}

// TestArraySetLoweringNestedValue: an undo that restores a container on a slot
// a peer moved sends the container in an Add. Every replica gets its members,
// and it stays editable.
func TestArraySetLoweringNestedValue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		init  func(arr *json.Array)
		edit  func(arr *json.Array)
		value string
		after string
	}{
		{
			"array",
			func(arr *json.Array) { arr.AddNewArray().AddString("x", "y").MoveAfterByIndex(1, 0) },
			func(arr *json.Array) { arr.GetArray(0).AddString("z") },
			`["y","x"]`, `["y","x","z"]`,
		},
		{
			"object",
			func(arr *json.Array) { arr.AddNewObject().SetString("k", "v") },
			func(arr *json.Array) { arr.GetObject(0).SetString("l", "w") },
			`{"k":"v"}`, `{"k":"v","l":"w"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, a, b, c := prTrio(t, func(r *json.Object) {
				arr := r.SetNewArray("arr")
				tc.init(arr)
				arr.AddString("b", "c")
			})
			prUpdate(t, a, func(arr *json.Array) { arr.SetInteger(0, 7) })
			prSync(t, srv, true, a, b, c, a)
			prUpdate(t, b, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
			prUpdate(t, b, func(arr *json.Array) { arr.MoveFront(arr.Get(2).CreatedAt()) })
			prSync(t, srv, true, b, c, a)
			require.Equal(t, `[7,"b","c"]`, prArr(a))

			require.NoError(t, a.doc.Undo())
			require.Equal(t, []string{"Add", "Remove"}, opNames(prPendingOps(a)))
			prDeliver(t, srv, a, b, c)
			require.Equal(t, `[`+tc.value+`,"b","c"]`, prArr(c))
			prUpdate(t, c, tc.edit)
			prDeliver(t, srv, c, a, b)
			require.Equal(t, `[`+tc.after+`,"b","c"]`, prArr(a))
		})
	}
}

// TestArraySetLoweringReissue: a set on a moved element made before attach is
// buffered lowered, and the re-issue rewrites the pair like any other ops.
func TestArraySetLoweringReissue(t *testing.T) {
	doc := document.New("adv-doc")
	arrUpdate := func(fn func(r *json.Object)) {
		require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
			fn(r)
			return nil
		}))
	}
	arrUpdate(func(r *json.Object) { prABC(r) })
	arrUpdate(func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(2, 0) })
	arrUpdate(func(r *json.Object) { r.GetArray("arr").SetInteger(2, 7) })
	a := &advClient{doc: doc}
	before := opNames(prPendingOps(a))
	require.Equal(t, []string{"Move", "Add", "Remove"}, before[len(before)-3:])

	actor := newAdvClients(t, 1)[0].id
	require.NoError(t, doc.SetActorWithOptions(actor, document.WithReissue()))
	a.id = actor
	require.Equal(t, `{"arr":["b","c",7]}`, doc.Marshal())
	ops := prPendingOps(a)
	require.Equal(t, before, opNames(ops))
	add := ops[len(ops)-2].(*operations.Add)
	require.Equal(t, actor, add.PrevCreatedAt().ActorID())
	require.Equal(t, add.ExecutedAt().Key(), add.Value().CreatedAt().Key())

	srv := newAdvServer()
	b := newAdvClients(t, 2)[1]
	prSync(t, srv, false, a, b)
	requireSameState(t, a.doc, b.doc)
}

// TestArraySetLoweringKeepsTheChange: lowering rebuilds the change, which must
// keep everything but its operations.
func TestArraySetLoweringKeepsTheChange(t *testing.T) {
	_, a, _, _ := prTrio(t, prABC)
	prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
	before := a.doc.VersionVector()
	mention := change.Event{Type: "comment.mention", Payload: `{"threadId":"t1"}`}
	require.NoError(t, a.doc.Update(func(r *json.Object, p *presence.Presence) error {
		r.GetArray("arr").SetInteger(2, 7)
		p.Set("cursor", "1")
		return nil
	}, document.UpdateOptions{Message: "m", Events: []change.Event{mention}}))

	changes := a.doc.CreateChangePack().Changes
	require.Len(t, changes, 2)
	c := changes[1]
	require.Equal(t, []string{"Add", "Remove"}, opNames(c.Operations()))
	require.Equal(t, "m", c.Message())
	require.Equal(t, []change.Event{mention}, c.Events())
	require.NotNil(t, c.PresenceChange())
	require.Equal(t, changes[0].ClientSeq()+1, c.ClientSeq())
	require.Equal(t, before.VersionOf(a.id)+1, c.ID().Lamport())
	require.Equal(t, a.doc.VersionVector(), c.ID().VersionVector())
}

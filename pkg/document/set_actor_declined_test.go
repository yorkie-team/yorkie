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
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// These tests cover operations minted under the initial actor that plain
// SetActor then re-stamps: a document edited before its first attach whose
// re-issue the client declined, and a queue that mixes both kinds of actor.

func declinedUpdate(t *testing.T, c *advClient, fns ...func(r *json.Object)) {
	t.Helper()
	for _, fn := range fns {
		require.NoError(t, c.doc.Update(func(r *json.Object, _ *presence.Presence) error {
			fn(r)
			return nil
		}))
	}
}

// TestDeclinedReissueKeepsWinner: two clients set one key under the initial
// actor. Their tickets are equal until SetActor gives each its own, so that the
// winner does not depend on which change the server stored first.
func TestDeclinedReissueKeepsWinner(t *testing.T) {
	for _, aFirst := range []bool{true, false} {
		srv := newAdvServer()
		cs := newAdvClients(t, 3)
		a, b, reader := cs[0], cs[1], cs[2]
		for i, c := range []*advClient{a, b} {
			c.doc = document.New("adv-doc")
			declinedUpdate(t, c, func(r *json.Object) { r.SetString("k", []string{"A", "B"}[i]) })
			c.doc.SetActor(c.id)
		}
		order := []*advClient{a, b, reader}
		if !aFirst {
			order = []*advClient{b, a, reader}
		}
		require.NoError(t, srv.syncAll(2, false, order...))
		assert.Equal(t, `{"k":"B"}`, reader.doc.Marshal(), "aFirst=%t", aFirst)
	}
}

// TestDeclinedReissueKeepsLaterEdits: two clients created one container under
// the initial actor, so both copies have one createdAt. Edits made after the
// sync have to reach every replica, the issuer's own included.
func TestDeclinedReissueKeepsLaterEdits(t *testing.T) {
	for _, undone := range []bool{false, true} {
		srv := newAdvServer()
		cs := newAdvClients(t, 3)
		for i, c := range cs[:2] {
			c.doc = document.New("adv-doc")
			declinedUpdate(t, c, func(r *json.Object) { r.SetNewObject("o").SetInteger("x", i) })
			if undone {
				declinedUpdate(t, c, func(r *json.Object) { r.SetInteger("k", i) }, func(r *json.Object) { r.Delete("k") })
			}
			c.doc.SetActor(c.id)
		}
		require.NoError(t, srv.syncAll(2, true, cs...))

		declinedUpdate(t, cs[0], func(r *json.Object) { r.GetObject("o").SetInteger("a", 1) })
		declinedUpdate(t, cs[1], func(r *json.Object) { r.GetObject("o").SetInteger("b", 2) })
		require.NoError(t, srv.syncAll(3, true, cs...))
		for _, c := range cs {
			assert.Contains(t, c.doc.Marshal(), `"a":1,"b":2`)
		}
	}
}

// TestDeclinedReissueMoveThenSet: the slot of a move made under the initial
// actor takes the ticket the move is sent with, so a set or an undo names the
// slot the peers have, whether it was queued with the move or made later.
func TestDeclinedReissueMoveThenSet(t *testing.T) {
	move := func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(2, 0) }
	set := func(r *json.Object) { r.GetArray("arr").SetInteger(2, 7) }
	insert := func(r *json.Object) { r.GetArray("arr").InsertIntegerAfter(2, 8) }
	remove := func(r *json.Object) { r.GetArray("arr").Delete(2) }
	undo := func(t *testing.T, c *advClient) { require.NoError(t, c.doc.Undo()) }
	setActor := func(_ *testing.T, c *advClient) { c.doc.SetActor(c.id) }
	edit := func(fn func(r *json.Object)) func(*testing.T, *advClient) {
		return func(t *testing.T, c *advClient) { declinedUpdate(t, c, fn) }
	}

	for name, tc := range map[string]struct {
		steps []func(*testing.T, *advClient)
		want  string
	}{
		"move, set": {
			[]func(*testing.T, *advClient){edit(move), edit(set), setActor}, `["b","c",7]`,
		},
		"move, set, undo": {
			[]func(*testing.T, *advClient){edit(move), edit(set), undo, setActor}, `["b","c","a"]`,
		},
		"move, set, undo after the actor": {
			[]func(*testing.T, *advClient){edit(move), edit(set), setActor, undo}, `["b","c","a"]`,
		},
		"move, actor, undo": {
			[]func(*testing.T, *advClient){edit(move), setActor, undo}, `["a","b","c"]`,
		},
		"move, actor, insert after it": {
			[]func(*testing.T, *advClient){edit(move), setActor, edit(insert)}, `["b","c","a",8]`,
		},
		"move, insert after it, actor": {
			[]func(*testing.T, *advClient){edit(move), edit(insert), setActor}, `["b","c","a",8]`,
		},
		"undo names a moved slot": {
			[]func(*testing.T, *advClient){edit(move), edit(func(r *json.Object) {
				r.GetArray("arr").AddInteger(8)
			}), edit(func(r *json.Object) {
				arr := r.GetArray("arr")
				arr.MoveFront(arr.Get(3).CreatedAt())
			}), setActor, undo}, `["b","c","a",8]`,
		},
		"move, set, remove, actor, undo twice": {
			[]func(*testing.T, *advClient){edit(move), edit(set), edit(remove), setActor, undo, undo},
			`["b","c","a"]`,
		},
		"move, actor, set": {
			[]func(*testing.T, *advClient){edit(move), setActor, edit(set)}, `["b","c",7]`,
		},
		"move, actor, set, undo": {
			[]func(*testing.T, *advClient){edit(move), setActor, edit(set), undo}, `["b","c","a"]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newAdvServer()
			cs := newAdvClients(t, 2)
			a, b := cs[0], cs[1]
			a.doc = document.New("adv-doc")
			declinedUpdate(t, a, prABC)
			for _, step := range tc.steps {
				step(t, a)
			}
			require.NoError(t, srv.syncAll(3, true, a, b))
			assert.Equal(t, `{"arr":`+tc.want+`}`, a.doc.Marshal())
			assert.Equal(t, a.doc.Marshal(), b.doc.Marshal())
		})
	}
}

// TestDeclinedReissuePeerNamesMovedSlot: a peer keys the slot of a move made
// under the initial actor by the ticket it received. What it then sends names
// that slot, which the issuer has to find.
func TestDeclinedReissuePeerNamesMovedSlot(t *testing.T) {
	srv := newAdvServer()
	cs := newAdvClients(t, 2)
	a, b := cs[0], cs[1]
	a.doc = document.New("adv-doc")
	declinedUpdate(t, a, prABC, func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(2, 0) })
	a.doc.SetActor(a.id)
	require.NoError(t, srv.syncAll(2, true, a, b))

	declinedUpdate(
		t, b,
		func(r *json.Object) { r.GetArray("arr").InsertIntegerAfter(2, 8) },
		func(r *json.Object) { r.GetArray("arr").SetInteger(2, 7) },
	)
	require.NoError(t, srv.syncAll(3, true, b, a))
	assert.Equal(t, `{"arr":["b","c",7,8]}`, a.doc.Marshal())
	assert.Equal(t, a.doc.Marshal(), b.doc.Marshal())
	requireSameState(t, a.doc, b.doc)

	// No vector covers the move before a makes a change under its own actor.
	declinedUpdate(t, a, func(r *json.Object) { r.SetString("k", "v") })
	require.NoError(t, srv.syncAll(3, true, a, b))
	assert.Equal(t, 0, a.doc.GarbageLen())
	assert.Equal(t, 0, b.doc.GarbageLen())
}

// TestSetAfterDetachedMove: a moved "a", everyone saw it, and a moves it again
// under the initial actor. The first move's slot is now dead, and peers collect
// it. A set then has to name the second one, by the ticket it was sent with.
func TestSetAfterDetachedMove(t *testing.T) {
	srv, a, b, c := prTrio(t, prABC)
	move := func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(2, 0) }
	declinedUpdate(t, a, move)
	prSync(t, srv, true, a, b, c)
	require.NoError(t, srv.syncAll(2, true, a, b, c))

	a.doc.SetActor(time.InitialActorID)
	declinedUpdate(t, a, func(r *json.Object) {
		arr := r.GetArray("arr")
		arr.MoveFront(arr.Get(2).CreatedAt())
	})
	old := a.id
	a.id = newAdvClients(t, 5)[4].id
	a.doc.SetActor(a.id)
	declinedUpdate(t, a, func(r *json.Object) { r.SetString("k", "v") })
	require.NoError(t, srv.sync(a, true))
	delete(srv.rows, old.String())

	// b and c collect; a, which has not pulled since, still holds the slot.
	require.NoError(t, srv.syncAll(3, true, b, c))
	require.Less(t, b.doc.GarbageLen(), a.doc.GarbageLen())

	declinedUpdate(t, a, func(r *json.Object) { r.GetArray("arr").SetInteger(0, 7) })
	require.Equal(t, []string{"Add", "Remove"}, opNames(prPendingOps(a)))
	require.NoError(t, srv.syncAll(3, true, a, b, c))
	assert.Equal(t, a.doc.Marshal(), b.doc.Marshal())
	assert.Equal(t, a.doc.Marshal(), c.doc.Marshal())
}

// TestSetActorDecidesPerOperation: a queue holds a move minted under a's own
// actor and edits minted under the initial one. Only the latter are re-stamped;
// the slot of the former is named by the set that follows it.
func TestSetActorDecidesPerOperation(t *testing.T) {
	srv, a, b, c := prTrio(t, prABC)
	old, next := a.id, newAdvClients(t, 5)[4].id
	declinedUpdate(t, a, func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(2, 0) })
	a.doc.SetActor(time.InitialActorID)
	declinedUpdate(
		t, a,
		func(r *json.Object) { r.GetArray("arr").SetInteger(2, 7) },
		func(r *json.Object) { r.SetString("k", "v") },
	)
	a.doc.SetActor(next)
	a.id = next

	for _, ch := range a.doc.CreateChangePack().Changes {
		assert.Equal(t, next, ch.ID().ActorID())
	}
	var actors []time.ActorID
	for _, op := range prPendingOps(a) {
		actors = append(actors, op.ExecutedAt().ActorID())
	}
	assert.Equal(t, []time.ActorID{old, next, next, next}, actors)

	require.NoError(t, srv.sync(a, true))
	delete(srv.rows, old.String())
	require.NoError(t, srv.syncAll(3, true, b, c, a))
	assert.Equal(t, `{"arr":["b","c",7],"k":"v"}`, a.doc.Marshal())
	assert.Equal(t, a.doc.Marshal(), b.doc.Marshal())
	assert.Equal(t, a.doc.Marshal(), c.doc.Marshal())
}

// TestDeclinedReissueFuzz fills a document under the initial actor, undoing
// some of it, takes the plain SetActor, and lets every client go on editing.
func TestDeclinedReissueFuzz(t *testing.T) {
	for seed := range int64(200) {
		rnd := rand.New(rand.NewSource(seed)) //nolint:gosec
		srv := newAdvServer()
		cs := newAdvClients(t, 3)
		a := cs[0]
		a.doc = document.New("adv-doc")
		edit := func(c *advClient) {
			declinedUpdate(t, c, func(r *json.Object) {
				for range 1 + rnd.Intn(3) {
					arr := r.GetArray("arr")
					n := arr.Len()
					if n < 2 {
						arr.AddInteger(rnd.Intn(99))
						continue
					}
					i, j := rnd.Intn(n), rnd.Intn(n)
					switch rnd.Intn(6) {
					case 0:
						arr.InsertIntegerAfter(i, rnd.Intn(99))
					case 1:
						arr.Delete(i)
					case 2, 3:
						if i != j {
							arr.MoveAfterByIndex(i, j)
						}
					case 4:
						r.SetInteger("k", rnd.Intn(99))
					default:
						arr.SetInteger(i, rnd.Intn(99))
					}
				}
			})
		}

		declinedUpdate(t, a, prABC)
		require.NoError(t, a.doc.ClearHistory())
		for range 1 + rnd.Intn(5) {
			edit(a)
			if rnd.Intn(4) == 0 {
				require.NoError(t, a.doc.Undo())
			}
		}
		a.doc.SetActor(a.id)
		if rnd.Intn(2) == 0 {
			require.NoError(t, a.doc.Undo())
		}
		require.NoError(t, srv.syncAll(2, true, cs...), "seed=%d", seed)
		for range 3 {
			for _, c := range cs {
				edit(c)
			}
			require.NoError(t, srv.syncAll(2, true, cs...), "seed=%d", seed)
		}
		for _, c := range cs[1:] {
			require.Equal(t, a.doc.Marshal(), c.doc.Marshal(), "seed=%d", seed)
		}
	}
}

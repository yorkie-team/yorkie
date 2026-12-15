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
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// actorQueue is a document that has synced, holds changes it has not pushed,
// and is attached again under another actor. WithReissue does not apply to it,
// so it takes the plain SetActor fallback.
type actorQueue struct {
	t    *testing.T
	srv  *advServer
	a    *advClient // the document that changes its actor
	b, c *advClient // peers; their actors sort around a's
	next time.ActorID
}

// newActorQueue syncs a document of an array, a text and an object to a, b and
// c. The actor a takes later sorts after every other one, or before.
func newActorQueue(t *testing.T, larger bool) *actorQueue {
	t.Helper()
	cs := newAdvClients(t, 5)
	q := &actorQueue{t: t, srv: newAdvServer(), b: cs[1], a: cs[2], c: cs[3], next: cs[0].id}
	if larger {
		q.next = cs[4].id
	}
	q.edit(q.a, func(r *json.Object) {
		r.SetNewArray("arr").AddString("a", "b", "c", "d")
		r.SetNewText("t").Edit(0, 0, "hello")
		r.SetNewObject("o").SetInteger("x", 1)
	})
	require.NoError(t, q.srv.syncAll(2, true, q.a, q.b, q.c))
	require.NoError(t, q.a.doc.ClearHistory())

	// The test server leaves the checkpoint initial; a real one does not, and
	// that is what declines the re-issue.
	require.NoError(t, q.a.doc.ApplyChangePack(change.NewPack(
		q.a.doc.Key(), change.NewCheckpoint(1, 1), nil, time.InitialVersionVector, nil,
	)))
	return q
}

func (q *actorQueue) edit(c *advClient, fns ...func(r *json.Object)) {
	q.t.Helper()
	for _, fn := range fns {
		require.NoError(q.t, c.doc.Update(func(r *json.Object, _ *presence.Presence) error {
			fn(r)
			return nil
		}))
	}
}

// reattach gives a its next actor the way Client.Attach does.
func (q *actorQueue) reattach() {
	q.t.Helper()
	before := q.a.doc.Marshal()
	require.NoError(q.t, q.a.doc.SetActorWithOptions(q.next, document.WithReissue()))
	require.Equal(q.t, before, q.a.doc.Marshal())
	for _, ch := range q.a.doc.CreateChangePack().Changes {
		require.Equal(q.t, q.next, ch.ID().ActorID())
	}
	q.a.id = q.next
}

// converge syncs everyone and requires one content, also from a replay of the
// whole log, and no garbage left once everyone has seen everything.
func (q *actorQueue) converge() string {
	q.t.Helper()
	old := newAdvClients(q.t, 3)[2].id
	require.NoError(q.t, q.srv.sync(q.a, true))
	delete(q.srv.rows, old.String())
	require.NoError(q.t, q.srv.syncAll(4, true, q.b, q.c, q.a))

	reader := newAdvClients(q.t, 6)[5]
	reader.noRow = true
	require.NoError(q.t, q.srv.sync(reader, false))
	want := reader.doc.Marshal()
	for _, c := range []*advClient{q.a, q.b, q.c} {
		require.Equal(q.t, want, c.doc.Marshal())
	}
	return want
}

func TestSetActorKeepsQueuedTickets(t *testing.T) {
	move := func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(3, 0) }

	for name, tc := range map[string]struct {
		before []func(r *json.Object)
		undo   int
		redo   int
		after  []func(r *json.Object)
		late   int // undos after the actor changed
		want   string
	}{
		"move then set": {
			before: []func(r *json.Object){move, func(r *json.Object) { r.GetArray("arr").SetInteger(3, 7) }},
			want:   `["b","c","d",7]`,
		},
		"move then set then undo": {
			before: []func(r *json.Object){move, func(r *json.Object) { r.GetArray("arr").SetInteger(3, 7) }},
			undo:   1,
			want:   `["b","c","d","a"]`,
		},
		"move then set then undo and redo": {
			before: []func(r *json.Object){move, func(r *json.Object) { r.GetArray("arr").SetInteger(3, 7) }},
			undo:   2,
			redo:   2,
			want:   `["b","c","d",7]`,
		},
		"move then insert after": {
			before: []func(r *json.Object){move, func(r *json.Object) { r.GetArray("arr").InsertIntegerAfter(3, 7) }},
			want:   `["b","c","d","a",7]`,
		},
		"move then append": {
			before: []func(r *json.Object){move, func(r *json.Object) { r.GetArray("arr").AddInteger(7) }},
			want:   `["b","c","d","a",7]`,
		},
		"move then move after": {
			before: []func(r *json.Object){move, func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(3, 0) }},
			want:   `["c","d","a","b"]`,
		},
		"move then delete": {
			before: []func(r *json.Object){move, func(r *json.Object) { r.GetArray("arr").Delete(3) }},
			want:   `["b","c","d"]`,
		},
		"move before the attach and set after it": {
			before: []func(r *json.Object){move},
			after:  []func(r *json.Object){func(r *json.Object) { r.GetArray("arr").SetInteger(3, 7) }},
			want:   `["b","c","d",7]`,
		},
		"move before the attach and undo after it": {
			before: []func(r *json.Object){
				move,
				func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(3, 0) },
				func(r *json.Object) { r.GetArray("arr").Delete(3) },
			},
			late: 2,
			want: `["b","c","d","a"]`,
		},
		// In one change the tickets differ by delimiter alone, so they only
		// keep their order while they share an actor.
		"insert and move at one anchor in one change": {
			before: []func(r *json.Object){func(r *json.Object) {
				r.GetArray("arr").InsertIntegerAfter(0, 7)
				r.GetArray("arr").MoveAfterByIndex(0, 4)
			}},
			want: `["a","d",7,"b","c"]`,
		},
		"insert and delete in one change": {
			before: []func(r *json.Object){func(r *json.Object) {
				r.GetArray("arr").InsertIntegerAfter(0, 7)
				r.GetArray("arr").Delete(1)
			}},
			want: `["a","b","c","d"]`,
		},
	} {
		for _, larger := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/larger=%t", name, larger), func(t *testing.T) {
				q := newActorQueue(t, larger)
				q.edit(q.a, tc.before...)
				for range tc.undo {
					require.NoError(t, q.a.doc.Undo())
				}
				for range tc.redo {
					require.NoError(t, q.a.doc.Redo())
				}
				q.reattach()
				q.edit(q.a, tc.after...)
				for range tc.late {
					require.NoError(t, q.a.doc.Undo())
				}
				got := q.converge()
				assert.Contains(t, got, `"arr":`+tc.want)
				assert.Zero(t, q.a.doc.GarbageLen())
				assert.Zero(t, q.b.doc.GarbageLen())
			})
		}
	}

	t.Run("text edited twice", func(t *testing.T) {
		q := newActorQueue(t, true)
		q.edit(
			q.a,
			func(r *json.Object) { r.GetText("t").Edit(5, 5, " world") },
			func(r *json.Object) { r.GetText("t").Edit(8, 8, "X") },
			func(r *json.Object) { r.GetText("t").Edit(6, 8, "") },
		)
		q.reattach()
		assert.Contains(t, q.converge(), `"t":[{"val":"hello"},{"val":" "},{"val":"X"},{"val":"rld"}]`)
	})

	t.Run("object key set and deleted in one change", func(t *testing.T) {
		q := newActorQueue(t, false)
		q.edit(q.a, func(r *json.Object) {
			r.GetObject("o").SetInteger("y", 2)
			r.GetObject("o").Delete("y")
			r.GetObject("o").SetInteger("x", 3)
			r.GetObject("o").SetInteger("x", 4)
		})
		q.reattach()
		assert.Contains(t, q.converge(), `"o":{"x":4}`)
	})

	// A peer's move of the same element carries the same lamport as the queued
	// one, and its actor sorts between the two a uses. The queued move lost on
	// a, which had applied both; it has to lose everywhere.
	t.Run("two actors share a lamport", func(t *testing.T) {
		q := newActorQueue(t, true)
		pending := q.srv.push(q.a)
		q.srv.updateMinVV(pending)
		for q.a.doc.VersionVector().VersionOf(q.a.id) < q.c.doc.VersionVector().VersionOf(q.c.id) {
			q.edit(q.a, func(r *json.Object) { r.GetObject("o").SetInteger("x", 2) })
		}
		for q.c.doc.VersionVector().VersionOf(q.c.id) < q.a.doc.VersionVector().VersionOf(q.a.id) {
			q.edit(q.c, func(r *json.Object) { r.GetObject("o").SetInteger("z", 2) })
		}
		q.edit(q.a, func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(3, 0) })
		q.edit(q.c, func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(1, 0) })
		lamport := func(c *advClient) int64 {
			chs := c.doc.CreateChangePack().Changes
			op, ok := chs[len(chs)-1].Operations()[0].(*operations.Move)
			require.True(t, ok)
			return op.ExecutedAt().Lamport()
		}
		require.Equal(t, lamport(q.a), lamport(q.c))

		require.NoError(t, q.srv.sync(q.c, true))
		q.srv.read(pending)
		require.NoError(t, q.srv.reply(pending, true))
		q.reattach()
		assert.Contains(t, q.converge(), `"arr":["b","a","c","d"]`)
	})

	// A client declines the re-issue for a second document of a key it already
	// attached. Its tickets all keep the initial actor.
	t.Run("a declined re-issue", func(t *testing.T) {
		q := newActorQueue(t, true)
		doc := document.New(q.a.doc.Key())
		second := &advClient{doc: doc, id: q.next}
		q.edit(
			second,
			func(r *json.Object) { r.SetNewArray("arr2").AddInteger(0, 1, 2) },
			func(r *json.Object) { r.GetArray("arr2").MoveAfterByIndex(2, 0) },
			func(r *json.Object) { r.GetArray("arr2").SetInteger(2, 7) },
		)
		require.NoError(t, doc.SetActorWithOptions(q.next))
		q.edit(second, func(r *json.Object) { r.GetArray("arr2").InsertIntegerAfter(2, 8) })

		require.NoError(t, q.srv.syncAll(3, true, second, q.b))
		assert.Contains(t, q.b.doc.Marshal(), `"arr2":[1,2,7,8]`)
		assert.Equal(t, q.b.doc.Marshal(), doc.Marshal())
	})

	t.Run("a document without local changes only takes the actor", func(t *testing.T) {
		q := newActorQueue(t, true)
		root := q.a.doc.InternalDocumentForTest().Root()
		q.reattach()
		assert.Same(t, root, q.a.doc.InternalDocumentForTest().Root())
		assert.Equal(t, q.next, q.a.doc.ActorID())
		assert.False(t, q.a.doc.HasLocalChanges())
	})
}

// TestSetActorQueueFuzz queues random edits, undos and redos, changes the actor
// in front of them -- with or without concurrent changes of a peer already
// applied on top -- and keeps editing. Everyone has to converge.
func TestSetActorQueueFuzz(t *testing.T) {
	arrayEdit := func(rnd *rand.Rand, r *json.Object) {
		arr := r.GetArray("arr")
		n := arr.Len()
		if n < 2 {
			arr.AddInteger(rnd.Intn(99))
			return
		}
		i, j := rnd.Intn(n), rnd.Intn(n)
		switch rnd.Intn(5) {
		case 0:
			arr.InsertIntegerAfter(i, rnd.Intn(99))
		case 1:
			arr.Delete(i)
		case 2, 3:
			if i != j {
				arr.MoveAfterByIndex(i, j)
			}
		default:
			arr.SetInteger(i, rnd.Intn(99))
		}
	}
	textEdit := func(rnd *rand.Rand, r *json.Object) {
		text := r.GetText("t")
		n := len(text.String())
		from := rnd.Intn(n + 1)
		text.Edit(from, min(n, from+rnd.Intn(3)), []string{"", "A", "B"}[rnd.Intn(3)])
	}

	for name, edit := range map[string]func(*rand.Rand, *json.Object){"array": arrayEdit, "text": textEdit} {
		t.Run(name, func(t *testing.T) {
			for seed := range int64(200) {
				rnd := rand.New(rand.NewSource(seed)) //nolint:gosec
				q := newActorQueue(t, seed%2 == 0)
				up := func(c *advClient) {
					q.edit(c, func(r *json.Object) {
						for range 1 + rnd.Intn(3) {
							edit(rnd, r)
						}
					})
				}

				pending := q.srv.push(q.a)
				q.srv.updateMinVV(pending)
				for range 1 + rnd.Intn(4) {
					switch rnd.Intn(6) {
					case 0:
						require.NoError(t, q.a.doc.Undo())
					case 1:
						require.NoError(t, q.a.doc.Redo())
					default:
						up(q.a)
					}
					if rnd.Intn(2) == 0 {
						up(q.c)
					}
				}
				if seed%4 < 2 {
					require.NoError(t, q.srv.sync(q.c, true))
					q.srv.read(pending)
					require.NoError(t, q.srv.reply(pending, true))
					up(q.a)
				}

				q.reattach()
				up(q.a)
				require.NoError(t, q.a.doc.Undo())
				require.NoError(t, q.a.doc.Undo())
				q.converge()
			}
		})
	}
}

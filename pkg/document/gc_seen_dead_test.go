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

// Regression tests for yorkie-team/yorkie#2443 and the invariants I1-I5 of
// docs/tasks/active/20260912-collection-changes-rga-insertion-todo.md
// ("Attempt 4 -- producer rule"): once minVV covers a removal, no replica may
// name the removed node again.
//
// Each scenario runs twice on advServer: with collection off as the control,
// which must converge, and with collection on. A failure with collection on
// is therefore caused by collection.
//
// Tests marked "Needs the producer rule" fail until phase 3 of that task (the
// Array producer rule) lands.

package document_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// seenUpdate runs a local edit and turns a panic into an error.
func seenUpdate(c *advClient, fn func(r *json.Object)) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in local op: %v", r)
		}
	}()
	return c.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		fn(r)
		return nil
	})
}

func seenConverged(cs ...*advClient) error {
	want := cs[0].doc.Marshal()
	for i, c := range cs[1:] {
		if got := c.doc.Marshal(); got != want {
			return fmt.Errorf("diverged: c0=%s c%d=%s", want, i+1, got)
		}
	}
	return nil
}

// seenWindow leaves B's pushed removal purged on C and seen, but not yet
// collected, on A: A has pulled it and reported it, and no reply has handed A
// a vector that covers it.
func seenWindow(srv *advServer, gc bool, a, b, c *advClient) error {
	for i, x := range []*advClient{a, c, a, b, c} {
		if err := srv.sync(x, gc); err != nil {
			return fmt.Errorf("window step %d: %w", i, err)
		}
	}
	return nil
}

// seenPaired runs the scenario with collection off, which must converge, and
// then with collection on.
func seenPaired(t *testing.T, scenario func(t *testing.T, gc bool) error) {
	t.Helper()
	require.NoError(t, scenario(t, false), "control: the scenario must converge without collection")
	require.NoError(t, scenario(t, true), "collection on")
}

// TestGCLateAttacherAppendsAfterSeenTombstone is the #2443 shape. B attaches
// after A purged the tail tombstone "x", receives "x" through the change log,
// and appends while it holds "x" as a seen but uncollected tombstone.
//
// Needs the producer rule: append must anchor on the last live slot (I2).
func TestGCLateAttacherAppendsAfterSeenTombstone(t *testing.T) {
	seenPaired(t, func(t *testing.T, gc bool) error {
		srv := newAdvServer()
		cs := newAdvClients(t, 2)
		a, b := cs[0], cs[1]

		if err := seenUpdate(a, func(r *json.Object) { r.SetNewArray("arr").AddString("x") }); err != nil {
			return err
		}
		if err := srv.sync(a, gc); err != nil {
			return err
		}
		if err := seenUpdate(a, func(r *json.Object) { r.GetArray("arr").Delete(0) }); err != nil {
			return err
		}
		// A is the only attached client: its row alone makes minVV cover the
		// removal, and A purges "x".
		if err := srv.syncAll(2, gc, a); err != nil {
			return err
		}

		// B attaches with an empty vector, so its reply covers nothing.
		if err := srv.sync(b, gc); err != nil {
			return err
		}
		if gc {
			require.Equal(t, 0, a.doc.GarbageLen(), "A purged the tombstone")
			require.Equal(t, 1, b.doc.GarbageLen(), "B holds the tombstone")
		}
		if err := seenUpdate(b, func(r *json.Object) { r.GetArray("arr").AddString("y") }); err != nil {
			return err
		}
		if err := srv.syncAll(3, gc, b, a); err != nil {
			return err
		}
		require.Equal(t, `{"arr":["y"]}`, a.doc.Marshal())
		return seenConverged(a, b)
	})
}

// TestGCMoveLoserSlotPurgedWhileLiveElsewhere covers I1 for a MoveAfter LWW
// loser. A and B move "a" concurrently and B's move wins. B applies A's move
// after its own and records A's slot dead at A's own ticket, so minVV covering
// A's move lets B purge that slot while A, which has not pulled B's move yet,
// still holds "a" there and inserts after it.
//
// Needs the producer rule: the loser slot's removedAt is the winner's ticket
// (entry.posMovedAt), which A has not seen.
func TestGCMoveLoserSlotPurgedWhileLiveElsewhere(t *testing.T) {
	seenPaired(t, func(t *testing.T, gc bool) error {
		srv := newAdvServer()
		cs := newAdvClients(t, 2)
		a, b := cs[0], cs[1]

		if err := seenUpdate(a, func(r *json.Object) { r.SetNewArray("arr").AddString("a", "b", "c") }); err != nil {
			return err
		}
		if err := srv.syncAll(2, gc, a, b); err != nil {
			return err
		}

		// Same Lamport on both moves; B's actor ID is larger, so B wins.
		if err := seenUpdate(a, func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(2, 0) }); err != nil {
			return err
		}
		if err := seenUpdate(b, func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(1, 0) }); err != nil {
			return err
		}
		if err := srv.sync(a, gc); err != nil {
			return err
		}
		// B pulls A's losing move, then reports it: minVV covers A's move.
		if err := srv.syncAll(2, gc, b); err != nil {
			return err
		}

		// A has not pulled B's move: "a" is live in A's slot, at the end.
		if err := seenUpdate(a, func(r *json.Object) {
			arr := r.GetArray("arr")
			arr.InsertStringAfter(arr.Len()-1, "z")
		}); err != nil {
			return err
		}
		if err := srv.syncAll(3, gc, a, b); err != nil {
			return err
		}
		require.Equal(t, `{"arr":["b","a","c","z"]}`, a.doc.Marshal())
		return seenConverged(a, b)
	})
}

// TestGCStaleTicketAfterSeenRemoval covers I2 for the by-ID APIs. A captures
// the ticket of "b" before B removes it, sees the removal, and then passes
// the stale ticket while C has already purged "b".
//
// Needs the producer rule: a by-ID call must not name a node its replica has
// seen dead, so moving a dead target is dropped. A local error from the call
// is accepted.
func TestGCStaleTicketAfterSeenRemoval(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   func(arr *json.Array, stale *time.Ticket)
	}{
		{"MoveLast target", func(arr *json.Array, stale *time.Ticket) {
			arr.MoveLast(stale)
		}},
		{"MoveFront target", func(arr *json.Array, stale *time.Ticket) {
			arr.MoveFront(stale)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seenPaired(t, func(t *testing.T, gc bool) error {
				srv := newAdvServer()
				cs := newAdvClients(t, 3)
				a, b, c := cs[0], cs[1], cs[2]

				if err := seenUpdate(a, func(r *json.Object) { r.SetNewArray("arr").AddString("a", "b", "c") }); err != nil {
					return err
				}
				if err := srv.syncAll(2, gc, a, b, c); err != nil {
					return err
				}
				var stale *time.Ticket
				if err := seenUpdate(a, func(r *json.Object) { stale = r.GetArray("arr").Get(1).CreatedAt() }); err != nil {
					return err
				}
				if err := seenUpdate(b, func(r *json.Object) { r.GetArray("arr").Delete(1) }); err != nil {
					return err
				}
				if err := srv.sync(b, gc); err != nil {
					return err
				}
				if err := seenWindow(srv, gc, a, b, c); err != nil {
					return err
				}

				if err := seenUpdate(a, func(r *json.Object) { tc.op(r.GetArray("arr"), stale) }); err != nil {
					t.Logf("gc=%v: local call refused: %v", gc, err)
				}
				if err := srv.syncAll(3, gc, a, b, c); err != nil {
					return err
				}
				return seenConverged(a, b, c)
			})
		})
	}
}

// TestGCUndoUnderRemovedParent covers I2 for the history stack. A edits
// arr[0][0], then B removes arr[0] and C purges it. A's undo reverses the edit
// inside a container A has seen dead.
//
// Needs the producer rule for "delete", "set" and "move": a history op whose
// parent A has seen dead is dropped instead of naming a purged container. A
// local error from Undo is accepted. "add" (reverse: Remove) passes on main;
// it guards the history rebase, which must look the target up within its own
// array rather than root-wide.
func TestGCUndoUnderRemovedParent(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(inner *json.Array)
	}{
		{"add", func(inner *json.Array) { inner.AddString("z") }},
		{"delete", func(inner *json.Array) { inner.Delete(1) }},
		{"set", func(inner *json.Array) { inner.SetString(1, "Y") }},
		{"move", func(inner *json.Array) { inner.MoveAfterByIndex(1, 0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seenPaired(t, func(t *testing.T, gc bool) error {
				srv := newAdvServer()
				cs := newAdvClients(t, 3)
				a, b, c := cs[0], cs[1], cs[2]

				if err := seenUpdate(a, func(r *json.Object) {
					r.SetNewArray("arr").AddNewArray().AddNewArray().AddString("x", "y")
				}); err != nil {
					return err
				}
				if err := srv.syncAll(2, gc, a, b, c); err != nil {
					return err
				}
				if err := seenUpdate(a, func(r *json.Object) {
					tc.edit(r.GetArray("arr").GetArray(0).GetArray(0))
				}); err != nil {
					return err
				}
				if err := srv.syncAll(2, gc, a, b, c); err != nil {
					return err
				}
				if err := seenUpdate(b, func(r *json.Object) { r.GetArray("arr").Delete(0) }); err != nil {
					return err
				}
				if err := srv.sync(b, gc); err != nil {
					return err
				}
				if err := seenWindow(srv, gc, a, b, c); err != nil {
					return err
				}

				if err := a.doc.Undo(); err != nil {
					t.Logf("gc=%v: undo refused: %v", gc, err)
				}
				if err := srv.syncAll(3, gc, a, b, c); err != nil {
					return err
				}
				require.Equal(t, `{"arr":[]}`, a.doc.Marshal())
				return seenConverged(a, b, c)
			})
		})
	}
}

// TestGCUndoReaddsAfterSeenDeadAnchor covers I2 for an undo anchor. A removes
// "c", whose reverse re-adds it after "b". B then removes "b" and C purges it
// before A undoes.
//
// Needs the producer rule: the history stack rebases the anchor to the
// nearest live slot before A collects, and resolves it again at execution.
func TestGCUndoReaddsAfterSeenDeadAnchor(t *testing.T) {
	seenPaired(t, func(t *testing.T, gc bool) error {
		srv := newAdvServer()
		cs := newAdvClients(t, 3)
		a, b, c := cs[0], cs[1], cs[2]

		if err := seenUpdate(a, func(r *json.Object) { r.SetNewArray("arr").AddString("a", "b", "c") }); err != nil {
			return err
		}
		if err := srv.syncAll(2, gc, a, b, c); err != nil {
			return err
		}
		if err := seenUpdate(a, func(r *json.Object) { r.GetArray("arr").Delete(2) }); err != nil {
			return err
		}
		if err := srv.syncAll(2, gc, a, b, c); err != nil {
			return err
		}
		if err := seenUpdate(b, func(r *json.Object) { r.GetArray("arr").Delete(1) }); err != nil {
			return err
		}
		if err := srv.sync(b, gc); err != nil {
			return err
		}
		if err := seenWindow(srv, gc, a, b, c); err != nil {
			return err
		}

		if err := a.doc.Undo(); err != nil {
			t.Logf("gc=%v: undo refused: %v", gc, err)
		}
		if err := srv.syncAll(3, gc, a, b, c); err != nil {
			return err
		}
		require.Equal(t, `{"arr":["a","c"]}`, a.doc.Marshal())
		return seenConverged(a, b, c)
	})
}

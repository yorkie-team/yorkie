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

// These tests pin how an undo or redo entry with more than one Array
// operation is replayed once history_rebase.go resolves it: every operation
// is resolved against what the operations before it in the entry left, and
// a local collection moves a stacked anchor only off a slot it purges.

package document_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// hrDoc returns a document holding the given strings in "arr", with an empty
// history.
func hrDoc(t *testing.T, values ...string) *document.Document {
	t.Helper()
	doc := newAdvClients(t, 1)[0].doc
	require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewArray("arr").AddString(values...)
		return nil
	}))
	require.NoError(t, doc.ClearHistory())
	return doc
}

// hrUpdate runs one Update that applies the given comma-separated edits to
// "arr": "before:i:j" moves the element at j before the one at i, "last:i"
// and "front:i" move the element at i to an end, "ins:i:v" inserts v after
// index i, "set:i:v" sets index i to v, "add:v" appends v and "del:i"
// deletes index i.
func hrUpdate(t *testing.T, doc *document.Document, script string) {
	t.Helper()
	require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
		arr := r.GetArray("arr")
		for _, desc := range strings.Split(script, ",") {
			f := strings.Split(desc, ":")
			at := func(i int) int {
				v, err := strconv.Atoi(f[i])
				require.NoError(t, err)
				return v
			}
			switch f[0] {
			case "before":
				arr.MoveBefore(arr.Get(at(1)).CreatedAt(), arr.Get(at(2)).CreatedAt())
			case "last":
				arr.MoveLast(arr.Get(at(1)).CreatedAt())
			case "front":
				arr.MoveFront(arr.Get(at(1)).CreatedAt())
			case "ins":
				arr.InsertStringAfter(at(1), f[2])
			case "set":
				arr.SetString(at(1), f[2])
			case "add":
				arr.AddString(f[1])
			case "del":
				arr.Delete(at(1))
			default:
				t.Fatalf("unknown edit %q", desc)
			}
		}
		return nil
	}))
}

func hrArr(doc *document.Document) string {
	return doc.Root().GetArray("arr").Marshal()
}

// TestHistoryReplayResolvesInOrder replays entries whose later operations
// depend on what the earlier ones place or move. Resolving the whole entry
// against the state before it ran anchored both moves of the first script on
// the same slot and undid it to ["i1","i0","i2"].
func TestHistoryReplayResolvesInOrder(t *testing.T) {
	for _, script := range []string{
		"before:0:1,last:1",
		"before:0:1,before:0:1",
		"before:0:1,ins:0:u0",
		"set:0:X,last:0",
		"set:1:X,del:1",
		"last:0,set:2:X",
		"del:2,del:1",
		"add:x,add:y,before:0:4",
	} {
		t.Run(script, func(t *testing.T) {
			doc := hrDoc(t, "i0", "i1", "i2")
			before := hrArr(doc)
			hrUpdate(t, doc, script)
			after := hrArr(doc)

			require.NoError(t, doc.Undo())
			require.Equal(t, before, hrArr(doc), "undo")
			require.NoError(t, doc.Redo())
			require.Equal(t, after, hrArr(doc), "redo")
			require.NoError(t, doc.Undo())
			require.Equal(t, before, hrArr(doc), "undo after redo")
		})
	}

	// The anchor of the later re-add dies on a peer before the undo. It
	// resolves past b's tombstone to the copy of b the same undo re-adds
	// first, whether or not the peer's removal was collected.
	for _, gc := range []bool{false, true} {
		t.Run(fmt.Sprintf("peer removes the anchor gc=%v", gc), func(t *testing.T) {
			srv := newAdvServer()
			cs := newAdvClients(t, 3)
			a, b, c := cs[0], cs[1], cs[2]
			update := func(cl *advClient, fn func(arr *json.Array)) {
				require.NoError(t, cl.doc.Update(func(r *json.Object, _ *presence.Presence) error {
					fn(r.GetArray("arr"))
					return nil
				}))
			}
			require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
				r.SetNewArray("arr").AddString("a", "b", "c", "d", "e")
				return nil
			}))
			require.NoError(t, srv.syncAll(2, gc, a, b, c))
			update(a, func(arr *json.Array) {
				arr.Delete(3)
				arr.Delete(1)
			})
			require.NoError(t, srv.syncAll(2, gc, a, b, c))
			update(b, func(arr *json.Array) { arr.Delete(1) })
			require.NoError(t, srv.syncAll(3, gc, a, b, c))

			require.NoError(t, a.doc.Undo())
			require.NoError(t, srv.syncAll(3, gc, a, b, c))
			want := `["a","b","d","e"]`
			if gc {
				// b's slot was collected before c's, so when c's goes,
				// nothing records that d's way back passes b, and d lands
				// next to a. origin/main fails this undo outright.
				want = `["a","d","b","e"]`
			}
			for _, cl := range cs {
				require.Equal(t, want, hrArr(cl.doc))
			}
		})
	}
}

// TestHistoryRebaseKeepsEntryOrder runs a local collection between an edit
// and its undo or redo. Moving every dead stacked anchor to the nearest live
// slot, even off slots the collection kept, undid a removal of c then b to
// ["a","c","b"]: c's re-add lost the copy of b re-added just before it.
func TestHistoryRebaseKeepsEntryOrder(t *testing.T) {
	for _, purge := range []bool{false, true} {
		collect := func(t *testing.T, doc *document.Document) {
			vector := time.NewVersionVector()
			if purge {
				vector = doc.VersionVector()
			}
			doc.GarbageCollect(vector)
			if purge {
				require.Zero(t, doc.GarbageLen())
			}
		}

		t.Run(fmt.Sprintf("undo of removals purge=%v", purge), func(t *testing.T) {
			doc := hrDoc(t, "a", "b", "c")
			hrUpdate(t, doc, "del:2,del:1")
			collect(t, doc)
			require.NoError(t, doc.Undo())
			require.Equal(t, `["a","b","c"]`, hrArr(doc))
		})

		t.Run(fmt.Sprintf("redo of appends purge=%v", purge), func(t *testing.T) {
			doc := hrDoc(t, "a", "b", "c")
			hrUpdate(t, doc, "add:x,add:y")
			require.NoError(t, doc.Undo())
			collect(t, doc)
			require.NoError(t, doc.Redo())
			require.Equal(t, `["a","b","c","x","y"]`, hrArr(doc))
		})

		t.Run(fmt.Sprintf("undo of a move off a removed slot purge=%v", purge), func(t *testing.T) {
			// x's way back is after b, which the same entry re-adds first.
			doc := hrDoc(t, "a", "b", "x", "c")
			hrUpdate(t, doc, "front:2,del:2")
			collect(t, doc)
			require.NoError(t, doc.Undo())
			require.Equal(t, `["a","b","x","c"]`, hrArr(doc))
		})
	}

	// Nothing re-adds i0's old slot, so only a collection that keeps it
	// keeps the information. Purging it is covered by the task notes.
	t.Run("undo of two moves after a collection that purges nothing", func(t *testing.T) {
		doc := hrDoc(t, "i0", "i1", "i2")
		hrUpdate(t, doc, "before:0:1,last:1")
		doc.GarbageCollect(time.NewVersionVector())
		require.NoError(t, doc.Undo())
		require.Equal(t, `["i0","i1","i2"]`, hrArr(doc))
	})
}

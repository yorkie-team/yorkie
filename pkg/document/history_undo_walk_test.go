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
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
)

// One client, no peer and no collection: undoing everything has to walk back
// through every state, and redoing forward through them again. The stacked
// operations name slots, and an undo puts an element back in a new one.

func undoWalkDoc(t *testing.T, init func(arr *json.Array)) *document.Document {
	t.Helper()
	doc := document.New("undo-walk")
	require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
		init(r.SetNewArray("arr"))
		return nil
	}))
	require.NoError(t, doc.ClearHistory())
	return doc
}

// undoWalk undoes every state back to the first one and redoes them all,
// twice: the second round runs on the slots the first one made.
func undoWalk(t *testing.T, doc *document.Document, states []string, label string) {
	t.Helper()
	for round := range 2 {
		for i := len(states) - 2; i >= 0; i-- {
			require.NoError(t, doc.Undo())
			require.Equal(t, states[i], doc.Marshal(), "%s round %d undo %d", label, round, i)
		}
		for i := 1; i < len(states); i++ {
			require.NoError(t, doc.Redo())
			require.Equal(t, states[i], doc.Marshal(), "%s round %d redo %d", label, round, i)
		}
	}
}

// TestUndoWalkMovedAndSetNeighbor: the set replaces x on the slot the move gave
// it. The undo of the removal of y names the slot x held before, which the undo
// of the move brings back.
func TestUndoWalkMovedAndSetNeighbor(t *testing.T) {
	doc := undoWalkDoc(t, func(arr *json.Array) { arr.AddString("a", "x", "y", "b") })
	states := []string{doc.Marshal()}
	for _, step := range []func(arr *json.Array){
		func(arr *json.Array) { arr.Delete(2) },
		func(arr *json.Array) { arr.MoveLast(arr.Get(1).CreatedAt()) },
		func(arr *json.Array) { arr.SetString(2, "X") },
	} {
		historyAnchorUpdate(t, doc, step)
		states = append(states, doc.Marshal())
	}
	require.Equal(t, []string{
		`{"arr":["a","x","y","b"]}`,
		`{"arr":["a","x","b"]}`,
		`{"arr":["a","b","x"]}`,
		`{"arr":["a","b","X"]}`,
	}, states)
	undoWalk(t, doc, states, "set")
}

func TestUndoWalkFuzz(t *testing.T) {
	for seed := range int64(1000) {
		rnd := rand.New(rand.NewSource(seed)) // nolint:gosec
		doc := undoWalkDoc(t, func(arr *json.Array) { arr.AddString("a", "b", "c", "d") })
		states := []string{doc.Marshal()}
		for step := range 12 {
			kind := rnd.Intn(10)
			historyAnchorUpdate(t, doc, func(arr *json.Array) {
				n := arr.Len()
				if n < 2 || kind < 1 {
					arr.AddString(fmt.Sprintf("p%d", step))
					return
				}
				i := rnd.Intn(n)
				switch {
				case kind < 3:
					arr.InsertStringAfter(i, fmt.Sprintf("i%d", step))
				case kind < 5:
					arr.Delete(i)
				case kind < 8:
					arr.MoveAfterByIndex(i, (i+1+rnd.Intn(n-1))%n)
				default:
					arr.SetString(i, fmt.Sprintf("s%d", step))
				}
			})
			states = append(states, doc.Marshal())
		}
		undoWalk(t, doc, states, fmt.Sprintf("seed=%d", seed))
	}
}

// TestUndoInRemovedContainerLeavesRestoredCopyAlone: a restored container shares
// the slots below it with the removed original. The undo of the move runs in the
// original, where it gives c a new slot. The redo of the insert anchors on the
// slot c still has in the restored one.
func TestUndoInRemovedContainerLeavesRestoredCopyAlone(t *testing.T) {
	doc := undoWalkDoc(t, func(arr *json.Array) { arr.AddNewArray().AddString("a", "b", "c") })
	historyAnchorUpdate(t, doc, func(arr *json.Array) {
		inner := arr.GetArray(0)
		inner.MoveLast(inner.Get(2).CreatedAt())
	})
	historyAnchorUpdate(t, doc, func(arr *json.Array) { arr.Delete(0) })
	require.NoError(t, doc.Undo())
	historyAnchorUpdate(t, doc, func(arr *json.Array) { arr.GetArray(0).AddString("d") })
	require.NoError(t, doc.Undo())
	require.NoError(t, doc.Undo())
	require.NoError(t, doc.Redo())
	require.NoError(t, doc.Redo())
	require.Equal(t, `{"arr":[["a","b","c","d"]]}`, doc.Marshal())
}

// The clone serves Root() and runs every operation apart from the root. A
// container an undo restored shares the createdAt of what is below it with the
// removed original. A rebuilt clone has to find the restored one, as the root
// does, or the undo edits the original there.

func nestedWalkDoc(t *testing.T) *document.Document {
	t.Helper()
	return undoWalkDoc(t, func(arr *json.Array) {
		arr.AddNewObject().SetNewArray("l").AddInteger(1)
		arr.AddNewObject().SetNewArray("l").AddInteger(2)
	})
}

// failUpdate makes the document drop its clone.
func failUpdate(t *testing.T, doc *document.Document) {
	t.Helper()
	errFail := errors.New("fail")
	require.ErrorIs(t, doc.Update(func(*json.Object, *presence.Presence) error { return errFail }), errFail)
}

func TestUndoOnRebuiltCloneBelowRestoredContainer(t *testing.T) {
	doc := nestedWalkDoc(t)
	historyAnchorUpdate(t, doc, func(arr *json.Array) { arr.Delete(0) })
	require.NoError(t, doc.Undo())
	failUpdate(t, doc)
	historyAnchorUpdate(t, doc, func(arr *json.Array) { arr.GetObject(0).GetArray("l").Delete(0) })
	require.NoError(t, doc.Undo())
	require.Equal(t, `{"arr":[{"l":[1]},{"l":[2]}]}`, doc.Marshal())
	require.Equal(t, doc.Marshal(), doc.Root().Marshal())
}

func TestUndoOnRebuiltCloneFuzz(t *testing.T) {
	for seed := range int64(1000) {
		rnd := rand.New(rand.NewSource(seed)) // nolint:gosec
		doc := nestedWalkDoc(t)
		for step := range 25 {
			switch kind := rnd.Intn(12); {
			case kind < 4:
				require.NoError(t, doc.Undo())
			case kind < 5:
				require.NoError(t, doc.Redo())
			case kind < 7:
				failUpdate(t, doc)
			default:
				historyAnchorUpdate(t, doc, func(arr *json.Array) {
					// No new container here: the redo of one brings it back
					// empty.
					if arr.Len() == 0 {
						return
					}
					i := rnd.Intn(arr.Len())
					switch inner := arr.GetObject(i).GetArray("l"); {
					case kind == 8:
						arr.Delete(i)
					case kind == 9:
						arr.MoveLast(arr.Get(i).CreatedAt())
					case kind < 11 || inner.Len() == 0:
						inner.AddInteger(step)
					default:
						inner.Delete(rnd.Intn(inner.Len()))
					}
				})
			}
			require.Equal(t, doc.Marshal(), doc.Root().Marshal(), "seed=%d step=%d", seed, step)
		}
	}
}

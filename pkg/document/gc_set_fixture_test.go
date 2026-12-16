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
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yorkie-team/yorkie/api/converter"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// The fixtures in testdata/array_set_*.txt are ChangePacks recorded from a
// producer that moves "a" of ["a","b","c"] to the end, sets it to 7, undoes
// and redoes the set. Each line is "FIX <name> <resulting document>
// <base64 ChangePack>". The JS SDK replays the same files.
//
//   - v0.7.33: an ArraySet on the moved element, with a version vector.
//   - lowered: an Add and a Remove for it.
//
// Stored changes look like the first and are never rewritten, so their result
// must not change with the code that reads them.
const (
	setFixturesOld     = "testdata/array_set_v0.7.33.txt"
	setFixturesLowered = "testdata/array_set_lowered.txt"
)

type setFixture struct {
	name string
	want string
	pb   *api.ChangePack
}

func readSetFixtures(t *testing.T, path string) []setFixture {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // a testdata path
	require.NoError(t, err)
	var fixtures []setFixture
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		require.Len(t, fields, 4)
		raw, err := base64.StdEncoding.DecodeString(fields[3])
		require.NoError(t, err)
		pb := &api.ChangePack{}
		require.NoError(t, proto.Unmarshal(raw, pb))
		fixtures = append(fixtures, setFixture{name: fields[1], want: fields[2], pb: pb})
	}
	require.Len(t, fixtures, 3)
	return fixtures
}

// changes decodes the fixture's changes anew, so no reader shares operations
// with another.
func (f setFixture) changes(t *testing.T) []*change.Change {
	t.Helper()
	changes, err := converter.FromChanges(f.pb.Changes)
	require.NoError(t, err)
	return changes
}

func (f setFixture) countArraySets() int {
	count := 0
	for _, c := range f.pb.Changes {
		for _, op := range c.Operations {
			if op.GetArraySet() != nil {
				count++
			}
		}
	}
	return count
}

func newSetReader(t *testing.T) *document.Document {
	t.Helper()
	id, err := time.ActorIDFromHex("000000000000000000000099")
	require.NoError(t, err)
	doc := document.New("k")
	doc.SetActor(id)
	return doc
}

func applySetChanges(t *testing.T, doc *document.Document, changes ...*change.Change) {
	t.Helper()
	require.NoError(t, doc.ApplyChangePack(change.NewPack(
		doc.Key(), change.InitialCheckpoint, changes, time.InitialVersionVector, nil,
	)))
}

// snapshotReader returns a replica loaded from the snapshot of the given one.
func snapshotReader(t *testing.T, src *document.Document) *document.Document {
	t.Helper()
	bytes, err := converter.SnapshotToBytes(src.RootObject(), nil)
	require.NoError(t, err)
	doc := newSetReader(t)
	require.NoError(t, doc.ApplyChangePack(change.NewPack(
		doc.Key(), change.NewCheckpoint(1, 0), nil, src.VersionVector(), bytes,
	)))
	return doc
}

// TestArraySetFixtures replays both recordings every way a replica reads them.
// The server build has its own copy in server/packs.
func TestArraySetFixtures(t *testing.T) {
	for _, path := range []string{setFixturesOld, setFixturesLowered} {
		for _, f := range readSetFixtures(t, path) {
			t.Run(path+" "+f.name, func(t *testing.T) {
				whole := newSetReader(t)
				applySetChanges(t, whole, f.changes(t)...)
				require.Equal(t, f.want, whole.Marshal(), "one pack")

				single := newSetReader(t)
				for _, c := range f.changes(t) {
					applySetChanges(t, single, c)
				}
				require.Equal(t, f.want, single.Marshal(), "one change at a time")

				for cut := range len(f.pb.Changes) + 1 {
					head := newSetReader(t)
					applySetChanges(t, head, f.changes(t)[:cut]...)
					tail := snapshotReader(t, head)
					applySetChanges(t, tail, f.changes(t)[cut:]...)
					require.Equal(t, f.want, tail.Marshal(), "snapshot after change %d", cut)
				}

				// No source, and no vector, makes a received set resolve to
				// another slot.
				for _, source := range []operations.OpSource{
					operations.OpSourceLocal, operations.OpSourceRemote,
					operations.OpSourceUndoRedo, operations.OpSourceReplay,
				} {
					root := crdt.NewRoot(crdt.NewObject(crdt.NewElementRHT(), time.InitialTicket))
					for _, c := range f.changes(t) {
						executeOps(t, root, c.Operations(), source, c.ID().VersionVector())
					}
					require.Equal(t, f.want, root.Object().Marshal(), "source %d", source)
				}
			})
		}
	}
}

func executeOps(
	t *testing.T,
	root *crdt.Root,
	ops []operations.Operation,
	source operations.OpSource,
	vector time.VersionVector,
) {
	t.Helper()
	for _, op := range ops {
		_, err := op.Execute(root, source, vector)
		require.NoError(t, err)
	}
}

// TestArraySetFixturesDiffer pins what the two recordings are: the same edits,
// with the set on the moved element encoded differently and nowhere else. The
// undo and redo target a value that never moved, so they stay ArraySets.
func TestArraySetFixturesDiffer(t *testing.T) {
	old := readSetFixtures(t, setFixturesOld)
	lowered := readSetFixtures(t, setFixturesLowered)
	for i := range old {
		require.Equal(t, old[i].name, lowered[i].name)
		require.Equal(t, i+1, old[i].countArraySets())
		require.Equal(t, i, lowered[i].countArraySets())
	}
}

// TestArraySetProducesLoweredFixtures: this SDK encodes the recorded edits as
// recorded, so the fixtures the JS SDK reads are what it receives.
func TestArraySetProducesLoweredFixtures(t *testing.T) {
	a := newAdvClients(t, 1)[0]
	require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewArray("arr").AddString("a", "b", "c")
		return nil
	}))
	prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 0) })
	prUpdate(t, a, func(arr *json.Array) { arr.SetInteger(2, 7) })

	for i, f := range readSetFixtures(t, setFixturesLowered) {
		switch i {
		case 1:
			require.NoError(t, a.doc.Undo())
		case 2:
			require.NoError(t, a.doc.Redo())
		}
		require.Equal(t, f.want, a.doc.Marshal(), f.name)
		got, err := converter.ToChanges(a.doc.CreateChangePack().Changes)
		require.NoError(t, err)
		require.Len(t, got, len(f.pb.Changes))
		for j := range got {
			require.True(t, proto.Equal(f.pb.Changes[j], got[j]),
				fmt.Sprintf("%s change %d:\nwant %v\ngot  %v", f.name, j, f.pb.Changes[j], got[j]))
		}
	}
}

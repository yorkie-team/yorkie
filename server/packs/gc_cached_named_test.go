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

package packs_test

import (
	"context"
	"fmt"
	"math/rand"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/server/clients"
	"github.com/yorkie-team/yorkie/server/packs"
	"github.com/yorkie-team/yorkie/server/profiling/prometheus"
)

// namedClient is a client of TestCachedDocNamesCollected. An old one sends
// every set in the form SDKs before v0.7.34 do: an ArraySet that names the
// element's first slot, which the producer may have seen dead.
type namedClient struct {
	*cacheFuzzClient
	old bool
}

// sync pushes and pulls like cacheFuzzClient.sync, after rewriting the sets of
// an old client.
func (c *namedClient) sync(t *testing.T, d *undoDoc) error {
	if !c.old {
		return c.cacheFuzzClient.sync(t, context.Background(), d.be, d.project, d.ref)
	}

	ctx := context.Background()
	info := c.info
	if c.attached {
		var err error
		info, err = clients.FindActiveClientInfo(ctx, d.be, c.info.RefKey())
		require.NoError(t, err)
	}
	c.attached = true
	pack := c.doc.CreateChangePack()
	changes := make([]*change.Change, 0, len(pack.Changes))
	for _, ch := range pack.Changes {
		changes = append(changes, change.New(ch.ID(), ch.Message(), unlowerSets(ch.Operations()), ch.PresenceChange()))
	}
	pack.Changes = changes
	res, err := packs.PushPull(ctx, d.be, d.project, info, d.ref, pack,
		packs.PushPullOptions{Mode: types.SyncModePushPull, Status: document.StatusAttached})
	require.NoError(t, err)
	pb, err := res.ToPBChangePack()
	require.NoError(t, err)
	reply, err := converter.FromChangePack(pb)
	require.NoError(t, err)
	return c.doc.ApplyChangePack(reply)
}

// unlowerSets turns every set ArraySet.Lower sent as an Add and a Remove at one
// ticket back into the ArraySet an old SDK sends.
func unlowerSets(ops []operations.Operation) []operations.Operation {
	var result []operations.Operation
	for i := 0; i < len(ops); i++ {
		add, ok := ops[i].(*operations.Add)
		if ok && i+1 < len(ops) {
			if remove, ok := ops[i+1].(*operations.Remove); ok &&
				remove.ExecutedAt().Key() == add.ExecutedAt().Key() &&
				add.Value().CreatedAt().Key() == add.ExecutedAt().Key() {
				result = append(result, operations.NewArraySet(
					add.ParentCreatedAt(), remove.CreatedAt(), add.Value(), add.ExecutedAt()))
				i++
				continue
			}
		}
		result = append(result, ops[i])
	}
	return result
}

// raceEnabled tells whether the tests run with the race detector.
var raceEnabled = false

var paragraphPattern = regexp.MustCompile(`<p[^>]*>([^<]*)</p>`)

// editNamed makes one random edit on the tree or the array, or an undo or a
// redo.
func editNamed(c *namedClient, rnd *rand.Rand, kind, tag string) error {
	switch k := rnd.Intn(100); {
	case k < 25 && c.doc.CanUndo():
		return c.doc.Undo()
	case k < 38 && c.doc.CanRedo():
		return c.doc.Redo()
	}
	return c.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		if kind == "array" {
			list := r.GetArray("a")
			n := list.Len()
			switch k := rnd.Intn(6); {
			case n == 0 || k == 0:
				list.AddString(tag)
			case k == 1:
				list.InsertStringAfter(rnd.Intn(n), tag)
			case k == 2:
				list.Delete(rnd.Intn(n))
			case k == 3 || k == 4:
				if from, to := rnd.Intn(n), rnd.Intn(n); from != to {
					list.MoveAfterByIndex(from, to)
				}
			default:
				list.SetString(rnd.Intn(n), tag)
			}
			return nil
		}

		tree := r.GetTree("x")
		paragraphs := paragraphPattern.FindAllStringSubmatch(tree.ToXML(), -1)
		n := len(paragraphs)
		k := rnd.Intn(12)
		if n == 0 || k == 0 {
			at := rnd.Intn(n + 1)
			tree.EditByPath([]int{at}, []int{at}, &json.TreeNode{
				Type: "p", Children: []json.TreeNode{{Type: "text", Value: "N"}},
			}, 0)
			return nil
		}
		i := rnd.Intn(n)
		size := len(paragraphs[i][1])
		switch {
		case k <= 2:
			tree.EditByPath([]int{i}, []int{i + 1}, nil, 0)
		case k <= 7 || size == 0:
			at := rnd.Intn(size + 1)
			tree.EditByPath([]int{i, at}, []int{i, at}, &json.TreeNode{
				Type: "text", Value: string(rune('A' + rnd.Intn(26))),
			}, 0)
		case k == 8:
			from := rnd.Intn(size)
			tree.EditByPath([]int{i, from}, []int{i, from + 1}, nil, 0)
		case k == 9:
			tree.StyleByPath([]int{i}, []int{i + 1}, map[string]string{"b": tag})
		case k == 10:
			at := rnd.Intn(size + 1)
			tree.EditByPath([]int{i, at}, []int{i, at}, nil, 1)
		default:
			if i+1 < n {
				tree.EditByPath([]int{i, size}, []int{i + 1, 0}, nil, 0)
			}
		}
		return nil
	})
}

// TestCachedDocNamesCollected lets clients edit a document while the server
// builds it through its collected cached document, and compares each build with
// a replay that collected nothing. A stored change that names what the cache
// collected must not land elsewhere on it without the cache being rebuilt: an
// undo that recreates collected tree nodes, or a set from an SDK before v0.7.34
// that names the first slot of an element that has moved since.
func TestCachedDocNamesCollected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  string
		seeds int
		old   int
	}{
		{"tree with undo", "tree", 250, 0},
		{"array, two of three clients before v0.7.34", "array", 400, 2},
		{"array, new clients only", "array", 400, 0},
	} {
		t.Run(tc.name+" test", func(t *testing.T) {
			ctx := context.Background()
			seeds := tc.seeds
			if raceEnabled {
				// Under the race detector the full run takes about ten
				// minutes, the package's time limit in CI.
				seeds /= 10
			}
			builds, wrong, wrongAttach, rebuilt, stopped := 0, 0, 0, 0, 0
			for seed := range seeds {
				rnd := rand.New(rand.NewSource(int64(seed))) //nolint:gosec // a reproducible test
				d := newUndoDoc(t, nil)
				var cs []*namedClient
				for i := range 3 {
					cs = append(cs, &namedClient{cacheFuzzClient: d.attach(fmt.Sprintf("c%d", i)), old: i < tc.old})
				}
				require.NoError(t, cs[0].doc.Update(func(r *json.Object, _ *presence.Presence) error {
					if tc.kind == "array" {
						r.SetNewArray("a").AddString("0", "1", "2", "3")
						return nil
					}
					p := func(s string) json.TreeNode {
						return json.TreeNode{Type: "p", Children: []json.TreeNode{{Type: "text", Value: s}}}
					}
					r.SetNewTree("x", json.TreeNode{Type: "r", Children: []json.TreeNode{p("ab"), p("cd"), p("ef")}})
					return nil
				}))
				require.NoError(t, cs[0].doc.ClearHistory())
				for range 2 {
					for _, c := range cs {
						require.NoError(t, c.sync(t, d))
					}
				}

				func() {
					for step := range 60 {
						c := cs[rnd.Intn(len(cs))]
						switch k := rnd.Intn(10); {
						case k < 5:
							if err := editNamed(c, rnd, tc.kind, fmt.Sprintf("s%d", step)); err != nil {
								stopped++
								return
							}
						case k < 8:
							// The client itself may have collected what a peer
							// names. This test is about the server.
							if err := c.sync(t, d); err != nil {
								stopped++
								return
							}
						default:
							builds++
							got := d.build()
							docInfo, err := d.be.DB.FindDocInfoByRefKey(ctx, d.ref)
							require.NoError(t, err)
							want, err := packs.BuildUncollectedDoc(ctx, d.be, docInfo, docInfo.ServerSeq)
							require.NoError(t, err)
							if got.Marshal() != want.Marshal() {
								wrong++
								if late := d.attachBySnapshot("late"); late.doc.Marshal() != want.Marshal() {
									wrongAttach++
								}
								return
							}
						}
					}
				}()
				rebuilt += d.rebuilds() + rebuilds(t, d.be, prometheus.SnapshotRebuildCache)
			}

			t.Logf("%d docs, %d builds, %d wrong, %d wrong documents handed to a new client, "+
				"%d rebuilds, %d clients stopped", seeds, builds, wrong, wrongAttach, rebuilt, stopped)
			require.Zero(t, wrong)
			require.Zero(t, wrongAttach)
		})
	}
}

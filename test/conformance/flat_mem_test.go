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

package conformance

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	gotime "time"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// heapNow returns the live heap after collecting garbage.
func heapNow() int64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// TestFlatMem compares a FlatTree with a Tree holding the same document of
// about a million characters in 22,700 paragraphs: the encoded snapshot,
// the time to load it, the live heap of the loaded document, then after
// Root (the clone, if loading did not build it), with the view read (a
// FlatTree's view; a Tree has none) and after a local edit, and the median
// and 95th percentile of a keystroke (local, and the remote apply with a
// view read) and an Enter (opt-in: FLAT_PERF=1).
func TestFlatMem(t *testing.T) {
	if os.Getenv("FLAT_PERF") == "" {
		t.Skip("set FLAT_PERF")
	}
	text := "The quick brown fox jumps over the lazy dog."
	const big = 22_700
	root := json.TreeNode{Type: "root"}
	for range big {
		root.Children = append(root.Children, json.TreeNode{Type: "p",
			Children: []json.TreeNode{{Type: "text", Value: text}}})
	}
	at := (big/2)*(len(text)+2) + 1 + 10

	type kind struct {
		name  string
		set   func(r *json.Object)
		edit  func(r *json.Object, at int, content *json.TreeNode, split int)
		xml   func(d *document.Document) string
		touch func(d *document.Document)
	}
	kinds := []kind{{
		name: "Tree",
		set:  func(r *json.Object) { r.SetNewTree("t", root) },
		edit: func(r *json.Object, at int, content *json.TreeNode, split int) {
			r.GetTree("t").Edit(at, at, content, split)
		},
		xml:   func(d *document.Document) string { return d.Root().GetTree("t").ToXML() },
		touch: func(d *document.Document) {},
	}, {
		name: "FlatTree",
		set: func(r *json.Object) {
			r.SetNewFlatTreeWithOptions("t", root, json.FlatTreeOptions{Rules: plainRules()})
		},
		edit: func(r *json.Object, at int, content *json.TreeNode, split int) {
			r.GetFlatTree("t").Edit(at, at, content, split)
		},
		xml:   func(d *document.Document) string { return d.Root().GetFlatTree("t").ToXML() },
		touch: func(d *document.Document) { _ = d.Root().GetFlatTree("t").View() },
	}}

	for _, k := range kinds {
		a := document.New("mem")
		a.SetActor(time.ActorID{1})
		require.NoError(t, a.Update(func(r *json.Object, _ *presence.Presence) error {
			k.set(r)
			return nil
		}))
		bytes, err := converter.SnapshotToBytes(a.RootObject(), nil)
		require.NoError(t, err)
		take := func() []*change.Change {
			changes := a.CreateChangePack().Changes
			if len(changes) > 0 {
				seq := changes[len(changes)-1].ClientSeq()
				require.NoError(t, a.ApplyChangePack(change.NewPack("mem", change.NewCheckpoint(0, seq),
					nil, nil, nil)))
			}
			return changes
		}
		_ = take()

		base := heapNow()
		t0 := gotime.Now()
		b := document.New("mem")
		b.SetActor(time.ActorID{2})
		require.NoError(t, b.ApplyChangePack(change.NewPack("mem", change.NewCheckpoint(0, 0), nil,
			a.VersionVector(), bytes)))
		load := gotime.Since(t0)
		loaded := heapNow() - base
		_ = b.Root()
		cloned := heapNow() - base
		k.touch(b)
		viewed := heapNow() - base
		require.NoError(t, b.Update(func(r *json.Object, _ *presence.Presence) error {
			k.edit(r, 1, &json.TreeNode{Type: "text", Value: "y"}, 0)
			return nil
		}))
		k.touch(b)
		edited := heapNow() - base

		const keys, enters = 50, 20
		var local, remote, enter []gotime.Duration
		for i := range keys {
			t1 := gotime.Now()
			require.NoError(t, a.Update(func(r *json.Object, _ *presence.Presence) error {
				k.edit(r, at+i, &json.TreeNode{Type: "text", Value: "x"}, 0)
				return nil
			}))
			local = append(local, gotime.Since(t1))
			changes := take()
			t2 := gotime.Now()
			require.NoError(t, b.ApplyChangePack(change.NewPack("mem", change.NewCheckpoint(0, 0),
				changes, nil, nil)))
			k.touch(b)
			remote = append(remote, gotime.Since(t2))
		}
		for i := range enters {
			t1 := gotime.Now()
			require.NoError(t, a.Update(func(r *json.Object, _ *presence.Presence) error {
				k.edit(r, at+keys+3*i, nil, 1)
				return nil
			}))
			enter = append(enter, gotime.Since(t1))
		}
		changes := take()
		require.NoError(t, b.ApplyChangePack(change.NewPack("mem", change.NewCheckpoint(0, 0),
			changes, nil, nil)))
		require.Equal(t, strings.Replace(k.xml(a), "<p>The", "<p>yThe", 1), k.xml(b))

		fmt.Println(strings.Join([]string{"MEM", k.name,
			fmt.Sprintf("snapshot %.1fMB", float64(len(bytes))/1e6),
			fmt.Sprintf("load %.0fms", float64(load.Microseconds())/1000),
			fmt.Sprintf("heap loaded %.1fMB", float64(loaded)/1e6),
			fmt.Sprintf("+root %.1fMB", float64(cloned)/1e6),
			fmt.Sprintf("+view %.1fMB", float64(viewed)/1e6),
			fmt.Sprintf("+edit %.1fMB", float64(edited)/1e6),
			"type " + pcts(local), "remote+view " + pcts(remote), "enter " + pcts(enter)}, "\t"))
		runtime.KeepAlive(b)
	}
}

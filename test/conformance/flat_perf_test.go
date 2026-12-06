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
	"slices"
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

// TestFlatPerf measures, per operation, the median and 95th percentile of:
// a view built from scratch, a keystroke (local, the remote apply, and the
// remote apply followed by a view read), an Enter and its undo. It runs on
// a document of about a million characters without materialized markers
// (with and without removed text, and all in one paragraph), on a list of
// 400 items made real, and in a cell of a 50x4 table between paragraphs
// (opt-in: FLAT_PERF=1).
func TestFlatPerf(t *testing.T) {
	if os.Getenv("FLAT_PERF") == "" {
		t.Skip("set FLAT_PERF")
	}
	flatRules = plainRules()
	defer func() { flatRules = nil }()
	text := "The quick brown fox jumps over the lazy dog."

	para := json.TreeNode{Type: "p", Children: []json.TreeNode{{Type: "text", Value: text}}}
	plain := func(paras int) json.TreeNode {
		root := json.TreeNode{Type: "root"}
		for range paras {
			root.Children = append(root.Children, para)
		}
		return root
	}
	// <p>text</p> is len(text)+2 long; the middle paragraph's text
	mid := func(paras int) int { return (paras/2)*(len(text)+2) + 1 + 10 }

	type setup struct {
		name  string
		root  json.TreeNode
		at    int
		after func(tr *json.FlatTree)
	}
	const big = 22_700 // 22,700 x 44 = 998,800 characters
	setups := []setup{
		{name: "1M chars", root: plain(big), at: mid(big)},
		{name: "1M chars, 250k removed", root: plain(big), at: mid(big), after: func(tr *json.FlatTree) {
			// remove the paragraphs from 2,000 to 7,700: tombstones the
			// walk passes
			from, to := 2000*(len(text)+2), 7700*(len(text)+2)
			tr.Edit(from, to, nil, 0)
		}},
	}
	// the same characters in one paragraph: one block
	long := json.TreeNode{Type: "root", Children: []json.TreeNode{{Type: "p",
		Children: []json.TreeNode{{Type: "text", Value: strings.Repeat(text, big)}}}}}
	setups = append(setups, setup{name: "1M chars in one paragraph", root: long, at: 1 + len(text)*big/2})
	const items = 400
	ul := json.TreeNode{Type: "ul"}
	for range items {
		ul.Children = append(ul.Children, json.TreeNode{Type: "p",
			Children: []json.TreeNode{{Type: "text", Value: "abcdefgh"}}})
	}
	// <ul> then per item: <li>(virtual) <p> abcdefgh </p> </li> = 12
	setups = append(setups, setup{
		name: "400 items made real", root: json.TreeNode{Type: "root", Children: []json.TreeNode{ul}},
		at: 1 + 12*(items/2) + 2 + 4,
		after: func(tr *json.FlatTree) {
			for k := range items {
				tr.Style(1+12*k, 2+12*k, map[string]string{"k": "v"})
			}
		},
	})
	// a 50x4 table between 100 paragraphs before and after; a cell is
	// <td><p>abcdefgh</p></td> = 12, a row <tr> 4 cells </tr> = 50
	const rows, cols, around = 50, 4, 100
	table := json.TreeNode{Type: "table"}
	for range rows {
		tr := json.TreeNode{Type: "tr"}
		for range cols {
			tr.Children = append(tr.Children, json.TreeNode{Type: "td", Children: []json.TreeNode{{Type: "p",
				Children: []json.TreeNode{{Type: "text", Value: "abcdefgh"}}}}})
		}
		table.Children = append(table.Children, tr)
	}
	withTable := plain(around)
	withTable.Children = append(withTable.Children, table)
	withTable.Children = append(withTable.Children, plain(around).Children...)
	setups = append(setups, setup{
		name: "50x4 table cell", root: withTable,
		at: around*(len(text)+2) + 1 + (rows/2)*50 + 1 + 12 + 2 + 2,
	})

	for _, s := range setups {
		if only := os.Getenv("FLAT_PERF_ONLY"); only != "" && !strings.Contains(s.name, only) {
			continue
		}
		a := document.New("perf")
		a.SetActor(time.ActorID{1})
		require.NoError(t, a.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetNewFlatTreeWithOptions("t", s.root, json.FlatTreeOptions{Rules: flatRules})
			return nil
		}))
		if s.after != nil {
			require.NoError(t, a.Update(func(r *json.Object, _ *presence.Presence) error {
				s.after(r.GetFlatTree("t"))
				return nil
			}))
		}
		bytes, err := converter.SnapshotToBytes(a.RootObject(), nil)
		require.NoError(t, err)
		b := document.New("perf")
		b.SetActor(time.ActorID{2})
		require.NoError(t, b.ApplyChangePack(change.NewPack("perf", change.NewCheckpoint(0, 0), nil,
			a.VersionVector(), bytes)))
		// take returns a's local changes and acks them, so the next pack
		// holds only what came after (an unacked pack keeps every change)
		take := func() []*change.Change {
			changes := a.CreateChangePack().Changes
			if len(changes) > 0 {
				seq := changes[len(changes)-1].ClientSeq()
				require.NoError(t, a.ApplyChangePack(change.NewPack("perf", change.NewCheckpoint(0, seq),
					nil, nil, nil)))
			}
			return changes
		}
		_ = take()
		_ = b.Root().GetFlatTree("t").View()

		tree := func() *json.FlatTree {
			return a.Root().GetFlatTree("t")
		}
		const builds, keys, enters = 10, 50, 20
		var build, local, remote, remoteView, enter, undo []gotime.Duration
		for range builds {
			tr := tree()
			t0 := gotime.Now()
			_ = tr.FlatView(tr.RootType())
			build = append(build, gotime.Since(t0))
		}
		for k := range keys {
			t0 := gotime.Now()
			require.NoError(t, a.Update(func(r *json.Object, _ *presence.Presence) error {
				r.GetFlatTree("t").Edit(s.at+k, s.at+k, &json.TreeNode{Type: "text", Value: "x"}, 0)
				return nil
			}))
			local = append(local, gotime.Since(t0))
			changes := take()
			require.Len(t, changes, 1)
			t1 := gotime.Now()
			require.NoError(t, b.ApplyChangePack(change.NewPack("perf", change.NewCheckpoint(0, 0),
				changes, nil, nil)))
			remote = append(remote, gotime.Since(t1))
			_ = b.Root().GetFlatTree("t").View()
			remoteView = append(remoteView, gotime.Since(t1))
		}
		// b took every keystroke
		require.Equal(t, tree().ToXML(), b.Root().GetFlatTree("t").ToXML())
		for k := range enters {
			t0 := gotime.Now()
			require.NoError(t, a.Update(func(r *json.Object, _ *presence.Presence) error {
				r.GetFlatTree("t").Edit(s.at+keys+3*k, s.at+keys+3*k, nil, 1)
				return nil
			}))
			enter = append(enter, gotime.Since(t0))
		}
		for range enters {
			t0 := gotime.Now()
			require.NoError(t, a.Undo())
			_ = tree().View()
			undo = append(undo, gotime.Since(t0))
		}
		fmt.Println(strings.Join([]string{"PERF", s.name, "build " + pcts(build), "type " + pcts(local),
			"apply " + pcts(remote), "apply+view " + pcts(remoteView), "enter " + pcts(enter),
			"undo " + pcts(undo)}, "\t"))
	}
}

// pcts is the median and the 95th percentile of the samples in
// milliseconds, as "p50/p95".
func pcts(ds []gotime.Duration) string {
	s := slices.Clone(ds)
	slices.Sort(s)
	at := func(p float64) float64 {
		return float64(s[int(p*float64(len(s)-1)+0.5)].Microseconds()) / 1000
	}
	return fmt.Sprintf("%.2f/%.2f", at(0.5), at(0.95))
}

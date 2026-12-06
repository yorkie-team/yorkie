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
	"strings"
	"testing"
	gotime "time"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// TestFlatPerf measures the view build, a keystroke, an Enter and the
// remote apply of a keystroke on a document of about a million characters
// without materialized markers (with and without removed text), and on a
// list of 400 items made real (opt-in: FLAT_PERF=1).
func TestFlatPerf(t *testing.T) {
	if os.Getenv("FLAT_PERF") == "" {
		t.Skip("set FLAT_PERF")
	}
	crdt.FlatTestSchema = plainSchema()
	defer func() { crdt.FlatTestSchema = nil }()
	text := "The quick brown fox jumps over the lazy dog."

	plain := func(paras int) json.TreeNode {
		root := json.TreeNode{Type: "root"}
		for range paras {
			root.Children = append(root.Children, json.TreeNode{Type: "p",
				Children: []json.TreeNode{{Type: "text", Value: text}}})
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

	for _, s := range setups {
		if only := os.Getenv("FLAT_PERF_ONLY"); only != "" && !strings.Contains(s.name, only) {
			continue
		}
		a := document.New("perf")
		a.SetActor(time.ActorID{1})
		require.NoError(t, a.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetNewFlatTree("t", s.root)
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
		_ = a.CreateChangePack()

		tree := func() *json.FlatTree {
			return a.Root().GetFlatTree("t")
		}
		const views, keys, enters = 10, 30, 10
		t0 := gotime.Now()
		for range views {
			_ = tree().View()
		}
		view := gotime.Since(t0) / views

		var local, remote, enter gotime.Duration
		for k := range keys {
			t0 := gotime.Now()
			require.NoError(t, a.Update(func(r *json.Object, _ *presence.Presence) error {
				r.GetFlatTree("t").Edit(s.at+k, s.at+k, &json.TreeNode{Type: "text", Value: "x"}, 0)
				return nil
			}))
			local += gotime.Since(t0)
			pack := a.CreateChangePack()
			t1 := gotime.Now()
			require.NoError(t, b.ApplyChangePack(change.NewPack("perf", change.NewCheckpoint(0, 0),
				pack.Changes, nil, nil)))
			remote += gotime.Since(t1)
		}
		for k := range enters {
			t0 := gotime.Now()
			require.NoError(t, a.Update(func(r *json.Object, _ *presence.Presence) error {
				r.GetFlatTree("t").Edit(s.at+keys+3*k, s.at+keys+3*k, nil, 1)
				return nil
			}))
			enter += gotime.Since(t0)
		}
		ms := func(d gotime.Duration, n int) string {
			return fmt.Sprintf("%.2f", float64(d.Microseconds())/1000/float64(n))
		}
		fmt.Println(strings.Join([]string{"PERF", s.name, "view " + ms(view, 1), "type " + ms(local, keys),
			"apply " + ms(remote, keys), "enter " + ms(enter, enters)}, "\t"))
	}
}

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
	gojson "encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
)

// TestSpaceEvents measures the change events of FlatTree over script sets:
// for every remote pack and undo or redo it compares the views, applies the
// fine-grained changes to "before" on a Tree (what a binding would do) and
// keeps them when that gives "after"; otherwise it applies the block
// fallback, which must always give "after".
//
//	SPACE_IN=<dir>[,<dir>...]  SPACE_OUT=<file.json>
func TestSpaceEvents(t *testing.T) {
	in, out := os.Getenv("SPACE_IN"), os.Getenv("SPACE_OUT")
	if in == "" || out == "" {
		t.Skip("set SPACE_IN and SPACE_OUT")
	}
	flatEngine, flatRules = true, spaceRules()
	defer func() { flatEngine, flatRules = false, nil }()
	stats := map[string]int{}
	examples := map[string][]string{}
	note := func(k, ex string) {
		stats[k]++
		if len(examples[k]) < 5 {
			examples[k] = append(examples[k], ex)
		}
	}
	var cur string
	flatEventHook = func(kind string, before, after *json.TreeNode) {
		fine, block := json.FlatTreeChanges(flatSchemaOf(flatRules), before, after)
		if block == nil {
			stats["none"]++
			return
		}
		stats["windows"]++
		want, err := v1Apply(after, nil)
		if err != nil {
			note("after-unbuildable", cur+": "+err.Error())
			return
		}
		if fine != nil {
			if got, err := v1Apply(before, fine); err == nil && got == want {
				var ks []string
				for _, c := range fine {
					ks = append(ks, c.Kind)
				}
				note("fine:"+strings.Join(ks, "+"), cur+" "+fmt.Sprint(fine))
				if len(fine) == 1 {
					checkLevels(note, cur, before, after, fine[0])
				}
				return
			}
			note("fine-rejected:"+fine[0].Kind, cur+" "+fmt.Sprint(fine))
		}
		if got, err := v1Apply(before, block); err == nil && got == want {
			note("block", cur)
			return
		}
		note("BLOCK-FAILED", cur)
	}
	defer func() { flatEventHook = nil }()
	var files []string
	for _, dir := range strings.Split(in, ",") {
		m, _ := filepath.Glob(filepath.Join(dir, "*.json"))
		files = append(files, m...)
	}
	sort.Strings(files)
	for _, f := range files {
		s, err := LoadScript(f)
		if err != nil {
			continue
		}
		cur = s.ID
		_, _ = replay(s, false)
	}
	b, _ := gojson.MarshalIndent(map[string]any{"stats": stats, "examples": examples}, "", " ")
	if err := os.WriteFile(out, b, 0o600); err != nil { // #nosec G703 -- test output path from SPACE_OUT
		t.Fatal(err)
	}
	t.Logf("%d scripts: %v", len(files), stats)
}

// elements counts the element nodes of n's subtree (n included).
func elements(n *json.TreeNode) int {
	if n.Type == crdt.FlatTextType {
		return 0
	}
	c := 1
	for i := range n.Children {
		c += elements(&n.Children[i])
	}
	return c
}

// checkLevels compares a lone change's split or merge level with what the
// views show: a split adds splitLevel elements, a boundary merge removes
// mergeLevel elements, and a range merge merges the right path's ancestors
// below the deepest common one (paths read on the tree engine).
func checkLevels(note func(string, string), cur string, before, after *json.TreeNode, c json.FlatTreeChange) {
	switch c.Kind {
	case "split":
		if d := elements(after) - elements(before); d != c.SplitLevel {
			note("LEVEL-MISMATCH:split", fmt.Sprintf("%s %v elements +%d", cur, c, d))
			return
		}
		note("level-ok:split", "")
	case "merge":
		if d := elements(before) - elements(after); d != c.MergeLevel {
			note("LEVEL-MISMATCH:merge", fmt.Sprintf("%s %v elements -%d", cur, c, d))
			return
		}
		note("level-ok:merge", "")
	case "rangeMerge", "rangeEdit":
		fp, tp, err := v1Paths(before, c.From, c.To)
		if err != nil {
			note("level-unchecked:"+c.Kind, cur+" "+err.Error())
			return
		}
		common := 0
		for common < len(fp)-1 && common < len(tp)-1 && fp[common] == tp[common] {
			common++
		}
		if want := len(tp) - 1 - common; want != c.MergeLevel {
			note("LEVEL-MISMATCH:"+c.Kind, fmt.Sprintf("%s %v paths %v→%v want %d", cur, c, fp, tp, want))
			return
		}
		note("level-ok:"+c.Kind, "")
	}
}

// v1Paths builds root on the tree engine and returns the paths of from and to.
func v1Paths(root *json.TreeNode, from, to int) (fp, tp []int, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	doc := document.New("paths")
	if err := doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewTree("t", *root)
		return nil
	}); err != nil {
		return nil, nil, err
	}
	tr := doc.Root().GetTree("t")
	if fp, err = v1IndexToPath(tr, from); err != nil {
		return nil, nil, err
	}
	tp, err = v1IndexToPath(tr, to)
	return fp, tp, err
}

// v1IndexToPath converts an index to a path on a Tree.
func v1IndexToPath(tr *json.Tree, index int) ([]int, error) {
	pos, err := tr.IndexTree.FindTreePos(index, true)
	if err != nil {
		return nil, err
	}
	return tr.IndexTree.TreePosToPath(pos)
}

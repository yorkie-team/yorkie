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
	"math/rand"
	"os"
	"strconv"
	"testing"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
)

// TestSpaceFuzz runs random multi-round concurrent edits on the flat engine
// (opt-in: SPACE_FUZZ=<seeds>): each round both replicas make one or two
// random edits on what they see, then they exchange. It checks that the
// replicas converge, that a snapshot rebuild shows the same, and counts the
// virtual nodes made real (and those that needed a level between levels).
func TestSpaceFuzz(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("SPACE_FUZZ"))
	if n == 0 {
		t.Skip("set SPACE_FUZZ")
	}
	flatEngine, crdt.FlatTestSchema = true, spaceSchema()
	defer func() { flatEngine, crdt.FlatTestSchema = false, nil }()
	p := func(v string) json.TreeNode {
		return json.TreeNode{Type: "p", Children: []json.TreeNode{{Type: "text", Value: v}}}
	}
	el := func(typ string, kids ...json.TreeNode) json.TreeNode { return json.TreeNode{Type: typ, Children: kids} }
	inits := []json.TreeNode{
		el("root", p("ab"), p("cd"), p("ef")),
		el("root", el("ul", el("li", p("ab")), el("li", p("cd"))), p("ef")),
		el("root", el("table", el("tr", el("td", p("a")), el("td", p("b"))), el("tr", el("td", p("c")), el("td", p("d"))))),
		el("root", p("ab"), el("ul", el("li", p("cd"), el("ul", el("li", p("ef"))))), p("gh")),
	}
	diverged, errs, ops, failed := 0, 0, 0, 0
	var examples []string
	made, clashes, moves := 0, 0, 0
	json.FlatMaterializeHook = func(clash, moved bool) {
		made++
		if clash {
			clashes++
		}
		if moved {
			moves++
		}
	}
	defer func() { json.FlatMaterializeHook = nil }()
	valid := os.Getenv("SPACE_FUZZ_VALID") != ""
	for seed := 1; seed <= n; seed++ {
		r := rand.New(rand.NewSource(int64(seed))) // #nosec G404 -- seeded for reproducible runs
		init := inits[seed%len(inits)]
		rn := &run{exchangeMode: true, snapshotOK: true}
		rn.setup(2, Init{Node: &init})
		var log []string
		for round := 0; round < 3; round++ {
			for ri := range rn.docs {
				for k := 0; k < 1+r.Intn(2); k++ {
					ops++
					desc, err := fuzzOp(rn.docs[ri], r, valid)
					if err != nil {
						failed++
						desc += " (refused)"
					}
					log = append(log, fmt.Sprintf("r%d %s", ri, desc))
				}
			}
			func() {
				defer func() {
					if p := recover(); p != nil {
						errs++
						log = append(log, fmt.Sprint("exchange error: ", p))
					}
				}()
				rn.exchange(nil)
			}()
			log = append(log, "exchange → "+treeXML(rn.docs[0]))
		}
		a, b := rn.docs[0], rn.docs[1]
		xa, xb := treeXML(a), treeXML(b)
		bs, err := converter.SnapshotToBytes(a.RootObject(), nil)
		must(err)
		obj, _, err := converter.BytesToSnapshot(bs)
		must(err)
		ft := obj.Get("t").(*crdt.FlatTree)
		xs := ft.View().ToXML()
		if xa != xb || xa != xs {
			diverged++
			if len(examples) < 4 {
				examples = append(examples, fmt.Sprintf("seed %d\n  a %s\n  b %s\n  snap %s\n  %v", seed, xa, xb, xs, log))
			}
		}
	}
	fmt.Printf("valid-only %v: seeds %d, ops %d (refused/skipped %d), diverged %d, apply errors %d, "+
		"made real %d (level clashes %d, view moved %d)\n",
		valid, n, ops, failed, diverged, errs, made, clashes, moves)
	for _, e := range examples {
		fmt.Println(e)
	}
}

// fuzzOp makes one random edit on d's tree.
func fuzzOp(d *document.Document, r *rand.Rand, valid bool) (desc string, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%v", p)
		}
	}()
	// with valid, an edit the schema would refuse locally is not made: text
	// and splits go in paragraphs, a paragraph where one is accepted
	parentType := func(t *json.FlatTree, i int) string {
		g, err := t.View().GapAt(i)
		if err != nil {
			return ""
		}
		if g.Text != nil {
			return g.Text.Parent.Type
		}
		return g.Parent.Type
	}
	err = d.Update(func(root *json.Object, _ *presence.Presence) error {
		t := root.GetFlatTree("t")
		n := t.Len()
		i := r.Intn(n + 1)
		k := r.Intn(10)
		if valid {
			pt := parentType(t, i)
			if (k < 4 || (k >= 6 && k < 8)) && pt != "p" {
				return fmt.Errorf("skip")
			}
			if k >= 9 && pt != "root" && pt != "li" && pt != "td" {
				return fmt.Errorf("skip")
			}
		}
		switch {
		case k < 4:
			desc = fmt.Sprintf("type %d", i)
			t.Edit(i, i, &json.TreeNode{Type: "text", Value: "x"}, 0)
		case k < 6:
			j := i + r.Intn(min(4, n-i)+1)
			desc = fmt.Sprintf("delete %d-%d", i, j)
			t.Edit(i, j, nil, 0)
		case k < 8:
			lv := 1 + r.Intn(2)
			desc = fmt.Sprintf("split %d level %d", i, lv)
			t.Edit(i, i, nil, lv)
		case k < 9:
			desc = fmt.Sprintf("style %d-%d", i, min(n, i+2))
			t.Style(i, min(n, i+2), map[string]string{"k": strconv.Itoa(r.Intn(3))})
		default:
			desc = fmt.Sprintf("insert p %d", i)
			t.Edit(i, i, &json.TreeNode{Type: "p", Children: []json.TreeNode{{Type: "text", Value: "y"}}}, 0)
		}
		return nil
	})
	return desc, err
}

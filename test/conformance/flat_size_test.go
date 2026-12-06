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
	"path/filepath"
	"strings"
	"testing"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
)

// TestSpaceSize compares snapshot sizes of Tree and FlatTree: the final
// documents of a script set (SPACE_IN), and generated documents.
func TestSpaceSize(t *testing.T) {
	in := os.Getenv("SPACE_IN")
	if in == "" {
		t.Skip("set SPACE_IN")
	}
	defer func() { flatEngine, crdt.FlatTestSchema = false, nil }()
	size := func(flat bool, f func() *document.Document) int {
		flatEngine, crdt.FlatTestSchema = flat, nil
		if flat {
			crdt.FlatTestSchema = spaceSchema()
		}
		doc := f()
		if doc == nil {
			return 0
		}
		b, err := converter.SnapshotToBytes(doc.RootObject(), nil)
		if err != nil {
			return 0
		}
		return len(b)
	}
	var files []string
	for _, dir := range strings.Split(in, ",") {
		m, _ := filepath.Glob(filepath.Join(dir, "*.json"))
		files = append(files, m...)
	}
	tree, flat, n := 0, 0, 0
	for _, f := range files {
		s, err := LoadScript(f)
		if err != nil {
			continue
		}
		run := func() *document.Document {
			rn, err := replay(s, false)
			if err != nil || rn == nil || len(rn.docs) == 0 {
				return nil
			}
			return rn.docs[0]
		}
		a, b := size(false, run), size(true, run)
		if a > 0 && b > 0 {
			tree, flat, n = tree+a, flat+b, n+1
		}
	}
	fmt.Printf("scripts %d: tree %d bytes, flat %d bytes (%.2fx)\n", n, tree, flat, float64(flat)/float64(tree))
	// generated documents: paragraphs, a list and a table, built and edited
	for _, paras := range []int{100, 1000} {
		build := func() *document.Document {
			doc := document.New("size")
			root := json.TreeNode{Type: "root"}
			for i := 0; i < paras; i++ {
				root.Children = append(root.Children, json.TreeNode{Type: "p", Children: []json.TreeNode{
					{Type: "text", Value: "The quick brown fox jumps over the lazy dog."},
				}})
			}
			li := func(v string) json.TreeNode {
				return json.TreeNode{Type: "li", Children: []json.TreeNode{
					{Type: "p", Children: []json.TreeNode{{Type: "text", Value: v}}},
				}}
			}
			root.Children = append(root.Children, json.TreeNode{
				Type: "ul", Children: []json.TreeNode{li("one"), li("two"), li("three")},
			})
			td := func(v string) json.TreeNode {
				return json.TreeNode{Type: "td", Children: []json.TreeNode{
					{Type: "p", Children: []json.TreeNode{{Type: "text", Value: v}}},
				}}
			}
			tr := json.TreeNode{Type: "tr", Children: []json.TreeNode{td("a"), td("b"), td("c")}}
			root.Children = append(root.Children, json.TreeNode{Type: "table", Children: []json.TreeNode{tr, tr, tr}})
			must(doc.Update(func(r *json.Object, _ *presence.Presence) error {
				if flatEngine {
					r.SetNewFlatTree("t", root)
				} else {
					r.SetNewTree("t", root)
				}
				return nil
			}))
			// type into every tenth paragraph, one character at a time
			for i := 0; i < paras; i += 10 {
				for k := 0; k < 5; k++ {
					must(doc.Update(func(r *json.Object, _ *presence.Presence) error {
						at := i*46 + (i/10)*5 + 11
						editorOf(r).Edit(at, at, &json.TreeNode{Type: "text", Value: "x"}, 0)
						return nil
					}))
				}
			}
			return doc
		}
		fmt.Printf("generated %d paragraphs: tree %d bytes, flat %d bytes\n", paras, size(false, build), size(true, build))
	}
}

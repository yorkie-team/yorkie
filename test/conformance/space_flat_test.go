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
	"sort"
	"strings"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
)

// spaceEngineFlat is SPACE_ENGINE for FlatTree runs.
const spaceEngineFlat = "flat"

// flatMaterializations, flatLevelClashes and flatMoved count, on the flat
// engine, the edits that made virtual nodes real, the ones among them where
// a real node inside the virtual ones has a level their markers close, and
// the ones that changed the view.
var flatMaterializations, flatLevelClashes, flatMoved int

// spaceRules is the view schema the flat runs are corrected with when no
// context schema applies (SPACE_SCHEMA=zero and zero-marked pick the Zero
// editor's). The roots take text too, as Tree does, so root-level text
// cells stay comparable.
func spaceRules() []json.FlatTreeRule {
	switch os.Getenv("SPACE_SCHEMA") {
	case "zero":
		return zeroRules(false)
	case "zero-marked":
		return zeroRules(true)
	}
	// Only the rules the contexts need: lists and tables are chains, an
	// image (and the empty i and b of some sets) is a leaf, table parts are
	// scoped. Every other type has no rule and takes anything, as Tree
	// does, so the first view of every script is the Tree's.
	return []json.FlatTreeRule{
		{NodeType: "ul", Content: "li+"},
		{NodeType: "li", Content: "(p | ul)+"},
		{NodeType: "table", Content: "tr+", TableRole: crdt.FlatTableRoleTable},
		{NodeType: "tr", Content: "td+", TableRole: crdt.FlatTableRoleRow},
		{NodeType: "td", Content: "p+", TableRole: crdt.FlatTableRoleCell},
		{NodeType: "img"},
		{NodeType: "i"},
		{NodeType: "b"},
	}
}

// zeroRules is the Zero editor's shape (content > paragraph > inline-text >
// text, an atomic inline-image, tables of rows of cells of paragraphs).
// inline-text takes text only, so its characters carry no text marker. With
// marked, inline-text also names a type no document has: it takes the same,
// but is not text-only, so text markers are written (the control for the
// implicit text node rule). never comes after text only, so it is no
// default.
func zeroRules(marked bool) []json.FlatTreeRule {
	inlineText := "text*"
	if marked {
		inlineText = "(text never?)*"
	}
	return []json.FlatTreeRule{
		{NodeType: "content", Content: "(paragraph | table)*"},
		{NodeType: "paragraph", Content: "(inline-text | inline-image)*"},
		{NodeType: "inline-text", Content: inlineText},
		{NodeType: "inline-image"},
		{NodeType: "table", Content: "table-row+", TableRole: crdt.FlatTableRoleTable},
		{NodeType: "table-row", Content: "table-cell+", TableRole: crdt.FlatTableRoleRow},
		{NodeType: "table-cell", Content: "paragraph+", TableRole: crdt.FlatTableRoleCell},
	}
}

// plainRules is the view schema of the contexts C1~C4: the same rules as
// spaceDocSchemas["plain"] (the root takes blocks only, so text typed
// between blocks gets a virtual paragraph).
func plainRules() []json.FlatTreeRule {
	return []json.FlatTreeRule{
		{NodeType: "root", Content: "block*"},
		{NodeType: "p", Content: "(text | span | img)*", Group: "block"},
		{NodeType: "h1", Content: "(text | span | img)*", Group: "block"},
		{NodeType: "ul", Content: "li+", Group: "block"},
		{NodeType: "table", Content: "tr+", Group: "block", TableRole: crdt.FlatTableRoleTable},
		{NodeType: "span", Content: "text*"},
		{NodeType: "li", Content: "(p | ul)+"},
		{NodeType: "tr", Content: "td+", TableRole: crdt.FlatTableRoleRow},
		{NodeType: "td", Content: "p+", TableRole: crdt.FlatTableRoleCell},
		{NodeType: "img"},
		{NodeType: "text"},
	}
}

// flatRulesFor is the view schema a flat run of a script uses: the
// context's own for sets a and fz (SPACE_A_SCHEMA=loose keeps the
// permissive one), the permissive space schema otherwise.
func flatRulesFor(id string) []json.FlatTreeRule {
	if (strings.HasPrefix(id, "a/") || strings.HasPrefix(id, "fz/")) && os.Getenv("SPACE_A_SCHEMA") != "loose" {
		switch strings.Split(id, "/")[1] {
		case "C5":
			return zeroRules(false)
		default:
			return plainRules()
		}
	}
	return spaceRules()
}

// flatSchemaOf is the view schema of the rules, for the event judges that
// compare views without their tree.
func flatSchemaOf(rules []json.FlatTreeRule) *crdt.FlatSchema {
	s, err := crdt.NewFlatSchema(rules)
	must(err)
	return s
}

// usesCellOps tells whether steps merge cells, which no engine runs yet.
func usesCellOps(steps []Step) bool {
	for _, st := range steps {
		if st.Op == opMergeCells || st.Op == opSetCellSpan || usesCellOps(st.Ops) {
			return true
		}
	}
	return false
}

// eventsJudge is L5: while the script runs, every remote pack and undo or
// redo is turned into change events, and applying them to the view before
// must give the view after (the fine changes, or the block fallback). It
// returns whether every event held and the kinds seen.
func eventsJudge(s *Script) (ok bool, detail string) {
	stats := map[string]int{}
	flatEventHook = func(kind string, before, after *json.TreeNode) {
		fine, block := json.FlatTreeChanges(flatSchemaOf(flatRules), before, after)
		if block == nil {
			return
		}
		want, err := v1Apply(after, nil)
		if err != nil {
			stats["after-unbuildable"]++
			return
		}
		if fine != nil {
			if got, err := v1Apply(before, fine); err == nil && got == want {
				stats["fine"]++
				return
			}
			stats["fine-rejected"]++
		}
		if got, err := v1Apply(before, block); err == nil && got == want {
			stats["block"]++
			return
		}
		stats["BLOCK-FAILED"]++
	}
	defer func() { flatEventHook = nil }()
	_, _ = replay(s, false)
	ok = stats["BLOCK-FAILED"] == 0 && stats["after-unbuildable"] == 0
	var ks []string
	for k, n := range stats {
		ks = append(ks, fmt.Sprintf("%s=%d", k, n))
	}
	sort.Strings(ks)
	return ok, strings.Join(ks, " ")
}

// v1Apply builds root as a Tree, applies the changes as a binding would and
// returns the XML.
func v1Apply(root *json.TreeNode, changes []json.FlatTreeChange) (xml string, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	doc := document.New("events")
	if err := doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewTree("t", *root)
		return nil
	}); err != nil {
		return "", err
	}
	if len(changes) > 0 {
		if err := doc.Update(func(r *json.Object, _ *presence.Presence) error {
			tr := r.GetTree("t")
			for _, c := range changes {
				switch {
				case len(c.Attributes) > 0:
					tr.Style(c.From, c.To, c.Attributes)
				case len(c.RemovedKeys) > 0:
					tr.RemoveStyle(c.From, c.To, c.RemovedKeys)
				case len(c.Value) == 0:
					tr.Edit(c.From, c.To, nil, c.SplitLevel)
				case len(c.Value) == 1:
					tr.Edit(c.From, c.To, c.Value[0], c.SplitLevel)
				default:
					tr.EditBulk(c.From, c.To, c.Value, c.SplitLevel)
				}
			}
			return nil
		}); err != nil {
			return "", err
		}
	}
	return doc.Root().GetTree("t").ToXML(), nil
}

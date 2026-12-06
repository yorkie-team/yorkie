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

// spaceSchema is the schema the flat runs are corrected with when no
// context schema applies. The roots take text too, as Tree does, so
// root-level text cells stay comparable.
func spaceSchema() *crdt.FlatSchema {
	switch os.Getenv("SPACE_SCHEMA") {
	case "zero":
		return zeroSchema(false)
	case "zero-marked":
		return zeroSchema(true)
	}
	// Only the rules the contexts need: lists and tables are chains, an
	// image (and the empty i and b of some sets) is a leaf, table parts are
	// scoped. Every other type takes anything, as Tree does, so the first
	// view of every script is the Tree's.
	return &crdt.FlatSchema{
		Accept: map[string][]string{
			"ul": {"li"}, "li": {"p", "ul"},
			"table": {"tr"}, "tr": {"td"}, "td": {"p"},
		},
		Atomic:   map[string]bool{"img": true, "i": true, "b": true},
		Default:  map[string]string{"ul": "li", "li": "p", "table": "tr", "tr": "td", "td": "p"},
		Required: map[string]bool{"ul": true, "li": true, "table": true, "tr": true, "td": true},
		Scoped:   map[string]bool{"table": true, "tr": true, "td": true},
		Grid:     &crdt.FlatGrid{Table: "table", Row: "tr", Cell: "td"},
	}
}

// zeroSchema is the Zero editor's shape (content > paragraph > inline-text >
// text, an atomic inline-image, tables of rows of cells of paragraphs).
// inline-text takes text only, so its characters carry no text marker. With
// marked, inline-text also names a type no document has: it takes the same,
// but is not text-only, so text markers are written (the control for the
// implicit text node rule).
func zeroSchema(marked bool) *crdt.FlatSchema {
	it := []string{"text"}
	if marked {
		it = append(it, "never")
	}
	return &crdt.FlatSchema{
		Accept: map[string][]string{
			"content":     {"paragraph", "table"},
			"paragraph":   {"inline-text", "inline-image"},
			"inline-text": it,
			"table":       {"table-row"}, "table-row": {"table-cell"}, "table-cell": {"paragraph"},
		},
		Atomic: map[string]bool{"inline-image": true},
		Default: map[string]string{
			"content": "paragraph", "paragraph": "inline-text",
			"table": "table-row", "table-row": "table-cell", "table-cell": "paragraph",
		},
		Required: map[string]bool{"table": true, "table-row": true, "table-cell": true},
		Scoped:   map[string]bool{"table": true, "table-row": true, "table-cell": true},
		Grid:     &crdt.FlatGrid{Table: "table", Row: "table-row", Cell: "table-cell"},
	}
}

// plainSchema is the flat schema of the contexts C1~C4: the same rules as
// spaceDocSchemas["plain"] (the root takes blocks only, so text typed
// between blocks gets a virtual paragraph).
func plainSchema() *crdt.FlatSchema {
	return &crdt.FlatSchema{
		Accept: map[string][]string{
			"root": {"p", "h1", "ul", "table"},
			"p":    {"text", "span", "img"}, "h1": {"text", "span", "img"},
			"span": {"text"}, "ul": {"li"}, "li": {"p", "ul"},
			"table": {"tr"}, "tr": {"td"}, "td": {"p"},
		},
		Atomic: map[string]bool{"img": true},
		Default: map[string]string{
			"root": "p", "ul": "li", "li": "p", "table": "tr", "tr": "td", "td": "p", "span": "text",
		},
		Required: map[string]bool{"ul": true, "li": true, "table": true, "tr": true, "td": true},
		Scoped:   map[string]bool{"table": true, "tr": true, "td": true},
		Grid:     &crdt.FlatGrid{Table: "table", Row: "tr", Cell: "td"},
	}
}

// flatSchemaFor is the schema a flat run of a script uses: the context's
// own for sets a and fz (SPACE_A_SCHEMA=loose keeps the permissive one), the
// permissive space schema otherwise.
func flatSchemaFor(id string) *crdt.FlatSchema {
	if (strings.HasPrefix(id, "a/") || strings.HasPrefix(id, "fz/")) && os.Getenv("SPACE_A_SCHEMA") != "loose" {
		switch strings.Split(id, "/")[1] {
		case "C5":
			return zeroSchema(false)
		default:
			return plainSchema()
		}
	}
	return spaceSchema()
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
		fine, block := json.FlatTreeChanges(before, after)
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

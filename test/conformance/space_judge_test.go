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
	"regexp"
	"sort"
	"strings"
)

// The judgments added to the test space with the follow-up, undo and
// observer tails: L2 over a whole script (each replica's ops, undone or
// not), L3 against the schema the context means, and L4 (a run whose
// replicas reload from snapshots after every exchange ends the same).

// docSchema is the content rule of one test-space context: the children
// each type takes ("text" for characters), the types that hold nothing,
// the types that must hold something, and an attribute whose values must
// not repeat (the id a binding finds a block by).
type docSchema struct {
	accept   map[string][]string
	atomic   map[string]bool
	required map[string]bool
	unique   string
}

// spaceDocSchemas are the schemas of the contexts: C1~C4 a plain editor
// (blocks under the root, lists and tables as chains), C5 the Zero shape
// (paragraph > inline-text > text, blocks carrying an id); C6 and C7 are
// plain too.
var spaceDocSchemas = map[string]*docSchema{
	"plain": {
		accept: map[string][]string{
			"root": {"p", "h1", "ul", "table"},
			"p":    {"text", "span", "img"}, "h1": {"text", "span", "img"},
			"span": {"text"}, "ul": {"li"}, "li": {"p", "ul"},
			"table": {"tr"}, "tr": {"td"}, "td": {"p"},
		},
		atomic:   map[string]bool{"img": true},
		required: map[string]bool{"ul": true, "li": true, "table": true, "tr": true, "td": true},
	},
	"zero": {
		accept: map[string][]string{
			"content":     {"paragraph", "table"},
			"paragraph":   {"inline-text", "inline-image"},
			"inline-text": {"text"},
			"table":       {"table-row"}, "table-row": {"table-cell"}, "table-cell": {"paragraph"},
		},
		atomic:   map[string]bool{"inline-image": true},
		required: map[string]bool{"table": true, "table-row": true, "table-cell": true},
		unique:   "id",
	},
}

// contextSchema is the schema of a test-space script by its id
// (a/<context>/...), nil outside the contexts.
func contextSchema(id string) *docSchema {
	parts := strings.Split(id, "/")
	if len(parts) < 2 || (parts[0] != "a" && parts[0] != "fz") {
		return nil
	}
	switch parts[1] {
	case "C1", "C2", "C3", "C4", "C6", "C7":
		return spaceDocSchemas["plain"]
	case "C5":
		return spaceDocSchemas["zero"]
	}
	return nil
}

// SpaceSchemaL3 is the L3 judgment: OK when the final view breaks no rule,
// V the broken rules with their counts.
type SpaceSchemaL3 struct {
	OK bool           `json:"ok"`
	V  map[string]int `json:"v,omitempty"`
}

var (
	xmlTokRe = regexp.MustCompile(`<(/?)([a-zA-Z0-9_-]+)([^>]*?)(/?)>|[^<]+`)
	attrRe   = regexp.MustCompile(`([a-zA-Z0-9_.-]+)="([^"]*)"`)
)

// judgeSchema checks a final view XML against a schema.
func judgeSchema(sc *docSchema, xml string) SpaceSchemaL3 {
	type frame struct {
		typ      string
		children int
	}
	v := map[string]int{}
	seen := map[string]bool{}
	allows := func(parent, child string) bool {
		for _, c := range sc.accept[parent] {
			if c == child {
				return true
			}
		}
		return false
	}
	var stack []*frame
	child := func(typ string) {
		if len(stack) == 0 {
			return
		}
		top := stack[len(stack)-1]
		top.children++
		switch {
		case sc.atomic[top.typ]:
			v["atomHolds:"+top.typ]++
		case !allows(top.typ, typ):
			v["notAllowed:"+top.typ+">"+typ]++
		}
	}
	for _, m := range xmlTokRe.FindAllStringSubmatch(xml, -1) {
		switch {
		case m[2] == "":
			child("text")
		case m[1] == "/":
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if top.children == 0 && sc.required[top.typ] {
				v["empty:"+top.typ]++
			}
		default:
			child(m[2])
			if sc.unique != "" {
				for _, a := range attrRe.FindAllStringSubmatch(m[3], -1) {
					if a[1] == sc.unique {
						if seen[a[2]] {
							v["dup:"+sc.unique]++
						}
						seen[a[2]] = true
					}
				}
			}
			if m[4] == "/" {
				if sc.required[m[2]] {
					v["empty:"+m[2]]++
				}
				continue
			}
			stack = append(stack, &frame{typ: m[2]})
		}
	}
	if len(v) == 0 {
		return SpaceSchemaL3{OK: true}
	}
	return SpaceSchemaL3{OK: false, V: v}
}

// contribution is what one op of a replica adds to and removes from the
// text: the initial tokens it removed and the text it inserted.
type contribution struct {
	removed  []int
	inserted string
	active   bool
}

// preservedScript is L2 over a whole script. The ops before the first
// delivery (exchange, pull or sync) are on the initial tree, at most one per
// replica; after it a replica may only type next to a marker (near), split
// or style, undo and redo. The final text must then be the initial
// characters no active op removed plus the text every active op inserted:
// undo deactivates the replica's last active op, redo reactivates it.
func preservedScript(s *Script, finalXML string) (ok bool, detail string, applies bool) {
	if s.Init.Node == nil {
		return false, "", false
	}
	var toks []rune
	tokensOf(s.Init.Node, &toks, true)
	ops, applies := contributions(s, len(toks))
	if !applies {
		return false, "", false
	}
	removed := make([]bool, len(toks))
	want := map[rune]int{}
	for _, list := range ops {
		for _, c := range list {
			if !c.active {
				continue
			}
			for _, i := range c.removed {
				removed[i] = true
			}
			for _, ch := range c.inserted {
				want[ch]++
			}
		}
	}
	for i, c := range toks {
		if c != 0 && !removed[i] {
			want[c]++
		}
	}
	ok, detail = sameRunes(want, tagRe.ReplaceAllString(finalXML, ""))
	return ok, detail, true
}

// contributions replays a script's steps as each replica's contributions,
// undone or not; false when the script is not one L2 can judge.
func contributions(s *Script, ntoks int) (map[int][]*contribution, bool) {
	ops := map[int][]*contribution{}
	redo := map[int][]*contribution{}
	delivered := false
	first := map[int]bool{}
	for _, st := range s.Steps {
		switch st.Op {
		case opExchange, opPull, opSync:
			delivered = true
		case opSnapshot, opExpect:
		case opEdit, opStyle, opRemoveStyle:
			c := &contribution{active: true}
			switch {
			case delivered && st.Op == opEdit, !delivered && first[st.R]:
				return nil, false
			case !delivered:
				first[st.R] = true
				if st.Op == opEdit {
					if st.From < 0 || st.To > ntoks || st.From > st.To {
						return nil, false
					}
					for i := st.From; i < st.To; i++ {
						c.removed = append(c.removed, i)
					}
					c.inserted = st.Text + textOfNodes(st.nodes)
				}
			}
			ops[st.R] = append(ops[st.R], c)
		case opNear:
			if !delivered {
				return nil, false
			}
			c := &contribution{active: true}
			if st.Do == nearType {
				c.inserted = st.Text
			}
			ops[st.R] = append(ops[st.R], c)
		case opUndo:
			list := ops[st.R]
			for i := len(list) - 1; i >= 0; i-- {
				if list[i].active {
					list[i].active = false
					redo[st.R] = append(redo[st.R], list[i])
					break
				}
			}
		case opRedo:
			if n := len(redo[st.R]); n > 0 {
				redo[st.R][n-1].active = true
				redo[st.R] = redo[st.R][:n-1]
			}
		default:
			return nil, false
		}
	}
	return ops, true
}

// sameRunes compares the characters a text should have with a text, as
// counts; the detail names what was lost and what came extra.
func sameRunes(want map[rune]int, text string) (bool, string) {
	got := map[rune]int{}
	for _, c := range text {
		got[c]++
	}
	var lost, extra []string
	for c, n := range want {
		if got[c] < n {
			lost = append(lost, strings.Repeat(string(c), n-got[c]))
		}
	}
	for c, n := range got {
		if want[c] < n {
			extra = append(extra, strings.Repeat(string(c), n-want[c]))
		}
	}
	sort.Strings(lost)
	sort.Strings(extra)
	if len(lost) == 0 && len(extra) == 0 {
		return true, ""
	}
	return false, "lost=" + strings.Join(lost, "") + " extra=" + strings.Join(extra, "")
}

// hasHistory tells whether a script undoes or redoes (a snapshot does not
// carry the history, so L4 does not apply to it).
func hasHistory(s *Script) bool {
	for _, st := range s.Steps {
		if st.Op == opUndo || st.Op == opRedo {
			return true
		}
	}
	return false
}

// snapContinues is L4: the script run with every replica reloaded from its
// snapshot after every exchange and pull ends with the same views.
func snapContinues(s *Script, want []string) (ok bool, detail string) {
	r := RunWith(s, Options{SnapEveryExchange: true})
	if r.Result == ResultError {
		return false, "error: " + r.Err
	}
	if len(r.XML) != len(want) {
		return false, "replicas differ"
	}
	for i := range want {
		if r.XML[i] != want[i] {
			return false, fmt.Sprintf("d%d %s", i+1, r.XML[i])
		}
	}
	return true, ""
}

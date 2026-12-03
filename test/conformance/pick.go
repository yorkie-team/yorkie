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
	"html"
	"strings"
	"unicode/utf16"

	yjson "github.com/yorkie-team/yorkie/pkg/document/json"
)

// A pick step stands for one edit an editor user could make on the view of
// its replica when the step runs: the runner lists the edits of the test
// space's op library on that view (type, Enter, delete, style, insert an
// image, paste blocks, merge, Backspace join, a selection across blocks)
// and takes one by the step's seed. Because a pick is resolved on the view,
// a fuzz script stays valid when a shrinker drops any of its steps.

// pickRules are the content rules picks follow: what each element type
// takes, which elements hold text, which split at level 2 and how a pasted
// block and an image look. A view whose root is `content` uses the Zero
// editor's rules, any other view the plain ones.
type pickRules struct {
	accept     map[string][]string
	textBlocks map[string]bool
	split2     map[string]bool
	img        string
	block      func(text string) *yjson.TreeNode
}

var (
	plainPickRules = &pickRules{
		accept: map[string][]string{
			"root": {"p", "h1", "ul", "table"}, "p": {textType, "span", "img"}, "h1": {textType, "span", "img"},
			"span": {textType}, "ul": {"li"}, "li": {"p", "ul"}, "table": {"tr"}, "tr": {"td"}, "td": {"p"},
		},
		textBlocks: map[string]bool{"p": true, "h1": true},
		split2:     map[string]bool{"p": true, "li": true},
		img:        "img",
		block: func(text string) *yjson.TreeNode {
			return &yjson.TreeNode{Type: "p", Children: []yjson.TreeNode{{Type: textType, Value: text}}}
		},
	}
	zeroPickRules = &pickRules{
		accept: map[string][]string{
			"content": {"paragraph", "table"}, "paragraph": {"inline-text", "inline-image"},
			"inline-text": {textType}, "table": {"table-row"}, "table-row": {"table-cell"},
			"table-cell": {"paragraph"},
		},
		textBlocks: map[string]bool{"paragraph": true},
		split2:     map[string]bool{"paragraph": true},
		img:        "inline-image",
		block: func(text string) *yjson.TreeNode {
			return &yjson.TreeNode{Type: "paragraph", Children: []yjson.TreeNode{
				{Type: "inline-text", Children: []yjson.TreeNode{{Type: textType, Value: text}}},
			}}
		},
	}
	tableTypes = map[string]bool{"table": true, "tr": true, "td": true, "table-row": true, "table-cell": true}
)

func (pr *pickRules) takes(parent, child string) bool {
	for _, c := range pr.accept[parent] {
		if c == child {
			return true
		}
	}
	return false
}

// vnode is a node of a parsed view: its type, text (text nodes), children,
// parent and the tree index right before it (a text: its first character).
type vnode struct {
	typ    string
	text   string
	kids   []*vnode
	parent *vnode
	start  int
	size   int
}

func (n *vnode) isText() bool { return n.typ == textType }

// parseView parses a view XML into nodes with tree indexes: the root's own
// tags take no index, every other tag one and every character its UTF-16
// length (the units nearIndex counts too).
func parseView(xml string) *vnode {
	var root *vnode
	var stack []*vnode
	for i := 0; i < len(xml); {
		if xml[i] == '<' {
			j := strings.IndexByte(xml[i:], '>')
			if j < 0 {
				break
			}
			tag := xml[i+1 : i+j]
			i += j + 1
			if strings.HasPrefix(tag, "/") {
				stack = stack[:len(stack)-1]
				continue
			}
			self := strings.HasSuffix(tag, "/")
			name := strings.TrimSuffix(tag, "/")
			if k := strings.IndexAny(name, " \t"); k >= 0 {
				name = name[:k]
			}
			n := &vnode{typ: name}
			if len(stack) == 0 {
				root = n
			} else {
				p := stack[len(stack)-1]
				n.parent = p
				p.kids = append(p.kids, n)
			}
			if !self {
				stack = append(stack, n)
			}
			continue
		}
		j := strings.IndexByte(xml[i:], '<')
		if j < 0 {
			j = len(xml) - i
		}
		if len(stack) > 0 {
			p := stack[len(stack)-1]
			p.kids = append(p.kids, &vnode{typ: textType, text: html.UnescapeString(xml[i : i+j]), parent: p})
		}
		i += j
	}
	if root != nil {
		place(root, 0, true)
	}
	return root
}

func place(n *vnode, start int, top bool) int {
	n.start = start
	if n.isText() {
		n.size = len(utf16.Encode([]rune(n.text)))
		return n.size
	}
	idx := start
	if !top {
		idx++
	}
	for _, c := range n.kids {
		idx += place(c, idx, false)
	}
	n.size = idx - start
	if !top {
		n.size++
	}
	return n.size
}

func (n *vnode) within(types map[string]bool) bool {
	for p := n.parent; p != nil; p = p.parent {
		if types[p.typ] {
			return true
		}
	}
	return false
}

// block is the nearest text block holding n, or nil.
func (n *vnode) block(pr *pickRules) *vnode {
	for p := n.parent; p != nil; p = p.parent {
		if pr.textBlocks[p.typ] {
			return p
		}
	}
	return nil
}

// pickMarks are the characters replica r types.
var pickMarks = []string{"x", "y", "w", "v"}

func pickMark(r int) string {
	return pickMarks[r%len(pickMarks)]
}

// pickCandidates lists the edits replica r could make on a view.
func pickCandidates(xml string, r int) []Step {
	root := parseView(xml)
	if root == nil {
		return nil
	}
	pr := plainPickRules
	if root.typ == "content" {
		pr = zeroPickRules
	}
	mark := pickMark(r)
	attrs := map[string]string{"k": "v" + mark}
	img := func() []*yjson.TreeNode { return []*yjson.TreeNode{{Type: pr.img}} }
	var out []Step
	add := func(st Step) { out = append(out, st) }
	var texts, elems []*vnode
	var walk func(n *vnode)
	walk = func(n *vnode) {
		for _, c := range n.kids {
			if c.isText() {
				texts = append(texts, c)
			} else {
				elems = append(elems, c)
				walk(c)
			}
		}
	}
	walk(root)

	for _, t := range texts {
		p := t.parent
		for _, off := range []int{0, t.size / 2, t.size} {
			i := t.start + off
			add(Step{Op: opEdit, From: i, To: i, Text: mark})
			add(Step{Op: opEdit, From: i, To: i, Split: 1})
			if g := p.parent; g != nil && g != root && pr.split2[g.typ] {
				add(Step{Op: opEdit, From: i, To: i, Split: 2})
			}
			if pr.takes(p.typ, pr.img) {
				add(Step{Op: opEdit, From: i, To: i, nodes: img()})
			}
		}
		if t.size >= 1 {
			add(Step{Op: opEdit, From: t.start + t.size/2, To: t.start + t.size/2 + 1})
			add(Step{Op: opEdit, From: t.start + t.size - 1, To: t.start + t.size, Text: "가"})
		}
		if t.size >= 2 {
			add(Step{Op: opEdit, From: t.start, To: t.start + t.size})
			add(Step{Op: opEdit, From: t.start + t.size/2, To: t.start + t.size, Text: mark})
		}
	}
	for _, e := range elems {
		a, b := e.start, e.start+e.size
		parent := e.parent
		add(Step{Op: opEdit, From: a, To: b})
		add(Step{Op: opStyle, From: a, To: a + 1, Attrs: attrs})
		add(Step{Op: opRemoveStyle, From: a, To: a + 1, Keys: []string{"k"}})
		if len(e.kids) == 0 && pr.takes(e.typ, textType) {
			add(Step{Op: opEdit, From: a + 1, To: a + 1, Text: mark})
		}
		if pr.takes(parent.typ, pr.img) {
			add(Step{Op: opEdit, From: a, To: a, nodes: img()})
		}
		if pr.textBlocks[e.typ] && pr.takes(parent.typ, e.typ) {
			add(Step{Op: opEdit, From: a, To: a, nodes: []*yjson.TreeNode{pr.block("P"), pr.block("Q")}})
		}
		sibs := parent.kids
		for k, s := range sibs {
			if s != e || k+1 >= len(sibs) || sibs[k+1].isText() {
				continue
			}
			add(Step{Op: opStyle, From: a, To: b + 1, Attrs: attrs})
			if sibs[k+1].typ == e.typ {
				add(Step{Op: opEdit, From: b - 1, To: b + 1})
			}
		}
	}
	for k := 0; k+1 < len(texts); k++ {
		t1, t2 := texts[k], texts[k+1]
		b1, b2 := t1.block(pr), t2.block(pr)
		if b1 == nil || b2 == nil || b1 == b2 || t1.within(tableTypes) || t2.within(tableTypes) {
			continue
		}
		f, t := t1.start+t1.size/2, t2.start+t2.size/2
		add(Step{Op: opEdit, From: t1.start + t1.size, To: t2.start})
		add(Step{Op: opEdit, From: f, To: t})
		add(Step{Op: opEdit, From: f, To: t, Text: mark})
		add(Step{Op: opEdit, From: f, To: t, nodes: []*yjson.TreeNode{pr.block("P"), pr.block("Q")}})
	}
	return out
}

// pickStep resolves a pick step on a view: the candidate its seed takes,
// or false when the view offers none.
func pickStep(xml string, st Step) (Step, bool) {
	cands := pickCandidates(xml, st.R)
	if len(cands) == 0 {
		return Step{}, false
	}
	rnd := Mulberry32(st.Seed)
	return cands[int(rnd()*float64(len(cands)))], true
}

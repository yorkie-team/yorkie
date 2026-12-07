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

package json

import (
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
)

// Change events of a FlatTree. A FlatTree operation speaks of tokens, so
// what happened in the tree is found by comparing the view before and after
// a change. FlatTreeChanges tries the fine-grained candidates in turn (text,
// nodes, split, merge, style) in the smallest window that holds the
// difference, and also gives the always-correct fallback: the changed
// top-level blocks replaced as one {from, to, value}. The caller applies the
// fine changes to "before" and keeps them only when that gives "after"
// (self-check); otherwise it sends the fallback. Positions are indexes.

// FlatTreeChange is one change event.
type FlatTreeChange struct {
	// Kind is the candidate that made it: text, nodes, replace, split,
	// merge, style or block (the fallback).
	Kind       string
	From, To   int
	Value      []*TreeNode
	SplitLevel int
	// Attributes and RemovedKeys are a style change's writes.
	Attributes  map[string]string
	RemovedKeys []string
	// MergeLevel is how many pairs of elements a deletion merged (0: none).
	// With SplitLevel it tells a split or a merge without guessing from paths.
	MergeLevel int
}

// FlatTreeOf is the view as TreeNodes (adjacent text joined).
func FlatTreeOf(v *crdt.FlatView) *TreeNode {
	root := &TreeNode{Type: v.Root.Type}
	root.Children = viewNodes(v.Root.Children)
	return root
}

// FlatTreeOfNodes is the view as TreeNodes, a text node for each (paths
// depend on how text is split into nodes).
func FlatTreeOfNodes(v *crdt.FlatView) *TreeNode {
	root := &TreeNode{Type: v.Root.Type}
	root.Children = viewNodesSplit(v.Root.Children, false)
	return root
}

func viewNodes(nodes []*crdt.FlatNode) []TreeNode { return viewNodesSplit(nodes, true) }

func viewNodesSplit(nodes []*crdt.FlatNode, join bool) []TreeNode {
	var out []TreeNode
	for _, n := range nodes {
		if n.IsText() {
			if v := n.Value(); v != "" {
				if l := len(out); join && l > 0 && out[l-1].Type == crdt.FlatTextType {
					out[l-1].Value += v
				} else {
					out = append(out, TreeNode{Type: crdt.FlatTextType, Value: v})
				}
			}
			continue
		}
		tn := TreeNode{Type: n.Type, Children: viewNodesSplit(n.Children, join)}
		if a := n.Attrs(); len(a) > 0 {
			tn.Attributes = a
		}
		out = append(out, tn)
	}
	return out
}

func nodeSize(n *TreeNode) int {
	if n.Type == crdt.FlatTextType {
		return len(utf16.Encode([]rune(n.Value)))
	}
	s := 2
	for i := range n.Children {
		s += nodeSize(&n.Children[i])
	}
	return s
}

func sizeOf(ns []TreeNode) int {
	s := 0
	for i := range ns {
		s += nodeSize(&ns[i])
	}
	return s
}

func nodeEqual(a, b *TreeNode) bool {
	if a.Type != b.Type || a.Value != b.Value || !attrsEqual(a.Attributes, b.Attributes) ||
		len(a.Children) != len(b.Children) {
		return false
	}
	for i := range a.Children {
		if !nodeEqual(&a.Children[i], &b.Children[i]) {
			return false
		}
	}
	return true
}

func nodesEqual(a, b []TreeNode) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !nodeEqual(&a[i], &b[i]) {
			return false
		}
	}
	return true
}

func attrsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// joined is a children list with adjacent text joined.
func joined(ns []TreeNode) []TreeNode {
	var out []TreeNode
	for _, n := range ns {
		if n.Type == crdt.FlatTextType {
			if n.Value == "" {
				continue
			}
			if l := len(out); l > 0 && out[l-1].Type == crdt.FlatTextType {
				out[l-1].Value += n.Value
				continue
			}
		}
		out = append(out, n)
	}
	return out
}

func ptrs(ns []TreeNode) []*TreeNode {
	out := make([]*TreeNode, len(ns))
	for i := range ns {
		c := ns[i]
		out[i] = &c
	}
	return out
}

// window strips the common prefix and suffix of two child lists.
func window(b, a []TreeNode) (p, s int) {
	for p < len(b) && p < len(a) && nodeEqual(&b[p], &a[p]) {
		p++
	}
	for s < len(b)-p && s < len(a)-p && nodeEqual(&b[len(b)-1-s], &a[len(a)-1-s]) {
		s++
	}
	return p, s
}

// FlatTreeChanges compares two views of a tree with the given schema. fine
// is nil when no candidate fits; block is nil when the views look the same.
func FlatTreeChanges(schema *crdt.FlatSchema, before, after *TreeNode) (fine, block []FlatTreeChange) {
	bc, ac := before.Children, after.Children
	p, s := window(bc, ac)
	if p == len(bc)-s && p == len(ac)-s {
		return nil, nil
	}
	from := sizeOf(bc[:p])
	block = replaceEdits("block", from, from+sizeOf(bc[p:len(bc)-s]), ac[p:len(ac)-s])
	return diffChildren(schema, bc, ac, 0), block
}

func diffChildren(schema *crdt.FlatSchema, bc, ac []TreeNode, base int) []FlatTreeChange {
	p, s := window(bc, ac)
	b, a := bc[p:len(bc)-s], ac[p:len(ac)-s]
	start := base + sizeOf(bc[:p])
	if len(b) == 0 && len(a) == 0 {
		return nil
	}
	isText := func(ns []TreeNode) bool { return len(ns) == 0 || (len(ns) == 1 && ns[0].Type == crdt.FlatTextType) }
	// one element on each side: look inside, or a style change
	if len(b) == 1 && len(a) == 1 && b[0].Type == a[0].Type && b[0].Type != crdt.FlatTextType {
		if attrsEqual(b[0].Attributes, a[0].Attributes) {
			return diffChildren(schema, b[0].Children, a[0].Children, start+1)
		}
		if nodesEqual(b[0].Children, a[0].Children) {
			return styleChanges(b[0].Attributes, a[0].Attributes, start, start+1)
		}
	}
	if isText(b) && isText(a) {
		return []FlatTreeChange{textChange(b, a, start)}
	}
	// nodes
	if len(b) == 0 {
		return replaceEdits("nodes", start, start, a)
	}
	if len(a) == 0 {
		return []FlatTreeChange{{Kind: "nodes", From: start, To: start + sizeOf(b)}}
	}
	if out := splitOrMerge(b, a, start); out != nil {
		return out
	}
	// a range deletion across element boundaries (the Tree merges the
	// elements it cuts): reported as the Tree edit, with its merge level
	if from, to, lvl, ok := rangeMergeOf(schema, b, a); ok {
		return []FlatTreeChange{{Kind: "rangeMerge", From: start + from, To: start + to, MergeLevel: lvl}}
	}
	// siblings changed one by one (a style over several of them, an edit in
	// each): each pair on its own, right to left so that every change keeps
	// the positions of "before"
	if len(b) == len(a) && len(b) > 1 && pairwise(b, a) {
		var out []FlatTreeChange
		for i := len(b) - 1; i >= 0; i-- {
			if !nodeEqual(&b[i], &a[i]) {
				out = append(out, diffChildren(schema, b[i:i+1], a[i:i+1], start+sizeOf(b[:i]))...)
			}
		}
		return out
	}
	// one index range replaced by whole nodes (a deletion, merging what it
	// cuts, with what survived or came in put back): one Tree edit
	if from, to, lvl, nodes, ok := rangeEditOf(schema, b, a); ok {
		out := replaceEdits("rangeEdit", start+from, start+to, nodes)
		out[0].MergeLevel = lvl
		return out
	}
	return replaceEdits("replace", start, start+sizeOf(b), a)
}

// textChange is the change between two text runs (each empty or one text
// node) starting at start.
func textChange(b, a []TreeNode, start int) FlatTreeChange {
	var bt, at string
	if len(b) == 1 {
		bt = b[0].Value
	}
	if len(a) == 1 {
		at = a[0].Value
	}
	bu, au := utf16.Encode([]rune(bt)), utf16.Encode([]rune(at))
	pre := 0
	for pre < len(bu) && pre < len(au) && bu[pre] == au[pre] {
		pre++
	}
	// never split a surrogate pair
	if pre > 0 && utf16.IsSurrogate(rune(bu[pre-1])) && bu[pre-1] < 0xdc00 {
		pre--
	}
	suf := 0
	for suf < len(bu)-pre && suf < len(au)-pre && bu[len(bu)-1-suf] == au[len(au)-1-suf] {
		suf++
	}
	if suf > 0 && bu[len(bu)-suf] >= 0xdc00 && bu[len(bu)-suf] <= 0xdfff {
		suf--
	}
	ch := FlatTreeChange{Kind: "text", From: start + pre, To: start + len(bu) - suf}
	if mid := au[pre : len(au)-suf]; len(mid) > 0 {
		ch.Value = []*TreeNode{{Type: crdt.FlatTextType, Value: string(utf16.Decode(mid))}}
	}
	return ch
}

// splitOrMerge reads one element becoming two as a split (Enter), and two
// becoming one as a merge (a boundary deleted); nil when it is neither.
func splitOrMerge(b, a []TreeNode, start int) []FlatTreeChange {
	if len(b) == 1 && len(a) == 2 {
		if lvl, pos := splitOf(&b[0], &a[0], &a[1], start); lvl > 0 {
			out := []FlatTreeChange{{Kind: "split", From: pos, To: pos, SplitLevel: lvl}}
			// a style that landed on the new half in the same change
			if right := start + nodeSize(&a[0]); !attrsEqual(b[0].Attributes, a[1].Attributes) {
				out = append(out, styleChanges(b[0].Attributes, a[1].Attributes, right, right+1)...)
			}
			return out
		}
	}
	if len(b) == 2 && len(a) == 1 {
		if lvl := mergeOf(&b[0], &b[1], &a[0]); lvl > 0 {
			mid := start + nodeSize(&b[0])
			return []FlatTreeChange{{Kind: "merge", From: mid - lvl, To: mid + lvl, MergeLevel: lvl}}
		}
	}
	return nil
}

// pairwise tells whether b and a pair up node by node: text with text, an
// element with an element of the same type.
func pairwise(b, a []TreeNode) bool {
	for i := range b {
		bt, at := b[i].Type == crdt.FlatTextType, a[i].Type == crdt.FlatTextType
		if bt != at || b[i].Type != a[i].Type {
			return false
		}
	}
	return true
}

// evTok is an index unit with the element it opens (nil otherwise).
type evTok struct {
	key  string
	node *TreeNode
	unit uint16
}

func evTokens(ns []TreeNode, out []evTok) []evTok {
	for i := range ns {
		n := &ns[i]
		if n.Type == crdt.FlatTextType {
			for _, u := range utf16.Encode([]rune(n.Value)) {
				out = append(out, evTok{key: "c" + strconv.Itoa(int(u)), unit: u})
			}
			continue
		}
		out = append(out, evTok{key: indexTokens([]TreeNode{{Type: n.Type, Attributes: n.Attributes}}, nil)[0], node: n})
		out = evTokens(n.Children, out)
		out = append(out, evTok{key: "</" + n.Type})
	}
	return out
}

func (t evTok) typ() string {
	if t.node != nil {
		return t.node.Type
	}
	if strings.HasPrefix(t.key, "</") {
		return t.key[2:]
	}
	return ""
}

func (t evTok) close() bool { return t.node == nil && strings.HasPrefix(t.key, "</") }

// evNodes reads whole nodes back from units (false: not whole nodes).
func evNodes(ts []evTok) ([]TreeNode, bool) {
	var out []TreeNode
	i := 0
	var text []uint16
	flush := func(dst *[]TreeNode) {
		if len(text) > 0 {
			*dst = append(*dst, TreeNode{Type: crdt.FlatTextType, Value: string(utf16.Decode(text))})
			text = nil
		}
	}
	var elem func() (TreeNode, bool)
	elem = func() (TreeNode, bool) {
		open := ts[i]
		i++
		n := TreeNode{Type: open.node.Type, Attributes: open.node.Attributes}
		for i < len(ts) {
			t := ts[i]
			switch {
			case t.close():
				flush(&n.Children)
				i++
				return n, t.typ() == n.Type
			case t.node != nil:
				flush(&n.Children)
				c, ok := elem()
				if !ok {
					return n, false
				}
				n.Children = append(n.Children, c)
			default:
				text = append(text, t.unit)
				i++
			}
		}
		return n, false
	}
	for i < len(ts) {
		t := ts[i]
		switch {
		case t.close():
			return nil, false
		case t.node != nil:
			flush(&out)
			n, ok := elem()
			if !ok {
				return nil, false
			}
			out = append(out, n)
		default:
			text = append(text, t.unit)
			i++
		}
	}
	flush(&out)
	return out, true
}

// rangeEditOf tells whether a is b with one index range [from, to) replaced
// by whole nodes: the range's unmatched closing tags pair with its unmatched
// opening tags of the same types (the elements the Tree's deletion merges;
// none of them scoped), and what is put in is whole nodes. lvl is the number
// of merged pairs.
func rangeEditOf(schema *crdt.FlatSchema, b, a []TreeNode) (from, to, lvl int, nodes []TreeNode, ok bool) {
	tb, ta := evTokens(b, nil), evTokens(a, nil)
	p := 0
	for p < len(tb) && p < len(ta) && tb[p].key == ta[p].key {
		p++
	}
	s := 0
	for s < len(tb)-p && s < len(ta)-p && tb[len(tb)-1-s].key == ta[len(ta)-1-s].key {
		s++
	}
	// never cut a surrogate pair
	if p > 0 && tb[p-1].node == nil && !tb[p-1].close() && utf16.IsSurrogate(rune(tb[p-1].unit)) && tb[p-1].unit < 0xdc00 {
		p--
	}
	if s > 0 {
		if t := tb[len(tb)-s]; t.node == nil && !t.close() && t.unit >= 0xdc00 && t.unit <= 0xdfff {
			s--
		}
	}
	from, to = p, len(tb)-s
	var closes, opens []string
	for _, t := range tb[from:to] {
		switch {
		case t.close():
			if len(opens) > 0 {
				opens = opens[:len(opens)-1]
			} else {
				closes = append(closes, t.typ())
			}
		case t.node != nil:
			opens = append(opens, t.typ())
		}
	}
	if len(closes) != len(opens) {
		return 0, 0, 0, nil, false
	}
	for i := range closes {
		if closes[i] != opens[len(opens)-1-i] {
			return 0, 0, 0, nil, false
		}
		if schema != nil && schema.Scoped[closes[i]] {
			return 0, 0, 0, nil, false
		}
	}
	nodes, ok = evNodes(ta[p : len(ta)-s])
	if !ok {
		return 0, 0, 0, nil, false
	}
	return from, to, len(closes), nodes, true
}

// indexTokens spells nodes as their Tree index units: an element's open
// and close tags around its children, a text node's UTF-16 units.
func indexTokens(ns []TreeNode, out []string) []string {
	for i := range ns {
		n := &ns[i]
		if n.Type == crdt.FlatTextType {
			for _, u := range utf16.Encode([]rune(n.Value)) {
				out = append(out, "c"+strconv.Itoa(int(u)))
			}
			continue
		}
		keys := make([]string, 0, len(n.Attributes))
		for k := range n.Attributes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var open strings.Builder
		open.WriteString("<" + n.Type)
		for _, k := range keys {
			open.WriteString(" " + k + "=" + n.Attributes[k])
		}
		out = append(out, open.String())
		out = indexTokens(n.Children, out)
		out = append(out, "</"+n.Type)
	}
	return out
}

// rangeMergeOf tells whether a is b with one index range [from, to) taken
// out by the Tree's range deletion that merges what it cuts: the units
// before and after the range join (a = b[:from] + b[to:]), and the range
// holds closing tags matched by opening tags of the same types (the merged
// pairs, at least one). It returns the range and the merge level.
func rangeMergeOf(schema *crdt.FlatSchema, b, a []TreeNode) (from, to, lvl int, ok bool) {
	tb, ta := indexTokens(b, nil), indexTokens(a, nil)
	if len(ta) >= len(tb) {
		return 0, 0, 0, false
	}
	p := 0
	for p < len(ta) && tb[p] == ta[p] {
		p++
	}
	for ; p >= 0; p-- {
		k := len(ta) - p
		if len(tb)-k < p {
			continue
		}
		same := true
		for i := range k {
			if tb[len(tb)-k+i] != ta[p+i] {
				same = false
				break
			}
		}
		if !same {
			continue
		}
		from, to = p, len(tb)-k
		var closes []string // unmatched closing tags, inner to outer
		var opens []string  // opening tags left open, outer to inner
		for _, t := range tb[from:to] {
			switch {
			case strings.HasPrefix(t, "</"):
				if len(opens) > 0 {
					opens = opens[:len(opens)-1]
				} else {
					closes = append(closes, t[2:])
				}
			case strings.HasPrefix(t, "<"):
				typ := t[1:]
				if i := strings.IndexByte(typ, ' '); i >= 0 {
					typ = typ[:i]
				}
				opens = append(opens, typ)
			}
		}
		if len(closes) == 0 || len(closes) != len(opens) {
			return 0, 0, 0, false
		}
		for i := range closes {
			if closes[i] != opens[len(opens)-1-i] {
				return 0, 0, 0, false
			}
			// scoped containers (table parts) are not merged by a range
			// deletion in the view (the grid keeps them apart): no Tree edit
			// describes that, so the window is replaced instead
			if schema != nil && schema.Scoped[closes[i]] {
				return 0, 0, 0, false
			}
		}
		return from, to, len(closes), true
	}
	return 0, 0, 0, false
}

// replaceEdits replaces [from, to) with nodes as edits of one kind of
// content each (an edit takes text or elements, not both).
func replaceEdits(kind string, from, to int, nodes []TreeNode) []FlatTreeChange {
	var out []FlatTreeChange
	at := from
	for i := 0; i < len(nodes); {
		j := i + 1
		text := nodes[i].Type == crdt.FlatTextType
		for j < len(nodes) && (nodes[j].Type == crdt.FlatTextType) == text {
			j++
		}
		run := nodes[i:j]
		if text {
			run = joined(run)
		}
		end := at
		if len(out) == 0 {
			end = to
		}
		out = append(out, FlatTreeChange{Kind: kind, From: at, To: end, Value: ptrs(run)})
		at += sizeOf(run)
		i = j
	}
	if len(out) == 0 {
		out = append(out, FlatTreeChange{Kind: kind, From: from, To: to})
	}
	return out
}

func styleChanges(b, a map[string]string, from, to int) []FlatTreeChange {
	var out []FlatTreeChange
	set := map[string]string{}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			set[k] = v
		}
	}
	if len(set) > 0 {
		out = append(out, FlatTreeChange{Kind: "style", From: from, To: to, Attributes: set})
	}
	var removed []string
	for k := range b {
		if _, ok := a[k]; !ok {
			removed = append(removed, k)
		}
	}
	if len(removed) > 0 {
		slices.Sort(removed)
		out = append(out, FlatTreeChange{Kind: "style", From: from, To: to, RemovedKeys: removed})
	}
	return out
}

// splitOf tells whether x1 and x2 are x split, giving the levels and the
// index of the split (start is x's start).
func splitOf(x, x1, x2 *TreeNode, start int) (int, int) {
	if x.Type == crdt.FlatTextType || x1.Type != x.Type || x2.Type != x.Type || !attrsEqual(x1.Attributes, x.Attributes) {
		return 0, 0
	}
	if nodesEqual(joined(append(slices.Clone(x1.Children), x2.Children...)), joined(x.Children)) {
		return 1, start + nodeSize(x1) - 1
	}
	n1, n2 := len(x1.Children), len(x2.Children)
	if n1 == 0 || n2 == 0 || len(x.Children) != n1+n2-1 {
		return 0, 0
	}
	k := n1 - 1
	if !nodesEqual(x.Children[:k], x1.Children[:k]) || !nodesEqual(x.Children[k+1:], x2.Children[1:]) {
		return 0, 0
	}
	lvl, pos := splitOf(&x.Children[k], &x1.Children[k], &x2.Children[0], start+1+sizeOf(x.Children[:k]))
	if lvl == 0 {
		return 0, 0
	}
	return lvl + 1, pos
}

// mergeOf tells whether x is x1 and x2 merged, giving the levels.
func mergeOf(x1, x2, x *TreeNode) int {
	if x.Type == crdt.FlatTextType || x1.Type != x.Type || x2.Type == crdt.FlatTextType ||
		!attrsEqual(x1.Attributes, x.Attributes) {
		return 0
	}
	if nodesEqual(joined(append(slices.Clone(x1.Children), x2.Children...)), joined(x.Children)) {
		return 1
	}
	n1, n2 := len(x1.Children), len(x2.Children)
	if n1 == 0 || n2 == 0 || len(x.Children) != n1+n2-1 {
		return 0
	}
	k := n1 - 1
	if !nodesEqual(x.Children[:k], x1.Children[:k]) || !nodesEqual(x.Children[k+1:], x2.Children[1:]) {
		return 0
	}
	if l := mergeOf(&x1.Children[k], &x2.Children[0], &x.Children[k]); l > 0 {
		return l + 1
	}
	return 0
}

// String is a short form of the change for logs.
func (c FlatTreeChange) String() string {
	var b strings.Builder
	b.WriteString(c.Kind)
	b.WriteString("(")
	b.WriteString(strconv.Itoa(c.From) + "," + strconv.Itoa(c.To))
	if c.SplitLevel > 0 {
		b.WriteString(",split " + strconv.Itoa(c.SplitLevel))
	}
	if c.MergeLevel > 0 {
		b.WriteString(",merge " + strconv.Itoa(c.MergeLevel))
	}
	if len(c.Attributes) > 0 {
		b.WriteString(",{")
		for i, k := range slices.Sorted(maps.Keys(c.Attributes)) {
			if i > 0 {
				b.WriteString(" ")
			}
			b.WriteString(k + "=" + c.Attributes[k])
		}
		b.WriteString("}")
	}
	b.WriteString(")")
	return b.String()
}

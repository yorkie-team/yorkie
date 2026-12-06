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

package crdt

// A block can be long (a paragraph of a million characters), and typing in
// it would rebuild all of it. patchText changes the one text node a
// characters-only edit is in instead.

import (
	"slices"
	"sort"

	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// flatTextHint is what a characters-only edit did: the n characters it put
// in (the node inserted) and the runs of tokens it removed. See
// FlatTree.patchText.
type flatTextHint struct {
	n        int
	inserted *RGATreeSplitNode[*FlatTokens]

	// caret is the node right after the edit (a deletion only: where it
	// was).
	caret *RGATreeSplitNode[*FlatTokens]

	removed  []flatRun
	nRemoved int

	// dirtyLen is how many ids were recorded with the edit.
	dirtyLen int
}

// flatRun is the ids [start, end) of one insertion.
type flatRun struct {
	createdAt  *time.Ticket
	start, end int
}

// holds tells whether the runs hold the token of the given id.
func (h *flatTextHint) holds(id *RGATreeSplitNodeID) bool {
	for _, r := range h.removed {
		if r.createdAt.Compare(id.createdAt) == 0 && id.offset >= r.start && id.offset < r.end {
			return true
		}
	}
	return false
}

// noteChange records one change for the view's fast path (h: what a
// characters-only edit did; nil for any other change).
func (t *FlatTree) noteChange(h *flatTextHint) {
	if t.view == nil || t.dirtyAll {
		return
	}
	if h != nil {
		h.dirtyLen = len(t.dirty)
	}
	t.hints = append(t.hints, h)
}

// noteEdit records an edit: a characters-only one with what it did.
func (t *FlatTree) noteEdit(
	content *FlatTokens,
	caret *RGATreeSplitNodePos,
	removed []restoreSpanValue[*FlatTokens],
	executedAt *time.Ticket,
) {
	if t.view == nil || t.dirtyAll {
		return
	}
	onlyChars := func(tokens []FlatToken) bool {
		for _, tok := range tokens {
			if tok.Marker != nil || tok.Ghost {
				return false
			}
		}
		return true
	}
	if !onlyChars(content.Tokens) {
		t.noteChange(nil)
		return
	}
	h := &flatTextHint{n: len(content.Tokens)}
	for _, span := range removed {
		if span.value == nil || !onlyChars(span.value.Tokens) {
			t.noteChange(nil)
			return
		}
		h.removed = append(h.removed, flatRun{createdAt: span.createdAt, start: span.start, end: span.end})
		h.nRemoved += span.end - span.start
	}
	if h.n > 0 {
		h.inserted = t.rgaTreeSplit.FindNode(NewRGATreeSplitNodeID(executedAt, 0))
	}
	if caret != nil {
		h.caret = t.rgaTreeSplit.FindNode(caret.id)
	}
	t.noteChange(h)
}

// textOf is the text node of a character in the latest view.
func textOf(tok *FlatTok) *FlatNode {
	n := tok.txt
	for n != nil && n.next != nil {
		n = n.next
	}
	if n != nil {
		tok.txt = n
	}
	return n
}

// patchText is the view after a characters-only edit whose removed
// characters and anchor (the character before the inserted ones) are all
// in one text node that keeps a character: that node and its ancestors are
// copied with the change, the block's token list and the starts of the
// blocks after it are updated, and nothing is read again. It gives up
// (nil) on anything else, and the blocks are rebuilt instead.
func (t *FlatTree) patchText(base *FlatView, h *flatTextHint, delta, total int, rootType string) *FlatView {
	r := h.n - delta
	if r < 0 || (h.n == 0 && r == 0) || r != h.nRemoved {
		return nil
	}
	// where the edit is, in units of the view before: a live node's own
	// index is exact (an index read off a tombstone is not)
	from, ok := t.patchUnit(h, total)
	if !ok {
		return nil
	}
	blocks := base.blocks
	probe := from
	if h.n > 0 {
		probe = from - 1
	}
	if probe < 0 {
		return nil
	}
	bi := sort.Search(len(blocks), func(i int) bool { return blocks[i].start > probe }) - 1
	if bi < 0 {
		return nil
	}
	b := blocks[bi]
	if b.len != len(b.toks) || probe >= b.start+b.len || from+r > b.start+b.len {
		return nil // dead scopes or ghosts in it, or it reaches out
	}
	at := from - b.start
	text, anchor, k0, ok := patchedText(b, at, r, h)
	if !ok {
		return nil
	}
	added, ok := t.patchedChars(b, h, anchor, delta)
	if !ok {
		return nil
	}

	// copy the text node and its ancestors with the change
	removed := b.toks[at : at+r]
	du := unitsOf(added, len(added)) - unitsOf(removed, len(removed))
	oldC := text.Chars
	newC := slices.Concat(oldC[:k0], added, oldC[k0+r:])
	oldLast, newLast := oldC[len(oldC)-1], newC[len(newC)-1]
	cp := func(n *FlatNode) *FlatNode {
		m := *n
		if m.last == oldLast {
			m.last = newLast
		}
		m.size, m.sized, m.next = n.Size()+du, true, nil
		return &m
	}
	text2 := cp(text)
	text2.Chars, text2.last = newC, newLast
	child, child2 := text, text2
	var copies []*FlatNode
	for p := text.Parent; p != nil && p.Parent != nil; p = p.Parent {
		p2 := cp(p)
		p2.Children = slices.Clone(p.Children)
		p2.Children[slices.Index(p.Children, child)] = child2
		copies = append(copies, p2)
		child, child2 = p, p2
	}
	ni := slices.Index(b.nodes, child)
	if ni < 0 {
		return nil
	}
	ri, total2 := ni, 0
	for i, x := range blocks {
		if i < bi {
			ri += len(x.nodes)
		}
		total2 += len(x.nodes)
	}
	bc := base.Root.Children
	if total2 != len(bc) || bc[ri] != child {
		return nil
	}

	// nothing changed so far but new nodes: commit
	text.next = text2
	for _, x := range added {
		x.txt = text2
	}
	for _, p2 := range copies {
		for _, c := range p2.Children {
			c.Parent = p2
		}
	}
	root := &FlatNode{Type: rootType, Children: slices.Clone(bc)}
	root.Children[ri] = child2
	child2.Parent = root
	root.size, root.sized = base.Root.Size()+du, true
	root.last = base.Root.last
	if root.last == oldLast {
		root.last = newLast
	}
	b.nodes = slices.Clone(b.nodes)
	b.nodes[ni] = child2
	b.toks = slices.Replace(b.toks, at, at+r, added...)
	for i := at; i < len(b.toks); i++ {
		b.toks[i].Seq = i
	}
	b.len += delta
	for _, x := range blocks[bi+1:] {
		x.start += delta
	}
	return &FlatView{Root: root, blocks: blocks, head: t.rgaTreeSplit.InitialHead()}
}

// patchUnit is the unit of the edit in the view before: of the characters
// put in, or for a deletion of the first live token after it.
func (t *FlatTree) patchUnit(h *flatTextHint, total int) (int, bool) {
	rga := t.rgaTreeSplit
	if h.n > 0 {
		if h.inserted == nil || h.inserted.removedAt != nil {
			return 0, false
		}
		from, err := rga.posToIndex(h.inserted.id, false)
		return from, err == nil
	}
	n := h.caret
	for n != nil && (n.removedAt != nil || n.value == nil || len(n.value.Tokens) == 0) {
		n = n.next
	}
	if n == nil {
		return total, true
	}
	from, err := rga.posToIndex(n.id, false)
	return from, err == nil
}

// patchedText is the text node an edit at token at of block b, removing r
// tokens there, changes, with the character before the inserted ones and
// the index in the node's characters the change starts at.
func patchedText(b *flatBlock, at, r int, h *flatTextHint) (*FlatNode, *FlatTok, int, bool) {
	if at+r > len(b.toks) {
		return nil, nil, 0, false
	}
	var text *FlatNode
	var anchor *FlatTok
	if h.n > 0 {
		if at < 1 {
			return nil, nil, 0, false
		}
		anchor = b.toks[at-1]
		if anchor.Token.Marker != nil {
			return nil, nil, 0, false
		}
		text = textOf(anchor)
	}
	removed := b.toks[at : at+r]
	for _, x := range removed {
		if x.Token.Marker != nil || !h.holds(x.ID()) {
			return nil, nil, 0, false
		}
		n := textOf(x)
		if n == nil || (text != nil && n != text) {
			return nil, nil, 0, false
		}
		text = n
	}
	if text == nil || text.Parent == nil || len(text.Chars) == 0 {
		return nil, nil, 0, false
	}
	chars := text.Chars
	first := chars[0].Seq
	var k0 int
	if anchor != nil {
		k0 = anchor.Seq - first + 1
		if k0 < 1 || k0 > len(chars) || chars[k0-1] != anchor {
			return nil, nil, 0, false
		}
	} else {
		k0 = removed[0].Seq - first
	}
	if r > 0 && (k0 < 0 || k0+r > len(chars) || chars[k0] != removed[0] || chars[k0+r-1] != removed[r-1]) {
		return nil, nil, 0, false
	}
	if len(chars)-r+h.n == 0 {
		return nil, nil, 0, false
	}
	return text, anchor, k0, true
}

// patchedChars are the characters an edit puts in block b after anchor,
// with the deepening the walk gives them: the anchor's, the inserted run
// coming right after it.
func (t *FlatTree) patchedChars(b *flatBlock, h *flatTextHint, anchor *FlatTok, delta int) ([]*FlatTok, bool) {
	if h.n == 0 {
		return nil, true
	}
	node := h.inserted
	if node.value == nil || len(node.value.Tokens) != h.n {
		return nil, false
	}
	if sc := node.value.Scope; sc != nil {
		key := sc.key()
		if !t.scopeLiveID(sc, key, map[string]bool{}) {
			return nil, false
		}
		if _, out := b.ext[key]; !out {
			mi, err := t.rgaTreeSplit.posToIndex(sc, false)
			if err != nil || mi < b.start || mi >= b.start+b.len+delta {
				return nil, false
			}
		}
	}
	if !t.deepensKnown || t.deepens {
		// a tombstone between the anchor and the run may close an extent
		p := node.prev
		aid := anchor.ID()
		if p == nil || p.removedAt != nil || p.value == nil || p.id.createdAt.Compare(aid.createdAt) != 0 ||
			p.id.offset+len(p.value.Tokens)-1 != aid.offset {
			return nil, false
		}
	}
	added := make([]*FlatTok, len(node.value.Tokens))
	for i, tok := range node.value.Tokens {
		added[i] = &FlatTok{Node: node, Offset: i, Token: tok, deepening: anchor.deepening, blk: b}
	}
	return added, true
}

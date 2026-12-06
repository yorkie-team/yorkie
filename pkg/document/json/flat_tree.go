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

// FlatTree has the Tree API over a token line. Index and path rules stay
// the Tree's; this layer translates them into token edits:
//
//   - text: characters only when a text node of the parent touches the gap,
//     otherwise a new text marker one level below the parent and the
//     characters;
//   - an element: a new child of the parent one level below it, and when it
//     lands inside a text node, a new text marker for the characters after
//     it;
//   - split level n: copies of the n ancestors' markers (attributes kept with
//     their own tickets), and a text marker when characters follow;
//   - a range delete: every live token between the two gaps (a boundary in
//     the range is a merge);
//   - style: a write on the marker of every element whose start or end token
//     is in the range.

import (
	"slices"
	"strconv"

	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// FlatMaterializeHook, when set, is called every time an edit makes virtual
// nodes real: levelClash tells that a real node inside them has a level
// their markers close, moved that the view changed by it. It is for
// measurements and tests, and costs two views per call while set.
var FlatMaterializeHook func(levelClash, moved bool)

// FlatTree is the token-line Tree (Tree v3) with the API of Tree.
type FlatTree struct {
	*crdt.FlatTree
	context *change.Context

	// colGroups gives the cells one column insert puts in at one index of a
	// table one column key.
	colGroups map[string]string
}

// NewFlatTree creates a FlatTree on the given element.
func NewFlatTree(ctx *change.Context, tree *crdt.FlatTree) *FlatTree {
	return &FlatTree{FlatTree: tree, context: ctx}
}

// Edit edits this tree with the given node. splitLevel is how many
// ancestors of the gap to split (not a marker level).
func (t *FlatTree) Edit(fromIdx, toIdx int, content *TreeNode, splitLevel int) bool {
	return t.edit(fromIdx, toIdx, []*TreeNode{content}, splitLevel)
}

// EditBulk edits this tree with the given nodes.
func (t *FlatTree) EditBulk(fromIdx, toIdx int, contents []*TreeNode, splitLevel int) bool {
	return t.edit(fromIdx, toIdx, contents, splitLevel)
}

// EditByPath edits this tree with the given path and node.
func (t *FlatTree) EditByPath(fromPath []int, toPath []int, content *TreeNode, splitLevel int) bool {
	from, to := t.pathRange(fromPath, toPath)
	return t.edit(from, to, []*TreeNode{content}, splitLevel)
}

// EditBulkByPath edits this tree with the given path and nodes.
func (t *FlatTree) EditBulkByPath(fromPath []int, toPath []int, contents []*TreeNode, splitLevel int) bool {
	from, to := t.pathRange(fromPath, toPath)
	return t.edit(from, to, contents, splitLevel)
}

// Style sets the attributes to the elements of the given range.
func (t *FlatTree) Style(fromIdx, toIdx int, attributes map[string]string) bool {
	return t.style(fromIdx, toIdx, styleWrites(attributes))
}

// RemoveStyle removes the attributes from the elements of the given range.
func (t *FlatTree) RemoveStyle(fromIdx, toIdx int, attributesToRemove []string) bool {
	return t.style(fromIdx, toIdx, removeWrites(attributesToRemove))
}

// StyleByPath sets the attributes to the elements of the given path range.
func (t *FlatTree) StyleByPath(fromPath []int, toPath []int, attributes map[string]string) bool {
	from, to := t.pathRange(fromPath, toPath)
	return t.style(from, to, styleWrites(attributes))
}

// RemoveStyleByPath removes the attributes from the elements of the given
// path range.
func (t *FlatTree) RemoveStyleByPath(fromPath []int, toPath []int, attributesToRemove []string) bool {
	from, to := t.pathRange(fromPath, toPath)
	return t.style(from, to, removeWrites(attributesToRemove))
}

// Len returns the length of this tree.
func (t *FlatTree) Len() int {
	return t.View().Len()
}

// PathToIndex converts a path to an index.
func (t *FlatTree) PathToIndex(path []int) (int, error) {
	return t.View().PathToIndex(path)
}

// IndexToPath converts an index to a path.
func (t *FlatTree) IndexToPath(index int) ([]int, error) {
	return t.View().IndexToPath(index)
}

// flatSchema is the schema the view is corrected with.
func flatSchema() *crdt.FlatSchema {
	return crdt.FlatTestSchema
}

// flatGrid names the table types of the schema (nil: none).
func flatGrid() *crdt.FlatGrid {
	if s := flatSchema(); s != nil {
		return s.Grid
	}
	return nil
}

// flatTokensOf flattens nodes into tokens starting at level. With omit (a
// text-only parent holding nothing but text), a text node carries no text
// marker. cols are the column keys of the cells among the nodes.
func flatTokensOf(
	nodes []*TreeNode,
	level crdt.FlatLevel,
	ticket *time.Ticket,
	omit bool,
	cols map[*TreeNode]string,
) []crdt.FlatToken {
	var out []crdt.FlatToken
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if n.Type == crdt.FlatTextType {
			if !omit {
				out = append(out, crdt.FlatToken{Marker: crdt.NewFlatMarker(crdt.FlatTextType, level)})
			}
			for _, r := range n.Value {
				out = append(out, crdt.FlatToken{Char: r})
			}
			continue
		}
		m := flatMarker(n.Type, level, n.Attributes, ticket)
		m.ColKey = cols[n]
		out = append(out, crdt.FlatToken{Marker: m})
		var kids []*TreeNode
		for i := range n.Children {
			kids = append(kids, &n.Children[i])
		}
		textOnly := flatSchema().TextOnly(n.Type) && allText(kids)
		out = append(out, flatTokensOf(kids, level.Next(), ticket, textOnly, cols)...)
	}
	return out
}

func flatMarker(typ string, level crdt.FlatLevel, attrs map[string]string, ticket *time.Ticket) *crdt.FlatMarker {
	m := crdt.NewFlatMarker(typ, level)
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		m.Attrs = append(m.Attrs, &crdt.FlatAttr{Key: k, Value: attrs[k], UpdatedAt: ticket})
	}
	return m
}

// assignCols gives the cells of the tables and rows in nodes column keys:
// a new table gets <ticket>.<index>, a new row the keys of ref (a row next
// to it), and a new cell of a row the group key of its index.
func assignCols(
	nodes []*TreeNode,
	ticket *time.Ticket,
	ref []string,
	cellKey func() string,
) map[*TreeNode]string {
	cols := map[*TreeNode]string{}
	g := flatGrid()
	if g == nil {
		return cols
	}
	set := func(n *TreeNode, key string) {
		if n.Type == g.Cell {
			cols[n] = key
		}
	}
	for _, n := range nodes {
		if n == nil {
			continue
		}
		switch n.Type {
		case g.Table:
			for ri := range n.Children {
				r := &n.Children[ri]
				for ci := range r.Children {
					set(&r.Children[ci], flatTicketKey(ticket)+"."+strconv.Itoa(ci))
				}
			}
		case g.Row:
			for ci := range n.Children {
				if ci < len(ref) && ref[ci] != "" {
					set(&n.Children[ci], ref[ci])
				} else {
					set(&n.Children[ci], flatTicketKey(ticket)+"."+strconv.Itoa(ci))
				}
			}
		case g.Cell:
			if cellKey != nil {
				set(n, cellKey())
			}
		}
	}
	return cols
}

// copyNodes deep-copies nodes, so the tokens made from them never share
// the caller's.
func copyNodes(nodes []*TreeNode) []*TreeNode {
	var cp func(n TreeNode) TreeNode
	cp = func(n TreeNode) TreeNode {
		out := TreeNode{Type: n.Type, Value: n.Value}
		if n.Attributes != nil {
			out.Attributes = map[string]string{}
			for k, v := range n.Attributes {
				out.Attributes[k] = v
			}
		}
		for _, c := range n.Children {
			out.Children = append(out.Children, cp(c))
		}
		return out
	}
	var out []*TreeNode
	for _, n := range nodes {
		if n == nil {
			out = append(out, nil)
			continue
		}
		c := cp(*n)
		out = append(out, &c)
	}
	return out
}

// buildFlatTree builds the element of a new FlatTree holding root.
func buildFlatTree(root *TreeNode, ticket *time.Ticket) *crdt.FlatTree {
	rootType := "root"
	var kids []*TreeNode
	if root != nil {
		rootType = root.Type
		for i := range root.Children {
			kids = append(kids, &root.Children[i])
		}
	}
	kids = copyNodes(kids)
	cols := assignCols(kids, ticket, nil, nil)
	textOnly := flatSchema().TextOnly(rootType) && allText(kids)
	return crdt.NewFlatTree(ticket, flatTokensOf(kids, crdt.IntLevel(1), ticket, textOnly, cols), rootType)
}

// gapParent is the element a gap is in.
func gapParent(g *crdt.FlatGap) *crdt.FlatNode {
	if g.Text != nil {
		return g.Text.Parent
	}
	return g.Parent
}

// omitText tells whether a text node of parent goes without a text marker:
// parent is text-only and holds nothing but text in the view (a parent that
// holds an element, which only a schema-breaking edit leaves, keeps the
// markers so the characters after the element are not read into it).
func omitText(parent *crdt.FlatNode) bool {
	if parent == nil || !flatSchema().TextOnly(parent.Type) {
		return false
	}
	for _, c := range parent.Children {
		if !c.IsText() {
			return false
		}
	}
	return true
}

func allText(nodes []*TreeNode) bool {
	for _, n := range nodes {
		if n != nil && n.Type != crdt.FlatTextType {
			return false
		}
	}
	return true
}

// charsAfter tells whether characters of the gap's text node follow it.
func charsAfter(g *crdt.FlatGap) bool {
	return g.Text != nil && g.Offset < len(g.Text.Chars)
}

// flatContent translates the inserted nodes at gap g.
func flatContent(
	g *crdt.FlatGap,
	contents []*TreeNode,
	ticket *time.Ticket,
	cols map[*TreeNode]string,
) []crdt.FlatToken {
	parent := gapParent(g)
	level := parent.Level.Next()
	var out []crdt.FlatToken
	inText := g.Text != nil
	for _, c := range contents {
		if c == nil {
			continue
		}
		if c.Type == crdt.FlatTextType {
			if inText {
				for _, r := range c.Value {
					out = append(out, crdt.FlatToken{Char: r})
				}
				continue
			}
			out = append(out, flatTokensOf([]*TreeNode{c}, level, ticket, omitText(parent) && allText(contents), cols)...)
			// what follows continues in this new text node
			inText = true
			continue
		}
		out = append(out, flatTokensOf([]*TreeNode{c}, level, ticket, false, cols)...)
		inText = false
	}
	// an element put inside a text node: the characters after it continue
	// in a new text node at the same level
	if !inText && charsAfter(g) {
		out = append(out, crdt.FlatToken{Marker: crdt.NewFlatMarker(crdt.FlatTextType, g.Text.Level)})
	}
	return out
}

// flatSplit translates a split of the given number of ancestors at gap g.
func flatSplit(g *crdt.FlatGap, splitLevel int) []crdt.FlatToken {
	var chain []*crdt.FlatNode
	for n := gapParent(g); n != nil && n.Parent != nil && len(chain) < splitLevel; n = n.Parent {
		chain = append(chain, n)
	}
	var out []crdt.FlatToken
	for i := len(chain) - 1; i >= 0; i-- {
		n := chain[i]
		m := crdt.NewFlatMarker(n.Type, n.Level)
		if n.Marker != nil && n.Marker.Token.Marker != nil {
			// A split copy keeps the registers' own tickets and the column.
			// It is a new node, not the virtual one, and the pending range
			// writes stay on the marker they started at.
			src := n.Marker.Token.Marker
			for _, a := range src.Attrs {
				cp := *a
				m.Attrs = append(m.Attrs, &cp)
			}
			m.ColKey = src.ColKey
		}
		out = append(out, crdt.FlatToken{Marker: m})
	}
	// the characters after the gap go on in the new copy's text node; a
	// text-only parent's text node has no marker
	if charsAfter(g) && !omitText(g.Text.Parent) {
		out = append(out, crdt.FlatToken{Marker: crdt.NewFlatMarker(crdt.FlatTextType, g.Text.Level)})
	}
	return out
}

func (t *FlatTree) edit(fromIdx, toIdx int, contents []*TreeNode, splitLevel int) bool {
	if fromIdx > toIdx {
		panic(ErrIndexBoundary)
	}
	if splitLevel < 0 {
		panic(ErrInvalidSplitLevel)
	}
	v := t.View()
	// An edit that puts markers in virtual nodes makes them real first, in
	// the same change; typing in a virtual text node does not.
	if needsMarkers(contents, splitLevel) {
		if g, err := v.GapAt(fromIdx); err == nil && (g.Text == nil || needsMarkersIn(contents, splitLevel)) {
			if t.materialize(v, gapParent(g)) {
				v = t.View()
			}
		}
	}
	gf, err := v.GapAt(fromIdx)
	if err != nil {
		panic(err)
	}
	gt := gf
	if toIdx > fromIdx {
		gt, err = v.GapAtEnd(toIdx)
	}
	if err != nil {
		panic(err)
	}
	fromPos, toPos := v.PosAfter(v.Anchor(gf)), v.PosAfter(v.Anchor(gt))
	ticket := t.context.IssueTimeTicket()
	var tokens []crdt.FlatToken
	if splitLevel > 0 {
		tokens = append(tokens, flatSplit(gf, splitLevel)...)
	}
	if len(contents) > 0 {
		contents = copyNodes(contents)
		cols := t.keyContents(gf, contents, ticket)
		tokens = append(tokens, flatContent(gf, contents, ticket, cols)...)
	}
	t.rawEdit(fromPos, toPos, crdt.NewFlatTokens(tokens, flatScope(gf)), ticket)
	return true
}

// needsMarkers tells whether an edit puts markers (a split, an element, or
// text that needs a text node).
func needsMarkers(contents []*TreeNode, splitLevel int) bool {
	if splitLevel > 0 {
		return true
	}
	for _, c := range contents {
		if c != nil {
			return true
		}
	}
	return false
}

// needsMarkersIn tells whether an edit at a gap in a text node puts markers.
func needsMarkersIn(contents []*TreeNode, splitLevel int) bool {
	if splitLevel > 0 {
		return true
	}
	for _, c := range contents {
		if c != nil && c.Type != crdt.FlatTextType {
			return true
		}
	}
	return false
}

// materialize makes n and its virtual ancestors real: their markers go
// right before the first token of the outermost, so they hold what the view
// shows in them. Each marker carries the node's anchor, so markers two
// replicas write for the same virtual node concurrently are one node.
func (t *FlatTree) materialize(v *crdt.FlatView, n *crdt.FlatNode) bool {
	var chain []*crdt.FlatNode
	for ; n != nil && n.Virtual(); n = n.Parent {
		chain = append(chain, n)
	}
	if len(chain) == 0 {
		return false
	}
	outer := chain[len(chain)-1]
	real := outer.Parent
	before := v.TokBefore(outer)
	anchor := crdt.FlatAnchor{}
	if f := v.FirstTok(outer); f != nil {
		anchor.ID = f.ID()
	} else if before != nil {
		anchor.ID, anchor.After = before.ID(), true
	}
	ticket := t.context.IssueTimeTicket()
	var tokens []crdt.FlatToken
	for i := len(chain) - 1; i >= 0; i-- {
		c := chain[i]
		m := crdt.NewFlatMarker(c.Type, c.Level)
		a := anchor
		m.Materialized = &a
		m.ColKey = c.Col
		tokens = append(tokens, crdt.FlatToken{Marker: m})
	}
	var scope *crdt.RGATreeSplitNodeID
	if s := flatSchema(); s != nil {
		for p := real; p != nil; p = p.Parent {
			if p.Marker != nil && s.Scoped[p.Type] {
				scope = p.Marker.ID()
				break
			}
		}
	}
	hook := FlatMaterializeHook
	var xml string
	if hook != nil {
		xml = v.ToXML()
	}
	at := v.PosAfter(before)
	t.rawEdit(at, at, crdt.NewFlatTokens(tokens, scope), ticket)
	if hook != nil {
		hook(levelClash(chain), t.View().ToXML() != xml)
	}
	return true
}

// levelClash tells whether a real node inside the chain's virtual nodes has
// a level at most theirs, which their new markers would close.
func levelClash(chain []*crdt.FlatNode) bool {
	for _, c := range chain {
		var walk func(n *crdt.FlatNode) bool
		walk = func(n *crdt.FlatNode) bool {
			for _, k := range n.Children {
				if k.Marker != nil && k.Level.Compare(c.Level) <= 0 {
					return true
				}
				if walk(k) {
					return true
				}
			}
			return false
		}
		if walk(c) {
			return true
		}
	}
	return false
}

// keyContents gives column keys to the tables, rows and cells inserted.
func (t *FlatTree) keyContents(g *crdt.FlatGap, contents []*TreeNode, ticket *time.Ticket) map[*TreeNode]string {
	grid := flatGrid()
	if grid == nil || g.Text != nil {
		return assignCols(contents, ticket, nil, nil)
	}
	parent := g.Parent
	var ref []string
	if parent.Type == grid.Table {
		// a new row takes the keys of the row next to it
		var near *crdt.FlatNode
		if g.Child > 0 {
			near = parent.Children[g.Child-1]
		} else if g.Child < len(parent.Children) {
			near = parent.Children[g.Child]
		}
		if near != nil {
			for _, c := range near.Children {
				ref = append(ref, c.Col)
			}
		}
	}
	var cellKey func() string
	if parent.Type == grid.Row && parent.Parent != nil && parent.Parent.Type == grid.Table &&
		parent.Parent.Marker != nil {
		table := parent.Parent.Marker.ID()
		group := table.CreatedAt().Key() + ":" + strconv.Itoa(table.Offset()) + "#" + strconv.Itoa(g.Child)
		cellKey = func() string {
			if t.colGroups == nil {
				t.colGroups = map[string]string{}
			}
			if k, ok := t.colGroups[group]; ok {
				return k
			}
			k := flatTicketKey(ticket) + ".c"
			t.colGroups[group] = k
			return k
		}
	}
	return assignCols(contents, ticket, ref, cellKey)
}

// flatStyleTargets are the elements whose start or end token is in [from, to).
func flatStyleTargets(v *crdt.FlatView, from, to int) []*crdt.FlatNode {
	var out []*crdt.FlatNode
	v.Walk(func(n *crdt.FlatNode) {
		if n.Parent == nil || n.IsText() {
			return
		}
		open := v.IndexOf(n)
		closeIdx := open + n.Size() - 1
		if (open >= from && open < to) || (closeIdx >= from && closeIdx < to) {
			out = append(out, n)
		}
	})
	return out
}

func (t *FlatTree) style(fromIdx, toIdx int, writes []crdt.FlatAttrWrite) bool {
	if fromIdx > toIdx {
		panic(ErrIndexBoundary)
	}
	v := t.View()
	// a virtual node styled is made real first
	for range 64 {
		var virtual *crdt.FlatNode
		for _, n := range flatStyleTargets(v, fromIdx, toIdx) {
			if n.Marker == nil {
				virtual = n
				break
			}
		}
		if virtual == nil || !t.materialize(v, virtual) {
			break
		}
		v = t.View()
	}
	for _, n := range flatStyleTargets(v, fromIdx, toIdx) {
		if n.Marker == nil {
			continue
		}
		ticket := t.context.IssueTimeTicket()
		id := n.Marker.ID()
		// A range write: markers of the same type and level up to the node's
		// last token in this view get it too, and so do ones a change that
		// did not know the write puts there.
		var last *crdt.RGATreeSplitNodeID
		if l := n.Last(); l != nil && l != n.Marker {
			last = l.ID()
		}
		_, pairs := t.FlatTree.SetAttrs(id, writes, ticket, last)
		for _, pair := range pairs {
			t.context.RegisterGCPair(pair)
		}
		t.context.Push(operations.NewFlatTreeStyle(t.CreatedAt(), id, writes, last, ticket))
	}
	return true
}

func styleWrites(attrs map[string]string) []crdt.FlatAttrWrite {
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out []crdt.FlatAttrWrite
	for _, k := range keys {
		out = append(out, crdt.FlatAttrWrite{Key: k, Value: attrs[k]})
	}
	return out
}

func removeWrites(keys []string) []crdt.FlatAttrWrite {
	var out []crdt.FlatAttrWrite
	for _, k := range keys {
		out = append(out, crdt.FlatAttrWrite{Key: k, Removed: true})
	}
	return out
}

// flatScope is the nearest live scoped marker enclosing gap g (nil when
// none): what is inserted there lives only while that marker does.
func flatScope(g *crdt.FlatGap) *crdt.RGATreeSplitNodeID {
	schema := flatSchema()
	if schema == nil {
		return nil
	}
	for n := gapParent(g); n != nil; n = n.Parent {
		if n.Marker != nil && schema.Scoped[n.Type] {
			return n.Marker.ID()
		}
	}
	return nil
}

// rawEdit replaces the tokens between two RGA positions.
func (t *FlatTree) rawEdit(from, to *crdt.RGATreeSplitNodePos, content *crdt.FlatTokens, ticket *time.Ticket) {
	pairs, diff, _, err := t.FlatTree.Edit(from, to, content.DeepCopy().(*crdt.FlatTokens), ticket, nil)
	if err != nil {
		panic(err)
	}
	for _, pair := range pairs {
		t.context.RegisterGCPair(pair)
	}
	t.context.Acc(diff)
	t.context.Push(operations.NewFlatTreeEdit(t.CreatedAt(), from, to, content, ticket, nil, crdt.RestoreModeNone, nil))
}

// pathRange converts a path range to indexes.
func (t *FlatTree) pathRange(fromPath, toPath []int) (int, int) {
	if len(fromPath) != len(toPath) {
		panic(ErrPathLenDiff)
	}
	if len(fromPath) == 0 {
		panic(ErrEmptyPath)
	}
	v := t.View()
	from, err := v.PathToIndex(fromPath)
	if err != nil {
		panic(err)
	}
	to, err := v.PathToIndex(toPath)
	if err != nil {
		panic(err)
	}
	return from, to
}

// flatTicketKey is the column-key form of a ticket, the same in every SDK:
// "<lamport>:<delimiter>:<actor hex>".
func flatTicketKey(t *time.Ticket) string {
	return strconv.FormatInt(t.Lamport(), 10) + ":" + strconv.FormatUint(uint64(t.Delimiter()), 10) +
		":" + t.ActorID().String()
}

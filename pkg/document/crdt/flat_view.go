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

// The view reads the live tokens of a FlatTree as a Yorkie Tree: a marker
// of type "text" opens a text node, any other marker an element. A node
// closes before the first later marker whose level is not greater than its
// own. A character with no open text node gets a virtual text node. The
// view never reads tombstones.

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf16"
)

// FlatTextType is the marker type that opens a text node.
const FlatTextType = "text"

// ErrFlatIndexOutOfRange is returned for an index outside the tree.
var ErrFlatIndexOutOfRange = errors.New("flat tree: index out of range")

// FlatTok is one live token with where it lives in the RGA. In the lists
// a view keeps (a block's tokens, a text node's characters) one FlatTok
// stands for a run of characters next to each other in one insertion
// (count of them, from Offset): a view holds no object per character. The
// view hands out single tokens (see tokAt).
type FlatTok struct {
	Node   *RGATreeSplitNode[*FlatTokens]
	Offset int

	// Token is the marker, or the first character of a run.
	Token FlatToken

	// count is how many tokens it stands for (1 for a marker), chars the
	// characters of a run: a view of the run's storage, which a split
	// shares and a ghost purge leaves as it was (see FlatTokens.toGhost).
	count int
	chars []FlatToken

	// Seq is the index in its block of the (first) token (see flatBlock).
	Seq int
	blk *flatBlock

	// txt is the text node of a character (follow FlatNode.next to the
	// copy that replaced it).
	txt *FlatNode

	// Level is a marker's level in the tree: its stored level plus the
	// deepening it lies in.
	Level FlatLevel

	// deepening is the deepening of a token inserted right after this one
	// (see FlatView.Deepening), the same after every character of a run.
	deepening int
}

// SameFlatTok tells whether a and b are the same token (nil: before every
// token). The view makes a character's FlatTok when it is asked for one, so
// two of them for one character are equal but not the same object.
func SameFlatTok(a, b *FlatTok) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a == b || (a.Node.id.createdAt.Compare(b.Node.id.createdAt) == 0 &&
		a.Node.id.offset+a.Offset == b.Node.id.offset+b.Offset)
}

// Len is how many tokens t stands for.
func (t *FlatTok) Len() int {
	return t.count
}

// tokAt is the k-th token of t: t itself when it stands for one.
func (t *FlatTok) tokAt(k int) *FlatTok {
	if t.count == 1 {
		return t
	}
	return &FlatTok{Node: t.Node, Offset: t.Offset + k, Token: t.chars[k], count: 1, chars: t.chars[k : k+1],
		Seq: t.Seq + k, blk: t.blk, txt: t.txt, deepening: t.deepening}
}

// lastTok is the last token of t.
func (t *FlatTok) lastTok() *FlatTok {
	return t.tokAt(t.count - 1)
}

// sub is the run of t's characters [from, to), t itself when that is all.
func (t *FlatTok) sub(from, to int) *FlatTok {
	if from == 0 && to == t.count {
		return t
	}
	return &FlatTok{Node: t.Node, Offset: t.Offset + from, Token: t.chars[from], count: to - from,
		chars: t.chars[from:to], Seq: t.Seq + from, blk: t.blk, txt: t.txt, deepening: t.deepening}
}

// units is the UTF-16 length of the first n characters of a run.
func (t *FlatTok) units(n int) int {
	u := 0
	for _, c := range t.chars[:n] {
		u += utf16.RuneLen(c.Char)
	}
	return u
}

// value writes the characters of a run.
func (t *FlatTok) value(b *strings.Builder) {
	for _, c := range t.chars {
		b.WriteRune(c.Char)
	}
}

// After is the RGA position right after this token.
func (t *FlatTok) After() *RGATreeSplitNodePos {
	// The node may have been split since the view was built (the block
	// index keeps the tokens of the blocks a change did not touch): name
	// the piece holding the token, as a view built now would, so that the
	// position is written the same whatever the view's history.
	node, at := t.Node, t.Node.id.offset+t.Offset
	for node.insNext != nil && node.insNext.id.createdAt.Compare(node.id.createdAt) == 0 &&
		node.insNext.id.offset <= at {
		node = node.insNext
	}
	return NewRGATreeSplitNodePos(node.id, at-node.id.offset+1)
}

// ID is the id of this token (its node's id plus its offset).
func (t *FlatTok) ID() *RGATreeSplitNodeID {
	return NewRGATreeSplitNodeID(t.Node.id.createdAt, t.Node.id.offset+t.Offset)
}

// FlatNode is a node of the view.
type FlatNode struct {
	Type     string
	Parent   *FlatNode
	Children []*FlatNode
	Level    FlatLevel

	// Implicit marks the text node of a text-only parent (no marker, not
	// virtual).
	Implicit bool

	// Marker is the open marker; nil for the root and for a virtual node.
	Marker *FlatTok

	// runs are the characters of a text node, as runs (see FlatTok), and
	// nChars how many there are.
	runs   []*FlatTok
	nChars int

	// last is the last token of the node's subtree (nil: none), or the run
	// it is the last character of.
	last *FlatTok

	// Col is a cell's column key ("" when none).
	Col string

	// Group are the markers folded into this node: markers that made the
	// same virtual node real concurrently.
	Group []*FlatTok

	// size is the node's Size once memoized (sized): a node never changes
	// once built, and views share the nodes of the blocks they share.
	size  int
	sized bool

	// next is the copy that replaced this text node in a later view (see
	// FlatTree.patchText).
	next *FlatNode
}

// registers are the attribute registers of the node, per key the latest of
// its marker and the markers folded into it (per-key LWW).
func (n *FlatNode) registers() map[string]*FlatAttr {
	if n.Marker == nil || n.Marker.Token.Marker == nil {
		return nil
	}
	out := map[string]*FlatAttr{}
	for _, tok := range append([]*FlatTok{n.Marker}, n.Group...) {
		for _, a := range tok.Token.Marker.Attrs {
			if cur, ok := out[a.Key]; !ok ||
				(a.UpdatedAt != nil && cur.UpdatedAt != nil && a.UpdatedAt.After(cur.UpdatedAt)) {
				out[a.Key] = a
			}
		}
	}
	return out
}

// attr is a live attribute of the node's marker.
func (n *FlatNode) attr(key string) (string, bool) {
	if a, ok := n.registers()[key]; ok && !a.Removed {
		return a.Value, true
	}
	return "", false
}

// IsText tells whether n is a text node.
func (n *FlatNode) IsText() bool { return n.Type == FlatTextType }

// Virtual tells whether n has no marker of its own (and is not the root).
func (n *FlatNode) Virtual() bool { return n.Marker == nil && n.Parent != nil && !n.Implicit }

// Value is the text of a text node.
func (n *FlatNode) Value() string {
	var b strings.Builder
	for _, r := range n.runs {
		r.value(&b)
	}
	return b.String()
}

// CharCount is the number of characters of a text node.
func (n *FlatNode) CharCount() int {
	return n.nChars
}

// CharAt is the k-th character of a text node.
func (n *FlatNode) CharAt(k int) *FlatTok {
	i, at := n.runOf(k)
	return n.runs[i].tokAt(at)
}

// runOf is the run of a text node the k-th character is in and where in
// it; for k at the end, the number of runs.
func (n *FlatNode) runOf(k int) (int, int) {
	for i, r := range n.runs {
		if k < r.count {
			return i, k
		}
		k -= r.count
	}
	return len(n.runs), 0
}

// addRun puts the characters of a run at the end of a text node.
func (n *FlatNode) addRun(r *FlatTok) {
	n.runs = append(n.runs, r)
	n.nChars += r.count
}

// unitsIn is the UTF-16 length of the characters [from, to) of a text
// node, read from them alone.
func (n *FlatNode) unitsIn(from, to int) int {
	i, at := n.runOf(from)
	u := 0
	for k := from; k < to; i, at = i+1, 0 {
		r := n.runs[i]
		end := min(r.count, at+to-k)
		for _, c := range r.chars[at:end] {
			u += utf16.RuneLen(c.Char)
		}
		k += end - at
	}
	return u
}

// units is the UTF-16 length of the first k characters of a text node.
func (n *FlatNode) units(k int) int {
	u := 0
	for _, r := range n.runs {
		if k <= r.count {
			return u + r.units(k)
		}
		u += r.units(r.count)
		k -= r.count
	}
	return u
}

// Attrs are the attributes of an element.
func (n *FlatNode) Attrs() map[string]string {
	if n.Marker == nil || n.Marker.Token.Marker == nil {
		return nil
	}
	out := map[string]string{}
	for k, a := range n.registers() {
		if a.Removed {
			continue
		}
		out[k] = a.Value
	}
	return out
}

// Size is the node's length in Tree indexes.
func (n *FlatNode) Size() int {
	if n.sized {
		return n.size
	}
	if n.IsText() {
		return n.units(n.nChars)
	}
	s := 0
	for _, c := range n.Children {
		s += c.Size()
	}
	if n.Parent != nil {
		s += 2
	}
	return s
}

// Path is the child-index path of n from the root.
func (n *FlatNode) Path() []int {
	var path []int
	for c := n; c.Parent != nil; c = c.Parent {
		path = append([]int{slices.Index(c.Parent.Children, c)}, path...)
	}
	return path
}

// Last is the last token of n's subtree (nil: none).
func (n *FlatNode) Last() *FlatTok {
	if n.last == nil {
		return nil
	}
	return n.last.lastTok()
}

// memoSizes memoizes the size of n and its subtree.
func memoSizes(n *FlatNode) int {
	s := 0
	if n.IsText() {
		s = n.Size()
	} else {
		for _, c := range n.Children {
			s += memoSizes(c)
		}
		if n.Parent != nil {
			s += 2
		}
	}
	n.size, n.sized = s, true
	return s
}

// FlatView is the Yorkie Tree view of a FlatTree.
type FlatView struct {
	Root *FlatNode

	// blocks are the top-level blocks of the view (see flatBlock); whole
	// tells that the view was built in one pass, its blocks holding no
	// nodes (a view the block index cannot update).
	blocks []*flatBlock
	whole  bool

	// head is the RGA head, for insertions before every token.
	head *RGATreeSplitNode[*FlatTokens]
}

// kids are the children of p, the view's own root's for a root: views
// share the top-level nodes of the blocks they share, whose parent is the
// root of the latest view.
func (v *FlatView) kids(p *FlatNode) []*FlatNode {
	if p.Parent == nil {
		return v.Root.Children
	}
	return p.Children
}

// FlatSchema is what the view corrects with, derived from the tree's rules
// by NewFlatSchema; nil corrects nothing. Accept[type] lists the
// children a type takes (missing: any); Atomic types take none; Default is
// the child a container is filled with; Required containers must hold one;
// Scoped containers take what was put inside them away with them.
type FlatSchema struct {
	Accept   map[string][]string
	Atomic   map[string]bool
	Default  map[string]string
	Required map[string]bool
	Scoped   map[string]bool

	// Grid names the row and cell types, and the table type if there is
	// one; nil: no grid.
	Grid *FlatGrid
}

// FlatGrid names the table types. Row and Cell are always named; Table may
// be empty, when no type is only a table (a block that is a table or a
// paragraph): a table is then a node that holds a row.
type FlatGrid struct{ Table, Row, Cell string }

// IsTable tells whether n is a table of the grid: of the table type when the
// grid names one, else a node holding a row.
func (g *FlatGrid) IsTable(n *FlatNode) bool {
	if g.Table != "" {
		return n.Type == g.Table
	}
	for _, c := range n.Children {
		if c.Type == g.Row {
			return true
		}
	}
	return false
}

// TextOnly tells whether a type takes text and nothing else (its content
// names only the text type, e.g. inline-text: "text*"). Its characters are
// its text node: they carry no text marker, and the view opens an implicit
// text node for them.
func (s *FlatSchema) TextOnly(typ string) bool {
	if s == nil {
		return false
	}
	list, ok := s.Accept[typ]
	return ok && len(list) == 1 && list[0] == FlatTextType
}

func (s *FlatSchema) accepts(parent, child string) bool {
	if s == nil {
		return true
	}
	if s.Atomic[parent] {
		return false
	}
	list, ok := s.Accept[parent]
	if !ok {
		return true
	}
	return slices.Contains(list, child)
}

// maxFlatWrapping is the most virtual nodes one wrapping fills in.
const maxFlatWrapping = 8

// wrapping is the shortest chain of types from parent down to one that
// takes child (nil when none). It searches the Accept graph breadth-first,
// as ProseMirror's findWrapping does: from each type its Default child
// first, then the types its Accept lists in schema order, so the default
// chain wins among chains of the same length. Text and atomic types wrap
// nothing.
func (s *FlatSchema) wrapping(parent, child string) []string {
	if s == nil {
		return nil
	}
	type step struct {
		typ    string
		prev   int
		length int
	}
	queue := []step{{typ: parent, prev: -1}}
	seen := map[string]bool{parent: true}
	for i := 0; i < len(queue); i++ {
		cur := queue[i]
		if cur.length == maxFlatWrapping {
			continue
		}
		var next []string
		if d, ok := s.Default[cur.typ]; ok {
			next = append(next, d)
		}
		next = append(next, s.Accept[cur.typ]...)
		for _, typ := range next {
			if seen[typ] || typ == FlatTextType || s.Atomic[typ] || !s.accepts(cur.typ, typ) {
				continue
			}
			seen[typ] = true
			queue = append(queue, step{typ: typ, prev: i, length: cur.length + 1})
			if !s.accepts(typ, child) {
				continue
			}
			var out []string
			for k := len(queue) - 1; k > 0; k = queue[k].prev {
				out = append(out, queue[k].typ)
			}
			slices.Reverse(out)
			return out
		}
	}
	return nil
}

func (s *FlatSchema) grid() *FlatGrid {
	if s == nil {
		return nil
	}
	return s.Grid
}

func cellOf(row *FlatNode, col string) *FlatNode {
	for _, c := range row.Children {
		if c.Col == col {
			return c
		}
	}
	return nil
}

// spanned tells whether a table holds a cell with a colspan or rowspan
// attribute; such a table is not padded.
func spanned(table *FlatNode) bool {
	for _, r := range table.Children {
		for _, c := range r.Children {
			for _, k := range []string{"colspan", "rowspan"} {
				if v, ok := c.attr(k); ok && v != "1" {
					return true
				}
			}
		}
	}
	return false
}

// padColumns gives a row without a cell for a live column an empty virtual
// cell there. Columns are ordered by how the rows order them.
func padColumns(n *FlatNode, g *FlatGrid) {
	for _, c := range n.Children {
		padColumns(c, g)
	}
	if !g.IsTable(n) || spanned(n) {
		return
	}
	var rows []*FlatNode
	for _, r := range n.Children {
		if r.Type == g.Row {
			rows = append(rows, r)
		}
	}
	order := colOrder(rows)
	for _, r := range rows {
		keyed := true
		for _, c := range r.Children {
			if c.Col == "" {
				keyed = false
			}
		}
		if !keyed {
			continue
		}
		for k, key := range order {
			if cellOf(r, key) != nil {
				continue
			}
			pos := len(r.Children)
			for _, later := range order[k+1:] {
				if c := cellOf(r, later); c != nil {
					pos = slices.Index(r.Children, c)
					break
				}
			}
			cell := &FlatNode{Type: g.Cell, Parent: r, Level: r.Level.Next(), Col: key}
			r.Children = slices.Insert(r.Children, pos, cell)
		}
	}
}

// colOrder merges the rows' column key orders into one.
func colOrder(rows []*FlatNode) []string {
	var order []string
	for _, r := range rows {
		at := 0
		for _, c := range r.Children {
			if c.Col == "" {
				continue
			}
			if k := slices.Index(order, c.Col); k < 0 {
				order = slices.Insert(order, at, c.Col)
				at++
			} else if k+1 > at {
				at = k + 1
			}
		}
	}
	return order
}

// LiveTokens lists the live tokens in order, each marker with its level in
// the tree (see flat_deepen.go). A run inserted under a scoped marker that
// is no longer live is left out with it.
func (t *FlatTree) LiveTokens() []*FlatTok {
	var out []*FlatTok
	live := map[string]bool{}
	t.walkDeepening(func(node *RGATreeSplitNode[*FlatTokens], i int, tok FlatToken, depth, after int) bool {
		if node.removedAt != nil || tok.Ghost || !t.scopeLive(node, live) {
			return true
		}
		ft := &FlatTok{Node: node, Offset: i, Token: tok, count: 1, Seq: len(out), deepening: after}
		if tok.Marker != nil {
			ft.Level = tok.Marker.level.Add(depth)
		}
		out = append(out, ft)
		return true
	})
	return out
}

// scopeLive tells whether the scoped marker a node was inserted under is
// live, remembering the answers in live.
func (t *FlatTree) scopeLive(node *RGATreeSplitNode[*FlatTokens], live map[string]bool) bool {
	sc := node.value.Scope
	if sc == nil {
		return true
	}
	key := sc.key()
	ok, found := live[key]
	if !found {
		n := t.rgaTreeSplit.FindNode(sc)
		ok = n != nil && n.removedAt == nil && n.value != nil &&
			n.id.createdAt.Compare(sc.createdAt) == 0 && t.FindMarker(sc) != nil
		live[key] = ok
	}
	return ok
}

// FlatView builds the Yorkie Tree view with the given root type from
// scratch in one pass, corrected with the tree's schema (none: not
// corrected): an atomic element takes no children, a token whose parent
// cannot take it goes under the nearest open ancestor that can (directly or
// through the shortest wrapping, filled with virtual nodes), and a required
// container left empty gets its default child. View gives the same view,
// kept by the block index.
func (t *FlatTree) FlatView(rootType string) *FlatView {
	return t.buildWhole(t.collectAll(), rootType)
}

// buildWhole builds the view of the blocks' tokens in one pass.
func (t *FlatTree) buildWhole(blocks []*flatBlock, rootType string) *FlatView {
	root := &FlatNode{Type: rootType}
	b := newFlatBuilder(t.schema, root)
	for _, bl := range blocks {
		for _, tok := range bl.toks {
			b.add(tok)
		}
	}
	if g := t.schema.grid(); g != nil {
		padColumns(root, g)
	}
	if t.schema != nil {
		fillRequired(root, t.schema)
	}
	memoSizes(root)
	return &FlatView{Root: root, blocks: blocks, whole: true, head: t.rgaTreeSplit.InitialHead()}
}

// flatBuilder builds the nodes of live tokens given in order under a root.
type flatBuilder struct {
	schema       *FlatSchema
	root         *FlatNode
	stack        []*FlatNode
	materialized map[flatIdentity]*FlatNode

	// coupled tells that a node depends on tokens other than the ones
	// given: a cell with a column key directly under the root (two cells
	// of one column in one parent fold), or a node at a level the root's
	// children do not close (a marker at level 0 or less in the tree).
	coupled bool
}

func newFlatBuilder(schema *FlatSchema, root *FlatNode) *flatBuilder {
	return &flatBuilder{schema: schema, root: root, stack: []*FlatNode{root}}
}

func (b *flatBuilder) top() *FlatNode { return b.stack[len(b.stack)-1] }

func (b *flatBuilder) mark(tok *FlatTok) {
	for _, n := range b.stack {
		n.last = tok
	}
}

// place finds where a node of type typ goes: it trims the stack to the
// nearest open ancestor that takes it, directly or through the shortest
// wrapping (filled with virtual nodes), and returns the parent. A list
// item or a table cell left where nothing takes it gets its list or its
// table and row back this way.
func (b *flatBuilder) place(typ string) *FlatNode {
	for k := len(b.stack) - 1; k >= 0; k-- {
		anc := b.stack[k]
		if anc.IsText() {
			continue
		}
		if b.schema.accepts(anc.Type, typ) {
			b.stack = b.stack[:k+1]
			return anc
		}
		if ch := b.schema.wrapping(anc.Type, typ); ch != nil {
			b.stack = b.stack[:k+1]
			p := anc
			for _, c := range ch {
				n := &FlatNode{Type: c, Parent: p, Level: p.Level.Next()}
				p.Children = append(p.Children, n)
				b.stack = append(b.stack, n)
				p = n
			}
			return p
		}
	}
	// nothing takes it: under the innermost open element
	for len(b.stack) > 1 && b.top().IsText() {
		b.stack = b.stack[:len(b.stack)-1]
	}
	return b.top()
}

// add puts the next token in, or the next run of characters.
func (b *flatBuilder) add(tok *FlatTok) {
	schema := b.schema
	if m := tok.Token.Marker; m != nil {
		// A marker that made the same virtual node real as an open one
		// opens nothing. The stack stays: the markers after it fold the
		// same way, and one that does not is placed by its level.
		id, isMat := m.identity(tok.Level)
		if isMat {
			if ex := b.materialized[id]; ex != nil && slices.Contains(b.stack, ex) {
				ex.Group = append(ex.Group, tok)
				b.mark(tok)
				return
			}
		}
		if tok.Level.Compare(IntLevel(0)) <= 0 {
			b.coupled = true
		}
		for len(b.stack) > 1 && b.top().Level.Compare(tok.Level) >= 0 {
			b.stack = b.stack[:len(b.stack)-1]
		}
		parent := b.place(m.Type)
		n := &FlatNode{Type: m.Type, Parent: parent, Level: tok.Level, Marker: tok}
		if g := schema.grid(); g != nil && m.Type == g.Cell {
			n.Col = m.ColKey
			// Two cells of one column in one row (a virtual cell made
			// real twice): the later one opens nothing.
			if n.Col != "" {
				if parent == b.root {
					b.coupled = true
				}
				if same := cellOf(parent, n.Col); same != nil {
					b.stack = append(b.stack, same)
					b.mark(tok)
					return
				}
			}
		}
		parent.Children = append(parent.Children, n)
		if isMat {
			if b.materialized == nil {
				b.materialized = map[flatIdentity]*FlatNode{}
			}
			b.materialized[id] = n
		}
		if schema == nil || !schema.Atomic[m.Type] {
			b.stack = append(b.stack, n)
		} else {
			n.last = tok // an atomic element is its own marker
		}
		b.mark(tok)
		return
	}
	parent := b.top()
	if !parent.IsText() {
		// a text-only parent's characters are its text node (no marker)
		implicit := parent.Parent != nil && schema.TextOnly(parent.Type)
		if !implicit {
			parent = b.place(FlatTextType)
		}
		n := &FlatNode{Type: FlatTextType, Parent: parent, Level: parent.Level.Next(), Implicit: implicit}
		parent.Children = append(parent.Children, n)
		b.stack = append(b.stack, n)
		parent = n
	}
	parent.addRun(tok)
	tok.txt = parent
	b.mark(tok)
}

// fillRequired gives every required container left empty in n's subtree
// its default children, as virtual nodes.
func fillRequired(n *FlatNode, schema *FlatSchema) {
	for _, c := range n.Children {
		fillRequired(c, schema)
	}
	if n.IsText() || len(n.Children) > 0 || !schema.Required[n.Type] {
		return
	}
	p := n
	for range 8 {
		d, ok := schema.Default[p.Type]
		if !ok {
			break
		}
		c := &FlatNode{Type: d, Parent: p, Level: p.Level.Next()}
		p.Children = append(p.Children, c)
		if !schema.Required[d] {
			break
		}
		p = c
	}
}

// ToXML is the XML of the view, in the format of Tree.ToXML.
func (v *FlatView) ToXML() string {
	var b strings.Builder
	var walk func(n *FlatNode)
	walk = func(n *FlatNode) {
		if n.IsText() {
			b.WriteString(n.Value())
			return
		}
		b.WriteString("<" + n.Type)
		if attrs := n.Attrs(); len(attrs) > 0 {
			keys := make([]string, 0, len(attrs))
			for k := range attrs {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				fmt.Fprintf(&b, ` %s="%s"`, k, EscapeString(attrs[k]))
			}
		}
		b.WriteString(">")
		for _, c := range n.Children {
			walk(c)
		}
		b.WriteString("</" + n.Type + ">")
	}
	walk(v.Root)
	return b.String()
}

// Len is the length of the root's content in Tree indexes.
func (v *FlatView) Len() int { return v.Root.Size() }

// FlatGap is where a Tree index falls: inside a text node at a character
// offset, or between the children of an element.
type FlatGap struct {
	Parent *FlatNode

	// Child is the child offset in Parent when Text is nil.
	Child int

	// Text and Offset locate the gap inside a text node.
	Text   *FlatNode
	Offset int
}

// GapAt resolves a Tree index. At a boundary between a text node and the
// next child the text node (its end) is chosen, and so is the start of a text
// node right after an element: the gap where text goes in.
func (v *FlatView) GapAt(index int) (*FlatGap, error) {
	return v.gapAt(index, false)
}

// GapAtEnd resolves the end of a range. At a boundary between an element and
// the text node after it, the gap after the element is chosen: a range that
// ends there does not reach into that text node (its marker stays).
func (v *FlatView) GapAtEnd(index int) (*FlatGap, error) {
	return v.gapAt(index, true)
}

func (v *FlatView) gapAt(index int, end bool) (*FlatGap, error) {
	if index < 0 || index > v.Len() {
		return nil, fmt.Errorf("%w: %d", ErrFlatIndexOutOfRange, index)
	}
	bad := false
	var locate func(n *FlatNode, idx int) *FlatGap
	locate = func(n *FlatNode, idx int) *FlatGap {
		pos := 0
		for i, c := range n.Children {
			if c.IsText() {
				l := c.Size()
				if end && idx == pos && i > 0 && !n.Children[i-1].IsText() {
					return &FlatGap{Parent: n, Child: i}
				}
				if idx >= pos && idx <= pos+l {
					k, ok := charIndexOf(c, idx-pos)
					if !ok {
						bad = true
					}
					return &FlatGap{Parent: n, Text: c, Offset: k}
				}
				pos += l
				continue
			}
			if idx == pos {
				return &FlatGap{Parent: n, Child: i}
			}
			s := c.Size()
			if idx < pos+s {
				return locate(c, idx-pos-1)
			}
			pos += s
		}
		return &FlatGap{Parent: n, Child: len(n.Children)}
	}
	g := locate(v.Root, index)
	if bad {
		return nil, fmt.Errorf("%w: %d is inside a surrogate pair", ErrFlatIndexOutOfRange, index)
	}
	return g, nil
}

// charIndexOf maps a UTF-16 offset in a text node to a character index
// (false: the offset is inside a surrogate pair).
func charIndexOf(n *FlatNode, units int) (int, bool) {
	u, k := 0, 0
	for _, r := range n.runs {
		for _, c := range r.chars {
			if u >= units {
				return k, u == units
			}
			u += utf16.RuneLen(c.Char)
			k++
		}
	}
	return k, u == units
}

// TokBefore is the last live token before the subtree of n (nil: none).
func (v *FlatView) TokBefore(n *FlatNode) *FlatTok {
	first := v.FirstTok(n)
	if first == nil {
		// an empty virtual node: the last token before it is the one before
		// its next sibling, or its parent's last one
		return v.lastOfPrefix(n)
	}
	if first.Seq > 0 {
		return first.blk.tokAt(first.Seq - 1)
	}
	for k := v.blockIndex(first.blk) - 1; k >= 0; k-- {
		if toks := v.blocks[k].toks; len(toks) > 0 {
			return toks[len(toks)-1].lastTok()
		}
	}
	return nil
}

// blockIndex is the index of b in the view's blocks (-1: none). The
// blocks of the latest view are in the order of their starts.
func (v *FlatView) blockIndex(b *flatBlock) int {
	i := sort.Search(len(v.blocks), func(i int) bool { return v.blocks[i].start >= b.start })
	if i < len(v.blocks) && v.blocks[i] == b {
		return i
	}
	return slices.Index(v.blocks, b)
}

// FirstTok is the first live token of the subtree of n (nil: none).
func (v *FlatView) FirstTok(n *FlatNode) *FlatTok {
	if n.Marker != nil {
		return n.Marker
	}
	if len(n.runs) > 0 {
		return n.runs[0].tokAt(0)
	}
	for _, c := range n.Children {
		if t := v.FirstTok(c); t != nil {
			return t
		}
	}
	return nil
}

func (v *FlatView) lastOfPrefix(n *FlatNode) *FlatTok {
	p := n.Parent
	if p == nil {
		return nil
	}
	kids := v.kids(p)
	i := slices.Index(kids, n)
	for j := i - 1; j >= 0; j-- {
		if kids[j].last != nil {
			return kids[j].Last()
		}
	}
	if p.Marker != nil {
		return p.Marker
	}
	return v.lastOfPrefix(p)
}

// Anchor is the last live token before the gap (nil: before every token).
func (v *FlatView) Anchor(g *FlatGap) *FlatTok {
	if g.Text != nil {
		if g.Offset > 0 {
			return g.Text.CharAt(g.Offset - 1)
		}
		if g.Text.Marker != nil {
			return g.Text.Marker
		}
		return v.TokBefore(g.Text)
	}
	if g.Child == 0 {
		if g.Parent.Marker != nil {
			return g.Parent.Marker
		}
		if g.Parent.Parent == nil {
			return nil
		}
		return v.TokBefore(g.Parent)
	}
	prev := g.Parent.Children[g.Child-1]
	if prev.last != nil {
		return prev.Last()
	}
	return v.lastOfPrefix(prev)
}

// PosAfter is the RGA position right after tok (the head when nil).
func (v *FlatView) PosAfter(tok *FlatTok) *RGATreeSplitNodePos {
	if tok == nil {
		return NewRGATreeSplitNodePos(v.head.id, 0)
	}
	return tok.After()
}

// Deepening is the deepening of a token other than a materialized marker
// inserted right after tok (before every token when nil), as the walk that
// built the view found it (see FlatTree.Deepening).
func (v *FlatView) Deepening(tok *FlatTok) int {
	if tok == nil {
		return 0
	}
	return tok.deepening
}

// IndexOf is the Tree index right before n's open tag (or its first
// character for a text node).
func (v *FlatView) IndexOf(n *FlatNode) int {
	idx := 0
	for c := n; c.Parent != nil; c = c.Parent {
		for _, s := range v.kids(c.Parent) {
			if s == c {
				break
			}
			idx += s.Size()
		}
		if c.Parent.Parent != nil {
			idx++
		}
	}
	return idx
}

// Walk visits every node in document order.
func (v *FlatView) Walk(fn func(n *FlatNode)) {
	var walk func(n *FlatNode)
	walk = func(n *FlatNode) {
		fn(n)
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(v.Root)
}

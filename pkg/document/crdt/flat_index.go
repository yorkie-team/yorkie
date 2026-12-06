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

// The block index keeps the view of a FlatTree by top-level block, so a
// change rebuilds only the blocks it touched instead of the whole view.
//
//   - A block is the run of RGA units from a block-start marker (or the
//     start of the line) to the next one: its live tokens and the nodes
//     they build. A block-start marker is at level 1 or less in the tree
//     (its stored level plus the deepening it lies in) and was not made for
//     a virtual node: such a marker closes every open node, so the block
//     builds alone from the root. A materialized marker does not start a
//     block, since it may fold into a node of the block before (one
//     identity).
//   - A block keeps the deepening extents open at its start (the state the
//     walk carries from token to token, see flat_deepen.go), so it builds
//     alone with the levels the whole walk gives.
//   - A change records the ids of the tokens it touched (FlatTree.dirty);
//     the next view turns them into units, rebuilds the blocks they fall
//     in and the one before, and keeps the other blocks' nodes. A change
//     that puts in, removes or brings back a deepening marker, or touches
//     its DeepenEnd, records the extent [marker, DeepenEnd], so the blocks
//     it spans are rebuilt. The rebuild stops at a kept block whose first
//     token, unit and deepening state are the ones it had; otherwise it
//     goes on.
//   - A view the index cannot keep (a node that depends on other blocks,
//     see flatBuilder.coupled; a root that is a table) is built in one pass
//     and rebuilt so on every change.
//
// Check mode (FLAT_VIEW_CHECK=1 or SetFlatViewCheck) compares every view
// the index gives with a view built from scratch in one pass.

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
)

// flatBlock is a top-level block of the view.
type flatBlock struct {
	// start is the unit (the index in the RGA's live content, dead scopes
	// and ghost characters included) the block starts at; len the units it
	// spans. toks are its live tokens, characters by runs (see FlatTok),
	// each with the index of its (first) token (Seq).
	start, len int
	toks       []*FlatTok
	nodes      []*FlatNode

	// ext are the scopes of runs in the block whose marker is outside it,
	// by id key, with whether they were live when it was built.
	ext map[string]flatScope

	// first is the id of the marker that starts the block (nil: the start
	// of the line).
	first *RGATreeSplitNodeID

	// deep is the deepening state before the block's first unit.
	deep flatDeepening

	// coupled tells that its nodes depend on other blocks (see
	// flatBuilder.coupled).
	coupled bool
}

// count is the number of live tokens of the block.
func (b *flatBlock) count() int {
	if len(b.toks) == 0 {
		return 0
	}
	last := b.toks[len(b.toks)-1]
	return last.Seq + last.count
}

// entry is the index in toks of what holds the token of index seq (the
// number of entries for seq at the end).
func (b *flatBlock) entry(seq int) int {
	i := sort.Search(len(b.toks), func(i int) bool { return b.toks[i].Seq > seq }) - 1
	if i < 0 || seq >= b.toks[i].Seq+b.toks[i].count {
		return len(b.toks)
	}
	return i
}

// tokAt is the token of index seq.
func (b *flatBlock) tokAt(seq int) *FlatTok {
	e := b.toks[b.entry(seq)]
	return e.tokAt(seq - e.Seq)
}

// renumber gives the entries of b from i on their indexes and the block.
func (b *flatBlock) renumber(i int) {
	seq := 0
	if i > 0 {
		seq = b.toks[i-1].Seq + b.toks[i-1].count
	}
	for _, x := range b.toks[i:] {
		x.Seq, x.blk = seq, b
		seq += x.count
	}
}

// flatScope is a scope a block's run lies in and whether it was live.
type flatScope struct {
	id   *RGATreeSplitNodeID
	live bool
}

// flatViewCache is the view a FlatTree last gave, with what it was built
// for.
type flatViewCache struct {
	schema   *FlatSchema
	rootType string
	view     *FlatView
	total    int
}

// maxFlatDirty is how many token ids a tree records before it asks for a
// whole rebuild instead.
const maxFlatDirty = 4096

// flatBlockStart tells whether a marker at the given level in the tree
// starts a block.
func flatBlockStart(m *FlatMarker, level FlatLevel) bool {
	return m.Materialized == nil && level.Compare(IntLevel(1)) <= 0
}

// FlatIndexCounts is what the block index did.
type FlatIndexCounts struct {
	// Incremental and Full count the views the index updated and the ones
	// it built from scratch; Reasons why it built from scratch, Notes what
	// an update did beyond the touched blocks.
	Incremental   int            `json:"incremental"`
	Full          int            `json:"full"`
	Reasons       map[string]int `json:"reasons"`
	Notes         map[string]int `json:"notes"`
	RebuiltBlocks int            `json:"rebuiltBlocks"`

	// FastText counts the views made by patching one text node.
	FastText int `json:"fastText"`

	// Rows counts the views made by rebuilding table rows only, RowBail
	// why that gave up.
	Rows    int            `json:"rows"`
	RowBail map[string]int `json:"rowBail"`

	// Checked and Mismatches count the views compared with a one-pass
	// build in check mode and the ones that differed; Example is the first.
	Checked    int    `json:"checked"`
	Mismatches int    `json:"mismatches"`
	Example    string `json:"example,omitempty"`
}

var (
	flatIndexMu     sync.Mutex
	flatIndexCounts = FlatIndexCounts{Reasons: map[string]int{}, Notes: map[string]int{}, RowBail: map[string]int{}}
	flatViewCheck   = os.Getenv("FLAT_VIEW_CHECK") != ""
)

// FlatIndexStats returns what the block index did since the last reset.
func FlatIndexStats() FlatIndexCounts {
	flatIndexMu.Lock()
	defer flatIndexMu.Unlock()
	c := flatIndexCounts
	c.Reasons, c.Notes, c.RowBail = maps.Clone(c.Reasons), maps.Clone(c.Notes), maps.Clone(c.RowBail)
	return c
}

// ResetFlatIndexStats starts the counts over.
func ResetFlatIndexStats() {
	flatIndexMu.Lock()
	defer flatIndexMu.Unlock()
	flatIndexCounts = FlatIndexCounts{Reasons: map[string]int{}, Notes: map[string]int{}, RowBail: map[string]int{}}
}

// SetFlatViewCheck turns check mode on or off (see the note above).
func SetFlatViewCheck(on bool) {
	flatIndexMu.Lock()
	defer flatIndexMu.Unlock()
	flatViewCheck = on
}

func isFlatViewCheck() bool {
	flatIndexMu.Lock()
	defer flatIndexMu.Unlock()
	return flatViewCheck
}

func countFlatIndex(f func(c *FlatIndexCounts)) {
	flatIndexMu.Lock()
	defer flatIndexMu.Unlock()
	f(&flatIndexCounts)
}

func flatIndexReason(r string) {
	countFlatIndex(func(c *FlatIndexCounts) { c.Reasons[r]++ })
}

func flatIndexNote(r string) {
	countFlatIndex(func(c *FlatIndexCounts) { c.Notes[r]++ })
}

// View is the Yorkie Tree view of the tree (see FlatView for what it is),
// kept by the block index.
func (t *FlatTree) View() *FlatView {
	rootType := t.RootType()
	c := t.view
	if c == nil {
		flatIndexReason("first view")
	} else if c.schema != t.schema || c.rootType != rootType {
		flatIndexReason("schema")
	} else if !t.dirtyAll && len(t.dirty) == 0 && t.rgaTreeSplit.treeByIndex.Len() == c.total {
		return c.view
	} else if v := t.updateView(c, rootType); v != nil {
		countFlatIndex(func(c *FlatIndexCounts) { c.Incremental++ })
		t.keepView(v, rootType)
		t.checkView(v, rootType)
		return v
	}
	countFlatIndex(func(c *FlatIndexCounts) { c.Full++ })
	v := t.buildView(rootType)
	t.keepView(v, rootType)
	t.checkView(v, rootType)
	return v
}

// keepView caches v and starts recording changes over.
func (t *FlatTree) keepView(v *FlatView, rootType string) {
	t.view = &flatViewCache{schema: t.schema, rootType: rootType, view: v,
		total: t.rgaTreeSplit.treeByIndex.Len()}
	t.dirty, t.dirtyAll, t.hints = t.dirty[:0], false, t.hints[:0]
}

// buildView builds the view from scratch, block by block, or in one pass
// when its blocks cannot be kept apart.
func (t *FlatTree) buildView(rootType string) *FlatView {
	blocks := t.collectAll()
	for _, b := range blocks {
		t.buildBlock(b, rootType)
	}
	if v := t.assemble(blocks, rootType); v != nil {
		return v
	}
	return t.buildWhole(blocks, rootType)
}

// buildBlock builds the nodes of a block's tokens under a root of their
// own, corrected as a whole view is.
func (t *FlatTree) buildBlock(b *flatBlock, rootType string) {
	schema := t.schema
	root := &FlatNode{Type: rootType}
	bl := newFlatBuilder(schema, root)
	for _, tok := range b.toks {
		bl.add(tok)
	}
	if g := schema.grid(); g != nil {
		for _, n := range root.Children {
			padColumns(n, g)
		}
	}
	if schema != nil {
		for _, n := range root.Children {
			fillRequired(n, schema)
		}
	}
	for _, n := range root.Children {
		memoSizes(n)
	}
	b.nodes, b.coupled = root.Children, bl.coupled
}

// assemble makes the view of built blocks: a root holding their nodes. It
// is nil when a block is coupled or the root is a table (padded across
// blocks).
func (t *FlatTree) assemble(blocks []*flatBlock, rootType string) *FlatView {
	n := 0
	for _, b := range blocks {
		if b.coupled {
			flatIndexNote("coupled block")
			return nil
		}
		n += len(b.nodes)
	}
	root := &FlatNode{Type: rootType, Children: make([]*FlatNode, 0, n)}
	size := 0
	for _, b := range blocks {
		for _, c := range b.nodes {
			c.Parent = root
			root.Children = append(root.Children, c)
			size += c.Size()
		}
	}
	if g := t.schema.grid(); g != nil && g.IsTable(root) {
		flatIndexNote("table root")
		return nil
	}
	for i := len(blocks) - 1; i >= 0 && root.last == nil; i-- {
		if toks := blocks[i].toks; len(toks) > 0 {
			root.last = toks[len(toks)-1]
		}
	}
	if t.schema != nil && len(root.Children) == 0 && t.schema.Required[rootType] {
		fillRequired(root, t.schema)
		size = 0
		for _, c := range root.Children {
			size += memoSizes(c)
		}
	}
	root.size, root.sized = size, true
	return &FlatView{Root: root, blocks: blocks, head: t.rgaTreeSplit.InitialHead()}
}

// updateView is the view after the changes the tree recorded, rebuilding
// the blocks they touched, or nil when it cannot tell them.
func (t *FlatTree) updateView(c *flatViewCache, rootType string) *FlatView {
	if r := t.unindexable(c); r != "" {
		flatIndexReason(r)
		return nil
	}
	rga := t.rgaTreeSplit
	total := rga.treeByIndex.Len()
	delta := total - c.total
	blocks := c.view.blocks
	// a characters-only edit inside one text node: patch it
	if len(t.hints) == 1 && t.hints[0] != nil && len(t.dirty) == t.hints[0].dirtyLen {
		if v := t.patchText(c.view, t.hints[0], delta, total, rootType); v != nil {
			countFlatIndex(func(c *FlatIndexCounts) { c.FastText++ })
			return v
		}
	}
	lo, hi, ok := t.dirtyUnits(total)
	if !ok {
		flatIndexReason("position")
		return nil
	}
	a := sort.Search(len(blocks), func(i int) bool { return blocks[i].start > lo }) - 1
	a = max(0, a-1)
	j := len(blocks)
	for i := a + 1; i < len(blocks); i++ {
		if blocks[i].start+delta > hi {
			j = i
			break
		}
	}
	// a scope outside a kept block that changed: rebuild it all
	if !t.scopesKept(blocks[:a]) || !t.scopesKept(blocks[j:]) {
		flatIndexReason("outside scope")
		return nil
	}
	// a change inside one table: rebuild its rows only
	if v := t.updateRows(c.view, lo, hi, delta, rootType); v != nil {
		return v
	}
	for {
		// The rebuild stops at the first kept block whose first token is
		// at the unit it had (moved by the change) with the deepening state
		// it had; past one that is not, the next one is tried.
		k := j
		stop := func(u int, id *RGATreeSplitNodeID, d *flatDeepening) bool {
			for k < len(blocks) && blocks[k].start+delta < u {
				k++
			}
			if k >= len(blocks) || blocks[k].start+delta != u || !blocks[k].first.Equal(id) {
				return false
			}
			if !d.equal(&blocks[k].deep) {
				flatIndexNote("deepening state")
				k++
				return false
			}
			return true
		}
		var res []*flatBlock
		var stopped bool
		if a == 0 {
			res, _, stopped = t.collect(rga.initialHead.next, 0, 0, flatDeepening{}, stop, nil)
		} else {
			node, off, err := t.unitAt(blocks[a].start)
			if err != nil {
				flatIndexReason("position")
				return nil
			}
			res, _, stopped = t.collect(node, off, blocks[a].start, blocks[a].deep.clone(), stop, nil)
		}
		// the first token there no longer starts a block: start one earlier
		if a > 0 && len(res) > 0 && res[0].first == nil && len(res[0].toks) > 0 {
			a--
			flatIndexNote("merged into the block before")
			continue
		}
		if !stopped && j < len(blocks) {
			flatIndexNote("rebuilt to the end")
		}
		for _, b := range res {
			t.buildBlock(b, rootType)
		}
		countFlatIndex(func(c *FlatIndexCounts) { c.RebuiltBlocks += len(res) })
		if !stopped {
			k = len(blocks)
		}
		v := t.replaceBlocks(c.view, a, k, res, delta, rootType)
		if v == nil {
			flatIndexReason("coupled")
		}
		return v
	}
}

// unindexable tells why the kept view cannot be updated by block ("": it
// can).
func (t *FlatTree) unindexable(c *flatViewCache) string {
	switch {
	case t.dirtyAll:
		return "too many changes"
	case c.view.whole:
		return "one-pass view"
	case len(t.dirty) == 0:
		return "unrecorded change"
	case len(c.view.blocks) == 0:
		return "empty"
	}
	return ""
}

// replaceBlocks is the view of base with its blocks [a, k) replaced by
// res, the blocks from k moved by delta units.
func (t *FlatTree) replaceBlocks(base *FlatView, a, k int, res []*flatBlock, delta int, rootType string) *FlatView {
	blocks := base.blocks
	next := make([]*flatBlock, 0, a+len(res)+len(blocks)-k)
	next = append(append(next, blocks[:a]...), res...)
	next = append(next, blocks[k:]...)
	v := t.splice(base, next, a, k, res, rootType)
	if v == nil {
		if v = t.assemble(next, rootType); v == nil {
			return nil
		}
	}
	// commit: the kept blocks after the change moved by it
	for _, b := range blocks[k:] {
		b.start += delta
	}
	return v
}

// splice is the view whose root children are base's with the nodes of its
// blocks [a, k) replaced by the nodes of res: two copies and the sizes of
// the nodes in the window, where assemble touches every top-level node.
// It is nil when base's root does not hold exactly its blocks' nodes or
// assemble has more to do (a root that may be a table or empty).
func (t *FlatTree) splice(base *FlatView, next []*flatBlock, a, k int, res []*flatBlock, rootType string) *FlatView {
	blocks := base.blocks
	if base.whole || base.Root.Type != rootType {
		return nil
	}
	g := t.schema.grid()
	s, w, total := 0, 0, 0
	for i, b := range blocks {
		switch {
		case i < a:
			s += len(b.nodes)
		case i < k:
			w += len(b.nodes)
		}
		total += len(b.nodes)
	}
	e := s + w
	bc := base.Root.Children
	if total != len(bc) {
		return nil
	}
	size := base.Root.Size()
	at := s
	for i := a; i < k; i++ {
		for _, n := range blocks[i].nodes {
			if bc[at] != n {
				return nil
			}
			size -= n.Size()
			at++
		}
	}
	fresh := 0
	for _, b := range res {
		if b.coupled {
			return nil
		}
		for _, n := range b.nodes {
			if g != nil && g.Table == "" && n.Type == g.Row {
				return nil
			}
			fresh++
		}
	}
	if len(bc)-w+fresh == 0 {
		return nil
	}
	root := &FlatNode{Type: rootType, Children: make([]*FlatNode, 0, len(bc)-w+fresh)}
	root.Children = append(root.Children, bc[:s]...)
	for _, b := range res {
		for _, n := range b.nodes {
			n.Parent = root
			root.Children = append(root.Children, n)
			size += n.Size()
		}
	}
	root.Children = append(root.Children, bc[e:]...)
	root.size, root.sized = size, true
	for i := len(next) - 1; i >= 0 && root.last == nil; i-- {
		if toks := next[i].toks; len(toks) > 0 {
			root.last = toks[len(toks)-1]
		}
	}
	return &FlatView{Root: root, blocks: next, head: t.rgaTreeSplit.InitialHead()}
}

// dirtyUnits is the range of units the recorded ids are at (false: an id
// the line does not hold). For each id it takes the token's own place and
// the place right after the token before it in its insertion: at the first
// token of a split piece the two can be far apart (the piece before it is
// where the split left it, maybe in another block), so the second alone
// misses the token's block.
func (t *FlatTree) dirtyUnits(total int) (int, int, bool) {
	lo, hi := total, -1
	for _, id := range t.dirty {
		for _, left := range []bool{false, true} {
			idx, err := t.rgaTreeSplit.posToIndex(id, left)
			if err != nil {
				return 0, 0, false
			}
			lo, hi = min(lo, idx), max(hi, idx)
		}
	}
	return lo, hi, true
}

// scopesKept tells whether the scopes outside the blocks their runs lie in
// are as live as when the blocks were built.
func (t *FlatTree) scopesKept(blocks []*flatBlock) bool {
	live := map[string]bool{}
	for _, b := range blocks {
		for key, sc := range b.ext {
			if t.scopeLiveID(sc.id, key, live) != sc.live {
				return false
			}
		}
	}
	return true
}

// unitAt is where the token at the given unit is.
func (t *FlatTree) unitAt(unit int) (*RGATreeSplitNode[*FlatTokens], int, error) {
	splayNode, off, err := t.rgaTreeSplit.treeByIndex.FindForText(unit)
	if err != nil {
		return nil, 0, err
	}
	if splayNode == nil {
		return nil, 0, fmt.Errorf("flat tree: no unit %d", unit)
	}
	node := splayNode.Value()
	// The nodes passed on the way (removed ones, the end of the node
	// before) lie before the unit: the state kept at it holds them.
	for node != nil && (node.removedAt != nil || node.value == nil || off >= len(node.value.Tokens)) {
		node, off = node.next, 0
	}
	if node == nil {
		return nil, 0, fmt.Errorf("flat tree: no unit %d", unit)
	}
	return node, off, nil
}

// collectAll reads the whole line into blocks.
func (t *FlatTree) collectAll() []*flatBlock {
	if t.deepens || !t.deepensKnown {
		t.deepenEnds = map[string][]*RGATreeSplitNodeID{}
	}
	blocks, _, _ := t.collect(t.rgaTreeSplit.initialHead.next, 0, 0, flatDeepening{}, nil, nil)
	return blocks
}

// collect reads the line from token off of node, the given unit, with the
// given deepening state (the walk's before that token) into blocks of live
// tokens (a run in a dead scope and ghost characters take units but no
// tokens). It stops before a block-start marker, or the marker of id
// stopAt (a row), for which stop says so, and returns the unit it ended at
// and whether it stopped.
func (t *FlatTree) collect(
	node *RGATreeSplitNode[*FlatTokens],
	off, unit int,
	d flatDeepening,
	stop func(u int, id *RGATreeSplitNodeID, d *flatDeepening) bool,
	stopAt *RGATreeSplitNodeID,
) ([]*flatBlock, int, bool) {
	c := &flatCollector{t: t, d: d, u: unit, stop: stop, stopAt: stopAt, live: map[string]bool{},
		whole: unit == 0 && stop == nil}
	for ; node != nil; node, off = node.next, 0 {
		if node.value != nil && c.node(node, off) {
			return c.finish(), c.u, true
		}
	}
	if c.whole && !t.deepensKnown {
		t.deepensKnown, t.deepens = true, c.seen
	}
	return c.finish(), c.u, false
}

// flatCollector is the state of collect.
type flatCollector struct {
	t      *FlatTree
	d      flatDeepening
	u      int
	stop   func(u int, id *RGATreeSplitNodeID, d *flatDeepening) bool
	stopAt *RGATreeSplitNodeID
	blocks []*flatBlock
	cur    *flatBlock

	// toks are the tokens of every block read, each block's a part of it
	// from its first (at), and seq the number of tokens of the current
	// block. A character next to the run before it in one insertion, with
	// the same deepening after it, joins the run.
	toks []*FlatTok
	at   int
	seq  int

	// own are the scoped markers of the current block, live the scopes
	// known live or dead.
	own  map[string]bool
	live map[string]bool

	// whole tells that the collector reads the whole line, seen that it
	// met a deepening marker.
	whole, seen bool
}

func (c *flatCollector) begin(first *RGATreeSplitNodeID) {
	c.seal()
	c.cur = &flatBlock{start: c.u, first: first, deep: c.d.clone()}
	c.blocks = append(c.blocks, c.cur)
	c.own = nil
	c.seq = 0
}

// seal gives the current block its tokens.
func (c *flatCollector) seal() {
	if c.cur != nil {
		c.cur.toks = c.toks[c.at:len(c.toks):len(c.toks)]
		c.at = len(c.toks)
	}
}

// finish seals the last block and sets the units each block spans.
func (c *flatCollector) finish() []*flatBlock {
	c.seal()
	return finishBlocks(c.blocks, c.u)
}

// inScope records that the current block has a run in the given scope.
func (c *flatCollector) inScope(key string, id *RGATreeSplitNodeID, live bool) {
	if key == "" || c.own[key] {
		return
	}
	if c.cur.ext == nil {
		c.cur.ext = map[string]flatScope{}
	}
	c.cur.ext[key] = flatScope{id: id, live: live}
}

// node reads the tokens of node from off; true: it stopped.
func (c *flatCollector) node(node *RGATreeSplitNode[*FlatTokens], off int) bool {
	tokens := node.value.Tokens
	removed := node.removedAt != nil
	dead, scope := false, ""
	if !removed && node.value.Scope != nil {
		scope = node.value.Scope.key()
		dead = !c.t.scopeLiveID(node.value.Scope, scope, c.live)
	}
	for i := off; i < len(tokens); i++ {
		tok := tokens[i]
		depth := c.d.depth(tok.Marker)
		if m := tok.Marker; m != nil && m.DeepenEnd != nil {
			c.seen = true
			if c.whole {
				c.t.noteDeepenEnd(m, NewRGATreeSplitNodeID(node.id.createdAt, node.id.offset+i))
			}
		}
		if removed {
			c.d.step(node, i, tok, depth)
			continue
		}
		if dead || tok.Ghost {
			if c.cur == nil {
				c.begin(nil)
			}
			c.inScope(scope, node.value.Scope, !dead)
			c.d.step(node, i, tok, depth)
			c.u++
			continue
		}
		var level FlatLevel
		if m := tok.Marker; m != nil {
			level = m.level.Add(depth)
			if c.marker(node, i, m, level) {
				return true
			}
		}
		if c.cur == nil {
			c.begin(nil)
		}
		c.inScope(scope, node.value.Scope, true)
		c.d.step(node, i, tok, depth)
		c.add(node, i, tok, level)
		c.u++
	}
	return false
}

// add puts a live token of the current block in, a character in the run
// before it when it can join it.
func (c *flatCollector) add(node *RGATreeSplitNode[*FlatTokens], i int, tok FlatToken, level FlatLevel) {
	deepening := len(c.d.count)
	if tok.Marker == nil && len(c.toks) > c.at {
		if r := c.toks[len(c.toks)-1]; r.Token.Marker == nil && r.Node == node &&
			r.Offset+r.count == i && r.deepening == deepening {
			r.count++
			r.chars = node.value.Tokens[r.Offset : i+1 : i+1]
			c.seq++
			return
		}
	}
	x := &FlatTok{Node: node, Offset: i, Token: tok, count: 1, Seq: c.seq, Level: level,
		deepening: deepening, blk: c.cur}
	if tok.Marker == nil {
		x.chars = node.value.Tokens[i : i+1 : i+1]
	}
	c.toks = append(c.toks, x)
	c.seq++
}

// marker starts a block at a block-start marker, or stops before it; true:
// it stopped.
func (c *flatCollector) marker(node *RGATreeSplitNode[*FlatTokens], i int, m *FlatMarker, level FlatLevel) bool {
	if c.stopAt != nil && c.stopAt.createdAt.Compare(node.id.createdAt) == 0 &&
		c.stopAt.offset == node.id.offset+i && c.stop(c.u, c.stopAt, &c.d) {
		return true
	}
	if flatBlockStart(m, level) {
		id := NewRGATreeSplitNodeID(node.id.createdAt, node.id.offset+i)
		if c.stop != nil && c.stop(c.u, id, &c.d) {
			return true
		}
		if c.cur == nil || len(c.toks) > c.at || c.cur.first != nil {
			c.begin(id)
		} else {
			c.cur.first = id
		}
	}
	if c.cur == nil {
		c.begin(nil)
	}
	if s := c.t.schema; s != nil && s.Scoped[m.Type] {
		if c.own == nil {
			c.own = map[string]bool{}
		}
		c.own[NewRGATreeSplitNodeID(node.id.createdAt, node.id.offset+i).key()] = true
	}
	return false
}

// finishBlocks sets the units each block spans.
func finishBlocks(blocks []*flatBlock, end int) []*flatBlock {
	for i, b := range blocks {
		next := end
		if i+1 < len(blocks) {
			next = blocks[i+1].start
		}
		b.len = next - b.start
	}
	return blocks
}

// scopeLiveID tells whether the scoped marker of the given id (key: its
// key) is live, remembering the answers in live.
func (t *FlatTree) scopeLiveID(id *RGATreeSplitNodeID, key string, live map[string]bool) bool {
	if ok, found := live[key]; found {
		return ok
	}
	n := t.rgaTreeSplit.FindNode(id)
	ok := n != nil && n.removedAt == nil && n.value != nil &&
		n.id.createdAt.Compare(id.createdAt) == 0 && t.FindMarker(id) != nil
	live[key] = ok
	return ok
}

// clone copies the state, so a walk from it leaves it as it is.
func (d *flatDeepening) clone() flatDeepening {
	if len(d.open) == 0 {
		return flatDeepening{}
	}
	return flatDeepening{open: slices.Clone(d.open), count: maps.Clone(d.count), byAnchor: maps.Clone(d.byAnchor)}
}

// equal tells whether two states hold the same open extents, in order.
func (d *flatDeepening) equal(o *flatDeepening) bool {
	if len(d.open) != len(o.open) {
		return false
	}
	for i, e := range d.open {
		f := o.open[i]
		if e.key != f.key || e.anchor != f.anchor || !e.end.Equal(f.end) {
			return false
		}
	}
	return true
}

// noteDeepenEnd records that the deepening marker of the given id ends at
// m.DeepenEnd (see FlatTree.deepenEnds).
func (t *FlatTree) noteDeepenEnd(m *FlatMarker, id *RGATreeSplitNodeID) {
	if t.deepenEnds == nil {
		t.deepenEnds = map[string][]*RGATreeSplitNodeID{}
	}
	key := m.DeepenEnd.key()
	for _, x := range t.deepenEnds[key] {
		if x.Equal(id) {
			return
		}
	}
	t.deepenEnds[key] = append(t.deepenEnds[key], id)
}

// markDirty records token ids a change touched, for the block index.
// Nothing is recorded before a view is kept.
func (t *FlatTree) markDirty(ids ...*RGATreeSplitNodeID) {
	if t.view == nil || t.dirtyAll {
		return
	}
	t.dirty = append(t.dirty, ids...)
	if len(t.dirty) > maxFlatDirty {
		t.dirty, t.dirtyAll, t.hints = nil, true, nil
	}
}

// markDeepening records the extents a change reaches by the tokens it put
// in, removed or brought back (tokens of an insertion createdAt from
// offset start): a deepening marker among them and the DeepenEnd it
// names, and for a token that is the DeepenEnd of deepening markers, those
// markers. New deepening markers are noted for later changes.
func (t *FlatTree) markDeepening(start *RGATreeSplitNodeID, tokens []FlatToken, note bool) {
	if t.view == nil {
		return // the next view reads deepenEnds again
	}
	for i, tok := range tokens {
		id := NewRGATreeSplitNodeID(start.createdAt, start.offset+i)
		if m := tok.Marker; m != nil && m.DeepenEnd != nil {
			if note {
				// deepenEnds is nil if the line had no deepening when read
				t.noteDeepenEnd(m, id)
			}
			t.markDirty(id, m.DeepenEnd)
		}
		if len(t.deepenEnds) > 0 {
			for _, w := range t.deepenEnds[id.key()] {
				t.markDirty(w, id)
			}
		}
	}
}

// markTouched records the deepening markers whose DeepenEnd is the token
// of the given id (a token an edit goes in right after).
func (t *FlatTree) markTouched(id *RGATreeSplitNodeID) {
	if t.view == nil || len(t.deepenEnds) == 0 || id == nil {
		return
	}
	for _, w := range t.deepenEnds[id.key()] {
		t.markDirty(w, id)
	}
}

// checkView compares, in check mode, a view the index gave with a view
// built from scratch in one pass.
func (t *FlatTree) checkView(v *FlatView, rootType string) {
	if v.whole || !isFlatViewCheck() {
		return
	}
	full := t.FlatView(rootType)
	got, want := flatSignature(v), flatSignature(full)
	tokens := flatTokenSignature(t.LiveTokens())
	ok := got == want && flatBlockTokens(full) == tokens && flatBlockTokens(v) == tokens
	countFlatIndex(func(c *FlatIndexCounts) {
		c.Checked++
		if !ok {
			c.Mismatches++
			if c.Example == "" {
				c.Example = "index " + v.ToXML() + "\nfull  " + full.ToXML()
			}
		}
	})
	if !ok {
		if f := os.Getenv("FLAT_CHECK_LOG"); f != "" {
			// #nosec G304 G703 -- test log path from FLAT_CHECK_LOG
			if fh, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				_, _ = fmt.Fprintf(fh, "index %s\nfull  %s\n%s\n%s\n\n", v.ToXML(), full.ToXML(), got, want)
				_ = fh.Close()
			}
		}
	}
}

// flatSignature is the structure of a view with its token ids, levels,
// deepenings and sizes (check mode).
func flatSignature(v *FlatView) string {
	var b strings.Builder
	tok := func(x *FlatTok) {
		if x == nil {
			b.WriteString("-")
			return
		}
		x = x.lastTok()
		fmt.Fprintf(&b, "%s/%s/%d", x.ID().key(), x.Level, x.deepening)
	}
	var walk func(n *FlatNode)
	walk = func(n *FlatNode) {
		fmt.Fprintf(&b, "%s@%s:%d", n.Type, n.Level, n.Size())
		if n.Implicit {
			b.WriteString("!")
		}
		if n.Col != "" {
			b.WriteString("#" + n.Col)
		}
		b.WriteString("<")
		tok(n.Marker)
		for _, g := range n.Group {
			b.WriteString("+")
			tok(g)
		}
		b.WriteString(">last=")
		tok(n.last)
		if attrs := n.Attrs(); len(attrs) > 0 {
			keys := slices.Sorted(maps.Keys(attrs))
			for _, k := range keys {
				fmt.Fprintf(&b, " %s=%q", k, attrs[k])
			}
		}
		if n.IsText() {
			b.WriteString("\"")
			for k := range n.nChars {
				tok(n.CharAt(k))
				b.WriteString(",")
			}
			b.WriteString("\"")
		}
		b.WriteString("[")
		for _, c := range n.Children {
			if c.Parent != n && n.Parent != nil {
				b.WriteString("^")
			}
			walk(c)
			b.WriteString(",")
		}
		b.WriteString("]")
	}
	walk(v.Root)
	return b.String()
}

// flatBlockTokens is the token list of a view's blocks, checking each
// token's block and index there (check mode).
func flatBlockTokens(v *FlatView) string {
	var all []*FlatTok
	for _, b := range v.blocks {
		seq := 0
		for _, x := range b.toks {
			if x.Seq != seq || x.blk != b || x.count < 1 || (x.Token.Marker != nil && x.count != 1) ||
				(x.Token.Marker == nil && len(x.chars) != x.count) {
				return "bad block index"
			}
			for k := range x.count {
				all = append(all, x.tokAt(k))
			}
			seq += x.count
		}
	}
	return flatTokenSignature(all)
}

func flatTokenSignature(toks []*FlatTok) string {
	var b strings.Builder
	for _, x := range toks {
		fmt.Fprintf(&b, "%s/%s/%d,", x.ID().key(), x.Level, x.deepening)
	}
	return b.String()
}

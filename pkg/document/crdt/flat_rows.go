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

// A table is one block, so a keystroke in a cell would rebuild the whole
// table. updateRows rebuilds only the rows a change is in.

import (
	"maps"
	"slices"
	"sort"
)

func flatRowBail(r string) *FlatView {
	countFlatIndex(func(c *FlatIndexCounts) { c.RowBail[r]++ })
	return nil
}

// updateRows is the view after a change inside one table block that
// touches neither the table marker nor the next block: only the rows the
// change is in are read again and rebuilt, the other rows (and every other
// block) keep their nodes, and the table node is copied with the new rows.
// It gives up (nil) where the table is more than its rows: merged cells, a
// column order the change alters, a token that would leave the rows, a
// scope from another row on a marker the change made or removed.
//
// The rows are read from the first one's marker with the deepening state
// the walk has there. A change to the deepening extents records them
// whole, so one that reaches past the rows read is refused (position), and
// the rows after them keep their levels.
func (t *FlatTree) updateRows(base *FlatView, lo, hi, delta int, rootType string) *FlatView {
	g := t.schema.grid()
	if g == nil {
		return nil
	}
	blocks := base.blocks
	k, end, ok := t.rowBlock(blocks, lo, hi, delta, g)
	if !ok {
		return nil
	}
	tb := blocks[k]
	table := tb.nodes[0]
	rows := table.Children
	level := rows[0].Level
	ra, rb, ok := t.rowsOf(rows, lo, hi)
	if !ok {
		return flatRowBail("position")
	}
	startTok := rows[ra].Marker
	var endTok *FlatTok
	if rb+1 < len(rows) {
		endTok = rows[rb+1].Marker
	}
	live := map[string]bool{}
	isLive := func(tok *FlatTok) bool { id := tok.ID(); return t.scopeLiveID(id, id.key(), live) }
	if !isLive(startTok) || (endTok != nil && !isLive(endTok)) {
		return flatRowBail("boundary row removed")
	}
	s, err := t.rgaTreeSplit.posToIndex(startTok.ID(), false)
	if err != nil {
		return flatRowBail("position")
	}
	s2 := end
	var endID *RGATreeSplitNodeID
	if endTok != nil {
		endID = endTok.ID()
		if s2, err = t.rgaTreeSplit.posToIndex(endID, false); err != nil {
			return flatRowBail("position")
		}
	}
	if s > lo-1 || s2 <= hi {
		return flatRowBail("position")
	}
	run := t.readRows(blocks, k, startTok, s, s2, end, endID)
	if run == nil {
		return flatRowBail("collect")
	}
	s0 := startTok.Seq
	e0, e1, ok := rowEntries(tb, startTok, endTok)
	if !ok {
		return flatRowBail("seq")
	}
	if r := t.rowMarkers(tb, e0, e1, run, g, level); r != "" {
		return flatRowBail(r)
	}
	table2, built, r := t.buildRows(table, run, s0, g, level, rootType)
	if r != "" {
		return flatRowBail(r)
	}
	all := slices.Concat(rows[:ra], built, rows[rb+1:])
	order := realColOrder(all)
	if !slices.Equal(realColOrder(rows), order) {
		return flatRowBail("columns")
	}
	// pad and fill the new rows as a whole build would
	for _, r := range built {
		padColumns(r, g)
		padRow(r, order, g)
		fillRequired(r, t.schema)
		memoSizes(r)
	}
	size := 2
	for _, r := range all {
		r.Parent = table2
		size += r.Size()
	}
	table2.Children = all
	table2.size, table2.sized = size, true
	table2.last = table.last
	if endTok == nil {
		table2.last = run.toks[len(run.toks)-1]
	}

	// the block with the new rows, its tokens renumbered
	nb := &flatBlock{start: tb.start, len: tb.len + delta, first: tb.first, deep: tb.deep,
		nodes: []*FlatNode{table2}, ext: tb.ext}
	if len(run.ext) > 0 {
		ext := maps.Clone(tb.ext)
		if ext == nil {
			ext = map[string]flatScope{}
		}
		for key, sc := range run.ext {
			if _, ok := ext[key]; !ok {
				ext[key] = sc
			}
		}
		nb.ext = ext
	}
	nb.toks = slices.Concat(tb.toks[:e0], run.toks, tb.toks[e1:])
	nb.renumber(0)
	v := t.replaceBlocks(base, k, k+1, []*flatBlock{nb}, delta, rootType)
	if v != nil {
		countFlatIndex(func(c *FlatIndexCounts) { c.Rows++ })
	}
	return v
}

// rowEntries is where the rows from the one of startTok to the one before
// endTok's (nil: to the end) are in the block's entries: [e0, e1).
func rowEntries(tb *flatBlock, startTok, endTok *FlatTok) (int, int, bool) {
	e0, e1 := tb.entry(startTok.Seq), len(tb.toks)
	if endTok != nil {
		e1 = tb.entry(endTok.Seq)
	}
	if e0 >= len(tb.toks) || tb.toks[e0] != startTok || (endTok != nil && (e1 >= len(tb.toks) || tb.toks[e1] != endTok)) {
		return 0, 0, false
	}
	return e0, e1, true
}

// rowBlock is the table block a change in units [lo, hi] is inside, with
// the unit it ends at, when its table is a plain table of rows.
func (t *FlatTree) rowBlock(blocks []*flatBlock, lo, hi, delta int, g *FlatGrid) (int, int, bool) {
	k := sort.Search(len(blocks), func(i int) bool { return blocks[i].start > lo }) - 1
	if k < 0 {
		return 0, 0, false
	}
	tb := blocks[k]
	if len(tb.nodes) != 1 {
		return 0, 0, false
	}
	table := tb.nodes[0]
	if !g.IsTable(table) || len(tb.toks) < 2 || table.Marker != tb.toks[0] || len(table.Group) > 0 {
		return 0, 0, false
	}
	end := t.rgaTreeSplit.treeByIndex.Len()
	if k+1 < len(blocks) {
		end = blocks[k+1].start + delta
	}
	if lo <= tb.start || hi >= end {
		flatRowBail("edge")
		return 0, 0, false
	}
	rows := table.Children
	if len(rows) == 0 {
		flatRowBail("no rows")
		return 0, 0, false
	}
	for _, r := range rows {
		if r.Type != g.Row || r.Marker == nil || r.Level.Compare(rows[0].Level) != 0 {
			flatRowBail("row shape")
			return 0, 0, false
		}
	}
	if tb.toks[1] != rows[0].Marker {
		flatRowBail("row shape")
		return 0, 0, false
	}
	if !t.scopesKept(blocks) {
		flatRowBail("outside scope")
		return 0, 0, false
	}
	return k, end, true
}

// rowsOf is the rows a change in units [lo, hi] is in: from the last row
// starting at or before lo-1 (a removed token's unit is where the next
// live one is, maybe the next row's marker) to the last starting at or
// before hi, by the units of their markers.
func (t *FlatTree) rowsOf(rows []*FlatNode, lo, hi int) (int, int, bool) {
	bad := false
	rowAt := func(u int) int {
		ans, l, h := 0, 1, len(rows)-1
		for l <= h {
			m := (l + h) / 2
			mu, err := t.rgaTreeSplit.posToIndex(rows[m].Marker.ID(), false)
			if err != nil {
				bad = true
				return 0
			}
			if mu <= u {
				ans, l = m, m+1
			} else {
				h = m - 1
			}
		}
		return ans
	}
	ra, rb := rowAt(lo-1), rowAt(hi)
	return ra, rb, !bad
}

// readRows reads the line from the marker of the first row to rebuild (at
// unit s) to the row after the last (endID, at unit s2) or the end of the
// table block (at unit end), with the deepening state there: one run of
// tokens starting with that marker, or nil.
func (t *FlatTree) readRows(
	blocks []*flatBlock, k int, startTok *FlatTok, s, s2, end int, endID *RGATreeSplitNodeID,
) *flatBlock {
	d, ok := t.stateAt(blocks[k], startTok)
	if !ok {
		return nil
	}
	node, off, err := t.unitAt(s)
	if err != nil {
		return nil
	}
	stop := func(u int, id *RGATreeSplitNodeID, d *flatDeepening) bool {
		if endID != nil {
			return id.Equal(endID)
		}
		return u == end && k+1 < len(blocks) && blocks[k+1].first.Equal(id) && d.equal(&blocks[k+1].deep)
	}
	res, at, _ := t.collect(node, off, s, d, stop, endID)
	if len(res) != 1 || at != s2 || len(res[0].toks) == 0 || !res[0].toks[0].ID().Equal(startTok.ID()) {
		return nil
	}
	return res[0]
}

// stateAt is the deepening state the walk has right before tok, a token of
// block b, walking from the block's start.
func (t *FlatTree) stateAt(b *flatBlock, tok *FlatTok) (flatDeepening, bool) {
	if t.deepensKnown && !t.deepens {
		return flatDeepening{}, true
	}
	node, off, err := t.unitAt(b.start)
	if err != nil {
		return flatDeepening{}, false
	}
	id := tok.ID()
	d := b.deep.clone()
	for ; node != nil; node, off = node.next, 0 {
		if node.value == nil {
			continue
		}
		for i := off; i < len(node.value.Tokens); i++ {
			if node.removedAt == nil && node.id.createdAt.Compare(id.createdAt) == 0 && node.id.offset+i == id.offset {
				return d, true
			}
			x := node.value.Tokens[i]
			d.step(node, i, x, d.depth(x.Marker))
		}
	}
	return flatDeepening{}, false
}

// rowMarkers checks the markers of the rows read again (run) against the
// tokens they replace (the entries tb.toks[e0:e1]): none made for a virtual node, none
// at the rows' level or above but rows, and no run of another row in the
// scope of a marker the change made or removed. It returns why not, or "".
func (t *FlatTree) rowMarkers(tb *flatBlock, e0, e1 int, run *flatBlock, g *FlatGrid, level FlatLevel) string {
	old := map[string]bool{}
	for _, x := range tb.toks[e0:e1] {
		if x.Token.Marker != nil {
			old[x.ID().key()] = true
		}
	}
	changed := map[string]bool{}
	for _, x := range run.toks {
		m := x.Token.Marker
		if m == nil {
			continue
		}
		if key := x.ID().key(); old[key] {
			delete(old, key)
		} else {
			changed[key] = true
		}
		if m.Materialized != nil {
			return "materialized"
		}
		if x.Level.Compare(level) <= 0 && m.Type != g.Row {
			return "not a row"
		}
	}
	for key := range old {
		changed[key] = true
	}
	if len(changed) == 0 {
		return ""
	}
	for i := 1; i < len(tb.toks); i++ {
		if i == e0 {
			i = e1
		}
		if i >= len(tb.toks) {
			break
		}
		if sc := tb.toks[i].Node.value.Scope; sc != nil && changed[sc.key()] {
			return "scope from another row"
		}
	}
	return ""
}

// buildRows builds the rows of run under a copy of table: the copy and the
// rows, or why they are not rows of it.
func (t *FlatTree) buildRows(
	table *FlatNode, run *flatBlock, s0 int, g *FlatGrid, level FlatLevel, rootType string,
) (*FlatNode, []*FlatNode, string) {
	fake := &FlatNode{Type: rootType}
	table2 := &FlatNode{Type: table.Type, Parent: fake, Level: table.Level, Marker: table.Marker,
		Col: table.Col, Implicit: table.Implicit}
	fake.Children = []*FlatNode{table2}
	b := newFlatBuilder(t.schema, fake)
	b.stack = append(b.stack, table2)
	seq := s0
	for _, x := range run.toks {
		x.Seq = seq
		seq += x.count
		b.add(x)
	}
	built := table2.Children
	if len(fake.Children) != 1 || len(table2.Group) > 0 || b.coupled {
		return nil, nil, "left the table"
	}
	n := 0
	for _, x := range run.toks {
		if m := x.Token.Marker; m != nil && m.Type == g.Row && x.Level.Compare(level) == 0 {
			n++
		}
	}
	if len(built) != n {
		return nil, nil, "row shape"
	}
	for _, r := range built {
		if r.Type != g.Row || r.Marker == nil {
			return nil, nil, "row shape"
		}
	}
	if spanned(table) || spanned(&FlatNode{Children: built}) {
		return nil, nil, "merged cells"
	}
	return table2, built, ""
}

// realColOrder is the column order of the cells the tokens made (padding
// left out).
func realColOrder(rows []*FlatNode) []string {
	real := make([]*FlatNode, 0, len(rows))
	for _, r := range rows {
		x := &FlatNode{}
		for _, c := range r.Children {
			if c.Marker != nil {
				x.Children = append(x.Children, c)
			}
		}
		real = append(real, x)
	}
	return colOrder(real)
}

// padRow gives a row whose cells all have column keys an empty virtual cell
// for each column of order it lacks, as padColumns does.
func padRow(r *FlatNode, order []string, g *FlatGrid) {
	for _, c := range r.Children {
		if c.Col == "" {
			return
		}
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

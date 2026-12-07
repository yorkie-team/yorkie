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

// Deepening. A marker made for a virtual node goes in at the level the
// view gave the node, which can be the level of a real marker inside the
// node (text typed at the root is at the level of the virtual paragraph
// that holds it). Instead of rewriting the markers inside, the new marker
// carries the extent it deepens (FlatMarker.DeepenEnd): every token after
// it up to and including DeepenEnd is one level deeper.
//
//   - A token's level in the tree is its stored level plus the number of
//     identities of deepening markers, live or removed, whose extent holds
//     it. Two
//     markers made for the same virtual node (one identity) deepen once,
//     and a materialized marker is not deepened by the markers of its own
//     anchor (flatDeepening.depth).
//   - A change writes a marker at the level it wants in the tree less the
//     deepening at the place it goes in. So a change that knows a deepening
//     marker is not deepened twice by it, and a concurrent change, which
//     wrote from the levels before it, is deepened with what it wrote into.
//   - The extent is an RGA range: it holds what a concurrent change inserts
//     inside it, and a deleted DeepenEnd keeps its place (tombstone, ghost).
//   - A removed deepening marker still deepens: what was written knowing
//     it keeps its level, so a merge that removes the marker (Backspace at
//     the start of the node) joins the content to the node before at the
//     right level. Deepening is a function of the token line alone,
//     tombstones and ghosts included (GC keeps markers), the same on every
//     replica that has the same changes.
//   - An undo does not remove the marker (operations.FlatTreeEdit.SetLasting).
//     Removed, it would still deepen, so the content would join the node
//     before like a merge instead of showing in a virtual node again; and
//     a removal that stopped deepening would leave what replicas wrote
//     knowing it one level too shallow.
//   - Nothing decided when an operation is applied reads a level (a range
//     style write finds split copies by FlatMarker.SplitOf), since levels
//     depend on which deepening markers have arrived.

// flatExtent is the extent of a deepening marker the walk is in.
type flatExtent struct {
	end    *RGATreeSplitNodeID
	key    string
	anchor string
}

// flatDeepening tracks the extents a walk of the token line is in: per
// identity the number of its extents open, and per anchor the number of
// identities open.
type flatDeepening struct {
	open     []flatExtent
	count    map[string]int
	byAnchor map[string]int
}

// depth is the deepening of a token the walk is at: the number of
// identities whose extent holds it. A materialized marker is not deepened
// by the markers of its own anchor: those are made for nodes that start
// where it does, its own (a concurrent copy) and the nodes around it, and
// its level is the one the view gave its node from the real parent outside
// them all. Two replicas making one chain real put their runs next to
// each other in either order, so a marker can land in the extent of the
// other replica's marker for its own node or for a node inside it.
func (d *flatDeepening) depth(m *FlatMarker) int {
	n := len(d.count)
	if n > 0 && m != nil && m.Materialized != nil {
		n -= d.byAnchor[m.Materialized.key()]
	}
	return n
}

// flatIdentityKey is the identity of a materialized marker at the given
// level in the tree, as a string.
func flatIdentityKey(m *FlatMarker, level FlatLevel) string {
	id, _ := m.identity(level)
	return id.typ + "|" + id.level.String() + "|" + id.anchor + "|" + id.col
}

// step moves the walk past a token at the given deepening: it opens the
// token's extent when it is a deepening marker, and closes the extents that
// end at it.
func (d *flatDeepening) step(node *RGATreeSplitNode[*FlatTokens], offset int, tok FlatToken, depth int) {
	if m := tok.Marker; m != nil && m.DeepenEnd != nil && m.Materialized != nil {
		e := flatExtent{end: m.DeepenEnd, key: flatIdentityKey(m, m.level.Add(depth)), anchor: m.Materialized.key()}
		if d.count == nil {
			d.count, d.byAnchor = map[string]int{}, map[string]int{}
		}
		d.open = append(d.open, e)
		if d.count[e.key]++; d.count[e.key] == 1 {
			d.byAnchor[e.anchor]++
		}
	}
	d.leave(node, offset)
}

// leave closes the extents that end at the token of the given id.
func (d *flatDeepening) leave(node *RGATreeSplitNode[*FlatTokens], offset int) {
	if len(d.open) == 0 {
		return
	}
	kept := d.open[:0]
	for _, e := range d.open {
		if e.end.createdAt.Compare(node.id.createdAt) == 0 && e.end.offset == node.id.offset+offset {
			if d.count[e.key]--; d.count[e.key] == 0 {
				delete(d.count, e.key)
				if d.byAnchor[e.anchor]--; d.byAnchor[e.anchor] == 0 {
					delete(d.byAnchor, e.anchor)
				}
			}
			continue
		}
		kept = append(kept, e)
	}
	d.open = kept
}

// flatVisit is called for every token of a walk with the deepening it is
// in (depth) and the deepening of a token inserted right after it (after);
// returning false stops the walk.
type flatVisit func(node *RGATreeSplitNode[*FlatTokens], offset int, tok FlatToken, depth, after int) bool

// walkDeepening visits every token, tombstones included, in order with the
// deepening it is in. It is the one pass that reads deepening: the view
// is built from it (LiveTokens) and keeps what a change needs (see
// FlatView.Deepening). The state it carries from token to token is the
// extents open there, so a walk can start at any token given them.
//
// Until a deepening marker is in the line (deepens), every deepening is 0
// and the walk only visits.
func (t *FlatTree) walkDeepening(visit flatVisit) {
	if t.deepensKnown && !t.deepens {
		for _, node := range t.Nodes() {
			if node.value == nil {
				continue
			}
			for i, tok := range node.value.Tokens {
				if !visit(node, i, tok, 0, 0) {
					return
				}
			}
		}
		return
	}
	var d flatDeepening
	seen := false
	for _, node := range t.Nodes() {
		if node.value == nil {
			continue
		}
		for i, tok := range node.value.Tokens {
			depth := d.depth(tok.Marker)
			if tok.Marker != nil && tok.Marker.DeepenEnd != nil {
				seen = true
			}
			d.step(node, i, tok, depth)
			if !visit(node, i, tok, depth, len(d.count)) {
				return
			}
		}
	}
	if !t.deepensKnown {
		t.deepensKnown, t.deepens = true, seen
	}
}

// noteDeepening records that content going into the line holds a
// deepening marker.
func (t *FlatTree) noteDeepening(content *FlatTokens) {
	if t.deepensKnown && t.deepens {
		return
	}
	for _, tok := range content.Tokens {
		if tok.Marker != nil && tok.Marker.DeepenEnd != nil {
			t.deepensKnown, t.deepens = true, true
			return
		}
	}
}

// Deepening is how much deeper than its stored level a token inserted right
// after the token of the given id (nil: before every token) is: the
// deepening there. A change stores its markers' levels less it. For a
// materialized marker, pass its own (see flatDeepening.depth); nil for any
// other token, whose deepening the view keeps (FlatView.Deepening).
func (t *FlatTree) Deepening(after *RGATreeSplitNodeID, m *FlatMarker) int {
	if after == nil || (t.deepensKnown && !t.deepens) {
		return 0
	}
	var d flatDeepening
	for _, node := range t.Nodes() {
		if node.value == nil {
			continue
		}
		for i, tok := range node.value.Tokens {
			d.step(node, i, tok, d.depth(tok.Marker))
			if node.id.createdAt.Compare(after.createdAt) == 0 && node.id.offset+i == after.offset {
				return d.depth(m)
			}
		}
	}
	return 0
}

// TreeLevels returns the level in the tree of every live marker, by id key.
func (t *FlatTree) TreeLevels() map[string]FlatLevel {
	out := map[string]FlatLevel{}
	t.walkDeepening(func(node *RGATreeSplitNode[*FlatTokens], i int, tok FlatToken, depth, _ int) bool {
		if tok.Marker != nil {
			out[NewRGATreeSplitNodeID(node.id.createdAt, node.id.offset+i).key()] = tok.Marker.level.Add(depth)
		}
		return true
	})
	return out
}

// FlatIDKey is the key TreeLevels uses for the token of the given id.
func FlatIDKey(id *RGATreeSplitNodeID) string {
	return id.key()
}

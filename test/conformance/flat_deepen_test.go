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
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
)

// The scripts below put a change that makes a virtual node real, and so
// deepens what it held, next to concurrent changes inside that content.
// Each runs on three replicas: r0 and r1 edit concurrently, r2 only
// watches. r2 receives the two in both orders, and reloads from a
// snapshot before and after. Every run also checks I1-I4: the replicas
// converge, a snapshot of each gives the same tree, and the run with GC
// (minVV) gives the same XML.

// deepenOrders are the delivery orders of the exchange: r2 receives r0
// first, or r1 first.
var deepenOrders = []string{`[[1, 2], [0, 2], [0, 1]]`, `[[1, 2], [0, 2], [1, 0]]`}

// deepenRun runs the script made of init, r0's steps, r1's steps and the
// steps after the first exchange, in each delivery order, and checks that
// the result is want and that no materialization left a level clash.
func deepenRun(t *testing.T, schema *crdt.FlatSchema, init string, r0, r1, after []string, want string) {
	t.Helper()
	for k, orders := range deepenOrders {
		var steps []string
		steps = append(steps, r0...)
		steps = append(steps, r1...)
		steps = append(steps, `{"r": 2, "op": "snapshot"}`)
		steps = append(steps, `{"op": "exchange", "orders": `+orders+`}`)
		steps = append(steps, `{"r": 2, "op": "snapshot"}`)
		steps = append(steps, after...)
		steps = append(steps, `{"op": "exchange"}`, `{"r": 0, "op": "snapshot"}`, `{"r": 2, "op": "snapshot"}`)
		raw := fmt.Sprintf(`{"v": 2, "id": "deepen/%s/%d", "replicas": 3, "delivery": "exchange",
			"init": %s, "steps": [%s]}`, strings.ReplaceAll(t.Name(), "/", "_"), k, init, strings.Join(steps, ",\n"))
		r, clashes := levelScript(t, schema, raw)
		require.Equal(t, ResultPass, r.Result, "order %d: %s %v %s", k, r.Err, r.Expects, r.Checks)
		assert.Equal(t, want, r.XML[0], "order %d", k)
		assert.Zero(t, clashes, "order %d", k)
	}
}

// pInText is a document whose second paragraph is text typed at the root:
// its text marker is at the level of the virtual paragraph holding it.
const pInText = `{"type": "root", "children": [
	{"type": "p", "children": [{"type": "text", "value": "ab"}]},
	{"type": "text", "value": "yz"}]}`

// pInList is a list holding a paragraph without an item: the paragraph is
// real, at the level of the virtual item holding it.
// <ul>0 <li>1 <p>2 q3 r4 </p>5 </li>6 </ul>7
const pInList = `{"type": "root", "children": [
	{"type": "ul", "children": [
		{"type": "p", "children": [{"type": "text", "value": "qr"}]}]}]}`

// textInList is a list holding text: a virtual item and paragraph hold it.
// <ul>0 <li>1 <p>2 y3 </p>4 </li>5 </ul>6
const textInList = `{"type": "root", "children": [
	{"type": "ul", "children": [{"type": "text", "value": "y"}]}]}`

const styleItem = `{"r": 0, "op": "style", "from": 1, "to": 2, "attrs": {"k": "f0"}}`

// TestFlatDeepenConcurrentInside covers a change concurrent with the
// deepening that writes inside the deepened content from the levels before
// it, without making the virtual node real itself: its markers lie in the
// extent and are deepened with it.
func TestFlatDeepenConcurrentInside(t *testing.T) {
	t.Run("an image into the paragraph of an item made real", func(t *testing.T) {
		deepenRun(t, plainSchema(), pInList,
			[]string{styleItem},
			[]string{`{"r": 1, "op": "edit", "from": 4, "to": 4, "contents": [{"type": "img"}]}`},
			nil, `<root><ul><li k="f0"><p>q<img></img>r</p></li></ul></root>`)
	})

	t.Run("a split of the paragraph of an item made real", func(t *testing.T) {
		deepenRun(t, plainSchema(), pInList,
			[]string{styleItem},
			[]string{`{"r": 1, "op": "edit", "from": 4, "to": 4, "split": 1}`},
			nil, `<root><ul><li k="f0"><p>q</p><p>r</p></li></ul></root>`)
	})

	t.Run("a span around a character of the paragraph", func(t *testing.T) {
		deepenRun(t, plainSchema(), pInList,
			[]string{styleItem},
			[]string{`{"r": 1, "op": "edit", "from": 3, "to": 4,
				"contents": [{"type": "span", "children": [{"type": "text", "value": "Q"}]}]}`},
			[]string{`{"r": 1, "op": "near", "find": "Q", "do": "type", "text": "w"}`},
			`<root><ul><li k="f0"><p><span>Qw</span>r</p></li></ul></root>`)
	})

	t.Run("an image in text typed at the root, made real twice", func(t *testing.T) {
		// r1 makes the same paragraph real to put the image in: one node.
		deepenRun(t, plainSchema(), pInText,
			[]string{`{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}}`},
			[]string{`{"r": 1, "op": "edit", "from": 6, "to": 6, "contents": [{"type": "img"}]}`},
			nil, `<root><p>ab</p><p k="f0">y<img></img>z</p></root>`)
	})

	t.Run("a split of text typed at the root while it is styled", func(t *testing.T) {
		// The split copy is made where r1 made the paragraph real too, so
		// it is the same node and the range write reaches the copy.
		deepenRun(t, plainSchema(), pInText,
			[]string{`{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}}`},
			[]string{`{"r": 1, "op": "edit", "from": 6, "to": 6, "split": 1}`},
			nil, `<root><p>ab</p><p k="f0">y</p><p k="f0">z</p></root>`)
	})

	t.Run("a deepened paragraph styled while another splits it", func(t *testing.T) {
		// The paragraph was written at level 2 and is at 3 under the item
		// made real; r1's copy is written at 3, stored at 2 (less the
		// deepening it knew), the paragraph's stored level: the range
		// write on the paragraph reaches it.
		deepenRun(t, plainSchema(), pInList,
			[]string{styleItem}, nil,
			[]string{
				`{"r": 0, "op": "style", "from": 2, "to": 3, "attrs": {"m": "f1"}}`,
				`{"r": 1, "op": "edit", "from": 4, "to": 4, "split": 1}`,
			}, `<root><ul><li k="f0"><p m="f1">q</p><p m="f1">r</p></li></ul></root>`)
	})

	t.Run("text typed after the paragraph while another styles it", func(t *testing.T) {
		deepenRun(t, plainSchema(), pInText,
			[]string{`{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}}`},
			[]string{`{"r": 1, "op": "edit", "from": 8, "to": 8, "text": "w"}`},
			nil, `<root><p>ab</p><p k="f0">yz</p><p>w</p></root>`)
	})
}

// TestFlatDeepenOverlap covers two changes that make overlapping virtual
// nodes real concurrently: the same node from two chains, a node and its
// virtual parent, and the same node with different ends.
func TestFlatDeepenOverlap(t *testing.T) {
	t.Run("one makes the item real, one the paragraph and the item", func(t *testing.T) {
		deepenRun(t, plainSchema(), textInList,
			[]string{styleItem},
			[]string{`{"r": 1, "op": "style", "from": 2, "to": 3, "attrs": {"m": "f1"}}`},
			nil, `<root><ul><li k="f0"><p m="f1">y</p></li></ul></root>`)
	})

	t.Run("both make the item and the paragraph real", func(t *testing.T) {
		deepenRun(t, plainSchema(), textInList,
			[]string{`{"r": 0, "op": "edit", "from": 4, "to": 4, "split": 2}`},
			[]string{`{"r": 1, "op": "style", "from": 2, "to": 3, "attrs": {"m": "f1"}}`},
			nil, `<root><ul><li><p m="f1">y</p></li><li><p></p></li></ul></root>`)
	})

	t.Run("the same paragraph with more text on one side", func(t *testing.T) {
		// r1 has typed after z before it styles, so its paragraph ends
		// later than r0's: the two extents are one node's, deepened once.
		deepenRun(t, plainSchema(), pInText,
			[]string{`{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}}`},
			[]string{
				`{"r": 1, "op": "edit", "from": 7, "to": 7, "contents": [{"type": "img"}]}`,
				`{"r": 1, "op": "style", "from": 4, "to": 5, "attrs": {"m": "f1"}}`,
			},
			nil, `<root><p>ab</p><p k="f0" m="f1">yz<img></img></p></root>`)
	})

	t.Run("two paragraphs of text typed at the root, one each", func(t *testing.T) {
		init := `{"type": "root", "children": [
			{"type": "p", "children": [{"type": "text", "value": "ab"}]},
			{"type": "text", "value": "y"}, {"type": "text", "value": "z"}]}`
		deepenRun(t, plainSchema(), init,
			[]string{`{"r": 0, "op": "near", "find": "y", "do": "style", "attrs": {"k": "f0"}}`},
			[]string{`{"r": 1, "op": "near", "find": "z", "do": "style", "attrs": {"m": "f1"}}`},
			nil, `<root><p>ab</p><p k="f0">y</p><p m="f1">z</p></root>`)
	})
}

// TestFlatDeepenWrap covers a list wrap (the paragraph replaced by a list
// holding a copy) concurrent with making the paragraph real.
func TestFlatDeepenWrap(t *testing.T) {
	wrap := `{"r": 1, "op": "edit", "from": 4, "to": 8, "contents": [{"type": "ul", "children": [
		{"type": "li", "children": [{"type": "p", "children": [{"type": "text", "value": "yz"}]}]}]}]}`

	// The markers made for the paragraph go in where the wrap removed its
	// content, after the list (the later change's run first): they stay,
	// empty, and nothing they deepen is left. Key levels (d79e68e3) give
	// the same views.
	t.Run("style", func(t *testing.T) {
		deepenRun(t, plainSchema(), pInText,
			[]string{`{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}}`},
			[]string{wrap}, nil,
			`<root><p>ab</p><ul><li><p>yz</p></li></ul><p k="f0"></p></root>`)
	})

	t.Run("enter", func(t *testing.T) {
		// r0's empty paragraph and the one its split made for yz.
		deepenRun(t, plainSchema(), pInText,
			[]string{`{"r": 0, "op": "edit", "from": 5, "to": 5, "split": 1}`},
			[]string{wrap}, nil,
			`<root><p>ab</p><ul><li><p>yz</p></li></ul><p></p><p></p></root>`)
	})
}

// TestFlatDeepenUndo covers undo and redo of the change that made the node
// real, alone, with the same node made real concurrently, after GC, and
// after edits inside it. An undo keeps the markers that made the node real
// (it looks the same either way) and takes back the rest of the change.
//
// An undo that removed the marker cannot give the virtual node back: the
// removed marker still deepens (what others wrote knowing it relies on
// that), so yz would join the paragraph before, <p>abyz</p> (the first
// subtest), as a Backspace merge does.
func TestFlatDeepenUndo(t *testing.T) {
	style := `{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}}`

	t.Run("undo and redo", func(t *testing.T) {
		deepenRun(t, plainSchema(), pInText, []string{style}, nil,
			[]string{
				`{"r": 0, "op": "undo"}`,
				`{"op": "expect", "xml": [
					"<root><p>ab</p><p>yz</p></root>", "<root><p>ab</p><p k=\"f0\">yz</p></root>",
					"<root><p>ab</p><p k=\"f0\">yz</p></root>"]}`,
				`{"op": "exchange"}`,
				`{"r": 0, "op": "redo"}`,
			}, `<root><p>ab</p><p k="f0">yz</p></root>`)
	})

	t.Run("undo while the other made the same paragraph real", func(t *testing.T) {
		deepenRun(t, plainSchema(), pInText, []string{style},
			[]string{`{"r": 1, "op": "edit", "from": 6, "to": 6, "contents": [{"type": "img"}]}`},
			[]string{`{"r": 0, "op": "undo"}`},
			`<root><p>ab</p><p>y<img></img>z</p></root>`)
	})

	t.Run("undo of an item made real while the other split its paragraph", func(t *testing.T) {
		// The item stays real, so both halves stay in it.
		deepenRun(t, plainSchema(), pInList, []string{styleItem},
			[]string{`{"r": 1, "op": "edit", "from": 4, "to": 4, "split": 1}`},
			[]string{`{"r": 0, "op": "undo"}`},
			`<root><ul><li><p>q</p><p>r</p></li></ul></root>`)
	})

	t.Run("undo of the style after another split the paragraph", func(t *testing.T) {
		// r1's copy of the paragraph is written inside the deepening. Were
		// the undo to remove the paragraph's marker, the copy would be read
		// one level too shallow and take w, typed after it at the root, in
		// (it does with key levels, d79e68e3).
		deepenRun(t, plainSchema(), pInText, []string{style}, nil,
			[]string{
				`{"r": 1, "op": "edit", "from": 6, "to": 6, "split": 1}`,
				`{"op": "exchange"}`,
				`{"r": 0, "op": "undo"}`,
				`{"op": "exchange"}`,
				`{"r": 1, "op": "edit", "from": 10, "to": 10, "text": "w"}`,
			}, `<root><p>ab</p><p>y</p><p>z</p><p>w</p></root>`)
	})

	t.Run("undo while the other puts an image inside", func(t *testing.T) {
		// r1 knows the paragraph is real and writes the image less its
		// deepening; the marker the undo keeps still holds it.
		deepenRun(t, plainSchema(), pInText, []string{style}, nil,
			[]string{
				`{"op": "exchange"}`,
				`{"r": 0, "op": "undo"}`,
				`{"r": 1, "op": "edit", "from": 6, "to": 6, "contents": [{"type": "img"}]}`,
			}, `<root><p>ab</p><p>y<img></img>z</p></root>`)
	})

	t.Run("undo, the other styles the paragraph, redo", func(t *testing.T) {
		// The kept marker is the node r1 styles; redo writes k on it again.
		deepenRun(t, plainSchema(), pInText, []string{style}, nil,
			[]string{
				`{"r": 0, "op": "undo"}`,
				`{"op": "exchange"}`,
				`{"r": 1, "op": "style", "from": 4, "to": 5, "attrs": {"m": "f1"}}`,
				`{"op": "exchange"}`,
				`{"r": 0, "op": "redo"}`,
			}, `<root><p>ab</p><p k="f0" m="f1">yz</p></root>`)
	})

	t.Run("undo of an item made real, then a split in it", func(t *testing.T) {
		// The kept item holds both halves; split in the virtual item before
		// it was made real, the copy would open an item of its own.
		deepenRun(t, plainSchema(), pInList, []string{styleItem}, nil,
			[]string{
				`{"r": 0, "op": "undo"}`,
				`{"op": "exchange"}`,
				`{"r": 1, "op": "edit", "from": 4, "to": 4, "split": 1}`,
			}, `<root><ul><li><p>q</p><p>r</p></li></ul></root>`)
	})

	t.Run("redo after GC", func(t *testing.T) {
		deepenRun(t, plainSchema(), pInText, []string{style}, nil,
			[]string{
				`{"r": 0, "op": "undo"}`,
				`{"op": "exchange"}`,
				`{"r": 2, "op": "snapshot"}`,
				`{"r": 0, "op": "redo"}`,
				`{"r": 1, "op": "near", "find": "z", "do": "type", "text": "w"}`,
			}, `<root><p>ab</p><p k="f0">yzw</p></root>`)
	})

	t.Run("undo after the end of the extent was removed and collected", func(t *testing.T) {
		deepenRun(t, plainSchema(), pInText, []string{style},
			[]string{`{"r": 1, "op": "edit", "from": 6, "to": 7}`},
			[]string{
				`{"op": "exchange"}`,
				`{"r": 1, "op": "edit", "from": 6, "to": 6, "contents": [{"type": "img"}]}`,
				`{"op": "exchange"}`,
				`{"r": 0, "op": "undo"}`,
				`{"op": "exchange"}`,
				`{"r": 0, "op": "redo"}`,
			}, `<root><p>ab</p><p k="f0">y<img></img></p></root>`)
	})
}

// TestFlatDeepenMerge covers a merge that removes the marker of a node made
// real, with content written inside it after. A removed deepening marker
// still deepens, so that content joins the node before at its level. (With
// key levels and with a deepening that ends with the marker, the image
// below is read at the root's child level and leaves the paragraph.)
func TestFlatDeepenMerge(t *testing.T) {
	style := `{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}}`

	t.Run("backspace at the start of the paragraph", func(t *testing.T) {
		deepenRun(t, plainSchema(), pInText, []string{style},
			[]string{`{"r": 1, "op": "edit", "from": 1, "to": 1, "text": "x"}`},
			[]string{
				`{"r": 0, "op": "edit", "from": 7, "to": 7, "contents": [{"type": "img"}]}`,
				`{"op": "exchange"}`,
				`{"r": 1, "op": "edit", "from": 4, "to": 6}`,
			}, `<root><p>xaby<img></img>z</p></root>`)
	})

	t.Run("an item made real merged into the item before", func(t *testing.T) {
		// 0<ul> 1<li> 2<p> 3a 4b 5</p> 6</li> 7<li>(virtual) 8<p> 9q 10r; after x
		// is typed before a, every index from 4 on is one more
		init := `{"type": "root", "children": [{"type": "ul", "children": [
			{"type": "li", "children": [{"type": "p", "children": [{"type": "text", "value": "ab"}]}]},
			{"type": "p", "children": [{"type": "text", "value": "qr"}]}]}]}`
		deepenRun(t, plainSchema(), init,
			[]string{`{"r": 0, "op": "style", "from": 7, "to": 8, "attrs": {"k": "f0"}}`},
			[]string{`{"r": 1, "op": "edit", "from": 3, "to": 3, "text": "x"}`},
			[]string{
				`{"r": 0, "op": "edit", "from": 11, "to": 11, "contents": [{"type": "img"}]}`,
				`{"op": "exchange"}`,
				`{"r": 1, "op": "edit", "from": 7, "to": 9}`,
			}, `<root><ul><li><p>xab</p><p>q<img></img>r</p></li></ul></root>`)
	})
}

// TestFlatDeepenCost checks that making a node real writes one marker per
// node however many real markers it holds: the markers inside are not
// rewritten.
func TestFlatDeepenCost(t *testing.T) {
	const n = 300
	var kids []string
	kids = append(kids, `{"type": "text", "value": "y"}`)
	for range n {
		kids = append(kids, `{"type": "img"}`)
	}
	// a paragraph of text and images in a list without an item: the item
	// holds the paragraph's marker and every image's
	init := `{"type": "root", "children": [{"type": "ul", "children": [{"type": "p", "children": [` +
		strings.Join(kids, ",") + `]}]}]}`
	s, err := ParseScript([]byte(`{"v": 2, "id": "deepen/cost", "replicas": 1, "init": ` + init + `,
		"steps": [{"r": 0, "op": "style", "from": 1, "to": 2, "attrs": {"k": "f0"}}]}`))
	require.NoError(t, err)
	written := 0
	flatEngine, crdt.FlatTestSchema = true, plainSchema()
	json.FlatMaterializeHook = func(clash, moved bool) {
		assert.False(t, clash)
		assert.False(t, moved)
		written++
	}
	defer func() { flatEngine, crdt.FlatTestSchema, json.FlatMaterializeHook = false, nil, nil }()
	r := Run(s)
	require.Equal(t, ResultPass, r.Result, r.Err)
	assert.Equal(t, `<root><ul><li k="f0"><p>y`+strings.Repeat(`<img></img>`, n)+`</p></li></ul></root>`, r.XML[0])
	assert.Equal(t, 2, written, "one materialization in each of the two runs (off, minVV)")
}

// TestFlatDeepenSplitThrough covers a split that copies the marker of a
// virtual ancestor, from inside a real node it holds, while another
// replica makes that ancestor real (deepening what it holds) and a third
// styles the item around it. The split makes the ancestor real first, so
// its copies are written with that node's deepening: without it the item's
// copy was deepened into a nested list, and whether the range write on the
// item reached the copy depended on the order the changes arrived in.
func TestFlatDeepenSplitThrough(t *testing.T) {
	// <ul>0 <li>1 <p>2 (virtual) <span>3 y4 z5 </span>6 </p>7 </li>8 </ul>9
	init := `{"type": "root", "children": [{"type": "ul", "children": [{"type": "li", "children": [
		{"type": "span", "children": [{"type": "text", "value": "yz"}]}]}]}]}`
	for k, orders := range []string{
		`[[1, 2], [0, 2], [0, 1]]`, `[[2, 1], [2, 0], [1, 0]]`,
		`[[1, 2], [2, 0], [1, 0]]`, `[[2, 1], [0, 2], [0, 1]]`,
	} {
		r, clashes := levelScript(t, plainSchema(), fmt.Sprintf(`{"v": 2, "id": "deepen/split-through/%d",
			"replicas": 3, "delivery": "exchange", "init": %s, "steps": [
			{"r": 0, "op": "style", "from": 1, "to": 2, "attrs": {"k": "f0"}},
			{"r": 1, "op": "style", "from": 2, "to": 3, "attrs": {"m": "f1"}},
			{"r": 2, "op": "edit", "from": 5, "to": 5, "split": 3},
			{"op": "exchange", "orders": %s},
			{"r": 2, "op": "snapshot"}]}`, k, init, orders))
		require.Equal(t, ResultPass, r.Result, "order %d: %s %s", k, r.Err, r.Checks)
		assert.Equal(t, `<root><ul><li k="f0"><p m="f1"><span>y</span></p></li>`+
			`<li k="f0"><p m="f1"><span>z</span></p></li></ul></root>`, r.XML[0], "order %d", k)
		assert.Zero(t, clashes)
	}
}

// TestFlatDeepenUnseen covers changes from replicas that have not seen the
// content as virtual. r0 wraps the empty paragraph in a list while r1
// types yz into it: on r2, which has both, yz is text in the list without
// an item, and r2 makes its item real (deepening yz). r1, still without
// the wrap, styles its paragraph (a range write up to z) and r3, with only
// the typing, splits that paragraph between y and z. r3's copy lands in
// the deepened extent and is deepened with it: z goes into the list next
// to y instead of after it (with key levels it went after the list). The
// range write compares stored levels, which no deepening marker changes,
// so every replica gives the copy the write whatever arrived first;
// compared by levels in the tree, the copy had the write on the replicas
// that had it before the deepening marker and not on the others.
func TestFlatDeepenUnseen(t *testing.T) {
	r, clashes := levelScript(t, plainSchema(), `{"v": 2, "id": "deepen/unseen", "replicas": 4,
		"init": {"type": "root", "children": [{"type": "p", "children": []}]},
		"steps": [
			{"r": 1, "op": "edit", "from": 1, "to": 1, "text": "yz"},
			{"r": 0, "op": "edit", "from": 0, "to": 2, "contents": [{"type": "ul", "children": [
				{"type": "li", "children": [{"type": "p", "children": []}]}]}]},
			{"r": 3, "op": "pull"},
			{"r": 2, "op": "sync"},
			{"op": "expect", "xml": [
				"<root><ul><li><p></p></li></ul></root>", "<root><p>yz</p></root>",
				"<root><ul><li><p></p></li><li><p>yz</p></li></ul></root>", "<root><p>yz</p></root>"]},
			{"r": 2, "op": "style", "from": 5, "to": 6, "attrs": {"m": "f1"}},
			{"r": 1, "op": "style", "from": 0, "to": 1, "attrs": {"k": "f0"}},
			{"r": 3, "op": "edit", "from": 2, "to": 2, "split": 1},
			{"r": 0, "op": "sync"}, {"r": 1, "op": "sync"}, {"r": 2, "op": "sync"}, {"r": 3, "op": "sync"},
			{"r": 3, "op": "snapshot"}]}`)
	require.Equal(t, ResultPass, r.Result, "%s %v %s", r.Err, r.Expects, r.Checks)
	assert.Equal(t, `<root><ul><li><p></p></li><li m="f1"><p>y</p></li><li><p k="f0">z</p></li></ul></root>`, r.XML[0])
	assert.Zero(t, clashes)
}

// logPerms runs, for every order of the blocks in the log, the script made
// of init, the steps before, the blocks in that order and a sync of every
// replica, and checks the result is want in each.
func logPerms(t *testing.T, replicas int, init string, before []string, blocks [][]string, want string) {
	t.Helper()
	var perms [][]int
	var permute func(p []int, rest []int)
	permute = func(p []int, rest []int) {
		if len(rest) == 0 {
			perms = append(perms, p)
			return
		}
		for i, k := range rest {
			permute(append(slices.Clone(p), k), append(slices.Clone(rest[:i]), rest[i+1:]...))
		}
	}
	var all []int
	for k := range blocks {
		all = append(all, k)
	}
	permute(nil, all)
	for _, perm := range perms {
		steps := slices.Clone(before)
		for _, k := range perm {
			steps = append(steps, blocks[k]...)
		}
		for r := range replicas {
			steps = append(steps, fmt.Sprintf(`{"r": %d, "op": "sync"}`, r))
		}
		steps = append(steps, `{"r": 0, "op": "snapshot"}`, fmt.Sprintf(`{"r": %d, "op": "snapshot"}`, replicas-1))
		r, clashes := levelScript(t, plainSchema(), fmt.Sprintf(`{"v": 2, "id": "deepen/perm/%v", "replicas": %d,
			"init": %s, "steps": [%s]}`, perm, replicas, init, strings.Join(steps, ",\n")))
		require.Equal(t, ResultPass, r.Result, "order %v: %s %v %s", perm, r.Err, r.Expects, r.Checks)
		assert.Equal(t, want, r.XML[0], "order %v", perm)
		assert.Zero(t, clashes, "order %v", perm)
	}
}

// TestFlatDeepenRangePieces pins which markers a range write reaches when
// the replicas that split or insert inside its range knew different
// deepening markers. A range write reaches the markers of its type whose
// elements (the marker a split copy names, or the marker itself) have the
// stored level of its marker's element: a stored level is the level a
// marker was written at less the deepening its writer knew there, so it
// does not depend on which deepening markers a writer had. Every case runs
// in every order of the concurrent changes in the log, with GC (I4) and
// snapshots.
func TestFlatDeepenRangePieces(t *testing.T) {
	// <ul>0 <li>1 (virtual) <p>2 q3 r4 s5 t6 </p>7 </li>8 </ul>9; r0 makes
	// the item real (the paragraph is deepened under it) and r2 has it
	const qrst = `{"type": "root", "children": [{"type": "ul", "children": [
		{"type": "p", "children": [{"type": "text", "value": "qrst"}]}]}]}`
	before := []string{
		`{"r": 0, "op": "style", "from": 1, "to": 2, "attrs": {"k": "f0"}}`,
		`{"r": 1, "op": "pull"}`,
	}

	t.Run("pieces split by replicas that did and did not see the item", func(t *testing.T) {
		// r1, which has the item, splits after q and styles the piece rst
		// (a range write up to t); r2, which has not, splits before t. Its
		// copy, written one level higher than r1's piece, is a piece of
		// the same paragraph and gets the write (it did not when copies
		// were matched by the level they were written at).
		logPerms(t, 3, qrst, before, [][]string{
			{
				`{"r": 1, "op": "edit", "from": 4, "to": 4, "split": 1}`,
				`{"r": 1, "op": "style", "from": 5, "to": 6, "attrs": {"m": "f1"}}`,
			},
			{`{"r": 2, "op": "edit", "from": 6, "to": 6, "split": 1}`},
		}, `<root><ul><li k="f0"><p>q</p><p m="f1">rs</p><p m="f1">t</p></li></ul></root>`)
	})

	t.Run("paragraphs inserted by replicas that did and did not see the item", func(t *testing.T) {
		// r2 (no item) styles the paragraph, a range write up to t. r1 (with
		// the item) splits after r and inserts X after the first half, in
		// the item: written at 3, stored at 2. r3 (no item) does the same
		// with Y between the two virtual items its split shows: written and
		// stored at 2. Both have the paragraph's stored level and get the
		// write; compared by the level they were written at, Y did and X
		// did not.
		logPerms(t, 4, qrst, before, [][]string{
			{`{"r": 2, "op": "style", "from": 2, "to": 3, "attrs": {"m": "f1"}}`},
			{
				`{"r": 1, "op": "edit", "from": 5, "to": 5, "split": 1}`,
				`{"r": 1, "op": "edit", "from": 6, "to": 6, "contents": [
					{"type": "p", "children": [{"type": "text", "value": "X"}]}]}`,
			},
			{
				`{"r": 3, "op": "edit", "from": 5, "to": 5, "split": 1}`,
				`{"r": 3, "op": "edit", "from": 7, "to": 7, "contents": [
					{"type": "p", "children": [{"type": "text", "value": "Y"}]}]}`,
			},
		}, `<root><ul><li k="f0"><p m="f1">qr</p><p m="f1">X</p><p m="f1">Y</p>`+
			`<p m="f1"></p><p m="f1">st</p></li></ul></root>`)
	})
}

// TestFlatDeepenPaddedCells covers the empty virtual cells a row is padded
// with: they are anchored after the same token, so markers made for two of
// them differ only by column. They are two nodes: as one, x and both styles
// went to one cell and the other stayed empty (with key levels too, and in
// fz/C7/6 typed text moved to the cell made real before it). The row shows
// its cells in token order, and r1's marker for the second cell, anchored
// after the same token, lands first.
func TestFlatDeepenPaddedCells(t *testing.T) {
	// <table>0 <tr>1 <td>2 <p>3 a4 </p>5 </td>6 <td>7 <p>8 b9 </p>10 </td>11
	// </tr>12 <tr>13 (padded) <td>14 <p>15 </p>16 </td>17 <td>18 <p>19 </p>20
	init := `{"type": "root", "children": [{"type": "table", "children": [
		{"type": "tr", "children": [
			{"type": "td", "children": [{"type": "p", "children": [{"type": "text", "value": "a"}]}]},
			{"type": "td", "children": [{"type": "p", "children": [{"type": "text", "value": "b"}]}]}]},
		{"type": "tr", "children": []}]}]}`
	deepenRun(t, plainSchema(), init,
		[]string{
			`{"r": 0, "op": "edit", "from": 19, "to": 19, "text": "x"}`,
			`{"r": 0, "op": "style", "from": 14, "to": 15, "attrs": {"k": "f0"}}`,
		},
		[]string{`{"r": 1, "op": "style", "from": 18, "to": 19, "attrs": {"m": "f1"}}`},
		nil, `<root><table><tr><td><p>a</p></td><td><p>b</p></td></tr>`+
			`<tr><td m="f1"><p>x</p></td><td k="f0"><p></p></td></tr></table></root>`)
}

// TestFlatDeepenNeighbours covers changes next to a node made real by a
// replica that did not see it made real: content put right before or
// right after it, its extent's end removed or moved, a wrap undone, a
// table cell, and two neighbours made real by two replicas.
//
// The marker that makes a node real goes right after the token before the
// node, and the extent ends at the node's last token. A concurrent change
// that puts content at the same place (the end of the node before, the
// start of the node, or after its end while its maker had typed more) is
// ordered against the marker by ticket. With an older ticket, content put
// before the node lands after the marker and is read into the node (the
// "known" cases below), and content put after the node lands before text
// its maker typed at the end, which then follows it. Key levels (d79e68e3)
// give the same views, except that a paragraph read into the node's range
// gets its range write here (it takes the rest of the text, as a pasted
// paragraph does). Telling such content from content put at the start of
// the node by a replica that knew the marker needs the insertion's origin,
// which the token line does not keep.
func TestFlatDeepenNeighbours(t *testing.T) {
	const pInTextNext = `{"type": "root", "children": [
		{"type": "p", "children": [{"type": "text", "value": "ab"}]},
		{"type": "text", "value": "yz"},
		{"type": "p", "children": [{"type": "text", "value": "cd"}]}]}`
	const textInUl = `{"type": "root", "children": [{"type": "ul", "children": [
		{"type": "p", "children": [{"type": "text", "value": "yz"}]}]}]}`
	const pInTr = `{"type": "root", "children": [{"type": "table", "children": [{"type": "tr", "children": [
		{"type": "p", "children": [{"type": "text", "value": "ab"}]}]}]}]}`
	style := func(r, from int, attrs string) string {
		return fmt.Sprintf(`{"r": %d, "op": "style", "from": %d, "to": %d, "attrs": %s}`, r, from, from+1, attrs)
	}
	// bump raises a replica's ticket by typing x twice before ab
	bump := func(r int) []string {
		x := fmt.Sprintf(`{"r": %d, "op": "edit", "from": 1, "to": 1, "text": "x"}`, r)
		return []string{x, x}
	}
	para := func(r, at int, text string) string {
		return fmt.Sprintf(`{"r": %d, "op": "edit", "from": %d, "to": %d, "contents": [
			{"type": "p", "children": [{"type": "text", "value": "%s"}]}]}`, r, at, at, text)
	}
	for _, c := range []struct {
		name, init string
		r0, r1     []string
		want       string
	}{
		{
			name: "text typed after the end deleted, then a paragraph after",
			init: pInText,
			r0:   []string{style(0, 4, `{"k": "f0"}`)},
			r1: []string{`{"r": 1, "op": "edit", "from": 6, "to": 7}`,
				`{"r": 1, "op": "edit", "from": 6, "to": 6, "contents": [{"type": "img"}]}`, para(1, 8, "P")},
			want: `<root><p>ab</p><p k="f0">y<img></img></p><p>P</p></root>`,
		},
		{
			name: "the end cut and typed into the next paragraph",
			init: pInTextNext,
			r0:   []string{style(0, 4, `{"k": "f0"}`)},
			r1: []string{`{"r": 1, "op": "edit", "from": 6, "to": 7}`,
				`{"r": 1, "op": "edit", "from": 10, "to": 10, "text": "z"}`},
			want: `<root><p>ab</p><p k="f0">y</p><p>cdz</p></root>`,
		},
		{
			name: "the list unwrapped while its item is made real",
			init: textInUl,
			r0:   []string{style(0, 1, `{"k": "f0"}`)},
			r1: []string{`{"r": 1, "op": "edit", "from": 0, "to": 7, "contents": [
				{"type": "p", "children": [{"type": "text", "value": "yz"}]}]}`},
			want: `<root><p>yz</p><ul><li k="f0"><p></p></li></ul></root>`,
		},
		{
			name: "a cell made real while the other splits its paragraph",
			init: pInTr,
			r0:   []string{style(0, 2, `{"k": "f0"}`)},
			r1:   []string{`{"r": 1, "op": "edit", "from": 5, "to": 5, "split": 1}`},
			want: `<root><table><tr><td k="f0"><p>a</p><p>b</p></td></tr></table></root>`,
		},
		{
			name: "a cell made real while the other adds a paragraph after the table",
			init: pInTr,
			r0:   []string{style(0, 2, `{"k": "f0"}`)},
			r1:   []string{para(1, 10, "P")},
			want: `<root><table><tr><td k="f0"><p>ab</p></td></tr></table><p>P</p></root>`,
		},
		{
			name: "two neighbours made real by two replicas",
			init: `{"type": "root", "children": [{"type": "p", "children": [{"type": "text", "value": "ab"}]},
				{"type": "text", "value": "y"}, {"type": "img"}, {"type": "text", "value": "z"}]}`,
			r0:   []string{`{"r": 0, "op": "near", "find": "y", "do": "style", "attrs": {"k": "f0"}}`},
			r1:   []string{`{"r": 1, "op": "near", "find": "z", "do": "style", "attrs": {"m": "f1"}}`},
			want: `<root><p>ab</p><p k="f0">y</p><p><img></img></p><p m="f1">z</p></root>`,
		},
		{
			name: "text after the start wrapped in a span",
			init: pInText,
			r0:   []string{style(0, 4, `{"k": "f0"}`)},
			r1: []string{`{"r": 1, "op": "edit", "from": 6, "to": 7, "contents": [
				{"type": "span", "children": [{"type": "text", "value": "Z"}]}]}`},
			want: `<root><p>ab</p><p k="f0">y<span>Z</span></p></root>`,
		},
		{
			name: "text typed before the node, with a newer ticket",
			init: pInText,
			r0:   []string{style(0, 4, `{"k": "f0"}`)},
			r1:   append(bump(1), `{"r": 1, "op": "edit", "from": 6, "to": 6, "text": "Q"}`),
			want: `<root><p>xxab</p><p>Q</p><p k="f0">yz</p></root>`,
		},
		{
			name: "known: text typed before the node, with an older ticket",
			init: pInText,
			r0:   append(bump(0), style(0, 6, `{"k": "f0"}`)),
			r1:   []string{`{"r": 1, "op": "edit", "from": 4, "to": 4, "text": "Q"}`},
			want: `<root><p>xxab</p><p k="f0">Qyz</p></root>`,
		},
		{
			name: "known: an image at the end of the paragraph before",
			init: pInText,
			r0:   append(bump(0), style(0, 6, `{"k": "f0"}`)),
			r1:   []string{`{"r": 1, "op": "edit", "from": 3, "to": 3, "contents": [{"type": "img"}]}`},
			want: `<root><p>xxab</p><p k="f0"><img></img>yz</p></root>`,
		},
		{
			name: "known: a paragraph before the node",
			init: pInText,
			r0:   append(bump(0), style(0, 6, `{"k": "f0"}`)),
			r1:   []string{para(1, 4, "P")},
			want: `<root><p>xxab</p><p k="f0"></p><p k="f0">P</p><p>yz</p></root>`,
		},
		{
			name: "known: an item before the item",
			init: `{"type": "root", "children": [{"type": "ul", "children": [
				{"type": "li", "children": [{"type": "p", "children": [{"type": "text", "value": "ab"}]}]},
				{"type": "p", "children": [{"type": "text", "value": "yz"}]}]}]}`,
			r0: []string{`{"r": 0, "op": "edit", "from": 3, "to": 3, "text": "x"}`,
				`{"r": 0, "op": "edit", "from": 3, "to": 3, "text": "x"}`, style(0, 9, `{"k": "f0"}`)},
			r1: []string{`{"r": 1, "op": "edit", "from": 7, "to": 7, "contents": [{"type": "li", "children": [
				{"type": "p", "children": [{"type": "text", "value": "L"}]}]}]}`},
			want: `<root><ul><li><p>xxab</p></li><li k="f0"><ul><li k="f0"><p>L</p></li></ul><p>yz</p></li></ul></root>`,
		},
		{
			name: "known: a paragraph after the node while its maker typed at its end",
			init: pInText,
			r0:   []string{`{"r": 0, "op": "edit", "from": 7, "to": 7, "text": "w"}`, style(0, 4, `{"k": "f0"}`)},
			r1:   []string{para(1, 8, "P")},
			want: `<root><p>ab</p><p k="f0">yz</p><p k="f0">Pw</p></root>`,
		},
		{
			name: "known: an item after the item while its maker typed at its end",
			init: textInUl,
			r0:   []string{`{"r": 0, "op": "edit", "from": 5, "to": 5, "text": "w"}`, style(0, 1, `{"k": "f0"}`)},
			r1: []string{`{"r": 1, "op": "edit", "from": 7, "to": 7, "contents": [{"type": "li", "children": [
				{"type": "p", "children": [{"type": "text", "value": "L"}]}]}]}`},
			want: `<root><ul><li k="f0"><p>yz</p><ul><li k="f0"><p>Lw</p></li></ul></li></ul></root>`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			deepenRun(t, plainSchema(), c.init, c.r0, c.r1, nil, c.want)
		})
	}
}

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
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
)

// levelScript runs a script on flat replicas corrected with schema and
// returns the record, counting the materializations whose markers a real
// node inside them closes.
func levelScript(t *testing.T, schema *crdt.FlatSchema, raw string) (Record, int) {
	t.Helper()
	s, err := ParseScript([]byte(raw))
	require.NoError(t, err)
	clashes := 0
	flatEngine, crdt.FlatTestSchema = true, schema
	json.FlatMaterializeHook = func(clash, _ bool) {
		if clash {
			clashes++
		}
	}
	defer func() { flatEngine, crdt.FlatTestSchema, json.FlatMaterializeHook = false, nil, nil }()
	return Run(s), clashes
}

// TestFlatLevelBetween covers markers that make virtual nodes real where
// a real marker inside is at the node's level (a level clash with the
// view's levels): the new marker deepens what the node holds, and each goes
// where its own node starts.
func TestFlatLevelBetween(t *testing.T) {
	t.Run("text typed at the root, then styled and typed after", func(t *testing.T) {
		// a3 C1 f-s: the styled virtual paragraph keeps its text
		r, clashes := levelScript(t, plainSchema(), `{"v": 2, "id": "level/root-text", "replicas": 1,
			"init": {"type": "root", "children": [
				{"type": "p", "children": [{"type": "text", "value": "ab"}]}]},
			"steps": [
				{"r": 0, "op": "edit", "from": 4, "to": 4, "text": "y"},
				{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}},
				{"r": 0, "op": "near", "find": "y", "do": "type", "text": "z"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err)
		assert.Equal(t, []string{`<root><p>ab</p><p k="f0">yz</p></root>`}, r.XML)
		assert.Zero(t, clashes)
	})

	t.Run("each marker goes where its node starts", func(t *testing.T) {
		// a3 C5 f-e instext-before-10~pastx-010: x's text marker and the one
		// left for "f" end up in one virtual paragraph, in two virtual
		// inline-texts. Enter after x makes both real; the inline-text's
		// marker goes before its own first token, so it does not take in
		// the empty inline-text before it.
		r, clashes := levelScript(t, zeroSchema(false), `{"v": 2, "id": "level/chain", "replicas": 2,
			"delivery": "exchange",
			"init": {"type": "content", "children": [
				{"type": "paragraph", "attributes": {"id": "p1"}, "children": [
					{"type": "inline-text", "children": [{"type": "text", "value": "ab"}]},
					{"type": "inline-text", "attributes": {"bold": "true"},
						"children": [{"type": "text", "value": "cd"}]}]},
				{"type": "paragraph", "attributes": {"id": "p2"}, "children": [
					{"type": "inline-text", "children": [{"type": "text", "value": "ef"}]}]}]},
			"steps": [
				{"r": 0, "op": "edit", "from": 11, "to": 11, "text": "x"},
				{"r": 1, "op": "edit", "from": 7, "to": 13, "contents": [
					{"type": "paragraph", "children": [
						{"type": "inline-text", "children": [{"type": "text", "value": "M"}]}]},
					{"type": "paragraph", "children": [
						{"type": "inline-text", "children": [{"type": "text", "value": "N"}]}]}]},
				{"op": "exchange"},
				{"r": 0, "op": "near", "find": "x", "do": "enter"},
				{"op": "exchange"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err)
		require.Len(t, r.XML, 2)
		assert.Contains(t, r.XML[0], `<paragraph><inline-text></inline-text>`+
			`<inline-text>x</inline-text><inline-text>f</inline-text></paragraph>`)
		assert.Equal(t, r.XML[0], r.XML[1])
		assert.Zero(t, clashes)
	})
}

// TestFlatLevelSameNode covers replicas that make the same virtual node
// real concurrently, from views that differ. A new marker's level in the
// tree is the view's level of its node, counted from the real parent
// outside the markers of its anchor, so the markers are one node however
// the rest of the views differ and in whichever order their runs land.
func TestFlatLevelSameNode(t *testing.T) {
	const pInit = `{"type": "root", "children": [
		{"type": "p", "children": [{"type": "text", "value": "ab"}]}]}`
	const liInit = `{"type": "root", "children": [
		{"type": "li", "children": [{"type": "p", "children": [{"type": "text", "value": "x"}]}]}]}`

	t.Run("both style the paragraph of text typed at the root", func(t *testing.T) {
		r, _ := levelScript(t, plainSchema(), `{"v": 2, "id": "level/same-style", "replicas": 2,
			"delivery": "exchange", "init": `+pInit+`,
			"steps": [
				{"r": 0, "op": "edit", "from": 4, "to": 4, "text": "y"},
				{"op": "exchange"},
				{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}},
				{"r": 1, "op": "style", "from": 4, "to": 5, "attrs": {"m": "f1"}},
				{"op": "exchange"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err)
		assert.Equal(t, `<root><p>ab</p><p k="f0" m="f1">y</p></root>`, r.XML[0])
	})

	t.Run("one styles, one puts an image in its text", func(t *testing.T) {
		r, _ := levelScript(t, plainSchema(), `{"v": 2, "id": "level/same-img", "replicas": 2,
			"delivery": "exchange", "init": `+pInit+`,
			"steps": [
				{"r": 0, "op": "edit", "from": 4, "to": 4, "text": "yz"},
				{"op": "exchange"},
				{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}},
				{"r": 1, "op": "edit", "from": 6, "to": 6, "contents": [{"type": "img"}]},
				{"op": "exchange"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err)
		assert.Equal(t, `<root><p>ab</p><p k="f0">y<img></img>z</p></root>`, r.XML[0])
	})

	t.Run("one has seen text typed before the paragraph", func(t *testing.T) {
		r, _ := levelScript(t, plainSchema(), `{"v": 2, "id": "level/same-before", "replicas": 3,
			"init": `+pInit+`,
			"steps": [
				{"r": 0, "op": "edit", "from": 4, "to": 4, "text": "y"},
				{"r": 1, "op": "sync"}, {"r": 2, "op": "sync"},
				{"r": 2, "op": "edit", "from": 4, "to": 4, "text": "w"},
				{"r": 1, "op": "sync"},
				{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}},
				{"r": 1, "op": "style", "from": 7, "to": 8, "attrs": {"m": "f1"}}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err)
		assert.Equal(t, `<root><p>ab</p><p>w</p><p k="f0" m="f1">y</p></root>`, r.XML[0])
	})

	t.Run("one has seen the paragraph made real by a third", func(t *testing.T) {
		r, _ := levelScript(t, plainSchema(), `{"v": 2, "id": "level/same-third", "replicas": 3,
			"init": `+pInit+`,
			"steps": [
				{"r": 0, "op": "edit", "from": 4, "to": 4, "text": "yz"},
				{"r": 1, "op": "sync"}, {"r": 2, "op": "sync"},
				{"r": 2, "op": "edit", "from": 6, "to": 6, "contents": [{"type": "img"}]},
				{"r": 1, "op": "sync"},
				{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}},
				{"r": 1, "op": "style", "from": 4, "to": 5, "attrs": {"m": "f1"}}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err)
		assert.Equal(t, `<root><p>ab</p><p k="f0" m="f1">y<img></img>z</p></root>`, r.XML[0])
	})

	t.Run("one styles the list, one the paragraph after it", func(t *testing.T) {
		r, _ := levelScript(t, plainSchema(), `{"v": 2, "id": "level/same-list", "replicas": 2,
			"delivery": "exchange", "init": `+liInit+`,
			"steps": [
				{"r": 0, "op": "edit", "from": 7, "to": 7, "text": "y"},
				{"op": "exchange"},
				{"r": 0, "op": "style", "from": 7, "to": 8, "attrs": {"k": "f0"}},
				{"r": 1, "op": "style", "from": 0, "to": 1, "attrs": {"m": "f1"}},
				{"op": "exchange"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err)
		assert.Equal(t, `<root><ul m="f1"><li><p>x</p></li></ul><p k="f0">y</p></root>`, r.XML[0])
	})

	t.Run("one has made the list before the paragraph real", func(t *testing.T) {
		// Making the list real must not take the paragraph after it in on
		// that replica only (as a key level once did), or its marker for the
		// paragraph goes under the list and is another node than the other's.
		r, _ := levelScript(t, plainSchema(), `{"v": 2, "id": "level/same-list-seen", "replicas": 2,
			"delivery": "exchange", "init": `+liInit+`,
			"steps": [
				{"r": 0, "op": "edit", "from": 7, "to": 7, "text": "y"},
				{"op": "exchange"},
				{"r": 0, "op": "style", "from": 0, "to": 1, "attrs": {"m": "f1"}},
				{"op": "expect", "xml": [
					"<root><ul m=\"f1\"><li><p>x</p></li></ul><p>y</p></root>",
					"<root><ul><li><p>x</p></li></ul><p>y</p></root>"]},
				{"r": 0, "op": "style", "from": 7, "to": 8, "attrs": {"k": "f0"}},
				{"r": 1, "op": "style", "from": 7, "to": 8, "attrs": {"n": "f2"}},
				{"op": "exchange"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err, r.Expects)
		assert.Equal(t, `<root><ul m="f1"><li><p>x</p></li></ul><p k="f0" n="f2">y</p></root>`, r.XML[0])
	})

	t.Run("an inline-text made real with its paragraph or alone", func(t *testing.T) {
		// r0 makes the inline-text real together with its virtual paragraph,
		// r1 makes the paragraph real first and the inline-text after. Each
		// marker carries the first token of its own node, so both
		// inline-text markers are one node.
		r, _ := levelScript(t, zeroSchema(false), `{"v": 2, "id": "level/same-chain", "replicas": 2,
			"delivery": "exchange",
			"init": {"type": "content", "children": [
				{"type": "paragraph", "attributes": {"id": "p1"}, "children": [
					{"type": "inline-text", "children": [{"type": "text", "value": "ab"}]},
					{"type": "inline-text", "attributes": {"bold": "true"},
						"children": [{"type": "text", "value": "cd"}]}]},
				{"type": "paragraph", "attributes": {"id": "p2"}, "children": [
					{"type": "inline-text", "children": [{"type": "text", "value": "ef"}]}]}]},
			"steps": [
				{"r": 0, "op": "edit", "from": 11, "to": 11, "text": "x"},
				{"r": 1, "op": "edit", "from": 7, "to": 13, "contents": [
					{"type": "paragraph", "children": [
						{"type": "inline-text", "children": [{"type": "text", "value": "M"}]}]},
					{"type": "paragraph", "children": [
						{"type": "inline-text", "children": [{"type": "text", "value": "N"}]}]}]},
				{"op": "exchange"},
				{"r": 0, "op": "style", "from": 22, "to": 23, "attrs": {"k": "f0"}},
				{"r": 1, "op": "style", "from": 19, "to": 20, "attrs": {"m": "f1"}},
				{"r": 1, "op": "style", "from": 22, "to": 23, "attrs": {"n": "f2"}},
				{"op": "exchange"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err)
		assert.Contains(t, r.XML[0], `<paragraph m="f1"><inline-text></inline-text>`+
			`<inline-text k="f0" n="f2">xf</inline-text></paragraph>`)
	})
}

// TestFlatLevelFollowers covers the siblings after a node made real. They
// start with a marker at the level of its first marker, which closed the
// virtual node. The new marker is at the virtual node's level and the
// deepening ends with the node, so they close it too. (With key levels the
// new marker sat below that level and the siblings had to be made real.)
func TestFlatLevelFollowers(t *testing.T) {
	const pInit = `{"type": "root", "children": [
		{"type": "p", "children": [{"type": "text", "value": "ab"}]}]}`

	t.Run("two runs of text typed at the root, the first styled", func(t *testing.T) {
		r, _ := levelScript(t, plainSchema(), `{"v": 2, "id": "level/follow-root", "replicas": 1,
			"init": `+pInit+`,
			"steps": [
				{"r": 0, "op": "edit", "from": 4, "to": 4, "text": "y"},
				{"r": 0, "op": "edit", "from": 7, "to": 7, "text": "z"},
				{"r": 0, "op": "edit", "from": 10, "to": 10, "text": "w"},
				{"op": "expect", "xml": ["<root><p>ab</p><p>y</p><p>z</p><p>w</p></root>"]},
				{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}},
				{"r": 0, "op": "snapshot"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err, r.Expects)
		assert.Equal(t, []string{`<root><p>ab</p><p k="f0">y</p><p>z</p><p>w</p></root>`}, r.XML)
	})

	t.Run("two inline-texts typed at one place, the first styled", func(t *testing.T) {
		// a3 C5 f-s instext-before-0~instext-before-0 (a smaller document)
		view := func(attr string) string {
			return `<content><paragraph><inline-text` + attr + `>y</inline-text></paragraph>` +
				`<paragraph><inline-text>x</inline-text></paragraph>` +
				`<paragraph id="p1"><inline-text>ab</inline-text></paragraph></content>`
		}
		before := strconv.Quote(view(""))
		r, _ := levelScript(t, zeroSchema(false), `{"v": 2, "id": "level/follow-inline", "replicas": 2,
			"delivery": "exchange",
			"init": {"type": "content", "children": [
				{"type": "paragraph", "attributes": {"id": "p1"}, "children": [
					{"type": "inline-text", "children": [{"type": "text", "value": "ab"}]}]}]},
			"steps": [
				{"r": 0, "op": "edit", "from": 0, "to": 0, "text": "x"},
				{"r": 1, "op": "edit", "from": 0, "to": 0, "text": "y"},
				{"op": "exchange"},
				{"op": "expect", "xml": [`+before+`, `+before+`]},
				{"r": 0, "op": "near", "find": "y", "do": "style", "attrs": {"k": "f0"}},
				{"op": "exchange"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err, r.Expects)
		assert.Equal(t, view(` k="f0"`), r.XML[0])
	})

	t.Run("a list after the styled paragraph is not taken in", func(t *testing.T) {
		// a3 C3 f-s enter2-0100@end~instext-before-1: the paragraph does not
		// take the list's item, so the list closes it as before and stays
		// virtual, and the paragraph after the list stays out of it.
		r, _ := levelScript(t, plainSchema(), `{"v": 2, "id": "level/follow-list", "replicas": 2,
			"delivery": "exchange",
			"init": {"type": "root", "children": [
				{"type": "ul", "children": [
					{"type": "li", "children": [{"type": "p", "children": [{"type": "text", "value": "ab"}]}]},
					{"type": "li", "children": [{"type": "p", "children": [{"type": "text", "value": "cd"}]}]}]},
				{"type": "p", "children": [{"type": "text", "value": "ef"}]}]},
			"steps": [
				{"r": 0, "op": "edit", "from": 11, "to": 11, "split": 2},
				{"r": 1, "op": "edit", "from": 14, "to": 14, "text": "y"},
				{"op": "exchange"},
				{"r": 0, "op": "near", "find": "y", "do": "style", "attrs": {"k": "f0"}},
				{"op": "exchange"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err)
		assert.Equal(t, `<root><ul><li><p>ab</p></li><li><p>cd</p></li></ul>`+
			`<p k="f0">y</p><ul><li><p></p></li></ul><p>ef</p></root>`, r.XML[0])
	})

	t.Run("text typed after the styled paragraph", func(t *testing.T) {
		// z's text marker is at the root's child level, which closes the
		// styled paragraph (at that level too), so z gets a paragraph of its
		// own. (With key levels the paragraph sat below that level and took
		// z in.)
		r, _ := levelScript(t, plainSchema(), `{"v": 2, "id": "level/follow-typed", "replicas": 2,
			"delivery": "exchange", "init": `+pInit+`,
			"steps": [
				{"r": 0, "op": "edit", "from": 4, "to": 4, "text": "y"},
				{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}},
				{"r": 0, "op": "edit", "from": 7, "to": 7, "text": "z"},
				{"op": "exchange"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err)
		assert.Equal(t, `<root><p>ab</p><p k="f0">y</p><p>z</p></root>`, r.XML[0])
	})

	t.Run("text typed after the paragraph while another styles it", func(t *testing.T) {
		// The same with the typing concurrent: z goes in after the end of the
		// extent the new paragraph deepens, so it is not deepened and
		// closes the paragraph on both replicas.
		r, _ := levelScript(t, plainSchema(), `{"v": 2, "id": "level/follow-concurrent", "replicas": 2,
			"delivery": "exchange", "init": `+pInit+`,
			"steps": [
				{"r": 0, "op": "edit", "from": 4, "to": 4, "text": "y"},
				{"op": "exchange"},
				{"r": 0, "op": "style", "from": 4, "to": 5, "attrs": {"k": "f0"}},
				{"r": 1, "op": "edit", "from": 7, "to": 7, "text": "z"},
				{"op": "exchange"}]}`)
		require.Equal(t, ResultPass, r.Result, r.Err)
		assert.Equal(t, `<root><p>ab</p><p k="f0">y</p><p>z</p></root>`, r.XML[0])
	})
}

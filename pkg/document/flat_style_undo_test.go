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

package document_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/test/helper"
)

// TestFlatTreeRangeStyleUndo checks that the undo of a range style puts
// back each piece it reached as that piece was, not the start marker's
// previous value on every piece.
func TestFlatTreeRangeStyleUndo(t *testing.T) {
	actorA, _ := time.ActorIDFromHex("000000000000000000000001")
	actorB, _ := time.ActorIDFromHex("000000000000000000000002")
	key := helper.TestKey(t)
	d1, d2 := document.New(key), document.New(key)
	d1.SetActor(actorA)
	d2.SetActor(actorB)
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTree("f", json.TreeNode{Type: "root", Children: []json.TreeNode{{
			Type: "p", Attributes: map[string]string{"a": "1"},
			Children: []json.TreeNode{{Type: "text", Value: "abcd"}},
		}}})
		return nil
	}))
	broadcast(t, d1, d2)
	require.NoError(t, d1.ClearHistory())

	// d2 splits p and styles the second piece; d1, not knowing it, styles
	// p over its whole range, which reaches the piece when the split
	// arrives. d2's style is the later one.
	require.NoError(t, d2.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(3, 3, nil, 1)
		return nil
	}))
	require.NoError(t, d2.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Style(4, 5, map[string]string{"a": "2"})
		return nil
	}))
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Style(0, 1, map[string]string{"a": "3"})
		return nil
	}))
	broadcast(t, d1, d2)
	broadcast(t, d2, d1)
	want := `<root><p a="3">ab</p><p a="2">cd</p></root>`
	assert.Equal(t, want, flatXML(d1, "f"))
	assert.Equal(t, want, flatXML(d2, "f"))

	require.NoError(t, d1.Undo())
	broadcast(t, d1, d2)
	want = `<root><p a="1">ab</p><p a="2">cd</p></root>`
	assert.Equal(t, want, flatXML(d1, "f"))
	assert.Equal(t, want, flatXML(d2, "f"))

	require.NoError(t, d1.Redo())
	broadcast(t, d1, d2)
	want = `<root><p a="3">ab</p><p a="2">cd</p></root>`
	assert.Equal(t, want, flatXML(d1, "f"))
	assert.Equal(t, want, flatXML(d2, "f"))
}

// TestFlatTreeRangeStyleUndoReachesConcurrentSplit checks that the undo of
// a range style reaches a piece another replica splits off concurrently,
// as the style itself did: the copy holds the style, and the undo of the
// piece it was split from takes it back on both.
func TestFlatTreeRangeStyleUndoReachesConcurrentSplit(t *testing.T) {
	actorA, _ := time.ActorIDFromHex("000000000000000000000001")
	actorB, _ := time.ActorIDFromHex("000000000000000000000002")
	key := helper.TestKey(t)
	d1, d2 := document.New(key), document.New(key)
	d1.SetActor(actorA)
	d2.SetActor(actorB)
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTree("f", json.TreeNode{Type: "root", Children: []json.TreeNode{{
			Type: "p", Children: []json.TreeNode{{Type: "text", Value: "abcd"}},
		}}})
		return nil
	}))
	broadcast(t, d1, d2)
	require.NoError(t, d1.ClearHistory())

	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Style(0, 1, map[string]string{"bold": "true"})
		return nil
	}))
	broadcast(t, d1, d2)

	// d2 splits the paragraph while d1 undoes the style
	require.NoError(t, d2.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(3, 3, nil, 1)
		return nil
	}))
	require.NoError(t, d1.Undo())
	broadcast(t, d1, d2)
	broadcast(t, d2, d1)
	want := `<root><p>ab</p><p>cd</p></root>`
	assert.Equal(t, want, flatXML(d1, "f"))
	assert.Equal(t, want, flatXML(d2, "f"))

	// the redo writes the style back over the same range, the copy too
	require.NoError(t, d1.Redo())
	broadcast(t, d1, d2)
	want = `<root><p bold="true">ab</p><p bold="true">cd</p></root>`
	assert.Equal(t, want, flatXML(d1, "f"))
	assert.Equal(t, want, flatXML(d2, "f"))
}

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

package json_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/yorkie-team/yorkie/pkg/document/json"
)

func eventParas(attrs map[string]string, texts ...string) *json.TreeNode {
	root := &json.TreeNode{Type: "root"}
	for _, s := range texts {
		root.Children = append(root.Children, json.TreeNode{
			Type: "p", Attributes: attrs, Children: []json.TreeNode{{Type: "text", Value: s}},
		})
	}
	return root
}

func TestFlatTreeChanges(t *testing.T) {
	t.Run("same views have no change", func(t *testing.T) {
		fine, block := json.FlatTreeChanges(nil, eventParas(nil, "ab"), eventParas(nil, "ab"))
		assert.Nil(t, fine)
		assert.Nil(t, block)
	})

	t.Run("typing is a text change", func(t *testing.T) {
		fine, block := json.FlatTreeChanges(nil, eventParas(nil, "ab"), eventParas(nil, "axb"))
		assert.Len(t, block, 1)
		assert.Len(t, fine, 1)
		assert.Equal(t, "text", fine[0].Kind)
		assert.Equal(t, 2, fine[0].From)
		assert.Equal(t, 2, fine[0].To)
		assert.Equal(t, "x", fine[0].Value[0].Value)
	})

	t.Run("enter is a split", func(t *testing.T) {
		fine, _ := json.FlatTreeChanges(nil, eventParas(nil, "ab"), eventParas(nil, "a", "b"))
		assert.Equal(t, []json.FlatTreeChange{{Kind: "split", From: 2, To: 2, SplitLevel: 1}}, fine)
	})

	t.Run("deleting a boundary is a merge", func(t *testing.T) {
		fine, _ := json.FlatTreeChanges(nil, eventParas(nil, "a", "b"), eventParas(nil, "ab"))
		assert.Equal(t, []json.FlatTreeChange{{Kind: "merge", From: 2, To: 4, MergeLevel: 1}}, fine)
	})

	t.Run("an attribute is a style change", func(t *testing.T) {
		fine, _ := json.FlatTreeChanges(nil, eventParas(nil, "ab"), eventParas(map[string]string{"k": "v"}, "ab"))
		assert.Equal(t, []json.FlatTreeChange{{
			Kind: "style", From: 0, To: 1, Attributes: map[string]string{"k": "v"},
		}}, fine)
	})
}

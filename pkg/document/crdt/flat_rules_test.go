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

package crdt_test

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
)

// flatSchemaVector is a derived schema as testdata/flat_rules.json writes
// it.
type flatSchemaVector struct {
	Accept   map[string][]string `json:"accept"`
	Atomic   []string            `json:"atomic"`
	Default  map[string]string   `json:"default"`
	Required []string            `json:"required"`
	Scoped   []string            `json:"scoped"`
	Grid     *struct {
		Table string `json:"table"`
		Row   string `json:"row"`
		Cell  string `json:"cell"`
	} `json:"grid"`
}

func vectorOf(s *crdt.FlatSchema) *flatSchemaVector {
	if s == nil {
		return nil
	}
	set := func(m map[string]bool) []string {
		out := []string{}
		for k, v := range m {
			if v {
				out = append(out, k)
			}
		}
		slices.Sort(out)
		return out
	}
	v := &flatSchemaVector{
		Accept:   s.Accept,
		Atomic:   set(s.Atomic),
		Default:  s.Default,
		Required: set(s.Required),
		Scoped:   set(s.Scoped),
	}
	if s.Grid != nil {
		v.Grid = &struct {
			Table string `json:"table"`
			Row   string `json:"row"`
			Cell  string `json:"cell"`
		}{s.Grid.Table, s.Grid.Row, s.Grid.Cell}
	}
	return v
}

// TestFlatSchemaVectors derives the schema of every case of the vectors the
// JS SDK shares.
func TestFlatSchemaVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/flat_rules.json")
	require.NoError(t, err)
	var file struct {
		Cases []struct {
			Name   string              `json:"name"`
			Rules  []crdt.FlatTreeRule `json:"rules"`
			Schema *flatSchemaVector   `json:"schema"`
			Error  bool                `json:"error"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(data, &file))
	require.NotEmpty(t, file.Cases)
	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) {
			s, err := crdt.NewFlatSchema(c.Rules)
			if c.Error {
				assert.ErrorIs(t, err, crdt.ErrInvalidFlatTreeRules)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.Schema, vectorOf(s))
		})
	}
}

func TestFlatTreeRules(t *testing.T) {
	rules := []crdt.FlatTreeRule{
		{NodeType: "ul", Content: "li+"},
		{NodeType: "li", Content: "p+"},
	}

	t.Run("the view is corrected with the tree's own schema", func(t *testing.T) {
		tokens := []crdt.FlatToken{
			{Marker: crdt.NewFlatMarker("ul", crdt.IntLevel(1))},
		}
		plain := crdt.NewFlatTree(tick(1), tokens, "root")
		assert.Equal(t, "<root><ul></ul></root>", plain.ToXML())
		assert.Nil(t, plain.Schema())

		ruled := crdt.NewFlatTree(tick(1), tokens, "root")
		require.NoError(t, ruled.SetRules(rules))
		assert.Equal(t, "<root><ul><li><p></p></li></ul></root>", ruled.ToXML())
		assert.Equal(t, "<root><ul></ul></root>", plain.ToXML(), "one tree's rules are not another's")
	})

	t.Run("bad rules are refused and leave the schema as it was", func(t *testing.T) {
		tree := crdt.NewFlatTree(tick(1), nil, "root")
		require.NoError(t, tree.SetRules(rules))
		err := tree.SetRules([]crdt.FlatTreeRule{{NodeType: "p", Content: "(text"}})
		assert.True(t, errors.Is(err, crdt.ErrInvalidFlatTreeRules))
		assert.Equal(t, rules, tree.Rules())
		require.NoError(t, tree.SetRules(nil))
		assert.Nil(t, tree.Rules())
		assert.Nil(t, tree.Schema())
	})

	t.Run("the rules count in the data size and are copied", func(t *testing.T) {
		plain := crdt.NewFlatTree(tick(1), flatParas("ab"), "root")
		ruled := crdt.NewFlatTree(tick(1), flatParas("ab"), "root")
		withScoped := append(slices.Clone(rules), crdt.FlatTreeRule{NodeType: "td", TableRole: "", Scoped: true})
		require.NoError(t, ruled.SetRules(withScoped))
		// ul li+ li p+ td: 11 UTF-16 units, 2 bytes each, and 1 for scoped
		assert.Equal(t, plain.DataSize().Data+23, ruled.DataSize().Data)
		assert.Equal(t, plain.DataSize().Meta, ruled.DataSize().Meta)

		cp, err := ruled.DeepCopy()
		require.NoError(t, err)
		assert.Equal(t, withScoped, cp.(*crdt.FlatTree).Rules())
		assert.Same(t, ruled.Schema(), cp.(*crdt.FlatTree).Schema())
		assert.Equal(t, ruled.DataSize(), cp.DataSize())
	})
}

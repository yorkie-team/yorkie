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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
)

// TestFlatTestRules checks that the rules of the test schemas derive the
// schemas the flat runs were corrected with when they were written by hand
// (before FlatTree carried its rules), so moving to rules changed no run.
func TestFlatTestRules(t *testing.T) {
	t.Setenv("SPACE_SCHEMA", "")

	t.Run("space", func(t *testing.T) {
		assert.Equal(t, &crdt.FlatSchema{
			Accept: map[string][]string{
				"ul": {"li"}, "li": {"p", "ul"},
				"table": {"tr"}, "tr": {"td"}, "td": {"p"},
			},
			Atomic:   map[string]bool{"img": true, "i": true, "b": true},
			Default:  map[string]string{"ul": "li", "li": "p", "table": "tr", "tr": "td", "td": "p"},
			Required: map[string]bool{"ul": true, "li": true, "table": true, "tr": true, "td": true},
			Scoped:   map[string]bool{"table": true, "tr": true, "td": true},
			Grid:     &crdt.FlatGrid{Table: "table", Row: "tr", Cell: "td"},
		}, flatSchemaOf(spaceRules()))
	})

	zero := func(marked bool) *crdt.FlatSchema {
		it := []string{"text"}
		if marked {
			it = append(it, "never")
		}
		return &crdt.FlatSchema{
			Accept: map[string][]string{
				"content":     {"paragraph", "table"},
				"paragraph":   {"inline-text", "inline-image"},
				"inline-text": it,
				"table":       {"table-row"}, "table-row": {"table-cell"}, "table-cell": {"paragraph"},
			},
			Atomic: map[string]bool{"inline-image": true},
			Default: map[string]string{
				"content": "paragraph", "paragraph": "inline-text",
				"table": "table-row", "table-row": "table-cell", "table-cell": "paragraph",
			},
			Required: map[string]bool{"table": true, "table-row": true, "table-cell": true},
			Scoped:   map[string]bool{"table": true, "table-row": true, "table-cell": true},
			Grid:     &crdt.FlatGrid{Table: "table", Row: "table-row", Cell: "table-cell"},
		}
	}
	t.Run("zero", func(t *testing.T) {
		assert.Equal(t, zero(false), flatSchemaOf(zeroRules(false)))
		t.Setenv("SPACE_SCHEMA", "zero")
		assert.Equal(t, zero(false), flatSchemaOf(spaceRules()))
	})
	t.Run("zero-marked", func(t *testing.T) {
		assert.Equal(t, zero(true), flatSchemaOf(zeroRules(true)))
		t.Setenv("SPACE_SCHEMA", "zero-marked")
		assert.Equal(t, zero(true), flatSchemaOf(spaceRules()))
	})

	t.Run("plain", func(t *testing.T) {
		hand := &crdt.FlatSchema{
			Accept: map[string][]string{
				"root": {"p", "h1", "ul", "table"},
				"p":    {"text", "span", "img"}, "h1": {"text", "span", "img"},
				"span": {"text"}, "ul": {"li"}, "li": {"p", "ul"},
				"table": {"tr"}, "tr": {"td"}, "td": {"p"},
			},
			Atomic: map[string]bool{"img": true},
			Default: map[string]string{
				"root": "p", "ul": "li", "li": "p", "table": "tr", "tr": "td", "td": "p", "span": "text",
			},
			Required: map[string]bool{"ul": true, "li": true, "table": true, "tr": true, "td": true},
			Scoped:   map[string]bool{"table": true, "tr": true, "td": true},
			Grid:     &crdt.FlatGrid{Table: "table", Row: "tr", Cell: "td"},
		}
		// Two defaults differ, neither read: a default is never the text
		// type, so span has none (the view skipped "text" anyway: text wraps
		// nothing and span is not required), and p and h1 get span, the
		// first type they take after text, which the wrapping search already
		// tried first among their children (and neither is required).
		delete(hand.Default, "span")
		hand.Default["p"], hand.Default["h1"] = "span", "span"
		assert.Equal(t, hand, flatSchemaOf(plainRules()))
	})

	t.Run("none", func(t *testing.T) {
		s, err := crdt.NewFlatSchema(nil)
		require.NoError(t, err)
		assert.Nil(t, s)
	})
}

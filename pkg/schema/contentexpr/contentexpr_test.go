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

package contentexpr_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/schema/contentexpr"
)

func TestParse(t *testing.T) {
	t.Run("the JS SDK's shapes", func(t *testing.T) {
		e, err := contentexpr.Parse("paragraph+")
		require.NoError(t, err)
		assert.Equal(t, &contentexpr.Expr{Kind: contentexpr.Repeat, Min: 1, Max: contentexpr.Unbounded,
			Children: []*contentexpr.Expr{{Kind: contentexpr.Node, NodeType: "paragraph"}}}, e)

		e, err = contentexpr.Parse("heading paragraph | (a | b)?")
		require.NoError(t, err)
		assert.Equal(t, contentexpr.Alternative, e.Kind)
		assert.Equal(t, contentexpr.Sequence, e.Children[0].Kind)
		assert.Equal(t, contentexpr.Repeat, e.Children[1].Kind)
		assert.Equal(t, 1, e.Children[1].Max)

		e, err = contentexpr.Parse("   ")
		require.NoError(t, err)
		assert.Equal(t, &contentexpr.Expr{Kind: contentexpr.Sequence}, e)

		e, err = contentexpr.Parse("inline-text*")
		require.NoError(t, err)
		assert.Equal(t, "inline-text", e.Children[0].NodeType, "a name may hold '-'")
	})

	t.Run("malformed expressions", func(t *testing.T) {
		for _, expr := range []string{"(a", "a)", "a & b", "+", "a | (", "a ++"} {
			_, err := contentexpr.Parse(expr)
			assert.ErrorIs(t, err, contentexpr.ErrInvalidExpression, expr)
		}
	})

	t.Run("nesting and length are bounded", func(t *testing.T) {
		nest := func(n int) string { return strings.Repeat("(", n) + "p" + strings.Repeat(")", n) }
		e, err := contentexpr.Parse(nest(contentexpr.MaxDepth) + "+")
		require.NoError(t, err)
		assert.Equal(t, []string{"p"}, e.First(func(n string) []string { return []string{n} }))

		_, err = contentexpr.Parse(nest(contentexpr.MaxDepth + 1))
		assert.ErrorIs(t, err, contentexpr.ErrInvalidExpression)

		// Deep enough to overflow the stack of a parser without the bound,
		// refused at once.
		_, err = contentexpr.Parse(strings.Repeat("(", 8<<20))
		assert.ErrorIs(t, err, contentexpr.ErrInvalidExpression)

		at := "p" + strings.Repeat(" ", contentexpr.MaxLength-1)
		_, err = contentexpr.Parse(at)
		assert.NoError(t, err)
		_, err = contentexpr.Parse(at + " ")
		assert.ErrorIs(t, err, contentexpr.ErrInvalidExpression)
	})
}

func TestMatch(t *testing.T) {
	resolve := contentexpr.GroupResolver([]contentexpr.Rule{
		{NodeType: "p", Group: "block"},
		{NodeType: "h", Group: "block heading"},
	})
	assert.Equal(t, []string{"p", "h"}, resolve("block"))
	assert.Equal(t, []string{"h"}, resolve("heading"))
	assert.Equal(t, []string{"x"}, resolve("x"))

	for _, c := range []struct {
		expr  string
		types []string
		ok    bool
	}{
		{"block+", []string{"p", "h", "p"}, true},
		{"block+", nil, false},
		{"block*", nil, true},
		{"heading block*", []string{"h", "p"}, true},
		{"heading block*", []string{"p"}, false},
		{"p* p", []string{"p", "p"}, true},
		{"p? h", []string{"h"}, true},
		{"(p | h)+ x", []string{"p", "h", "x"}, true},
		{"", nil, true},
		{"", []string{"p"}, false},
	} {
		e, err := contentexpr.Parse(c.expr)
		require.NoError(t, err)
		assert.Equal(t, c.ok, contentexpr.Match(e, c.types, resolve), "%s %v", c.expr, c.types)
	}
}

func TestAnalysis(t *testing.T) {
	resolve := contentexpr.GroupResolver([]contentexpr.Rule{
		{NodeType: "p", Group: "block"},
		{NodeType: "h", Group: "block"},
	})
	for _, c := range []struct {
		expr     string
		names    []string
		first    []string
		nullable bool
	}{
		{"block+", []string{"p", "h"}, []string{"p", "h"}, false},
		{"text* img", []string{"text", "img"}, []string{"text", "img"}, false},
		{"h? block* x", []string{"h", "p", "x"}, []string{"h", "p", "x"}, false},
		{"(text never?)*", []string{"text", "never"}, []string{"text"}, true},
		{"a | b*", []string{"a", "b"}, []string{"a", "b"}, true},
		{"", nil, nil, true},
	} {
		e, err := contentexpr.Parse(c.expr)
		require.NoError(t, err)
		assert.Equal(t, c.names, e.Names(resolve), c.expr)
		assert.Equal(t, c.first, e.First(resolve), c.expr)
		assert.Equal(t, c.nullable, e.Nullable(), c.expr)
	}
}

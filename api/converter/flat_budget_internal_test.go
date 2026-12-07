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

package converter

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
)

// TestFlatBudgetCountsGhostsOnly checks that the message's budget counts
// only the tokens that cost the message no bytes of their own: a run of
// ghost characters travels as its length, while every character and marker
// takes bytes of the message, which bounds them already. So a pull pack
// holding several large pastes others made still decodes.
func TestFlatBudgetCountsGhostsOnly(t *testing.T) {
	chars := &api.FlatTreeTokens{Tokens: []*api.FlatTreeToken{
		{Body: &api.FlatTreeToken_Chars{Chars: "abcdef"}},
	}}
	ghosts := &api.FlatTreeTokens{Tokens: []*api.FlatTreeToken{
		{Body: &api.FlatTreeToken_Ghost{Ghost: 2}},
	}}
	// a message with one ghost character left
	budget := &flatBudget{left: 1}

	_, err := fromFlatTreeTokens(chars, flatTokensRule{limit: MaxFlatTreeTokens, budget: budget})
	require.NoError(t, err)
	assert.Equal(t, 1, budget.left, "characters leave the budget alone")

	_, err = fromFlatTreeTokens(ghosts, flatTokensRule{ghosts: true, limit: MaxFlatTreeTokens, budget: budget})
	assert.ErrorIs(t, err, ErrInvalidFlatTreeTokens)
	assert.ErrorContains(t, err, "more than 1 ghost characters")

	// a run is still bounded by its own limit
	_, err = fromFlatTreeTokens(chars, flatTokensRule{limit: 5, budget: budget})
	assert.ErrorIs(t, err, ErrInvalidFlatTreeTokens)
	assert.ErrorContains(t, err, "more than 5 tokens")
}

// TestFlatBudgetOverspent checks that a budget spent past zero refuses every
// ghost character, rather than wrapping around to a huge allowance.
func TestFlatBudgetOverspent(t *testing.T) {
	ghosts := &api.FlatTreeTokens{Tokens: []*api.FlatTreeToken{
		{Body: &api.FlatTreeToken_Ghost{Ghost: 2}},
	}}
	_, err := fromFlatTreeTokens(ghosts, flatTokensRule{ghosts: true, limit: MaxFlatTreeTokens,
		budget: &flatBudget{left: -1}})
	assert.ErrorIs(t, err, ErrInvalidFlatTreeTokens)
}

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
)

func TestParseView(t *testing.T) {
	root := parseView(`<root><p k="v">ab</p><p><img/>c</p></root>`)
	assert.Equal(t, "root", root.typ)
	assert.Equal(t, 9, root.size)
	p0, p1 := root.kids[0], root.kids[1]
	assert.Equal(t, []int{0, 4}, []int{p0.start, p0.size})
	assert.Equal(t, []int{1, 2}, []int{p0.kids[0].start, p0.kids[0].size})
	assert.Equal(t, []int{4, 5}, []int{p1.start, p1.size})
	assert.Equal(t, []int{5, 2}, []int{p1.kids[0].start, p1.kids[0].size})
	assert.Equal(t, 7, p1.kids[1].start)
}

func TestPickStep(t *testing.T) {
	xml := `<root><p>abc</p><p>def</p></root>`
	cands := pickCandidates(xml, 0)
	assert.NotEmpty(t, cands)
	// the same seed takes the same edit, and every edit stays in the tree
	for seed := uint32(0); seed < 64; seed++ {
		a, ok := pickStep(xml, Step{R: 0, Op: opPick, Seed: seed})
		assert.True(t, ok)
		b, _ := pickStep(xml, Step{R: 0, Op: opPick, Seed: seed})
		assert.Equal(t, describeOp(a), describeOp(b))
		assert.True(t, a.From >= 0 && a.From <= a.To && a.To <= 10, describeOp(a))
	}
	_, ok := pickStep(`<root></root>`, Step{Op: opPick, Seed: 1})
	assert.False(t, ok)
}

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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
)

// TestSpacePaths checks the flat path API against the tree engine's on the
// same documents: the final flat views of a script set (SPACE_IN), rebuilt
// on the tree engine, for every index and every path.
func TestSpacePaths(t *testing.T) {
	in := os.Getenv("SPACE_IN")
	if in == "" {
		t.Skip("set SPACE_IN")
	}
	defer func() { flatEngine, crdt.FlatTestSchema = false, nil }()
	var files []string
	for _, dir := range strings.Split(in, ",") {
		m, _ := filepath.Glob(filepath.Join(dir, "*.json"))
		files = append(files, m...)
	}
	docs, idxs, bad, mixed, flatBad := 0, 0, 0, 0, 0
	var examples []string
	for _, f := range files {
		s, err := LoadScript(f)
		if err != nil {
			continue
		}
		flatEngine, crdt.FlatTestSchema = true, spaceSchema()
		rn, err := replay(s, false)
		if err != nil || rn == nil || len(rn.docs) == 0 {
			continue
		}
		ft := rn.docs[0].Root().GetFlatTree("t")
		root := json.FlatTreeOfNodes(ft.View())
		v1 := document.New("paths")
		if err := v1.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetNewTree("t", *root)
			return nil
		}); err != nil {
			continue
		}
		vt := v1.Root().GetTree("t")
		if vt.ToXML() != ft.ToXML() {
			continue
		}
		docs++
		for i := 0; i <= vt.Len(); i++ {
			idxs++
			want, err1 := v1IndexToPath(vt, i)
			got, err2 := ft.IndexToPath(i)
			back, err3 := ft.PathToIndex(want)
			wback, err4 := vt.IndexTree.PathToIndex(want)
			if err1 != nil || err4 != nil || wback != i {
				mixed++ // the tree engine itself does not round-trip here (mixed text and elements)
				if back != i {
					flatBad++
				}
				continue
			}
			if (err1 == nil) != (err2 == nil) || !slices.Equal(want, got) || err3 != nil || err4 != nil || back != wback {
				bad++
				if len(examples) < 8 {
					examples = append(examples, fmt.Sprintf("%s %s i=%d v1=%v flat=%v back=%d/%d",
						s.ID, vt.ToXML(), i, want, got, back, wback))
				}
			}
		}
	}
	fmt.Printf("docs %d, indexes %d, mismatches %d; v1 not round-tripping %d (flat not round-tripping there %d)\n",
		docs, idxs, bad, mixed, flatBad)
	for _, e := range examples {
		fmt.Println(" ", e)
	}
}

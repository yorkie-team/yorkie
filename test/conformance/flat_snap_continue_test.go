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
	gojson "encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
)

// TestSpaceSnapContinue runs every script twice in each GC mode: as is, and
// with every replica replaced by its rebuild from its own snapshot after every
// exchange or pull (SnapEveryExchange). The rest of the script then runs on
// documents loaded from snapshots; the final XML must be the same, or the
// snapshot lost something an edit after it needed.
//
//	SPACE_IN=<dir>[,<dir>...]  SPACE_OUT=<file.json>  [SPACE_ENGINE=flat]
func TestSpaceSnapContinue(t *testing.T) {
	in, out := os.Getenv("SPACE_IN"), os.Getenv("SPACE_OUT")
	if in == "" || out == "" {
		t.Skip("set SPACE_IN and SPACE_OUT")
	}
	if os.Getenv("SPACE_ENGINE") == spaceEngineFlat {
		flatEngine, crdt.FlatTestSchema = true, spaceSchema()
		defer func() { flatEngine, crdt.FlatTestSchema = false, nil }()
	}
	stats := map[string]int{}
	examples := map[string][]string{}
	note := func(k, ex string) {
		stats[k]++
		if len(examples[k]) < 6 && ex != "" {
			examples[k] = append(examples[k], ex)
		}
	}
	for _, dir := range strings.Split(in, ",") {
		files, err := filepath.Glob(filepath.Join(dir, "*.json"))
		must(err)
		for _, f := range files {
			s, err := LoadScript(f)
			if err != nil {
				note("unreadable", f)
				continue
			}
			undo := false
			for _, st := range s.Steps {
				if st.Op == opUndo || st.Op == opRedo {
					undo = true
				}
			}
			for _, mv := range []bool{false, true} {
				mode := "off"
				if mv {
					mode = "minvv"
				}
				a, errA := replayWith(s, mv, Options{})
				b, errB := replayWith(s, mv, Options{SnapEveryExchange: true})
				switch {
				case errA != nil && errB != nil:
					note(mode+":both-error", "")
				case errA != nil || errB != nil:
					note(mode+":one-error", fmt.Sprintf("%s plain=%v snap=%v", s.ID, errA, errB))
				default:
					xa, _ := a.state()
					xb, _ := b.state()
					same := len(xa) == len(xb)
					for i := range xa {
						if !same || xa[i] != xb[i] {
							same = false
						}
					}
					set := strings.SplitN(s.ID, "/", 2)[0]
					opsSame := strings.Join(a.lines, "\n") == strings.Join(b.lines, "\n")
					switch {
					case same:
						note(mode+":same", "")
					case !opsSame && undo:
						note(mode+":other-ops-with-undo:"+set, "")
					case !opsSame:
						note(mode+":differs-other-ops:"+set, fmt.Sprintf("%s\n    plain %s\n    snap  %s", s.ID, xa[0], xb[0]))
					case undo:
						note(mode+":differs-with-undo:"+set, fmt.Sprintf("%s\n    plain %s\n    snap  %s", s.ID, xa[0], xb[0]))
					default:
						note(mode+":differs-same-ops:"+set, fmt.Sprintf("%s\n    plain %s\n    snap  %s", s.ID, xa[0], xb[0]))
					}
				}
			}
		}
	}
	keys := make([]string, 0, len(stats))
	for k := range stats {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("%-24s %d\n", k, stats[k])
	}
	bs, _ := gojson.MarshalIndent(map[string]any{"stats": stats, "examples": examples}, "", " ")
	must(os.WriteFile(out, bs, 0o600)) // #nosec G703 -- test output path from SPACE_OUT
}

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

import "testing"

// TestTextUndoRecreatePlacement replays seeds of the Text undo fuzz (GC on,
// inserts) where a replica that purged a piece recreated it somewhere other
// than where replicas holding its tombstone revived it, and the replicas
// diverged. Each names the mechanism its trace showed.
func TestTextUndoRecreatePlacement(t *testing.T) {
	for _, tc := range []struct {
		seed int64
		why  string
	}{
		// A node inserted concurrently with the restore sat between the
		// piece's left sibling and the piece.
		{seed: 133, why: "unseen node after the left sibling"},
		{seed: 425, why: "unseen node after the left sibling"},
		// One span covered two pieces with a node the issuer saw between.
		{seed: 412, why: "span cut at the issuer's chain gaps"},
		// A single-character insertion has no sibling piece; the head-relative
		// from captured when the forward edit ran named a different place.
		{seed: 436, why: "issuer anchor"},
		{seed: 577, why: "issuer anchor"},
		{seed: 609, why: "issuer anchor"},
		{seed: 763, why: "issuer anchor"},
		{seed: 942, why: "issuer anchor"},
	} {
		if why := undoFuzzSeed(t, tc.seed, true, false, 100, 3, 40); why != "" {
			t.Errorf("seed %d (%s): %s", tc.seed, tc.why, why)
		}
	}
}

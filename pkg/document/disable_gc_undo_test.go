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

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/json"
)

// attachWithDisableGC attaches c again with DisableGC. That drops its row.
func attachWithDisableGC(s *advServer, c *advClient) {
	c.noRow = true
	c.doc.SetDisableGC(true)
	delete(s.rows, c.id.String())
}

// TestUndoWithDisableGCAvoidsCollectedSlot: the server keeps no row for a
// client attached with DisableGC, so the peers collect "x" without waiting for
// that client, and its own vector never says that it has seen the removal. Its
// undo must still not name "x".
func TestUndoWithDisableGCAvoidsCollectedSlot(t *testing.T) {
	srv, a, b, c := prTrio(t, func(r *json.Object) { r.SetNewArray("arr").AddString("w", "x", "y", "z") })
	attachWithDisableGC(srv, a)

	prUpdate(t, a, func(arr *json.Array) { arr.Delete(2) })
	prUpdate(t, a, func(arr *json.Array) { arr.MoveAfterByIndex(2, 1) })
	require.Equal(t, `["w","z","x"]`, prArr(a))
	prSync(t, srv, true, a, b, c)
	prUpdate(t, b, func(arr *json.Array) { arr.Delete(2) })
	require.NoError(t, srv.syncAll(3, true, b, c))
	require.Zero(t, b.doc.GarbageLen())

	// a receives the removal after the peers collected it.
	prSync(t, srv, true, a)
	require.Positive(t, a.doc.GarbageLen())

	require.NoError(t, a.doc.Undo())
	require.NoError(t, a.doc.Undo())
	prDeliver(t, srv, a, b, c)
	require.Equal(t, `["w","y","z"]`, prArr(c))
}

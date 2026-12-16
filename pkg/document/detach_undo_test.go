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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
)

// TestUndoWhileDetachedAvoidsCollectedSlot: the last pull before a detach
// brings the removal of "x". The detached document has no row on the server, so
// the peers collect "x" although a never reported having seen it removed. An
// undo run before the next attach must not name it.
func TestUndoWhileDetachedAvoidsCollectedSlot(t *testing.T) {
	srv, a, b, c := prTrio(t, func(r *json.Object) { r.SetNewArray("arr").AddString("w", "x", "y") })
	a.doc.SetStatus(document.StatusAttached)
	declinedUpdate(t, a, func(r *json.Object) { r.GetArray("arr").Delete(2) })
	prSync(t, srv, true, a, b, c)
	declinedUpdate(t, b, func(r *json.Object) { r.GetArray("arr").Delete(1) })
	require.NoError(t, srv.sync(b, true))

	// The detach pushes, pulls the removal and drops a's row.
	require.NoError(t, srv.sync(a, true))
	a.doc.SetStatus(document.StatusDetached)
	delete(srv.rows, a.id.String())
	require.NoError(t, srv.syncAll(3, true, b, c))
	require.Zero(t, b.doc.GarbageLen())

	require.NoError(t, a.doc.Undo())
	require.NoError(t, srv.sync(a, true))
	require.NoError(t, srv.syncAll(3, true, b, c, a))
	assert.Equal(t, `{"arr":["w","y"]}`, a.doc.Marshal())
	assert.Equal(t, a.doc.Marshal(), b.doc.Marshal())
	assert.Equal(t, a.doc.Marshal(), c.doc.Marshal())
}

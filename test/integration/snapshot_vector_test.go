//go:build integration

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

package integration

import (
	"context"
	"testing"
	gotime "time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/client"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/test/helper"
)

// TestSnapshotVersionVector checks that a client attaching from a snapshot
// stored with an empty version vector, as it is when no client has a
// versionvectors row, still gets a vector covering the snapshot's content.
// Without that, its deletions of older nodes were no-ops on every other
// replica.
func TestSnapshotVersionVector(t *testing.T) {
	t.Run("delete after attaching from a snapshot stored while detached test", func(t *testing.T) {
		ctx := context.Background()
		clients := activeClients(t, 3)
		defer deactivateAndCloseClients(t, clients)
		writer, visitor, editor := clients[0], clients[1], clients[2]
		docKey := helper.TestKey(t)

		// 01. The writer creates the text and the tree, then leaves.
		d1 := document.New(docKey)
		require.NoError(t, writer.Attach(ctx, d1))
		require.NoError(t, d1.Update(func(root *json.Object, p *presence.Presence) error {
			root.SetNewText("t").Edit(0, 0, "AAAA")
			root.SetNewTree("tree", json.TreeNode{
				Type: "r",
				Children: []json.TreeNode{{
					Type:     "p",
					Children: []json.TreeNode{{Type: "text", Value: "AAAA"}},
				}},
			})
			root.SetInteger("n", 0)
			return nil
		}))
		require.NoError(t, writer.Detach(ctx, d1))

		// 02. A visitor attaches, writes and detaches until a snapshot is
		// stored. It opts out of GC, so no client has a versionvectors row
		// whenever the snapshot is stored, as when nobody is attached.
		for i := range int(helper.SnapshotInterval) + 2 {
			d2 := document.New(docKey)
			require.NoError(t, visitor.Attach(ctx, d2, client.WithDisableGC()))
			require.NoError(t, d2.Update(func(root *json.Object, p *presence.Presence) error {
				root.SetInteger("n", i+1)
				return nil
			}))
			require.NoError(t, visitor.Detach(ctx, d2))
		}

		be := defaultServer.Backend()
		project, err := defaultServer.DefaultProject(ctx)
		require.NoError(t, err)
		docInfo, err := be.DB.FindDocInfoByKey(ctx, project.ID, docKey)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			info, err := be.DB.FindClosestSnapshotInfo(ctx, docInfo.RefKey(), docInfo.ServerSeq, false)
			return err == nil && info.ServerSeq > 0
		}, 5*gotime.Second, 10*gotime.Millisecond, "a snapshot must be stored")
		info, err := be.DB.FindClosestSnapshotInfo(ctx, docInfo.RefKey(), docInfo.ServerSeq, false)
		require.NoError(t, err)
		require.Empty(t, info.VersionVector, "sanity: stored without a versionvectors row")

		// 03. The editor attaches from that snapshot and replaces both. Drop
		// the cached document first, as a restart or another node would: it
		// was built from the changes, so its vector is complete.
		be.Cache.Snapshot.Remove(docInfo.RefKey())
		d3 := document.New(docKey)
		require.NoError(t, editor.Attach(ctx, d3))
		_, ok := d3.VersionVector().Get(writer.ID())
		assert.True(t, ok, "the editor's vector must cover the writer: %s", d3.VersionVector().Marshal())
		require.NoError(t, d3.Update(func(root *json.Object, p *presence.Presence) error {
			root.GetText("t").Edit(0, 4, "B")
			root.GetTree("tree").Edit(1, 5, &json.TreeNode{Type: "text", Value: "B"}, 0)
			return nil
		}))
		require.NoError(t, editor.Detach(ctx, d3))
		assert.Equal(t, `{"n":12,"t":[{"val":"B"}],"tree":{"type":"r","children":[{"type":"p","children":[{"type":"text","value":"B"}]}]}}`, d3.Marshal())

		// 04. A later reader must see the deletions too.
		d4 := document.New(docKey)
		require.NoError(t, writer.Attach(ctx, d4))
		assert.Equal(t, d3.Marshal(), d4.Marshal())
		require.NoError(t, writer.Detach(ctx, d4))
	})
}

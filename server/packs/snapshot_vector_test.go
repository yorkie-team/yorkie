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

package packs_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/clients"
	"github.com/yorkie-team/yorkie/server/documents"
	"github.com/yorkie-team/yorkie/server/packs"
	"github.com/yorkie-team/yorkie/test/helper"
)

// TestSnapshotWithEmptyStoredVector checks that a snapshot stored with an
// empty vector, as it is when no client has a versionvectors row, still gives
// a client that attaches from it a vector covering its content, so the
// client's deletions apply on every replica.
func TestSnapshotWithEmptyStoredVector(t *testing.T) {
	ctx := context.Background()
	be := newMemoryBackend(t)
	projectInfo, err := be.DB.FindProjectInfoByID(ctx, database.DefaultProjectID)
	require.NoError(t, err)
	project := projectInfo.ToProject()
	project.SnapshotThreshold = 1000
	project.SnapshotInterval = 1 << 40 // stored by hand below
	docKey := helper.TestKey(t)

	var ref types.DocRefKey
	attach := func(name string) *cacheFuzzClient {
		info, err := clients.Activate(ctx, be, project, name, nil)
		require.NoError(t, err)
		docInfo, err := documents.FindOrCreateDocInfo(ctx, be, info, docKey, false)
		require.NoError(t, err)
		info, err = clients.AttachDocument(ctx, be, info, docInfo, false, 0, change.InitialCheckpoint)
		require.NoError(t, err)
		ref = docInfo.RefKey()
		actor, err := info.ID.ToActorID()
		require.NoError(t, err)
		c := &cacheFuzzClient{doc: document.New(docKey), info: info}
		c.doc.SetActor(actor)
		return c
	}
	sync := func(c *cacheFuzzClient) {
		require.NoError(t, c.sync(t, ctx, be, project, ref))
	}

	// 01. The writer writes the text and the tree, and the server stores a
	// snapshot of them with an empty vector.
	writer := attach("writer")
	require.NoError(t, writer.doc.Update(func(root *json.Object, p *presence.Presence) error {
		root.SetNewText("t").Edit(0, 0, "AAAA")
		root.SetNewTree("tree", json.TreeNode{
			Type: "r",
			Children: []json.TreeNode{{
				Type:     "p",
				Children: []json.TreeNode{{Type: "text", Value: "AAAA"}},
			}},
		})
		return nil
	}))
	// The writer opts out of GC, so it leaves no versionvectors row, as a
	// detached client would not either.
	res, err := packs.PushPull(ctx, be, project, writer.info, ref, writer.doc.CreateChangePack(),
		packs.PushPullOptions{Mode: types.SyncModePushPull, Status: document.StatusAttached, DisableGC: true})
	require.NoError(t, err)
	pb, err := res.ToPBChangePack()
	require.NoError(t, err)
	pack, err := converter.FromChangePack(pb)
	require.NoError(t, err)
	require.NoError(t, writer.doc.ApplyChangePack(pack))
	writer.attached = true
	docInfo, err := be.DB.FindDocInfoByRefKey(ctx, ref)
	require.NoError(t, err)
	require.NoError(t, packs.StoreSnapshot(ctx, be, 1, docInfo))
	info, err := be.DB.FindClosestSnapshotInfo(ctx, ref, docInfo.ServerSeq, false)
	require.NoError(t, err)
	require.Equal(t, docInfo.ServerSeq, info.ServerSeq)
	require.Empty(t, info.VersionVector)

	// 02. The editor attaches from the stored snapshot, as after a restart.
	be.Cache.Snapshot.Remove(ref)
	project.SnapshotThreshold = 1
	editor := attach("editor")
	sync(editor)
	project.SnapshotThreshold = 1000
	_, ok := editor.doc.VersionVector().Get(writer.doc.ActorID())
	require.True(t, ok, "the snapshot vector must cover the writer: %s",
		editor.doc.VersionVector().Marshal())

	// 03. The editor's deletions must apply on the writer and the server.
	require.NoError(t, editor.doc.Update(func(root *json.Object, p *presence.Presence) error {
		root.GetText("t").Edit(0, 4, "B")
		root.GetTree("tree").Edit(1, 5, &json.TreeNode{Type: "text", Value: "B"}, 0)
		return nil
	}))
	sync(editor)
	sync(writer)
	want := `{"t":[{"val":"B"}],"tree":{"type":"r","children":[{"type":"p","children":[{"type":"text","value":"B"}]}]}}`
	require.Equal(t, want, editor.doc.Marshal())
	require.Equal(t, want, writer.doc.Marshal())

	docInfo, err = be.DB.FindDocInfoByRefKey(ctx, ref)
	require.NoError(t, err)
	built, err := packs.BuildUncollectedDoc(ctx, be, docInfo, docInfo.ServerSeq)
	require.NoError(t, err)
	require.Equal(t, want, built.Marshal())
}

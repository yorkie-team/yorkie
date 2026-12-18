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

package documents_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/yson"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/documents"
	"github.com/yorkie-team/yorkie/server/packs"
	"github.com/yorkie-team/yorkie/server/revisions"
)

// A server write must not leave a version vector row behind. The system
// client is never detached, so such a row would hold the min version vector
// at the write's lamport and keep every later tombstone uncollected.
func TestServerWriteDoesNotPinGC(t *testing.T) {
	ctx := context.Background()
	be, project := newServerWriteBackend(t)
	clientInfo, docInfo := newServerWriteDoc(t, be, project)

	clientInfo, err := be.DB.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
	require.NoError(t, err)
	require.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
	actor, err := clientInfo.OwnActorID()
	require.NoError(t, err)

	doc := document.New(docInfo.Key)
	doc.SetActor(actor)
	sync := func() {
		res, err := packs.PushPull(ctx, be, project, clientInfo, docInfo.RefKey(), doc.CreateChangePack(),
			packs.PushPullOptions{Mode: types.SyncModePushPull, Status: document.StatusAttached})
		require.NoError(t, err)
		pbPack, err := res.ToPBChangePack()
		require.NoError(t, err)
		pack, err := converter.FromChangePack(pbPack)
		require.NoError(t, err)
		require.NoError(t, doc.ApplyChangePack(pack))
	}

	require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewArray("l").AddInteger(1, 2, 3, 4)
		return nil
	}))
	sync()

	_, err = documents.UpdateDocument(ctx, be, project, latestDocInfo(t, be, docInfo),
		yson.Object{"server": int32(1)}, nil, documents.UpdateModeRootOnly)
	require.NoError(t, err)
	sync()

	for range 4 {
		require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
			r.GetArray("l").Delete(0)
			return nil
		}))
		// The first sync pushes the delete; the second carries the min
		// version vector that covers it.
		sync()
		sync()
	}
	assert.Equal(t, 0, doc.GarbageLen())
}

// A restore built at a head removes every root member by its ticket. A client
// that removes one of them after that head, and collects it once every client
// has seen the removal, must still be able to apply the restore: before the
// restore is stored, nothing else holds the min version vector below it.
func TestServerWriteAfterCollectedRemoval(t *testing.T) {
	ctx := context.Background()
	be, project := newServerWriteBackend(t)
	clientInfo, docInfo := newServerWriteDoc(t, be, project)

	clientInfo, err := be.DB.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
	require.NoError(t, err)
	require.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
	actor, err := clientInfo.OwnActorID()
	require.NoError(t, err)

	doc := document.New(docInfo.Key)
	doc.SetActor(actor)
	sync := func() error {
		res, err := packs.PushPull(ctx, be, project, clientInfo, docInfo.RefKey(), doc.CreateChangePack(),
			packs.PushPullOptions{Mode: types.SyncModePushPull, Status: document.StatusAttached})
		if err != nil {
			return err
		}
		pbPack, err := res.ToPBChangePack()
		if err != nil {
			return err
		}
		pack, err := converter.FromChangePack(pbPack)
		if err != nil {
			return err
		}
		return doc.ApplyChangePack(pack)
	}

	require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewObject("k").SetInteger("v", 1)
		r.SetInteger("keep", 1)
		return nil
	}))
	require.NoError(t, sync())

	attempts := 0
	_, err = packs.WriteAsServer(ctx, be, project, latestDocInfo(t, be, docInfo), func(sdoc *document.Document) error {
		attempts++
		if attempts == 1 {
			// After the build head: the client removes "k", and once its
			// row covers the removal it collects the tombstone.
			require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
				r.Delete("k")
				return nil
			}))
			require.NoError(t, sync())
			require.NoError(t, sync())
			require.Equal(t, 0, doc.GarbageLen(), "the client must have collected the removal")
		}

		// The restore removes "k" by its ticket: the revision has no "k".
		return sdoc.Update(func(r *json.Object, _ *presence.Presence) error {
			revisions.RestoreRoot(r, yson.Object{"restored": int32(1)})
			return nil
		})
	})
	require.NoError(t, err)
	assert.Equal(t, 2, attempts, "the restore must be rebuilt past the removal")

	require.NoError(t, sync(), "the client must apply the stored restore")
	assert.Equal(t, `{"restored":1}`, doc.Marshal())
}

// attachedClient attaches a client to the document and returns its document
// and a function that syncs it, push and pull.
func attachedClient(
	t *testing.T,
	be *backend.Backend,
	project *types.Project,
	clientInfo *database.ClientInfo,
	docInfo *database.DocInfo,
) (*document.Document, func() error) {
	ctx := context.Background()
	clientInfo, err := be.DB.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
	require.NoError(t, err)
	require.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
	actor, err := clientInfo.OwnActorID()
	require.NoError(t, err)

	doc := document.New(docInfo.Key)
	doc.SetActor(actor)
	return doc, func() error {
		res, err := packs.PushPull(ctx, be, project, clientInfo, docInfo.RefKey(), doc.CreateChangePack(),
			packs.PushPullOptions{Mode: types.SyncModePushPull, Status: document.StatusAttached})
		if err != nil {
			return err
		}
		pbPack, err := res.ToPBChangePack()
		if err != nil {
			return err
		}
		pack, err := converter.FromChangePack(pbPack)
		if err != nil {
			return err
		}
		return doc.ApplyChangePack(pack)
	}
}

// restoreUnder runs a restore to root whose every attempt first lets the
// client make the given edit after the build head and sync until it collects.
// It returns the number of attempts.
func restoreUnder(
	t *testing.T,
	be *backend.Backend,
	project *types.Project,
	docInfo *database.DocInfo,
	root yson.Object,
	doc *document.Document,
	sync func() error,
	edit func(attempt int, r *json.Object),
) int {
	ctx := context.Background()
	attempts := 0
	_, err := packs.WriteAsServer(ctx, be, project, latestDocInfo(t, be, docInfo), func(sdoc *document.Document) error {
		attempts++
		if edit != nil {
			require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
				edit(attempts, r)
				return nil
			}))
			require.NoError(t, sync())
			require.NoError(t, sync())
		}
		return sdoc.Update(func(r *json.Object, _ *presence.Presence) error {
			revisions.RestoreRoot(r, root)
			return nil
		})
	})
	require.NoError(t, err)
	return attempts
}

// A restore on a document whose clients keep writing root keys must land:
// only a change that removes or replaces a member the restore removes by its
// ticket refuses it.
func TestRestoreUnderRootWrites(t *testing.T) {
	be, project := newServerWriteBackend(t)
	clientInfo, docInfo := newServerWriteDoc(t, be, project)
	doc, sync := attachedClient(t, be, project, clientInfo, docInfo)

	require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetString("title", "a")
		r.SetNewObject("k").SetInteger("v", 1)
		return nil
	}))
	require.NoError(t, sync())

	// Every attempt, the client replaces "title", which the revision sets,
	// and adds a key the build head did not have.
	attempts := restoreUnder(t, be, project, docInfo,
		yson.Object{"title": "restored"}, doc, sync,
		func(attempt int, r *json.Object) {
			r.SetString("title", fmt.Sprintf("t%d", attempt))
			r.SetInteger(fmt.Sprintf("n%d", attempt), attempt)
		})
	assert.Equal(t, 1, attempts)

	require.NoError(t, sync())
	assert.NotContains(t, doc.Marshal(), `"k"`)
	assert.Contains(t, doc.Marshal(), `"n1":1`)
}

// A restore must be rebuilt when a client replaces a member it removes by its
// ticket, and the client must apply the rebuilt one.
func TestRestoreRebuildsWhenNamedMemberReplaced(t *testing.T) {
	be, project := newServerWriteBackend(t)
	clientInfo, docInfo := newServerWriteDoc(t, be, project)
	doc, sync := attachedClient(t, be, project, clientInfo, docInfo)

	require.NoError(t, doc.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewObject("k").SetInteger("v", 1)
		return nil
	}))
	require.NoError(t, sync())

	attempts := restoreUnder(t, be, project, docInfo,
		yson.Object{"restored": int32(1)}, doc, sync,
		func(attempt int, r *json.Object) {
			if attempt == 1 {
				r.SetNewObject("k").SetInteger("v", 2)
			}
		})
	assert.Equal(t, 2, attempts)

	require.NoError(t, sync())
	assert.Equal(t, `{"restored":1}`, doc.Marshal())
}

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

	"github.com/stretchr/testify/assert"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/clients"
	"github.com/yorkie-team/yorkie/server/documents"
	"github.com/yorkie-team/yorkie/server/packs"
	"github.com/yorkie-team/yorkie/test/helper"
)

// pushBeforeVectorDB runs hook once, right before the next
// UpdateMinVersionVector, to model a push that lands between a request's
// own push and its vector read.
type pushBeforeVectorDB struct {
	database.Database
	hook func()
}

func (d *pushBeforeVectorDB) UpdateMinVersionVector(
	ctx context.Context,
	clientInfo *database.ClientInfo,
	docRefKey types.DocRefKey,
	vector time.VersionVector,
) (time.VersionVector, error) {
	if hook := d.hook; hook != nil {
		d.hook = nil
		hook()
	}
	return d.Database.UpdateMinVersionVector(ctx, clientInfo, docRefKey, vector)
}

// TestPullVectorCoversOnlyPulledChanges checks I3 of
// docs/design/garbage-collection.md on the server: the vector a pull reply
// carries never covers a change the reply omits.
func TestPullVectorCoversOnlyPulledChanges(t *testing.T) {
	ctx := context.Background()
	be := newMemoryBackend(t)
	db := &pushBeforeVectorDB{Database: be.DB}
	be.DB = db

	projectInfo, err := be.DB.FindProjectInfoByID(ctx, database.DefaultProjectID)
	assert.NoError(t, err)
	project := projectInfo.ToProject()

	clientInfo, err := clients.Activate(ctx, be, project, t.Name(), nil)
	assert.NoError(t, err)
	docInfo, err := documents.FindOrCreateDocInfo(ctx, be, clientInfo, helper.TestKey(t), false)
	assert.NoError(t, err)
	changes := tombstoneAnchorChanges(t, docInfo.Key)
	docInfo = storeChanges(t, be, docInfo, changes[:2]...)
	_, err = clients.AttachDocument(ctx, be, clientInfo, docInfo, false, 0, change.InitialCheckpoint)
	assert.NoError(t, err)

	actorID, err := clientInfo.ID.ToActorID()
	assert.NoError(t, err)
	doc := document.New(docInfo.Key)
	doc.SetActor(actorID)
	sync := func() error {
		clientInfo, err := clients.FindActiveClientInfo(ctx, be, clientInfo.RefKey())
		if err != nil {
			return err
		}
		resPack, err := packs.PushPull(ctx, be, project, clientInfo, docInfo.RefKey(), doc.CreateChangePack(),
			packs.PushPullOptions{Mode: types.SyncModePushPull, Status: document.StatusAttached})
		if err != nil {
			return err
		}
		pbPack, err := resPack.ToPBChangePack()
		if err != nil {
			return err
		}
		pack, err := converter.FromChangePack(pbPack)
		if err != nil {
			return err
		}
		return doc.ApplyChangePack(pack)
	}

	// 01. The client pulls the removal of "y" and keeps its tombstone.
	assert.NoError(t, sync())
	assert.Equal(t, `{"list":["x"]}`, doc.Marshal())
	assert.Equal(t, 1, doc.GarbageLen())

	// 02. B's append, anchored on "y", lands after this request's push but
	// before its vector is read. The vector covers the removal, so the reply
	// must carry the append before the client collects "y".
	db.hook = func() { storeChanges(t, be, docInfo, changes[2]) }
	assert.NoError(t, sync())

	// 03. The next pull must not hand the client a change it cannot apply.
	assert.NoError(t, sync())
	assert.Equal(t, `{"list":["x","z"]}`, doc.Marshal())
}

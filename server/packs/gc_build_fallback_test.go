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
	"errors"
	gosync "sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

var errFakeDB = errors.New("fake db down")

// failChangesDB fails FindChangesBetweenServerSeqs once armed, and counts calls.
type failChangesDB struct {
	database.Database
	armed bool
	calls int
}

func (d *failChangesDB) FindChangesBetweenServerSeqs(
	ctx context.Context,
	k types.DocRefKey,
	from, to int64,
) ([]*change.Change, error) {
	d.calls++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.armed {
		return nil, errFakeDB
	}
	return d.Database.FindChangesBetweenServerSeqs(ctx, k, from, to)
}

func TestBuildFallbackKeepsNonApplyErrors(t *testing.T) {
	ctx := context.Background()
	be := newMemoryBackend(t)
	db := &failChangesDB{Database: be.DB}
	be.DB = db
	clientInfo, err := be.DB.ActivateClient(ctx, database.DefaultProjectID, t.Name(), nil)
	require.NoError(t, err)
	docInfo, err := be.DB.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), helper.TestKey(t), false)
	require.NoError(t, err)
	changes := tombstoneAnchorChanges(t, docInfo.Key)
	docInfo = storeChanges(t, be, docInfo, changes[:2]...)
	_, err = packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
	require.NoError(t, err)
	docInfo = storeChanges(t, be, docInfo, changes[2])

	// DB error: returned as is, exactly one query, cache kept.
	db.armed, db.calls = true, 0
	_, err = packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
	assert.ErrorIs(t, err, errFakeDB)
	assert.Equal(t, 1, db.calls)
	_, ok := be.Cache.Snapshot.Get(docInfo.RefKey())
	assert.True(t, ok, "cache must not be evicted on a DB error")

	// Cancelled context: returned as is, no rebuild.
	db.armed, db.calls = false, 0
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = packs.BuildInternalDocForServerSeq(cctx, be, docInfo, docInfo.ServerSeq)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, db.calls)

	// Healthy again.
	doc, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
	require.NoError(t, err)
	assert.Equal(t, `{"list":["x","z"]}`, doc.Marshal())
}

// Concurrent builds, producer builds and rebuild fallbacks share the cache.
func TestBuildFallbackConcurrentBuilds(t *testing.T) {
	ctx := context.Background()
	be := newMemoryBackend(t)
	clientInfo, err := be.DB.ActivateClient(ctx, database.DefaultProjectID, t.Name(), nil)
	require.NoError(t, err)
	docInfo, err := be.DB.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), helper.TestKey(t), false)
	require.NoError(t, err)
	changes := tombstoneAnchorChanges(t, docInfo.Key)
	docInfo = storeChanges(t, be, docInfo, changes[:2]...)
	doc, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
	require.NoError(t, err)
	_, err = doc.GarbageCollect(doc.VersionVector())
	require.NoError(t, err)
	require.NoError(t, be.DB.CreateSnapshotInfo(ctx, docInfo.RefKey(), doc))
	be.Cache.Snapshot.Remove(docInfo.RefKey())
	info2 := docInfo
	docInfo = storeChanges(t, be, docInfo, changes[2])

	var wg gosync.WaitGroup
	errs := make(chan error, 200)
	for i := range 40 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 4 {
			case 0:
				d, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
				if err == nil && d.Marshal() != `{"list":["x","z"]}` {
					err = errors.New("bad " + d.Marshal())
				}
				errs <- err
			case 1:
				cp := change.Checkpoint{ServerSeq: docInfo.ServerSeq}
				d, err := packs.BuildDocForCheckpoint(ctx, be, docInfo, cp, time.InitialActorID)
				if err == nil && (d.Marshal() != `{"list":["x","z"]}` || d.GarbageLen() != 0) {
					err = errors.New("bad producer " + d.Marshal())
				}
				errs <- err
			case 2:
				d, err := packs.BuildInternalDocForServerSeq(ctx, be, info2, info2.ServerSeq)
				if err == nil && d.Marshal() != `{"list":["x"]}` {
					err = errors.New("bad old " + d.Marshal())
				}
				errs <- err
			case 3:
				be.Cache.Snapshot.Remove(docInfo.RefKey())
				errs <- nil
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		assert.NoError(t, err)
	}
}

// A request cancelled after the range read, whose reader ignores ctx, must not
// evict the base or rebuild and cache the document.
func TestBuildFallbackStopsOnCancelAfterRead(t *testing.T) {
	ctx := context.Background()
	be := newMemoryBackend(t)
	clientInfo, err := be.DB.ActivateClient(ctx, database.DefaultProjectID, t.Name(), nil)
	require.NoError(t, err)
	docInfo, err := be.DB.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), helper.TestKey(t), false)
	require.NoError(t, err)
	changes := tombstoneAnchorChanges(t, docInfo.Key)
	docInfo = storeChanges(t, be, docInfo, changes[:2]...)
	doc, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
	require.NoError(t, err)
	_, err = doc.GarbageCollect(doc.VersionVector())
	require.NoError(t, err)
	require.NoError(t, be.DB.CreateSnapshotInfo(ctx, docInfo.RefKey(), doc))
	be.Cache.Snapshot.Remove(docInfo.RefKey())
	docInfo = storeChanges(t, be, docInfo, changes[2])

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = packs.BuildInternalDocForServerSeq(cctx, be, docInfo, docInfo.ServerSeq)
	assert.ErrorIs(t, err, context.Canceled)
	_, ok := be.Cache.Snapshot.Get(docInfo.RefKey())
	assert.False(t, ok, "a cancelled request must not cache a rebuild")

	doc, err = packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
	require.NoError(t, err)
	assert.Equal(t, `{"list":["x","z"]}`, doc.Marshal())
}

// getMinHookDB runs hook once before the next GetMinVersionVector.
type getMinHookDB struct {
	database.Database
	hook func()
}

func (d *getMinHookDB) GetMinVersionVector(
	ctx context.Context,
	k types.DocRefKey,
	v time.VersionVector,
) (time.VersionVector, error) {
	if h := d.hook; h != nil {
		d.hook = nil
		h()
	}
	return d.Database.GetMinVersionVector(ctx, k, v)
}

// A snapshot reply is collected with a vector read before another client's
// append that anchors on the collected tombstone lands.
func TestPullSnapshotAppliesLaterChanges(t *testing.T) {
	ctx := context.Background()
	be := newMemoryBackend(t)
	db := &getMinHookDB{Database: be.DB}
	be.DB = db
	projectInfo, err := be.DB.FindProjectInfoByID(ctx, database.DefaultProjectID)
	require.NoError(t, err)
	project := projectInfo.ToProject()
	project.SnapshotThreshold = 2

	clientInfo, err := clients.Activate(ctx, be, project, t.Name(), nil)
	require.NoError(t, err)
	docInfo, err := documents.FindOrCreateDocInfo(ctx, be, clientInfo, helper.TestKey(t), false)
	require.NoError(t, err)
	changes := tombstoneAnchorChanges(t, docInfo.Key)
	docInfo = storeChanges(t, be, docInfo, changes[:2]...)
	_, err = clients.AttachDocument(ctx, be, clientInfo, docInfo, false, 0, change.InitialCheckpoint)
	require.NoError(t, err)

	actorID, err := clientInfo.ID.ToActorID()
	require.NoError(t, err)
	doc := document.New(docInfo.Key)
	doc.SetActor(actorID)
	sync := func() (int, error) {
		ci, err := clients.FindActiveClientInfo(ctx, be, clientInfo.RefKey())
		if err != nil {
			return 0, err
		}
		resPack, err := packs.PushPull(ctx, be, project, ci, docInfo.RefKey(), doc.CreateChangePack(),
			packs.PushPullOptions{Mode: types.SyncModePushPull, Status: document.StatusAttached})
		if err != nil {
			return 0, err
		}
		n := resPack.SnapshotLen()
		pbPack, err := resPack.ToPBChangePack()
		if err != nil {
			return 0, err
		}
		pack, err := converter.FromChangePack(pbPack)
		if err != nil {
			return 0, err
		}
		return n, doc.ApplyChangePack(pack)
	}

	pr := presenceOnlyChanges(t, 3)
	// sync1/sync2 make the client's row cover the removal of "y".
	n, err := sync()
	require.NoError(t, err)
	assert.Greater(t, n, 0, "expected a snapshot reply")
	docInfo = storeChanges(t, be, docInfo, pr[0])
	_, err = sync()
	require.NoError(t, err)
	docInfo = storeChanges(t, be, docInfo, pr[1], pr[2])
	// sync3: B's append lands while the snapshot's vector is read.
	db.hook = func() { storeChanges(t, be, docInfo, changes[2]) }
	n, err = sync()
	require.NoError(t, err)
	t.Logf("after sync3: %s garbage=%d cp=%v", doc.Marshal(), doc.GarbageLen(), doc.Checkpoint())
	assert.Greater(t, n, 0, "expected a snapshot reply")
	n, err = sync()
	require.NoError(t, err)
	assert.Equal(t, 0, n, "the last pull must be a change pull")
	assert.Equal(t, `{"list":["x","z"]}`, doc.Marshal())
}

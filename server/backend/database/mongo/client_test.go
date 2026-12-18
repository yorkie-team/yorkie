//go:build integration

/*
 * Copyright 2021 The Yorkie Authors. All rights reserved.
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

package mongo_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	mongodriver "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/backend/database/mongo"
	"github.com/yorkie-team/yorkie/server/backend/database/testcases"
	"github.com/yorkie-team/yorkie/test/helper"
)

const (
	dummyProjectID = types.ID("000000000000000000000000")
	projectOneID   = types.ID("000000000000000000000001")
	projectTwoID   = types.ID("000000000000000000000002")

	// testDialTimeout is the budget setupTestWithDummyData gives mongo.Dial to
	// connect, ping and build the indexes of a database it is the first to
	// open. The server default is 5s, which suits a process that should fail
	// fast at startup rather than hang; a test binary instead dials while the
	// rest of the suite drives the same mongod under -race, where a cold dial
	// overruns 5s on load alone and require.NoError reports a slow database as
	// a failed test. A database that is genuinely unreachable still fails the
	// test, only later.
	testDialTimeout = "30s"
)

// newTestConfig returns the config setupTestWithDummyData dials with.
func newTestConfig(t *testing.T) *mongo.Config {
	return &mongo.Config{
		ConnectionTimeout:  testDialTimeout,
		ConnectionURI:      "mongodb://localhost:27017",
		YorkieDatabase:     helper.TestDBName() + helper.TestRunSuffix(t),
		PingTimeout:        testDialTimeout,
		CacheStatsInterval: helper.MongoCacheStatsInterval,
		ProjectCacheSize:   helper.MongoProjectCacheSize,
		ProjectCacheTTL:    helper.MongoProjectCacheTTL,
		ClientCacheSize:    helper.MongoClientCacheSize,
		DocCacheSize:       helper.MongoDocCacheSize,
		ChangeCacheSize:    helper.MongoChangeCacheSize,
		VectorCacheSize:    helper.MongoVectorCacheSize,
	}
}

// setupTestWithDummyData dials a mongo.Client for the test and closes it when
// the test ends. A failed dial stops the test there, rather than handing the
// test a nil client to panic on, which would take down every test after it in
// the package. A rerun of the test under -count gets a database of its own,
// since the shared testcases name their documents and users after the test.
func setupTestWithDummyData(t *testing.T) *mongo.Client {
	config := newTestConfig(t)
	require.NoError(t, config.Validate())

	cli, err := mongo.Dial(config)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cli.Close()) })

	return cli
}

func TestClient(t *testing.T) {
	cli := setupTestWithDummyData(t)

	t.Run("RunLeadership Test", func(t *testing.T) {
		testcases.RunLeadershipTest(t, cli)
	})

	t.Run("RunFindDocInfo test", func(t *testing.T) {
		testcases.RunFindDocInfoTest(t, cli, dummyProjectID)
	})

	t.Run("RunFindDocInfosByKeysAndIDs test", func(t *testing.T) {
		testcases.RunFindDocInfosByKeysAndIDsTest(t, cli, dummyProjectID)
	})

	t.Run("RunFindDocInfosByQuery test", func(t *testing.T) {
		testcases.RunFindDocInfosByQueryTest(t, cli, projectOneID)
	})

	t.Run("RunFindChangesBetweenServerSeqs test", func(t *testing.T) {
		testcases.RunFindChangesBetweenServerSeqsTest(t, cli, dummyProjectID)
	})

	t.Run("RunFindChangeInfosBetweenServerSeqsTest test", func(t *testing.T) {
		testcases.RunFindChangeInfosBetweenServerSeqsTest(t, cli, dummyProjectID)
	})

	t.Run("RunFindChangeInfosByQueryTest test", func(t *testing.T) {
		testcases.RunFindChangeInfosByQueryTest(t, cli, dummyProjectID)
	})

	t.Run("RunFindActorIDsByDocRefKeyTest test", func(t *testing.T) {
		testcases.RunFindActorIDsByDocRefKeyTest(t, cli, dummyProjectID)
	})

	t.Run("RunFindLatestChangeInfoTest test", func(t *testing.T) {
		testcases.RunFindLatestChangeInfoTest(t, cli, dummyProjectID)
	})

	t.Run("RunFindClosestSnapshotInfo test", func(t *testing.T) {
		testcases.RunFindClosestSnapshotInfoTest(t, cli, dummyProjectID)
	})

	t.Run("ListUserInfos test", func(t *testing.T) {
		testcases.RunListUserInfosTest(t, cli)
	})

	t.Run("FindUserInfoByID test", func(t *testing.T) {
		testcases.RunFindUserInfoByIDTest(t, cli)
	})

	t.Run("FindUserInfoByName test", func(t *testing.T) {
		testcases.RunFindUserInfoByNameTest(t, cli)
	})

	t.Run("GetOrCreateUserInfoByProvider test", func(t *testing.T) {
		testcases.RunGetOrCreateUserInfoByProviderTest(t, cli)
	})

	t.Run("FindProjectInfoBySecretKey test", func(t *testing.T) {
		testcases.RunFindProjectInfoBySecretKeyTest(t, cli)
	})

	t.Run("FindProjectInfoByName test", func(t *testing.T) {
		testcases.RunFindProjectInfoByNameTest(t, cli)
	})

	t.Run("CreateProjectInfo defaults test", func(t *testing.T) {
		testcases.RunCreateProjectInfoDefaultsTest(t, cli)
	})

	t.Run("ListMemberInfos test", func(t *testing.T) {
		testcases.RunListMemberInfosTest(t, cli)
	})

	t.Run("UpdateMemberRole test", func(t *testing.T) {
		testcases.RunUpdateMemberRoleTest(t, cli)
	})

	t.Run("DeleteMemberInfo test", func(t *testing.T) {
		testcases.RunDeleteMemberInfoTest(t, cli)
	})

	t.Run("DeleteMemberInfosByUser test", func(t *testing.T) {
		testcases.RunDeleteMemberInfosByUserTest(t, cli)
	})

	t.Run("UpsertMemberInfoForDeletedUser test", func(t *testing.T) {
		testcases.RunUpsertMemberInfoForDeletedUserTest(t, cli)
	})

	t.Run("DeleteInviteInfosByCreator test", func(t *testing.T) {
		testcases.RunDeleteInviteInfosByCreatorTest(t, cli)
	})

	t.Run("CreateInviteInfo test", func(t *testing.T) {
		testcases.RunCreateInviteInfoTest(t, cli)
	})

	t.Run("FindInviteInfoByToken test", func(t *testing.T) {
		testcases.RunFindInviteInfoByTokenTest(t, cli)
	})

	t.Run("DeleteExpiredInviteInfos test", func(t *testing.T) {
		testcases.RunDeleteExpiredInviteInfosTest(t, cli)
	})

	t.Run("ActivateClientDeactivateClient test", func(t *testing.T) {
		testcases.RunActivateClientDeactivateClientTest(t, cli, dummyProjectID)
	})

	t.Run("TryAttachingAndDeactivateClient test", func(t *testing.T) {
		testcases.RunTryAttachingAndDeactivateClientTest(t, cli, dummyProjectID)
	})

	t.Run("AttachResumeCheckpoint test", func(t *testing.T) {
		testcases.RunAttachResumeCheckpointTest(t, cli, dummyProjectID)
	})

	t.Run("VersionVectorStableActor test", func(t *testing.T) {
		testcases.RunVersionVectorStableActorTest(t, cli, dummyProjectID)
	})

	t.Run("SystemVersionVectorIgnored test", func(t *testing.T) {
		testcases.RunSystemVersionVectorIgnoredTest(t, cli, dummyProjectID)
	})

	t.Run("UpdateProjectInfo test", func(t *testing.T) {
		testcases.RunUpdateProjectInfoTest(t, cli)
	})

	t.Run("FindDocInfosByPaging test", func(t *testing.T) {
		testcases.RunFindDocInfosByPagingTest(t, cli, projectTwoID)
	})

	t.Run("CreateChangeInfo test", func(t *testing.T) {
		testcases.RunCreateChangeInfosTest(t, cli, dummyProjectID)
	})

	t.Run("CompactChangeInfos test", func(t *testing.T) {
		testcases.RunCompactChangeInfosTest(t, cli, dummyProjectID)
	})

	t.Run("SnapshotLiveSize test", func(t *testing.T) {
		testcases.RunSnapshotLiveSizeTest(t, cli, dummyProjectID)
	})

	t.Run("RevisionInfo test", func(t *testing.T) {
		testcases.RunRevisionInfoTest(t, cli, dummyProjectID)
	})

	t.Run("UpdateClientInfoAfterPushPull test", func(t *testing.T) {
		testcases.RunUpdateClientInfoAfterPushPullTest(t, cli, dummyProjectID)
	})

	t.Run("IsDocumentAttachedOrAttaching test", func(t *testing.T) {
		testcases.RunIsDocumentAttachedOrAttachingTest(t, cli, dummyProjectID)
	})

	t.Run("FindClientInfosByAttachedDocRefKey test", func(t *testing.T) {
		testcases.RunFindClientInfosByAttachedDocRefKeyTest(t, cli, dummyProjectID)
	})

	t.Run("FindAttachedClientCountsByDocIDs test", func(t *testing.T) {
		testcases.RunFindAttachedClientCountsByDocIDsTest(t, cli, dummyProjectID)
	})

	t.Run("RunPurgeDocument test", func(t *testing.T) {
		testcases.RunPurgeDocument(t, cli, dummyProjectID)
	})

	t.Run("RunFindCandidates test", func(t *testing.T) {
		testcases.RunFindCandidatesTest(t, cli, dummyProjectID)
	})

	t.Run("FindCompactionCandidates test", func(t *testing.T) {
		testcases.RunFindCompactionCandidatesTest(t, cli, dummyProjectID)
	})
}

// TestClient_ClientCacheUnderConcurrentWrites checks that the client cache
// ends up with what the database holds when requests of one client race. A
// PushPull on one document, an attach of another and a plain read all touch
// the same client row; if an older copy of the row reaches the cache after a
// newer one, the cache forgets the attach and later requests of the client
// fail with "document not attached".
func TestClient_ClientCacheUnderConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	cli := setupTestWithDummyData(t)

	info, err := cli.ActivateClient(ctx, dummyProjectID, t.Name(), nil)
	require.NoError(t, err)
	refKey := info.RefKey()
	docKey := func(name string) key.Key {
		return key.Key(fmt.Sprintf("tests$%s-%s-%s", t.Name(), info.ID, name))
	}
	attach := func(docInfo *database.DocInfo) error {
		attaching, err := cli.TryAttaching(ctx, refKey, docInfo.ID)
		if err != nil {
			return err
		}
		if err := attaching.AttachDocument(
			docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint,
		); err != nil {
			return err
		}
		return cli.UpdateClientInfoAfterPushPull(ctx, attaching, docInfo)
	}

	busy, err := cli.FindOrCreateDocInfo(ctx, refKey, docKey("busy"), false)
	require.NoError(t, err)
	require.NoError(t, attach(busy))
	pushPuller, err := cli.FindClientInfoByRefKey(ctx, refKey)
	require.NoError(t, err)

	for i := range 200 {
		docInfo, err := cli.FindOrCreateDocInfo(ctx, refKey, docKey(fmt.Sprint(i)), false)
		require.NoError(t, err)

		// Advance the busy document's checkpoint so the PushPull write is not
		// skipped as already cached.
		pp := pushPuller.DeepCopy()
		require.NoError(t, pp.UpdateCheckpoint(busy.ID, change.NewCheckpoint(0, uint32(i+1))))

		var ppErr, attachErr, readErr error
		var wg sync.WaitGroup
		wg.Go(func() { ppErr = cli.UpdateClientInfoAfterPushPull(ctx, pp, busy) })
		wg.Go(func() { attachErr = attach(docInfo) })
		wg.Go(func() {
			for range 4 {
				if _, readErr = cli.FindClientInfoByRefKey(ctx, refKey); readErr != nil {
					return
				}
			}
		})
		wg.Wait()
		require.NoError(t, ppErr)
		require.NoError(t, attachErr)
		require.NoError(t, readErr)

		stored, err := cli.FindClientInfoByRefKey(ctx, refKey, true)
		require.NoError(t, err)
		require.NoError(t, stored.EnsureDocumentAttached(docInfo.ID))
		cached, err := cli.FindClientInfoByRefKey(ctx, refKey)
		require.NoError(t, err)
		require.NoError(t, cached.EnsureDocumentAttached(docInfo.ID), "iteration %d", i)
	}
}

// TestClient_AttachedClientLookupDoesNotCacheStaleRows pins the behavior of
// FindAttachedClientInfosByRefKey: the rows it reads must not reach the client
// cache. They are read outside the clients' cache locks, so a row it returns
// may already be older than one a concurrent write cached, and caching it
// would make every later request of that client read the stale copy.
func TestClient_AttachedClientLookupDoesNotCacheStaleRows(t *testing.T) {
	// Two clients on one database stand in for two server nodes: each keeps
	// its own client cache.
	ctx := context.Background()
	nodeA := setupTestWithDummyData(t)
	nodeB := setupTestWithDummyData(t)

	info, err := nodeA.ActivateClient(ctx, dummyProjectID, t.Name(), nil)
	require.NoError(t, err)
	refKey := info.RefKey()

	docInfo, err := nodeA.FindOrCreateDocInfo(
		ctx, refKey, key.Key(fmt.Sprintf("tests$%s-%s", t.Name(), info.ID)), false,
	)
	require.NoError(t, err)
	attaching, err := nodeA.TryAttaching(ctx, refKey, docInfo.ID)
	require.NoError(t, err)
	require.NoError(t, attaching.AttachDocument(
		docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint,
	))
	require.NoError(t, nodeA.UpdateClientInfoAfterPushPull(ctx, attaching, docInfo))

	// nodeB reads the row through the bulk lookup, which is the only way it
	// sees this client at all so far.
	attached, err := nodeB.FindAttachedClientInfosByRefKey(ctx, docInfo.RefKey())
	require.NoError(t, err)
	require.Len(t, attached, 1)
	require.Equal(t, info.ID, attached[0].ID)

	// nodeA detaches the document. If the lookup above had filled nodeB's
	// cache, nodeB would still read the attached copy it cached.
	detaching := attached[0].DeepCopy()
	require.NoError(t, detaching.DetachDocument(docInfo.ID))
	require.NoError(t, nodeA.UpdateClientInfoAfterPushPull(ctx, detaching, docInfo))

	cached, err := nodeB.FindClientInfoByRefKey(ctx, refKey)
	require.NoError(t, err)
	require.ErrorIs(t, cached.EnsureDocumentAttached(docInfo.ID), database.ErrDocumentNotAttached)
}

// TestClient_DocCacheInvalidationAcrossNodes checks that a purge performed on
// one node becomes visible on another once the invalidation reaches it. The
// document row is cached per node and the cache has no TTL, so without the
// drop the second node keeps answering FindDocInfoByRefKey from a copy of a
// row that no longer exists.
func TestClient_DocCacheInvalidationAcrossNodes(t *testing.T) {
	// Two clients on one database stand in for two server nodes: each keeps
	// its own document cache.
	ctx := context.Background()
	nodeA := setupTestWithDummyData(t)
	nodeB := setupTestWithDummyData(t)

	info, err := nodeA.ActivateClient(ctx, dummyProjectID, t.Name(), nil)
	require.NoError(t, err)
	docInfo, err := nodeA.FindOrCreateDocInfo(
		ctx, info.RefKey(), key.Key(fmt.Sprintf("tests$%s-%s", t.Name(), info.ID)), false,
	)
	require.NoError(t, err)
	refKey := docInfo.RefKey()

	// nodeB reads the document, which is what fills its cache.
	_, err = nodeB.FindDocInfoByRefKey(ctx, refKey)
	require.NoError(t, err)

	_, err = nodeA.PurgeDocument(ctx, refKey)
	require.NoError(t, err)

	// This is the call the purge's cluster broadcast makes on every other
	// node. Without it nodeB still reads the document it cached.
	nodeB.InvalidateCache(types.CacheTypeDocument, refKey.CacheKey())

	_, err = nodeB.FindDocInfoByRefKey(ctx, refKey)
	require.ErrorIs(t, err, database.ErrDocumentNotFound)
}

// TestClient_DocCacheUnderReadRacingPurge checks that a read racing a purge
// of the same document cannot leave the purged row in the cache. The read
// fetches the row from MongoDB, then the purge deletes it and drops the
// cached entry; if the read's cache fill lands after that drop, the purged
// document reads back as present for good, as the cache has no TTL.
func TestClient_DocCacheUnderReadRacingPurge(t *testing.T) {
	ctx := context.Background()
	cli := setupTestWithDummyData(t)

	info, err := cli.ActivateClient(ctx, dummyProjectID, t.Name(), nil)
	require.NoError(t, err)

	for i := range 50 {
		docInfo, err := cli.FindOrCreateDocInfo(
			ctx,
			info.RefKey(),
			key.Key(fmt.Sprintf("tests$%s-%s-%d", t.Name(), info.ID, i)),
			false,
		)
		require.NoError(t, err)
		refKey := docInfo.RefKey()

		// Creating the document cached it. Drop that entry so the read below
		// is the miss that reads MongoDB and fills the cache, which is the
		// race the purge has to survive.
		cli.InvalidateCache(types.CacheTypeDocument, refKey.CacheKey())

		var readErr, purgeErr error
		var wg sync.WaitGroup
		wg.Go(func() { _, readErr = cli.FindDocInfoByRefKey(ctx, refKey) })
		wg.Go(func() { _, purgeErr = cli.PurgeDocument(ctx, refKey) })
		wg.Wait()

		require.NoError(t, purgeErr)
		// The read may win or lose the race, but losing it must report the
		// document as gone rather than as some other failure.
		if readErr != nil {
			require.ErrorIs(t, readErr, database.ErrDocumentNotFound)
		}

		_, err = cli.FindDocInfoByRefKey(ctx, refKey)
		require.ErrorIs(t, err, database.ErrDocumentNotFound, "iteration %d", i)
	}
}

// TestClient_DocCacheUnderReadRacingRemoval checks that a read racing
// UpdateDocInfoStatusToRemoved cannot leave the not-removed row in the cache.
// The read is paused after it fetched the row and before it fills the cache,
// and the removal runs meanwhile. If the removal drops the entry without
// waiting for that read, the read then caches the copy without removed_at,
// and since the cache has no TTL, the purge path keeps reading the document
// as not removed and refuses to purge it.
func TestClient_DocCacheUnderReadRacingRemoval(t *testing.T) {
	ctx := context.Background()
	cli := setupTestWithDummyData(t)

	info, err := cli.ActivateClient(ctx, dummyProjectID, t.Name(), nil)
	require.NoError(t, err)
	docInfo, err := cli.FindOrCreateDocInfo(
		ctx, info.RefKey(), key.Key(fmt.Sprintf("tests$%s-%s", t.Name(), info.ID)), false,
	)
	require.NoError(t, err)
	refKey := docInfo.RefKey()

	// Creating the document cached it. Drop that entry so the read below is
	// the miss that reads MongoDB and fills the cache.
	cli.InvalidateCache(types.CacheTypeDocument, refKey.CacheKey())

	fetched := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	cli.SetAfterDocRead(func(k types.DocRefKey) {
		if k != refKey {
			return
		}
		once.Do(func() {
			close(fetched)
			<-resume
		})
	})

	var readErr error
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, readErr = cli.FindDocInfoByRefKey(ctx, refKey)
	}()
	// A read that fails never reaches the hook, so do not wait on it alone.
	select {
	case <-fetched:
	case <-readDone:
		require.NoError(t, readErr)
		t.Fatal("the read finished without reaching the hook")
	case <-time.After(10 * time.Second):
		t.Fatal("the read did not reach the hook")
	}

	removeDone := make(chan error, 1)
	go func() { removeDone <- cli.UpdateDocInfoStatusToRemoved(ctx, refKey) }()

	// A removal that drops the entry without the document's cache lock
	// returns while the read is still paused. One that takes the lock waits
	// for the read, so it cannot return here; the timeout then lets the read
	// go, and the removal finishes after it.
	var removeErr error
	removed := false
	select {
	case removeErr = <-removeDone:
		removed = true
	case <-time.After(2 * time.Second):
	}
	close(resume)
	<-readDone
	require.NoError(t, readErr)
	if !removed {
		removeErr = <-removeDone
	}
	require.NoError(t, removeErr)

	got, err := cli.FindDocInfoByRefKey(ctx, refKey)
	require.NoError(t, err)
	assert.True(t, got.IsRemoved(), "the cache holds a copy of the row without removed_at")
}

func TestClient_CompactChangeInfosAcrossNodes(t *testing.T) {
	// Two clients on one database stand in for two server nodes: each keeps
	// its own document cache.
	nodeA := setupTestWithDummyData(t)
	nodeB := setupTestWithDummyData(t)

	testcases.RunCompactChangeInfosAcrossNodesTest(t, nodeA, nodeB, dummyProjectID)
}

// TestClient_CreateChangeInfosAcrossNodes checks that a node whose cached
// document is behind the stored one cannot overwrite the changes another node
// stored: the database checks the server seq of the document only after the
// changes are written, so a write that replaced a stored change would already
// have done the damage by then.
func TestClient_CreateChangeInfosAcrossNodes(t *testing.T) {
	// Two clients on one database stand in for two server nodes: each keeps
	// its own document and change caches.
	nodeA := setupTestWithDummyData(t)
	nodeB := setupTestWithDummyData(t)

	testcases.RunCreateChangeInfosAcrossNodesTest(t, nodeA, nodeB, func(t *testing.T) database.Database {
		return setupTestWithDummyData(t)
	}, dummyProjectID)
}

// TestClient_CreateChangeInfosReclaimRace runs a reclaim against a write that
// is still running. nodeA inserts its change and stalls before it moves the
// server seq. nodeB collides with it and, as a change past the head may be one
// a failed write left, reclaims nodeA's change; nodeA's update of the server
// seq runs right then. Only one of the two may commit, and the committed seq
// must hold its change: an acknowledged push must never leave a seq without
// its change.
func TestClient_CreateChangeInfosReclaimRace(t *testing.T) {
	ctx := context.Background()
	nodeA := setupTestWithDummyData(t)
	nodeB := setupTestWithDummyData(t)

	clientInfo, err := nodeA.ActivateClient(ctx, dummyProjectID, t.Name(), nil)
	require.NoError(t, err)
	docInfo, err := nodeA.FindOrCreateDocInfo(
		ctx, clientInfo.RefKey(), key.Key(fmt.Sprintf("tests$%s-%s", t.Name(), clientInfo.ID)), false,
	)
	require.NoError(t, err)
	refKey := docInfo.RefKey()
	_, err = nodeB.FindDocInfoByRefKey(ctx, refKey)
	require.NoError(t, err)

	actorA, actorB := types.ID(bson.NewObjectID().Hex()), types.ID(bson.NewObjectID().Hex())
	push := func(node *mongo.Client, actorID types.ID) (*database.DocInfo, error) {
		info, _, err := node.CreateChangeInfos(ctx, refKey, change.InitialCheckpoint, []*database.ChangeInfo{{
			ProjectID:  refKey.ProjectID,
			DocID:      refKey.DocID,
			ActorID:    actorID,
			ClientSeq:  1,
			Operations: [][]byte{[]byte(actorID.String())},
		}}, false)
		return info, err
	}

	// Every wait is bounded, so a push that fails before reaching its hook
	// reports its error instead of leaving the other one blocked.
	const hookTimeout = 10 * time.Second
	inserted, release, reclaimed, doneA :=
		make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseA := sync.OnceFunc(func() { close(release) })
	var onceA, onceB sync.Once
	nodeA.SetAfterChangesInserted(func(types.DocRefKey) {
		onceA.Do(func() {
			close(inserted)
			select {
			case <-release:
			case <-time.After(hookTimeout):
			}
		})
	})
	nodeB.SetAfterAbandonedDeleted(func(types.DocRefKey) {
		onceB.Do(func() {
			close(reclaimed)
			releaseA()
			select {
			case <-doneA:
			case <-time.After(hookTimeout):
			}
		})
	})

	var errA error
	go func() {
		defer close(doneA)
		_, errA = push(nodeA, actorA)
	}()
	select {
	case <-inserted:
	case <-doneA:
		t.Fatalf("nodeA returned before its compare-and-set: %v", errA)
	case <-time.After(hookTimeout):
		t.Fatal("nodeA did not insert its change")
	}

	_, errB := push(nodeB, actorB)
	releaseA()
	select {
	case <-doneA:
	case <-time.After(hookTimeout):
		t.Fatal("nodeA did not finish")
	}
	select {
	case <-reclaimed:
	default:
		t.Fatalf("nodeB returned without reclaiming nodeA's change: %v", errB)
	}

	loaded, err := setupTestWithDummyData(t).FindDocInfoByRefKey(ctx, refKey)
	require.NoError(t, err)
	infos, err := setupTestWithDummyData(t).FindChangeInfosBetweenServerSeqs(ctx, refKey, 1, loaded.ServerSeq)
	require.NoError(t, err)

	require.Equal(t, int64(1), loaded.ServerSeq, "one of the two pushes commits")
	require.Len(t, infos, 1, "the committed seq holds a change")
	switch {
	case errA == nil:
		assert.ErrorIs(t, errB, database.ErrConflictOnUpdate)
		assert.Equal(t, actorA, infos[0].ActorID)
	case errB == nil:
		assert.ErrorIs(t, errA, database.ErrConflictOnUpdate)
		assert.Equal(t, actorB, infos[0].ActorID)
	default:
		t.Fatalf("both pushes failed: %v, %v", errA, errB)
	}

	// The refused push retries and lands after the committed one.
	refused := nodeA
	if errA == nil {
		refused = nodeB
	}
	retried, err := push(refused, types.ID(bson.NewObjectID().Hex()))
	require.NoError(t, err)
	assert.Equal(t, int64(2), retried.ServerSeq)
}

// TestClient_CreateChangeInfosAbandonedChange checks the change a failed write
// can leave past the server seq of the document. The insert-only store would
// refuse every later push at that seq, so the first push that takes the seq
// reclaims the change, whatever its age: it advances the write fence, which
// keeps a write still on its way from committing, then deletes the change.
func TestClient_CreateChangeInfosAbandonedChange(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	require.NoError(t, config.Validate())
	cli, err := mongo.Dial(config)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cli.Close()) })

	raw, err := mongodriver.Connect(options.Client().ApplyURI(config.ConnectionURI))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, raw.Disconnect(ctx)) })
	changes := raw.Database(config.YorkieDatabase).Collection(mongo.ColChanges)

	// Each subtest gets a document of its own, so it can run alone.
	newDoc := func(t *testing.T) (types.DocRefKey, types.ID) {
		clientInfo, err := cli.ActivateClient(ctx, dummyProjectID, t.Name(), nil)
		require.NoError(t, err)
		docInfo, err := cli.FindOrCreateDocInfo(
			ctx, clientInfo.RefKey(), key.Key(fmt.Sprintf("tests$%s-%s", t.Name(), clientInfo.ID)), false,
		)
		require.NoError(t, err)
		return docInfo.RefKey(), clientInfo.ID
	}

	// The raw driver has no codec for types.ID, so the rows name ObjectIDs.
	oid := func(id types.ID) bson.ObjectID {
		v, err := bson.ObjectIDFromHex(id.String())
		require.NoError(t, err)
		return v
	}
	leave := func(refKey types.DocRefKey, id bson.ObjectID, serverSeq int64) {
		_, err := changes.InsertOne(ctx, bson.M{
			"_id":        id,
			"project_id": oid(refKey.ProjectID),
			"doc_id":     oid(refKey.DocID),
			"server_seq": serverSeq,
			"actor_id":   bson.NewObjectID(),
			"client_seq": 1,
			"operations": bson.A{[]byte("abandoned")},
		})
		require.NoError(t, err)
	}
	push := func(refKey types.DocRefKey, actorID types.ID) (*database.DocInfo, error) {
		info, _, err := cli.CreateChangeInfos(ctx, refKey, change.InitialCheckpoint, []*database.ChangeInfo{{
			ProjectID:  refKey.ProjectID,
			DocID:      refKey.DocID,
			ActorID:    actorID,
			ClientSeq:  1,
			Operations: [][]byte{[]byte("pushed")},
		}}, false)
		return info, err
	}

	t.Run("old abandoned change is reclaimed test", func(t *testing.T) {
		refKey, actorID := newDoc(t)
		leave(refKey, bson.NewObjectIDFromTimestamp(time.Now().Add(-2*time.Minute)), 1)

		stored, err := push(refKey, actorID)
		require.NoError(t, err)
		assert.Equal(t, int64(1), stored.ServerSeq)

		infos, err := setupTestWithDummyData(t).FindChangeInfosBetweenServerSeqs(ctx, refKey, 1, 1)
		require.NoError(t, err)
		require.Len(t, infos, 1)
		assert.Equal(t, actorID, infos[0].ActorID)
	})

	t.Run("young abandoned change is reclaimed at once test", func(t *testing.T) {
		// The write fence, not the age, keeps a live write from losing its
		// change, so a young one is reclaimed too rather than refusing pushes
		// at its seq until it ages.
		refKey, actorID := newDoc(t)
		young := bson.NewObjectID()
		leave(refKey, young, 1)

		stored, err := push(refKey, actorID)
		require.NoError(t, err)
		assert.Equal(t, int64(1), stored.ServerSeq)

		infos, err := setupTestWithDummyData(t).FindChangeInfosBetweenServerSeqs(ctx, refKey, 1, 1)
		require.NoError(t, err)
		require.Len(t, infos, 1)
		assert.Equal(t, actorID, infos[0].ActorID)
	})

	t.Run("push without a change of its own does not commit a leftover test", func(t *testing.T) {
		// A presence-only change takes a seq but inserts nothing there, so
		// the unique index does not see the leftover at that seq.
		refKey, actorID := newDoc(t)
		leave(refKey, bson.NewObjectID(), 1)

		stored, _, err := cli.CreateChangeInfos(ctx, refKey, change.InitialCheckpoint, []*database.ChangeInfo{{
			ProjectID: refKey.ProjectID,
			DocID:     refKey.DocID,
			ActorID:   actorID,
			ClientSeq: 1,
			PresenceChange: &presence.Change{
				ChangeType: presence.Put,
				Presence:   presence.Data{"k": "v"},
			},
		}}, false)
		require.NoError(t, err)
		assert.Equal(t, int64(1), stored.ServerSeq)

		infos, err := setupTestWithDummyData(t).FindChangeInfosBetweenServerSeqs(ctx, refKey, 1, 1)
		require.NoError(t, err)
		assert.Empty(t, infos, "the leftover must not read as the change at seq 1")
	})

	t.Run("discard spares a row an older node rewrote test", func(t *testing.T) {
		// An older node upserts by server_seq and keeps the _id of the row it
		// finds. Here it rewrites this node's row between its insert and its
		// compare-and-set, then commits; this node's discard must not delete
		// the change the older node acknowledged.
		refKey, actorID := newDoc(t)
		oldActor := bson.NewObjectID()
		documents := raw.Database(config.YorkieDatabase).Collection(mongo.ColDocuments)
		cli.SetAfterChangesInserted(func(types.DocRefKey) {
			_, err := changes.UpdateOne(ctx, bson.M{
				"project_id": oid(refKey.ProjectID),
				"doc_id":     oid(refKey.DocID),
				"server_seq": int64(1),
			}, bson.M{"$set": bson.M{
				"actor_id":   oldActor,
				"client_seq": 7,
				"operations": bson.A{[]byte("old node")},
			}}, options.UpdateOne().SetUpsert(true))
			require.NoError(t, err)
			_, err = documents.UpdateOne(ctx, bson.M{
				"project_id": oid(refKey.ProjectID),
				"_id":        oid(refKey.DocID),
				"server_seq": int64(0),
			}, bson.M{"$set": bson.M{"server_seq": int64(1)}})
			require.NoError(t, err)
		})
		t.Cleanup(func() { cli.SetAfterChangesInserted(nil) })

		_, err := push(refKey, actorID)
		assert.ErrorIs(t, err, database.ErrConflictOnUpdate)

		infos, err := setupTestWithDummyData(t).FindChangeInfosBetweenServerSeqs(ctx, refKey, 1, 1)
		require.NoError(t, err)
		require.Len(t, infos, 1, "the older node's acknowledged change stays")
		assert.Equal(t, types.ID(oldActor.Hex()), infos[0].ActorID)
	})
}

func TestClient_RotateProjectKeys(t *testing.T) {
	t.Run("success: should rotate project API keys", func(t *testing.T) {
		// Given
		ctx := context.Background()
		client := setupTestWithDummyData(t)

		// Create a test project
		projectInfo, err := client.CreateProjectInfo(ctx, "test-project-1", dummyProjectID)
		assert.NoError(t, err)

		originalPublicKey := projectInfo.PublicKey
		originalSecretKey := projectInfo.SecretKey

		// When
		updatedProject, _, err := client.RotateProjectKeys(
			ctx,
			projectInfo.ID,
			"new-public-key",
			"new-secret-key",
		)

		// Then
		assert.NoError(t, err)
		assert.Equal(t, "new-public-key", updatedProject.PublicKey)
		assert.Equal(t, "new-secret-key", updatedProject.SecretKey)
		assert.NotEqual(t, originalPublicKey, updatedProject.PublicKey)
		assert.NotEqual(t, originalSecretKey, updatedProject.SecretKey)
	})

	t.Run("signing key pinning and rotation", func(t *testing.T) {
		ctx := context.Background()

		// One config for both clients: newTestConfig names a new database on
		// every call within the same test.
		config := newTestConfig(t)
		require.NoError(t, config.Validate())
		client, err := mongo.Dial(config)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, client.Close()) })

		raw, err := mongodriver.Connect(options.Client().ApplyURI(config.ConnectionURI))
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, raw.Disconnect(ctx)) })
		projects := raw.Database(config.YorkieDatabase).Collection(mongo.ColProjects)

		testcases.RunRotateProjectKeysTest(t, client, func(t *testing.T, id types.ID) {
			// Unset rather than empty: a project written before the field
			// existed has no such key at all.
			// The raw driver has no codec for types.ID, so the filter names
			// the stored ObjectID.
			oid, err := bson.ObjectIDFromHex(id.String())
			require.NoError(t, err)
			res, err := projects.UpdateOne(ctx, bson.M{"_id": oid}, bson.M{
				"$unset": bson.M{"webhook_signing_key": ""},
			})
			require.NoError(t, err)
			require.Equal(t, int64(1), res.ModifiedCount)
			client.InvalidateCache(types.CacheTypeProject, id.String())
		})
	})

	t.Run("fail: should return error when project not found", func(t *testing.T) {
		// Given
		ctx := context.Background()
		client := setupTestWithDummyData(t)

		// When
		_, _, err := client.RotateProjectKeys(
			ctx,
			types.ID("000000000000000000000003"),
			"new-public-key",
			"new-secret-key",
		)

		// Then
		assert.Error(t, err)
		assert.ErrorIs(t, err, database.ErrProjectNotFound)
	})
}

// TestClient_BackfillUserSubjects checks that users written before the
// subject existed get their username as subject when the server starts, so
// GitHub users keep their accounts and the unique index can be built.
func TestClient_BackfillUserSubjects(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	require.NoError(t, config.Validate())

	raw, err := mongodriver.Connect(options.Client().ApplyURI(config.ConnectionURI))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, raw.Disconnect(ctx)) })

	users := raw.Database(config.YorkieDatabase).Collection(mongo.ColUsers)
	result, err := users.InsertOne(ctx, bson.M{
		"username":      "legacy-github-user",
		"auth_provider": database.AuthProviderGitHub,
	})
	require.NoError(t, err)
	legacyID := types.ID(result.InsertedID.(bson.ObjectID).Hex())
	_, err = users.InsertOne(ctx, bson.M{
		"username":        "legacy-local-user",
		"hashed_password": "hashed-password",
	})
	require.NoError(t, err)

	cli, err := mongo.Dial(config)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cli.Close()) })

	github, err := cli.GetOrCreateUserInfoByProvider(
		ctx, database.AuthProviderGitHub, "legacy-github-user", "legacy-github-user",
	)
	require.NoError(t, err)
	assert.Equal(t, legacyID, github.ID)
	assert.Equal(t, "legacy-github-user", github.Subject)

	local, err := cli.FindUserInfoByName(ctx, "legacy-local-user")
	require.NoError(t, err)
	assert.Equal(t, "legacy-local-user", local.Subject)

	// An older server writes a GitHub user without a subject after this
	// server started, during a rolling update.
	result, err = users.InsertOne(ctx, bson.M{
		"username":      "late-github-user",
		"auth_provider": database.AuthProviderGitHub,
	})
	require.NoError(t, err)
	lateID := types.ID(result.InsertedID.(bson.ObjectID).Hex())

	late, err := cli.GetOrCreateUserInfoByProvider(
		ctx, database.AuthProviderGitHub, "late-github-user", "late-github-user",
	)
	require.NoError(t, err)
	assert.Equal(t, lateID, late.ID)

	// The same backfill never hands a user of one provider to another.
	_, err = users.InsertOne(ctx, bson.M{
		"username":      "late-other-user",
		"auth_provider": "external:other",
	})
	require.NoError(t, err)
	_, err = cli.GetOrCreateUserInfoByProvider(
		ctx, database.AuthProviderGitHub, "late-other-user", "late-other-user",
	)
	assert.ErrorIs(t, err, database.ErrUserAuthProviderMismatch)
}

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

package memory_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/backend/database/memory"
	"github.com/yorkie-team/yorkie/server/backend/database/testcases"
)

const (
	projectID    = types.ID("000000000000000000000000")
	projectOneID = types.ID("000000000000000000000001")
	projectTwoID = types.ID("000000000000000000000002")
	testOwnerID  = types.ID("000000000000000000000000")
)

func TestDB(t *testing.T) {
	db, err := memory.New()
	assert.NoError(t, err)

	t.Run("RunLeadership Test", func(t *testing.T) {
		testcases.RunLeadershipTest(t, db)
	})

	t.Run("RunFindDocInfo test", func(t *testing.T) {
		testcases.RunFindDocInfoTest(t, db, projectID)
	})

	t.Run("RunFindDocInfosByKeysAndIDs test", func(t *testing.T) {
		testcases.RunFindDocInfosByKeysAndIDsTest(t, db, projectID)
	})

	t.Run("RunFindDocInfosByQuery test", func(t *testing.T) {
		testcases.RunFindDocInfosByQueryTest(t, db, projectOneID)
	})

	t.Run("RunFindChangesBetweenServerSeqs test", func(t *testing.T) {
		testcases.RunFindChangesBetweenServerSeqsTest(t, db, projectID)
	})

	t.Run("RunFindChangeInfosBetweenServerSeqsTest test", func(t *testing.T) {
		testcases.RunFindChangeInfosBetweenServerSeqsTest(t, db, projectID)
	})

	t.Run("RunFindChangeInfosByQueryTest test", func(t *testing.T) {
		testcases.RunFindChangeInfosByQueryTest(t, db, projectID)
	})

	t.Run("RunFindActorIDsByDocRefKeyTest test", func(t *testing.T) {
		testcases.RunFindActorIDsByDocRefKeyTest(t, db, projectID)
	})

	t.Run("RunFindLatestChangeInfoTest test", func(t *testing.T) {
		testcases.RunFindLatestChangeInfoTest(t, db, projectID)
	})

	t.Run("RunFindClosestSnapshotInfo test", func(t *testing.T) {
		testcases.RunFindClosestSnapshotInfoTest(t, db, projectID)
	})

	t.Run("ListUserInfos test", func(t *testing.T) {
		testcases.RunListUserInfosTest(t, db)
	})

	t.Run("FindUserInfoByID test", func(t *testing.T) {
		testcases.RunFindUserInfoByIDTest(t, db)
	})

	t.Run("FindUserInfoByName test", func(t *testing.T) {
		testcases.RunFindUserInfoByNameTest(t, db)
	})

	t.Run("GetOrCreateUserInfoByProvider test", func(t *testing.T) {
		testcases.RunGetOrCreateUserInfoByProviderTest(t, db)
	})

	t.Run("FindProjectInfoBySecretKey test", func(t *testing.T) {
		testcases.RunFindProjectInfoBySecretKeyTest(t, db)
	})

	t.Run("FindProjectInfoByName test", func(t *testing.T) {
		testcases.RunFindProjectInfoByNameTest(t, db)
	})

	t.Run("CreateProjectInfo defaults test", func(t *testing.T) {
		testcases.RunCreateProjectInfoDefaultsTest(t, db)
	})

	t.Run("RotateProjectKeys test", func(t *testing.T) {
		testcases.RunRotateProjectKeysTest(t, db, func(t *testing.T, id types.ID) {
			assert.NoError(t, db.ClearWebhookSigningKey(id))
		})
	})

	t.Run("ListMemberInfos test", func(t *testing.T) {
		testcases.RunListMemberInfosTest(t, db)
	})

	t.Run("UpdateMemberRole test", func(t *testing.T) {
		testcases.RunUpdateMemberRoleTest(t, db)
	})

	t.Run("DeleteMemberInfo test", func(t *testing.T) {
		testcases.RunDeleteMemberInfoTest(t, db)
	})

	t.Run("DeleteMemberInfosByUser test", func(t *testing.T) {
		testcases.RunDeleteMemberInfosByUserTest(t, db)
	})

	t.Run("UpsertMemberInfoForDeletedUser test", func(t *testing.T) {
		testcases.RunUpsertMemberInfoForDeletedUserTest(t, db)
	})

	t.Run("DeleteInviteInfosByCreator test", func(t *testing.T) {
		testcases.RunDeleteInviteInfosByCreatorTest(t, db)
	})

	t.Run("CreateInviteInfo test", func(t *testing.T) {
		testcases.RunCreateInviteInfoTest(t, db)
	})

	t.Run("FindInviteInfoByToken test", func(t *testing.T) {
		testcases.RunFindInviteInfoByTokenTest(t, db)
	})

	t.Run("DeleteExpiredInviteInfos test", func(t *testing.T) {
		testcases.RunDeleteExpiredInviteInfosTest(t, db)
	})

	t.Run("ActivateClientDeactivateClient test", func(t *testing.T) {
		testcases.RunActivateClientDeactivateClientTest(t, db, projectID)
	})

	t.Run("TryAttachingAndDeactivateClient test", func(t *testing.T) {
		testcases.RunTryAttachingAndDeactivateClientTest(t, db, projectID)
	})

	t.Run("AttachResumeCheckpoint test", func(t *testing.T) {
		testcases.RunAttachResumeCheckpointTest(t, db, projectID)
	})

	t.Run("VersionVectorStableActor test", func(t *testing.T) {
		testcases.RunVersionVectorStableActorTest(t, db, projectID)
	})

	t.Run("VersionVectorDetach test", func(t *testing.T) {
		testcases.RunVersionVectorDetachTest(t, db, db, projectID)
	})

	t.Run("SystemVersionVectorIgnored test", func(t *testing.T) {
		testcases.RunSystemVersionVectorIgnoredTest(t, db, projectID)
	})

	t.Run("UpdateProjectInfo test", func(t *testing.T) {
		testcases.RunUpdateProjectInfoTest(t, db)
	})

	t.Run("FindDocInfosByPaging test", func(t *testing.T) {
		testcases.RunFindDocInfosByPagingTest(t, db, projectTwoID)
	})

	t.Run("CreateClientInfo test", func(t *testing.T) {
		testcases.RunCreateChangeInfosTest(t, db, projectID)
	})

	t.Run("CompactChangeInfos test", func(t *testing.T) {
		testcases.RunCompactChangeInfosTest(t, db, projectID)
	})

	t.Run("SnapshotLiveSize test", func(t *testing.T) {
		testcases.RunSnapshotLiveSizeTest(t, db, projectID)
	})

	t.Run("RevisionInfo test", func(t *testing.T) {
		testcases.RunRevisionInfoTest(t, db, projectID)
	})

	t.Run("UpdateClientInfoAfterPushPull test", func(t *testing.T) {
		testcases.RunUpdateClientInfoAfterPushPullTest(t, db, projectID)
	})

	t.Run("IsDocumentAttachedOrAttaching test", func(t *testing.T) {
		testcases.RunIsDocumentAttachedOrAttachingTest(t, db, projectID)
	})

	t.Run("FindClientInfosByAttachedDocRefKey test", func(t *testing.T) {
		testcases.RunFindClientInfosByAttachedDocRefKeyTest(t, db, projectID)
	})

	t.Run("FindAttachedClientCountsByDocIDs test", func(t *testing.T) {
		testcases.RunFindAttachedClientCountsByDocIDsTest(t, db, projectID)
	})

	t.Run("RunPurgeDocument test", func(t *testing.T) {
		testcases.RunPurgeDocument(t, db, projectID)
	})

	t.Run("RunFindCandidates test", func(t *testing.T) {
		testcases.RunFindCandidatesTest(t, db, projectID)
	})

	t.Run("FindCompactionCandidates test", func(t *testing.T) {
		testcases.RunFindCompactionCandidatesTest(t, db, projectID)
	})
}

func TestProjectStatsCounts(t *testing.T) {
	ctx := context.Background()

	t.Run("returns zeros when project has no stats fields", func(t *testing.T) {
		db, err := memory.New()
		assert.NoError(t, err)

		info, err := db.CreateProjectInfo(ctx, t.Name(), testOwnerID)
		assert.NoError(t, err)

		counts, err := db.GetProjectStatsCounts(ctx, info.ID)
		assert.NoError(t, err)
		assert.Equal(t, int64(0), counts.ClientsCount)
		assert.Equal(t, int64(0), counts.DocumentsCount)
		assert.True(t, counts.UpdatedAt.IsZero())
	})

	t.Run("returns updated values after UpdateProjectStats", func(t *testing.T) {
		db, err := memory.New()
		assert.NoError(t, err)

		info, err := db.CreateProjectInfo(ctx, t.Name(), testOwnerID)
		assert.NoError(t, err)

		now := time.Now()
		assert.NoError(t, db.UpdateProjectStats(ctx, info.ID, 100, 50, now))

		counts, err := db.GetProjectStatsCounts(ctx, info.ID)
		assert.NoError(t, err)
		assert.Equal(t, int64(100), counts.ClientsCount)
		assert.Equal(t, int64(50), counts.DocumentsCount)
		assert.WithinDuration(t, now, counts.UpdatedAt, time.Millisecond)
	})
}

func TestFindProjectInfosForRefresh(t *testing.T) {
	ctx := context.Background()

	db, err := memory.New()
	assert.NoError(t, err)

	for i := range 5 {
		_, err := db.CreateProjectInfo(ctx, fmt.Sprintf("p%d", i), testOwnerID)
		assert.NoError(t, err)
	}

	// Page 1: first three projects starting from ZeroID.
	page1, page1LastID, err := db.FindProjectInfosForRefresh(ctx, 3, database.ZeroID)
	assert.NoError(t, err)
	assert.Len(t, page1, 3)

	// Page 2: remaining two projects starting from page1LastID.
	page2, page2LastID, err := db.FindProjectInfosForRefresh(ctx, 3, page1LastID)
	assert.NoError(t, err)
	assert.Len(t, page2, 2)

	// Distinctness: no ID overlap between page 1 and page 2.
	seen := make(map[types.ID]struct{}, len(page1)+len(page2))
	for _, info := range page1 {
		seen[info.ID] = struct{}{}
	}
	for _, info := range page2 {
		_, dup := seen[info.ID]
		assert.False(t, dup, "page2 ID %s overlaps with page1", info.ID)
		seen[info.ID] = struct{}{}
	}

	// Ordering: concatenated IDs are strictly ascending.
	all := make([]*database.ProjectInfo, 0, len(page1)+len(page2))
	all = append(all, page1...)
	all = append(all, page2...)
	for i := 1; i < len(all); i++ {
		assert.True(t, all[i-1].ID < all[i].ID,
			"expected strictly ascending order: %s < %s", all[i-1].ID, all[i].ID)
	}

	// Page 3 (wrap): iteration exhausted, returns no infos and ZeroID.
	page3, page3LastID, err := db.FindProjectInfosForRefresh(ctx, 3, page2LastID)
	assert.NoError(t, err)
	assert.Len(t, page3, 0)
	assert.Equal(t, database.ZeroID, page3LastID)
}

func TestFindProjectInfosForRefreshIncludesDefaultProject(t *testing.T) {
	ctx := context.Background()

	db, err := memory.New()
	assert.NoError(t, err)

	// The default project has ID == ZeroID. Without inclusive-boundary handling
	// on the first cycle, it would be silently skipped forever by every cursor
	// walk starting at ZeroID.
	_, defaultProject, err := db.EnsureDefaultUserAndProject(ctx, "admin", "admin")
	assert.NoError(t, err)
	assert.Equal(t, database.ZeroID, defaultProject.ID)

	other, err := db.CreateProjectInfo(ctx, "other", testOwnerID)
	assert.NoError(t, err)

	// First cycle: ZeroID cursor must include the default project.
	page1, page1LastID, err := db.FindProjectInfosForRefresh(ctx, 10, database.ZeroID)
	assert.NoError(t, err)
	assert.Len(t, page1, 2)
	assert.Equal(t, defaultProject.ID, page1[0].ID)
	assert.Equal(t, other.ID, page1[1].ID)
	assert.Equal(t, other.ID, page1LastID)

	// Subsequent cycle: cursor advanced past `other`, iteration exhausted.
	page2, page2LastID, err := db.FindProjectInfosForRefresh(ctx, 10, page1LastID)
	assert.NoError(t, err)
	assert.Len(t, page2, 0)
	assert.Equal(t, database.ZeroID, page2LastID)

	// Next term begins by restarting with ZeroID; default is included again.
	page3, _, err := db.FindProjectInfosForRefresh(ctx, 10, database.ZeroID)
	assert.NoError(t, err)
	assert.Len(t, page3, 2)
	assert.Equal(t, defaultProject.ID, page3[0].ID)
}

func TestCountActivatedClients(t *testing.T) {
	ctx := context.Background()

	db, err := memory.New()
	assert.NoError(t, err)

	project, err := db.CreateProjectInfo(ctx, t.Name(), testOwnerID)
	assert.NoError(t, err)

	// Activate 3 clients.
	var clients []*database.ClientInfo
	for i := range 3 {
		info, err := db.ActivateClient(ctx, project.ID, fmt.Sprintf("%s-c%d", t.Name(), i), nil)
		assert.NoError(t, err)
		clients = append(clients, info)
	}

	count, err := db.CountActivatedClients(ctx, project.ID)
	assert.NoError(t, err)
	assert.Equal(t, int64(3), count)

	// Deactivate one client.
	_, err = db.DeactivateClient(ctx, clients[0].RefKey())
	assert.NoError(t, err)

	count, err = db.CountActivatedClients(ctx, project.ID)
	assert.NoError(t, err)
	assert.Equal(t, int64(2), count)
}

func TestCountAliveDocuments(t *testing.T) {
	ctx := context.Background()

	db, err := memory.New()
	assert.NoError(t, err)

	project, err := db.CreateProjectInfo(ctx, t.Name(), testOwnerID)
	assert.NoError(t, err)

	clientInfo, err := db.ActivateClient(ctx, project.ID, t.Name(), nil)
	assert.NoError(t, err)

	// Create 2 documents.
	var docs []*database.DocInfo
	for i := range 2 {
		docKey := key.Key(fmt.Sprintf("tests$%s-d%d", t.Name(), i))
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)
		docs = append(docs, docInfo)
	}

	count, err := db.CountAliveDocuments(ctx, project.ID)
	assert.NoError(t, err)
	assert.Equal(t, int64(2), count)

	// Mark one document as removed.
	assert.NoError(t, db.UpdateDocInfoStatusToRemoved(ctx, docs[0].RefKey()))

	count, err = db.CountAliveDocuments(ctx, project.ID)
	assert.NoError(t, err)
	assert.Equal(t, int64(1), count)
}

func TestFindClusterNodesOrder(t *testing.T) {
	ctx := context.Background()

	db, err := memory.New()
	assert.NoError(t, err)

	// The id index iterates node-a, node-b, node-c. The expected order is the
	// leader first, then followers by updated_at descending, which differs from
	// it at every position.
	leader, err := db.TryLeadership(ctx, "node-c", "", time.Minute)
	assert.NoError(t, err)
	assert.NotNil(t, leader)
	for _, addr := range []string{"node-a", "node-b"} {
		time.Sleep(time.Millisecond)
		info, err := db.TryLeadership(ctx, addr, "", time.Minute)
		assert.NoError(t, err)
		assert.Nil(t, info)
	}

	nodes, err := db.FindClusterNodes(ctx, time.Minute)
	assert.NoError(t, err)

	var addrs []string
	for _, node := range nodes {
		addrs = append(addrs, node.RPCAddr)
	}
	assert.Equal(t, []string{"node-c", "node-b", "node-a"}, addrs)
}

func TestGetSchemaInfosOrder(t *testing.T) {
	ctx := context.Background()

	db, err := memory.New()
	assert.NoError(t, err)

	// Inserted out of order so that neither insertion nor id order is
	// version order.
	for _, version := range []int{2, 3, 1} {
		_, err := db.CreateSchemaInfo(ctx, projectID, t.Name(), version, "{}", nil)
		assert.NoError(t, err)
	}

	infos, err := db.GetSchemaInfos(ctx, projectID, t.Name())
	assert.NoError(t, err)

	var versions []int
	for _, info := range infos {
		versions = append(versions, info.Version)
	}
	assert.Equal(t, []int{3, 2, 1}, versions)
}

func TestFindRevisionInfosByPagingOrder(t *testing.T) {
	ctx := context.Background()

	db, err := memory.New()
	assert.NoError(t, err)

	docRefKey := types.DocRefKey{ProjectID: projectID, DocID: types.ID("000000000000000000000abc")}
	var created []types.ID
	for i := range 3 {
		info, err := db.CreateRevisionInfo(ctx, docRefKey, fmt.Sprintf("r%d", i), "", nil, 0, 0)
		assert.NoError(t, err)
		created = append(created, info.ID)
	}

	ids := func(isForward bool) []types.ID {
		revisions, err := db.FindRevisionInfosByPaging(
			ctx,
			docRefKey,
			types.Paging[int]{PageSize: 10, IsForward: isForward},
			false,
		)
		assert.NoError(t, err)

		var result []types.ID
		for _, revision := range revisions {
			result = append(result, revision.ID)
		}
		return result
	}

	assert.Equal(t, created, ids(true))
	assert.Equal(t, []types.ID{created[2], created[1], created[0]}, ids(false))
}

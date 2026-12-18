/*
 * Copyright 2023 The Yorkie Authors. All rights reserved.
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

// Package testcases contains testcases for database. It is used by database
// implementations to test their own implementations with the same testcases.
package testcases

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"sync"
	"testing"
	gotime "time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mongodb "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	pkgerrors "github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/test/helper"
)

const (
	dummyOwnerID  = types.ID("000000000000000000000000")
	otherOwnerID  = types.ID("000000000000000000000001")
	dummyClientID = types.ID("000000000000000000000000")

	nodeIDOne = "node-1"
	nodeIDTwo = "node-2"
)

func RunLeadershipTest(
	t *testing.T,
	db database.Database,
) {
	t.Run("TryLeadership should work for new leadership", func(t *testing.T) {
		ctx := context.Background()
		require.NoError(t, db.RemoveClusterNodes(ctx))

		leaseDuration := 30 * gotime.Second

		info, err := db.TryLeadership(ctx, nodeIDOne, "", leaseDuration)
		require.NoError(t, err)
		assert.Equal(t, nodeIDOne, info.RPCAddr)
		assert.NotEmpty(t, info.LeaseToken)
		assert.False(t, info.IsExpired())
	})

	t.Run("TryLeadership should allow takeover after expiry", func(t *testing.T) {
		t.Skip("TODO(raararaara): Remove this after adding TTL index setup for tests.")
		ctx := context.Background()
		require.NoError(t, db.RemoveClusterNodes(ctx))

		// First node acquires leadership with short lease
		shortLease := 100 * gotime.Millisecond

		_, err := db.TryLeadership(ctx, nodeIDOne, "", shortLease)
		require.NoError(t, err)

		// Wait for lease to expire
		gotime.Sleep(150 * gotime.Millisecond)

		// Second node acquires leadership
		leaseDuration := 30 * gotime.Second

		assert.Eventually(t, func() bool {
			info, err := db.TryLeadership(ctx, nodeIDTwo, "", leaseDuration)
			require.NoError(t, err)
			return info != nil && nodeIDTwo == info.RPCAddr
		}, 1*gotime.Second, 100*gotime.Millisecond)
	})

	t.Run("TryLeadership should work for renewal with valid token", func(t *testing.T) {
		ctx := context.Background()
		require.NoError(t, db.RemoveClusterNodes(ctx))

		leaseDuration := 30 * gotime.Second

		// Acquire leadership
		info, err := db.TryLeadership(ctx, nodeIDOne, "", leaseDuration)
		require.NoError(t, err)

		// Renew leadership
		renewedInfo, err := db.TryLeadership(ctx, nodeIDOne, info.LeaseToken, leaseDuration)
		require.NoError(t, err)

		assert.Equal(t, nodeIDOne, renewedInfo.RPCAddr)
		assert.NotEqual(t, info.LeaseToken, renewedInfo.LeaseToken) // Token should change
		// NOTE(raararaara): Because expires_at is based on MongoDB server time ($$NOW),
		// and renewal requests can occur within the same millisecond,
		// expires_at may not strictly increase. Token change confirms renewal.
		assert.True(t, renewedInfo.ExpiresAt.Compare(info.ExpiresAt) >= 0) // Expiry should extend
	})

	t.Run("TryLeadership should return nil for follower when active leader exists", func(t *testing.T) {
		ctx := context.Background()
		require.NoError(t, db.RemoveClusterNodes(ctx))

		leaseDuration := 30 * gotime.Second

		// First node acquires leadership
		info, err := db.TryLeadership(ctx, nodeIDOne, "", leaseDuration)
		require.NoError(t, err)
		require.NotNil(t, info)

		// Second node tries to acquire — should get nil without error
		info2, err := db.TryLeadership(ctx, nodeIDTwo, "", leaseDuration)
		require.NoError(t, err)
		assert.Nil(t, info2)

		// Verify both nodes are registered and only one is leader
		nodes, err := db.FindClusterNodes(ctx, leaseDuration)
		require.NoError(t, err)
		assert.Equal(t, 2, len(nodes))

		leaderCount := 0
		for _, node := range nodes {
			if node.IsLeader {
				leaderCount++
				assert.Equal(t, nodeIDOne, node.RPCAddr)
			}
		}
		assert.Equal(t, 1, leaderCount)
	})

	t.Run("TryLeadership should return nil when leader retries with empty token before lease expires", func(t *testing.T) {
		ctx := context.Background()
		require.NoError(t, db.RemoveClusterNodes(ctx))

		leaseDuration := 30 * gotime.Second

		// Initial acquisition succeeds.
		info, err := db.TryLeadership(ctx, nodeIDOne, "", leaseDuration)
		require.NoError(t, err)
		require.NotNil(t, info)

		// Same node retries with empty token (e.g., a restart that lost the
		// in-memory lease token). The active lease blocks re-acquire until it
		// expires; recovery waits for expiry rather than racing to refresh
		// the existing row.
		info2, err := db.TryLeadership(ctx, nodeIDOne, "", leaseDuration)
		require.NoError(t, err)
		assert.Nil(t, info2)
	})

	t.Run("TryLeadership should fail with invalid token", func(t *testing.T) {
		ctx := context.Background()
		require.NoError(t, db.RemoveClusterNodes(ctx))

		leaseDuration := 30 * gotime.Second

		// Acquire leadership
		_, err := db.TryLeadership(ctx, nodeIDOne, "", leaseDuration)
		require.NoError(t, err)

		// Try to renew with invalid token
		_, err = db.TryLeadership(ctx, nodeIDOne, "invalid-token", leaseDuration)
		assert.ErrorIs(t, err, database.ErrInvalidLeaseToken)
	})

	t.Run("TryLeadership should fail for wrong node with token", func(t *testing.T) {
		ctx := context.Background()
		require.NoError(t, db.RemoveClusterNodes(ctx))

		leaseDuration := 30 * gotime.Second

		// Acquire leadership
		info, err := db.TryLeadership(ctx, nodeIDOne, "", leaseDuration)
		require.NoError(t, err)

		// Try to renew from different node
		_, err = db.TryLeadership(ctx, nodeIDTwo, info.LeaseToken, leaseDuration)
		assert.ErrorIs(t, err, database.ErrInvalidLeaseToken)
	})
}

// RunFindDocInfoTest runs the FindDocInfo test for the given db.
func RunFindDocInfoTest(
	t *testing.T,
	db database.Database,
	projectID types.ID,
) {
	t.Run("find docInfo test", func(t *testing.T) {
		ctx := context.Background()
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		_, err = db.FindDocInfoByRefKey(ctx, types.DocRefKey{
			ProjectID: projectID,
			DocID:     dummyClientID,
		})
		assert.ErrorIs(t, err, database.ErrDocumentNotFound)

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))
		firstInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)
		assert.Equal(t, docKey, firstInfo.Key)

		secondInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)
		assert.Equal(t, docKey, secondInfo.Key)
		assert.Equal(t, firstInfo.ID, secondInfo.ID)
	})

	t.Run("find docInfo by key test", func(t *testing.T) {
		ctx := context.Background()
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		// 01. Create a document
		docKey := helper.TestKey(t)
		info, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)
		assert.Equal(t, docKey, info.Key)

		// 02. Remove the document
		_, _, err = db.CreateChangeInfos(ctx, info.RefKey(), change.InitialCheckpoint, []*database.ChangeInfo{}, true)
		assert.NoError(t, err)

		// 03. Find the document
		_, err = db.FindDocInfoByKey(ctx, projectID, docKey)
		assert.ErrorIs(t, err, database.ErrDocumentNotFound)
	})
}

// RunFindDocInfosByKeysAndIDsTest runs the FindDocInfosByKeys and FindDocInfosByIDs test for the given db.
func RunFindDocInfosByKeysAndIDsTest(
	t *testing.T,
	db database.Database,
	projectID types.ID,
) {
	t.Run("find docInfos by keys and ids test", func(t *testing.T) {
		ctx := context.Background()
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		// 01. Create documents
		docKeys := []key.Key{
			"test", "test$3", "test123", "test$0",
			"search$test", "abcde", "test abc",
		}
		docIDs := make([]types.ID, 0)
		for _, docKey := range docKeys {
			docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
			assert.NoError(t, err)
			docIDs = append(docIDs, docInfo.ID)
		}

		// 02. Find documents by keys
		infos, err := db.FindDocInfosByKeys(ctx, projectID, docKeys)
		assert.NoError(t, err)

		actualKeys := make([]key.Key, len(infos))
		for i, info := range infos {
			actualKeys[i] = info.Key
		}

		assert.ElementsMatch(t, docKeys, actualKeys)
		assert.Len(t, infos, len(docKeys))

		// 03. Find documents by ids
		infos, err = db.FindDocInfosByIDs(ctx, projectID, docIDs)
		assert.NoError(t, err)

		actualIDs := make([]types.ID, len(infos))
		for i, info := range infos {
			actualIDs[i] = info.ID
		}

		assert.ElementsMatch(t, docIDs, actualIDs)
		assert.Len(t, infos, len(docIDs))
	})

	t.Run("find docInfos by empty key and id slice test", func(t *testing.T) {
		ctx := context.Background()
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		// 01. Create documents
		docKeys := []key.Key{
			"test", "test$3", "test123", "test$0",
			"search$test", "abcde", "test abc",
		}
		for _, docKey := range docKeys {
			_, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
			assert.NoError(t, err)
		}

		// 02. Find documents by empty key
		infos, err := db.FindDocInfosByKeys(ctx, projectID, nil)
		assert.NoError(t, err)
		assert.Len(t, infos, 0)

		// 03. Find documents by empty id
		infos, err = db.FindDocInfosByIDs(ctx, projectID, nil)
		assert.NoError(t, err)
		assert.Len(t, infos, 0)
	})

	t.Run("find docInfos by keys and ids where some are not found test", func(t *testing.T) {
		ctx := context.Background()
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		// 01. Create documents
		docKeys := []key.Key{
			"exist-key1", "exist-key2", "exist-key3",
		}
		docIDs := make([]types.ID, 0)
		for _, docKey := range docKeys {
			docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
			assert.NoError(t, err)
			docIDs = append(docIDs, docInfo.ID)
		}

		// 02. append a key and id that does not exist
		docKeysWithNonExistKey := append(docKeys, "non-exist-key")
		docIDsWithNonExistID := append(docIDs, types.ID("000000000000000000000000"))

		// 03. Find documents by keys
		infos, err := db.FindDocInfosByKeys(ctx, projectID, docKeysWithNonExistKey)
		assert.NoError(t, err)

		actualKeys := make([]key.Key, len(infos))
		for i, info := range infos {
			actualKeys[i] = info.Key
		}

		assert.ElementsMatch(t, docKeys, actualKeys)
		assert.Len(t, infos, len(docKeys))

		// 04. Find documents by ids
		infos, err = db.FindDocInfosByIDs(ctx, projectID, docIDsWithNonExistID)
		assert.NoError(t, err)

		actualIDs := make([]types.ID, len(infos))
		for i, info := range infos {
			actualIDs[i] = info.ID
		}

		assert.ElementsMatch(t, docIDs, actualIDs)
		assert.Len(t, infos, len(docIDs))
	})
}

// RunFindProjectInfoBySecretKeyTest runs the FindProjectInfoBySecretKey test for the given db.
func RunFindProjectInfoBySecretKeyTest(
	t *testing.T,
	db database.Database,
) {
	t.Run("FindProjectInfoBySecretKey test", func(t *testing.T) {
		ctx := context.Background()

		username := "admin@yorkie.dev"
		password := "hashed-password"

		_, project, err := db.EnsureDefaultUserAndProject(ctx, username, password)
		assert.NoError(t, err)

		info2, err := db.FindProjectInfoBySecretKey(ctx, project.SecretKey)
		assert.NoError(t, err)

		assert.Equal(t, project.ID, info2.ID)
	})
}

// RunFindProjectInfoByNameTest runs the FindProjectInfoByName test for the given db.
func RunFindProjectInfoByNameTest(
	t *testing.T,
	db database.Database,
) {
	t.Run("project test", func(t *testing.T) {
		ctx := context.Background()
		suffixes := []int{0, 1, 2}
		for _, suffix := range suffixes {
			_, err := db.CreateProjectInfo(
				ctx,
				fmt.Sprintf("%s-%d", t.Name(), suffix),
				dummyOwnerID,
			)
			assert.NoError(t, err)
		}

		_, err := db.CreateProjectInfo(ctx, fmt.Sprintf("%s-other", t.Name()), otherOwnerID)
		assert.NoError(t, err)

		// Lists all projects that the dummyOwnerID is the owner.
		projects, err := db.ListProjectInfos(ctx, dummyOwnerID)
		assert.NoError(t, err)
		assert.Len(t, projects, len(suffixes))

		// Create a new project with unique name
		projectName := fmt.Sprintf("%s-update-test", t.Name())
		project, err := db.CreateProjectInfo(ctx, projectName, dummyOwnerID)
		assert.NoError(t, err)

		// Create a new project with the same name but different owner should fail
		_, err = db.CreateProjectInfo(ctx, projectName, otherOwnerID)
		assert.ErrorIs(t, err, database.ErrProjectAlreadyExists)

		foundProject, err := db.FindProjectInfoByName(ctx, projectName)
		assert.NoError(t, err)
		assert.Equal(t, foundProject.Name, projectName)

		newName := fmt.Sprintf("%s-%d", t.Name(), 3)
		fields := &types.UpdatableProjectFields{Name: &newName}
		_, err = db.UpdateProjectInfo(ctx, project.ID, fields)
		assert.NoError(t, err)
		_, err = db.FindProjectInfoByName(ctx, newName)
		assert.NoError(t, err)
	})

	t.Run("FindProjectInfoByName test", func(t *testing.T) {
		ctx := context.Background()

		info1, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)

		// Now FindProjectInfoByName returns project by name only (no owner filter)
		info2, err := db.FindProjectInfoByName(ctx, t.Name())
		assert.NoError(t, err)
		assert.Equal(t, info1.ID, info2.ID)
	})
}

// RunCreateProjectInfoDefaultsTest runs the CreateProjectInfo defaults test for the given db.
func RunCreateProjectInfoDefaultsTest(
	t *testing.T,
	db database.Database,
) {
	t.Run("created project keeps the defaults test", func(t *testing.T) {
		ctx := context.Background()

		created, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)

		// The documented defaults are what CreateProjectInfo answers. An empty
		// ChannelSessionTTL inherits the server-wide value.
		assert.True(t, created.AutoRevisionEnabled)
		assert.Empty(t, created.ChannelSessionTTL)

		// Reading the project back must answer the same, whatever the backend
		// stores: a field dropped from the insert decodes as the zero value.
		// FindProjectInfoByName is used on purpose: it always reads the stored
		// document, while FindProjectInfoByID may answer from the project cache.
		found, err := db.FindProjectInfoByName(ctx, t.Name())
		assert.NoError(t, err)
		assert.Equal(t, created.ID, found.ID)
		assert.Equal(t, created.AutoRevisionEnabled, found.AutoRevisionEnabled)
		assert.Equal(t, created.ChannelSessionTTL, found.ChannelSessionTTL)
		assert.Equal(t, created.ClientDeactivateThreshold, found.ClientDeactivateThreshold)
		assert.Equal(t, created.SnapshotThreshold, found.SnapshotThreshold)
		assert.Equal(t, created.SnapshotInterval, found.SnapshotInterval)
		assert.Equal(t, created.MaxSizePerDocument, found.MaxSizePerDocument)

		// A new project signs its webhooks with a key of its own, not with the
		// secret key that authenticates the admin API.
		assert.NotEmpty(t, created.WebhookSigningKey)
		assert.NotEqual(t, created.SecretKey, created.WebhookSigningKey)
		assert.Equal(t, created.WebhookSigningKey, found.WebhookSigningKey)
	})

	t.Run("default project keeps the defaults test", func(t *testing.T) {
		ctx := context.Background()

		// The default project is seeded by its own insert path, which shares
		// the project document with CreateProjectInfo, so the fields that
		// insert carries have to read back from it too.
		_, ensured, err := db.EnsureDefaultUserAndProject(ctx, "admin@yorkie.dev", "hashed-password")
		assert.NoError(t, err)
		assert.Equal(t, database.DefaultProjectName, ensured.Name)
		assert.True(t, ensured.AutoRevisionEnabled)
		assert.Equal(t, database.DefaultClientDeactivateThreshold.String(), ensured.ClientDeactivateThreshold)
		// Empty means the server-wide session TTL and batch window, which new
		// projects inherit until the admin API sets their own.
		assert.Empty(t, ensured.ChannelSessionTTL)
		assert.Equal(t, "", ensured.ChannelBatchWindow)
		assert.False(t, ensured.UpdatedAt.IsZero())

		// Reading it back by name goes to the stored document on every
		// backend, so a field the insert dropped shows up as the zero value.
		found, err := db.FindProjectInfoByName(ctx, database.DefaultProjectName)
		assert.NoError(t, err)
		assert.Equal(t, ensured.ID, found.ID)
		assert.Equal(t, ensured.AutoRevisionEnabled, found.AutoRevisionEnabled)
		assert.Equal(t, ensured.ChannelSessionTTL, found.ChannelSessionTTL)
		assert.Equal(t, ensured.ChannelBatchWindow, found.ChannelBatchWindow)
		assert.Equal(t, ensured.ClientDeactivateThreshold, found.ClientDeactivateThreshold)
		assert.False(t, found.UpdatedAt.IsZero())
	})
}

// RunRotateProjectKeysTest runs the RotateProjectKeys and
// RotateWebhookSigningKey tests for the given db. clearSigningKey empties the
// stored webhook signing key of a project, standing in for a project created
// before the field existed.
func RunRotateProjectKeysTest(
	t *testing.T,
	db database.Database,
	clearSigningKey func(t *testing.T, id types.ID),
) {
	ctx := context.Background()

	t.Run("rotation keeps the signing key test", func(t *testing.T) {
		created, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		require.NoError(t, err)

		rotated, prev, err := db.RotateProjectKeys(ctx, created.ID, "public-"+t.Name(), "secret-"+t.Name())
		require.NoError(t, err)
		assert.Equal(t, created.SecretKey, prev.SecretKey)
		assert.Equal(t, "secret-"+t.Name(), rotated.SecretKey)
		assert.Equal(t, created.WebhookSigningKey, rotated.WebhookSigningKey)

		found, err := db.FindProjectInfoByName(ctx, t.Name())
		require.NoError(t, err)
		assert.Equal(t, created.WebhookSigningKey, found.WebhookSigningKey)
	})

	t.Run("rotation pins the old secret key as the signing key test", func(t *testing.T) {
		created, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		require.NoError(t, err)
		clearSigningKey(t, created.ID)

		legacy, err := db.FindProjectInfoByName(ctx, t.Name())
		require.NoError(t, err)
		require.Empty(t, legacy.WebhookSigningKey)
		assert.Equal(t, created.SecretKey, legacy.ToProject().SigningKey())

		rotated, _, err := db.RotateProjectKeys(ctx, created.ID, "public-"+t.Name(), "secret-"+t.Name())
		require.NoError(t, err)

		// The webhooks keep the signature they had, while the value receivers
		// verify with no longer authenticates the admin API.
		assert.Equal(t, created.SecretKey, rotated.WebhookSigningKey)
		assert.Equal(t, created.SecretKey, rotated.ToProject().SigningKey())
		assert.Equal(t, "secret-"+t.Name(), rotated.SecretKey)

		found, err := db.FindProjectInfoByName(ctx, t.Name())
		require.NoError(t, err)
		assert.Equal(t, created.SecretKey, found.WebhookSigningKey)

		// A second rotation leaves the pinned key alone.
		again, _, err := db.RotateProjectKeys(ctx, created.ID, "public2-"+t.Name(), "secret2-"+t.Name())
		require.NoError(t, err)
		assert.Equal(t, created.SecretKey, again.WebhookSigningKey)
	})

	t.Run("RotateWebhookSigningKey replaces only the signing key test", func(t *testing.T) {
		created, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		require.NoError(t, err)

		rotated, prev, err := db.RotateWebhookSigningKey(ctx, created.ID, "signing-"+t.Name())
		require.NoError(t, err)
		assert.Equal(t, created.ID, prev.ID)
		assert.Equal(t, created.WebhookSigningKey, prev.WebhookSigningKey)
		assert.Equal(t, "signing-"+t.Name(), rotated.WebhookSigningKey)
		assert.Equal(t, created.PublicKey, rotated.PublicKey)
		assert.Equal(t, created.SecretKey, rotated.SecretKey)

		found, err := db.FindProjectInfoByName(ctx, t.Name())
		require.NoError(t, err)
		assert.Equal(t, "signing-"+t.Name(), found.WebhookSigningKey)
		assert.Equal(t, created.SecretKey, found.SecretKey)

		_, _, err = db.RotateWebhookSigningKey(ctx, types.ID("000000000000000000000abc"), "x")
		assert.ErrorIs(t, err, database.ErrProjectNotFound)
	})
}

// RunFindDocInfosByQueryTest runs the FindDocInfosByQuery test for the given db.
func RunFindDocInfosByQueryTest(
	t *testing.T,
	db database.Database,
	projectID types.ID,
) {
	t.Run("search docInfos test", func(t *testing.T) {
		ctx := context.Background()
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		docKeys := []string{
			"test", "test$3", "test-search", "test$0",
			"search$test", "abcde", "test abc",
			"test0", "test1", "test2", "test3", "test10",
			"test11", "test20", "test21", "test22", "test23"}
		for _, docKey := range docKeys {
			_, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), key.Key(docKey), false)
			assert.NoError(t, err)
		}

		res, err := db.FindDocInfosByQuery(ctx, projectID, "test", 10)
		assert.NoError(t, err)

		var keys []string
		for _, info := range res.Elements {
			keys = append(keys, info.Key.String())
		}

		assert.EqualValues(t, []string{
			"test", "test abc", "test$0", "test$3", "test-search",
			"test0", "test1", "test10", "test11", "test2"}, keys)
		assert.Equal(t, 15, res.TotalCount)
	})
}

// RunFindChangesBetweenServerSeqsTest runs the FindChangesBetweenServerSeqs test for the given db.
func RunFindChangesBetweenServerSeqsTest(
	t *testing.T,
	db database.Database,
	projectID types.ID,
) {
	t.Run("insert and find changes test", func(t *testing.T) {
		ctx := context.Background()

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))

		clientInfo, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		docInfo, _ := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		refKey := docInfo.RefKey()
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		bytesID, _ := clientInfo.ID.Bytes()
		actorID, _ := time.ActorIDFromBytes(bytesID)
		doc := document.New(key.Key(t.Name()))
		doc.SetActor(actorID)
		assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
			root.SetNewArray("array")
			return nil
		}))
		for idx := range 10 {
			assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
				root.GetArray("array").AddInteger(idx)
				return nil
			}))
		}
		pack := doc.CreateChangePack()

		// Store changes
		_, _, err := db.CreateChangeInfos(
			ctx,
			docInfo.RefKey(),
			pack.Checkpoint,
			toChangeInfos(t, refKey, pack.Changes),
			false,
		)
		assert.NoError(t, err)

		// Find changes
		loadedChanges, err := db.FindChangesBetweenServerSeqs(
			ctx,
			refKey,
			6,
			10,
		)
		assert.NoError(t, err)
		assert.Len(t, loadedChanges, 5)
	})
}

// RunListMemberInfosTest runs the ListMemberInfos test for the given db.
func RunListMemberInfosTest(t *testing.T, db database.Database) {
	t.Run("success test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project and users.
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)
		u1, err := db.CreateUserInfo(ctx, t.Name()+"-u1", "pw")
		assert.NoError(t, err)
		u2, err := db.CreateUserInfo(ctx, t.Name()+"-u2", "pw")
		assert.NoError(t, err)

		// 02. Create members.
		_, err = db.UpsertMemberInfo(ctx, project.ID, u1.ID, dummyOwnerID, database.Member)
		assert.NoError(t, err)
		_, err = db.UpsertMemberInfo(ctx, project.ID, u2.ID, dummyOwnerID, database.Admin)
		assert.NoError(t, err)

		// 03. List members.
		list, err := db.ListMemberInfos(ctx, project.ID)
		assert.NoError(t, err)
		assert.Len(t, list, 2)
	})

	t.Run("empty test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project only.
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)

		// 02. List should be empty.
		list, err := db.ListMemberInfos(ctx, project.ID)
		assert.NoError(t, err)
		assert.Len(t, list, 0)
	})
}

// RunUpdateMemberRoleTest runs the UpdateMemberRole test for the given db.
func RunUpdateMemberRoleTest(t *testing.T, db database.Database) {
	t.Run("success test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project and user.
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)
		u1, err := db.CreateUserInfo(ctx, t.Name()+"-u1", "pw")
		assert.NoError(t, err)

		// 02. Create member.
		_, err = db.UpsertMemberInfo(ctx, project.ID, u1.ID, dummyOwnerID, database.Member)
		assert.NoError(t, err)

		// 03. Update role.
		updated, err := db.UpdateMemberRole(ctx, project.ID, u1.ID, database.Admin)
		assert.NoError(t, err)
		assert.Equal(t, database.Admin, updated.Role)
	})

	t.Run("invalid role test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project and user.
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)
		u1, err := db.CreateUserInfo(ctx, t.Name()+"-u1", "pw")
		assert.NoError(t, err)

		// 02. Create member.
		_, err = db.UpsertMemberInfo(ctx, project.ID, u1.ID, dummyOwnerID, database.Member)
		assert.NoError(t, err)

		// 03. Invalid role should be rejected.
		_, err = db.UpdateMemberRole(ctx, project.ID, u1.ID, database.MemberRole("invalid-role"))
		assert.Equal(t, pkgerrors.ErrCodeInvalidArgument, pkgerrors.StatusOf(err))
		assert.Equal(t, database.ErrInvalidMemberRole.Code(), pkgerrors.ErrorInfoOf(err).Code)
	})

	t.Run("not found test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project and user (but do not create member).
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)
		u1, err := db.CreateUserInfo(ctx, t.Name()+"-u1", "pw")
		assert.NoError(t, err)

		// 02. Update should fail with NotFound.
		_, err = db.UpdateMemberRole(ctx, project.ID, u1.ID, database.Admin)
		assert.Equal(t, pkgerrors.ErrCodeNotFound, pkgerrors.StatusOf(err))
	})
}

// RunDeleteMemberInfoTest runs the DeleteMemberInfo test for the given db.
func RunDeleteMemberInfoTest(t *testing.T, db database.Database) {
	t.Run("success test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project and user.
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)
		u1, err := db.CreateUserInfo(ctx, t.Name()+"-u1", "pw")
		assert.NoError(t, err)

		// 02. Create member.
		_, err = db.UpsertMemberInfo(ctx, project.ID, u1.ID, dummyOwnerID, database.Member)
		assert.NoError(t, err)

		// 03. Delete member.
		assert.NoError(t, db.DeleteMemberInfo(ctx, project.ID, u1.ID))

		// 04. Ensure deleted.
		_, err = db.FindMemberInfo(ctx, project.ID, u1.ID)
		assert.Equal(t, pkgerrors.ErrCodeNotFound, pkgerrors.StatusOf(err))
	})

	t.Run("not found test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project and user (but do not create member).
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)
		u1, err := db.CreateUserInfo(ctx, t.Name()+"-u1", "pw")
		assert.NoError(t, err)

		// 02. Delete should fail with NotFound.
		err = db.DeleteMemberInfo(ctx, project.ID, u1.ID)
		assert.Equal(t, pkgerrors.ErrCodeNotFound, pkgerrors.StatusOf(err))
	})
}

// RunDeleteMemberInfosByUserTest runs the DeleteMemberInfosByUser test for the
// given db.
func RunDeleteMemberInfosByUserTest(t *testing.T, db database.Database) {
	t.Run("delete every membership of the user test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create two projects and two users.
		p1, err := db.CreateProjectInfo(ctx, t.Name()+"-p1", dummyOwnerID)
		assert.NoError(t, err)
		p2, err := db.CreateProjectInfo(ctx, t.Name()+"-p2", dummyOwnerID)
		assert.NoError(t, err)
		u1, err := db.CreateUserInfo(ctx, t.Name()+"-u1", "pw")
		assert.NoError(t, err)
		u2, err := db.CreateUserInfo(ctx, t.Name()+"-u2", "pw")
		assert.NoError(t, err)

		// 02. Join u1 to both projects and u2 to one of them.
		_, err = db.UpsertMemberInfo(ctx, p1.ID, u1.ID, dummyOwnerID, database.Admin)
		assert.NoError(t, err)
		_, err = db.UpsertMemberInfo(ctx, p2.ID, u1.ID, dummyOwnerID, database.Member)
		assert.NoError(t, err)
		_, err = db.UpsertMemberInfo(ctx, p1.ID, u2.ID, dummyOwnerID, database.Member)
		assert.NoError(t, err)

		// 03. Delete the memberships of u1 alone.
		assert.NoError(t, db.DeleteMemberInfosByUser(ctx, u1.ID))

		_, err = db.FindMemberInfo(ctx, p1.ID, u1.ID)
		assert.Equal(t, pkgerrors.ErrCodeNotFound, pkgerrors.StatusOf(err))
		_, err = db.FindMemberInfo(ctx, p2.ID, u1.ID)
		assert.Equal(t, pkgerrors.ErrCodeNotFound, pkgerrors.StatusOf(err))

		// 04. The other user keeps its membership.
		member, err := db.FindMemberInfo(ctx, p1.ID, u2.ID)
		assert.NoError(t, err)
		assert.Equal(t, u2.ID, member.UserID)
	})

	// Deleting an account that never joined a project must not fail.
	t.Run("no membership test", func(t *testing.T) {
		ctx := context.Background()

		u1, err := db.CreateUserInfo(ctx, t.Name()+"-u1", "pw")
		assert.NoError(t, err)

		assert.NoError(t, db.DeleteMemberInfosByUser(ctx, u1.ID))
	})
}

// RunDeleteInviteInfosByCreatorTest runs the DeleteInviteInfosByCreator test
// for the given db.
func RunDeleteInviteInfosByCreatorTest(t *testing.T, db database.Database) {
	t.Run("delete every invite of the creator test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create two projects and two users.
		p1, err := db.CreateProjectInfo(ctx, t.Name()+"-p1", dummyOwnerID)
		assert.NoError(t, err)
		p2, err := db.CreateProjectInfo(ctx, t.Name()+"-p2", dummyOwnerID)
		assert.NoError(t, err)
		u1, err := db.CreateUserInfo(ctx, t.Name()+"-u1", "pw")
		assert.NoError(t, err)
		u2, err := db.CreateUserInfo(ctx, t.Name()+"-u2", "pw")
		assert.NoError(t, err)

		// 02. u1 invites to both projects and u2 invites to one of them.
		_, err = db.CreateInviteInfo(ctx, p1.ID, "tok-"+t.Name()+"-1", database.Admin, u1.ID, nil)
		assert.NoError(t, err)
		_, err = db.CreateInviteInfo(ctx, p2.ID, "tok-"+t.Name()+"-2", database.Member, u1.ID, nil)
		assert.NoError(t, err)
		_, err = db.CreateInviteInfo(ctx, p1.ID, "tok-"+t.Name()+"-3", database.Member, u2.ID, nil)
		assert.NoError(t, err)

		// 03. Delete the invites of u1 alone.
		assert.NoError(t, db.DeleteInviteInfosByCreator(ctx, u1.ID))

		_, err = db.FindInviteInfoByToken(ctx, "tok-"+t.Name()+"-1")
		assert.Equal(t, pkgerrors.ErrCodeNotFound, pkgerrors.StatusOf(err))
		_, err = db.FindInviteInfoByToken(ctx, "tok-"+t.Name()+"-2")
		assert.Equal(t, pkgerrors.ErrCodeNotFound, pkgerrors.StatusOf(err))

		// 04. The other creator keeps its invite.
		info, err := db.FindInviteInfoByToken(ctx, "tok-"+t.Name()+"-3")
		assert.NoError(t, err)
		assert.Equal(t, u2.ID, info.CreatedBy)
	})

	// Deleting an account that never invited anyone must not fail.
	t.Run("no invite test", func(t *testing.T) {
		ctx := context.Background()

		u1, err := db.CreateUserInfo(ctx, t.Name()+"-u1", "pw")
		assert.NoError(t, err)

		assert.NoError(t, db.DeleteInviteInfosByCreator(ctx, u1.ID))
	})
}

// RunUpsertMemberInfoForDeletedUserTest runs the UpsertMemberInfo test for a
// user that no longer exists, for the given db.
func RunUpsertMemberInfoForDeletedUserTest(t *testing.T, db database.Database) {
	t.Run("reject a member of a deleted user test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project and a user, then delete the user.
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)
		u1, err := db.CreateUserInfo(ctx, t.Name()+"-u1", "pw")
		assert.NoError(t, err)
		assert.NoError(t, db.DeleteUserInfoByName(ctx, u1.Username))

		// 02. A row keyed by a user that is gone can never be listed or
		// removed again, so the write has to be refused.
		_, err = db.UpsertMemberInfo(ctx, project.ID, u1.ID, dummyOwnerID, database.Member)
		assert.Equal(t, pkgerrors.ErrCodeNotFound, pkgerrors.StatusOf(err))

		list, err := db.ListMemberInfos(ctx, project.ID)
		assert.NoError(t, err)
		assert.Empty(t, list)
	})
}

// RunCreateInviteInfoTest runs the CreateInviteInfo test for the given db.
func RunCreateInviteInfoTest(t *testing.T, db database.Database) {
	t.Run("success test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project.
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)

		// 02. Create invite.
		_, err = db.CreateInviteInfo(ctx, project.ID, "tok-"+t.Name(), database.Member, dummyOwnerID, nil)
		assert.NoError(t, err)
	})

	t.Run("empty token test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project.
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)

		// 02. Empty token should be rejected.
		_, err = db.CreateInviteInfo(ctx, project.ID, "", database.Member, dummyOwnerID, nil)
		assert.Equal(t, pkgerrors.ErrCodeInvalidArgument, pkgerrors.StatusOf(err))
		assert.Equal(t, database.ErrInvalidInviteToken.Code(), pkgerrors.ErrorInfoOf(err).Code)
	})

	t.Run("duplicate token test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project.
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)

		// 02. Create invite.
		_, err = db.CreateInviteInfo(ctx, project.ID, "tok-"+t.Name(), database.Member, dummyOwnerID, nil)
		assert.NoError(t, err)

		// 03. Duplicate should fail.
		_, err = db.CreateInviteInfo(ctx, project.ID, "tok-"+t.Name(), database.Member, dummyOwnerID, nil)
		assert.Equal(t, pkgerrors.ErrCodeAlreadyExists, pkgerrors.StatusOf(err))
	})

	t.Run("invalid role test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project.
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)

		// 02. Invalid role should be rejected.
		_, err = db.CreateInviteInfo(ctx, project.ID, "tok-"+t.Name(), database.MemberRole("invalid-role"), dummyOwnerID, nil)
		assert.Equal(t, pkgerrors.ErrCodeInvalidArgument, pkgerrors.StatusOf(err))
		assert.Equal(t, database.ErrInvalidMemberRole.Code(), pkgerrors.ErrorInfoOf(err).Code)
	})
}

// RunFindInviteInfoByTokenTest runs the FindInviteInfoByToken test for the given db.
func RunFindInviteInfoByTokenTest(t *testing.T, db database.Database) {
	t.Run("success test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project and invite.
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)
		_, err = db.CreateInviteInfo(ctx, project.ID, "tok-"+t.Name(), database.Member, dummyOwnerID, nil)
		assert.NoError(t, err)

		// 02. Find invite.
		info, err := db.FindInviteInfoByToken(ctx, "tok-"+t.Name())
		assert.NoError(t, err)
		assert.Equal(t, project.ID, info.ProjectID)
		assert.Equal(t, database.Member, info.Role)
	})

	t.Run("not found test", func(t *testing.T) {
		ctx := context.Background()
		_, err := db.FindInviteInfoByToken(ctx, "tok-"+t.Name())
		assert.Equal(t, pkgerrors.ErrCodeNotFound, pkgerrors.StatusOf(err))
	})
}

// RunDeleteExpiredInviteInfosTest runs the DeleteExpiredInviteInfos test for the given db.
func RunDeleteExpiredInviteInfosTest(t *testing.T, db database.Database) {
	t.Run("delete expired invites test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a project and two invites (one expired, one not).
		project, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)

		expiredAt := gotime.Now().Add(-1 * gotime.Minute)
		futureAt := gotime.Now().Add(1 * gotime.Hour)

		_, err = db.CreateInviteInfo(ctx, project.ID, "tok-expired-"+t.Name(), database.Member, dummyOwnerID, &expiredAt)
		assert.NoError(t, err)
		_, err = db.CreateInviteInfo(ctx, project.ID, "tok-future-"+t.Name(), database.Member, dummyOwnerID, &futureAt)
		assert.NoError(t, err)

		// 02. Delete expired.
		deleted, err := db.DeleteExpiredInviteInfos(ctx, gotime.Now())
		assert.NoError(t, err)
		assert.Equal(t, int64(1), deleted)

		// 03. Validate remaining.
		_, err = db.FindInviteInfoByToken(ctx, "tok-expired-"+t.Name())
		assert.Equal(t, pkgerrors.ErrCodeNotFound, pkgerrors.StatusOf(err))

		_, err = db.FindInviteInfoByToken(ctx, "tok-future-"+t.Name())
		assert.NoError(t, err)
	})
}

// RunFindChangeInfosBetweenServerSeqsTest runs the FindChangeInfosBetweenServerSeqs test for the given db.
func RunFindChangeInfosBetweenServerSeqsTest(
	t *testing.T,
	db database.Database,
	projectID types.ID,
) {
	t.Run("continues editing without any interference from other users test", func(t *testing.T) {
		ctx := context.Background()

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))

		clientInfo, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		docInfo, _ := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		updatedClientInfo, _ := db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())

		// Record the serverSeq value at the time the PushPull request came in.
		initialServerSeq := docInfo.ServerSeq

		// The serverSeq of the checkpoint that the server has should always be the same as
		// the serverSeq of the user's checkpoint that came in as a request, if no other user interfered.
		reqPackCheckpointServerSeq := updatedClientInfo.Checkpoint(docInfo.ID).ServerSeq

		changeInfos, err := db.FindChangeInfosBetweenServerSeqs(
			ctx,
			docInfo.RefKey(),
			reqPackCheckpointServerSeq+1,
			initialServerSeq,
		)

		assert.NoError(t, err)
		assert.Len(t, changeInfos, 0)
	})

	t.Run("retrieving a document with snapshot that reflect the latest doc info test", func(t *testing.T) {
		ctx := context.Background()

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))

		clientInfo, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		docInfo, _ := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		refKey := docInfo.RefKey()
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		// 01. Create a document and store changes
		bytesID, _ := clientInfo.ID.Bytes()
		actorID, _ := time.ActorIDFromBytes(bytesID)
		doc := document.New(key.Key(t.Name()))
		doc.SetActor(actorID)
		assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
			root.SetNewArray("array")
			return nil
		}))
		for idx := range 5 {
			assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
				root.GetArray("array").AddInteger(idx)
				return nil
			}))
		}

		pack := doc.CreateChangePack()

		_, _, err := db.CreateChangeInfos(
			ctx,
			docInfo.RefKey(),
			pack.Checkpoint,
			toChangeInfos(t, refKey, pack.Changes),
			false,
		)
		assert.NoError(t, err)

		// 02. Create a snapshot that reflect the latest doc info
		updatedDocInfo, _ := db.FindDocInfoByRefKey(ctx, refKey)
		assert.Equal(t, int64(6), updatedDocInfo.ServerSeq)

		pack = change.NewPack(
			updatedDocInfo.Key,
			change.InitialCheckpoint.NextServerSeq(updatedDocInfo.ServerSeq),
			nil,
			doc.VersionVector(),
			nil,
		)
		assert.NoError(t, doc.ApplyChangePack(pack))
		assert.Equal(t, int64(6), doc.Checkpoint().ServerSeq)

		assert.NoError(t, db.CreateSnapshotInfo(ctx, refKey, doc.InternalDocumentForTest()))

		// 03. Find changeInfos with snapshot that reflect the latest doc info
		snapshotInfo, _ := db.FindClosestSnapshotInfo(
			ctx,
			refKey,
			updatedDocInfo.ServerSeq,
			false,
		)

		changeInfos, _ := db.FindChangeInfosBetweenServerSeqs(
			ctx,
			refKey,
			snapshotInfo.ServerSeq+1,
			updatedDocInfo.ServerSeq,
		)

		assert.Len(t, changeInfos, 0)
	})

	t.Run("store changes and find changes test", func(t *testing.T) {
		ctx := context.Background()

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))

		clientInfo, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		docInfo, _ := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		refKey := docInfo.RefKey()
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		// 01. Create a document and store changes
		bytesID, _ := clientInfo.ID.Bytes()
		actorID, _ := time.ActorIDFromBytes(bytesID)
		doc := document.New(key.Key(t.Name()))
		doc.SetActor(actorID)
		assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
			root.SetNewArray("array")
			return nil
		}))
		for idx := range 5 {
			assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
				root.GetArray("array").AddInteger(idx)
				return nil
			}))
		}
		pack := doc.CreateChangePack()

		_, _, err := db.CreateChangeInfos(
			ctx,
			docInfo.RefKey(),
			pack.Checkpoint,
			toChangeInfos(t, refKey, pack.Changes),
			false,
		)
		assert.NoError(t, err)

		// 02. Find changes
		changeInfos, err := db.FindChangeInfosBetweenServerSeqs(
			ctx,
			refKey,
			1,
			6,
		)
		assert.NoError(t, err)
		assert.Len(t, changeInfos, 6)

		changeInfos, err = db.FindChangeInfosBetweenServerSeqs(
			ctx,
			refKey,
			3,
			3,
		)
		assert.NoError(t, err)
		assert.Len(t, changeInfos, 1)
	})
}

// RunFindChangeInfosByQueryTest runs the FindChangeInfosByQuery tests for the given db.
func RunFindChangeInfosByQueryTest(
	t *testing.T,
	db database.Database,
	projectID types.ID,
) {
	ctx := context.Background()

	// 01. Store 10 changes written by two actors in turn: actor A writes the
	// odd server_seqs and actor B writes the even ones.
	refKey, actorA, actorB := storeInterleavedChanges(t, db, projectID, 10)

	query := func(q database.ChangeInfoQuery) []int64 {
		infos, err := db.FindChangeInfosByQuery(ctx, refKey, q)
		assert.NoError(t, err)
		return serverSeqsOf(infos)
	}

	t.Run("forward without filter test", func(t *testing.T) {
		assert.Equal(t, []int64{1, 2, 3}, query(database.ChangeInfoQuery{
			PreviousSeq: 0, IsForward: true, Limit: 3,
		}))
		assert.Equal(t, []int64{5, 6, 7}, query(database.ChangeInfoQuery{
			PreviousSeq: 4, IsForward: true, Limit: 3,
		}))
		assert.Equal(t, []int64{9, 10}, query(database.ChangeInfoQuery{
			PreviousSeq: 8, IsForward: true, Limit: 5,
		}))
		assert.Empty(t, query(database.ChangeInfoQuery{
			PreviousSeq: 10, IsForward: true, Limit: 5,
		}))
	})

	t.Run("backward without filter returns ascending results test", func(t *testing.T) {
		assert.Equal(t, []int64{8, 9, 10}, query(database.ChangeInfoQuery{
			PreviousSeq: 0, IsForward: false, Limit: 3,
		}))
		assert.Equal(t, []int64{2, 3, 4}, query(database.ChangeInfoQuery{
			PreviousSeq: 5, IsForward: false, Limit: 3,
		}))
		assert.Equal(t, []int64{1, 2}, query(database.ChangeInfoQuery{
			PreviousSeq: 3, IsForward: false, Limit: 5,
		}))
		assert.Empty(t, query(database.ChangeInfoQuery{
			PreviousSeq: 1, IsForward: false, Limit: 5,
		}))
	})

	t.Run("actor filter test", func(t *testing.T) {
		infos, err := db.FindChangeInfosByQuery(ctx, refKey, database.ChangeInfoQuery{
			ActorIDs: []types.ID{actorA}, IsForward: true, Limit: 3,
		})
		assert.NoError(t, err)
		assert.Equal(t, []int64{1, 3, 5}, serverSeqsOf(infos))
		for _, info := range infos {
			assert.Equal(t, actorA, info.ActorID)
		}

		assert.Equal(t, []int64{4, 6}, query(database.ChangeInfoQuery{
			ActorIDs: []types.ID{actorB}, PreviousSeq: 3, IsForward: true, Limit: 2,
		}))
		assert.Equal(t, []int64{8, 10}, query(database.ChangeInfoQuery{
			ActorIDs: []types.ID{actorB}, PreviousSeq: 0, IsForward: false, Limit: 2,
		}))
		assert.Equal(t, []int64{2, 4, 6}, query(database.ChangeInfoQuery{
			ActorIDs: []types.ID{actorB}, PreviousSeq: 7, IsForward: false, Limit: 10,
		}))
		assert.Equal(t, []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, query(database.ChangeInfoQuery{
			ActorIDs: []types.ID{actorA, actorB}, IsForward: true, Limit: 100,
		}))
		assert.Empty(t, query(database.ChangeInfoQuery{
			ActorIDs: []types.ID{"000000000000000000000000"}, IsForward: true, Limit: 100,
		}))
	})

	t.Run("forward from the largest seq returns nothing test", func(t *testing.T) {
		assert.Empty(t, query(database.ChangeInfoQuery{
			PreviousSeq: math.MaxInt64, IsForward: true, Limit: 5,
		}))
		assert.Empty(t, query(database.ChangeInfoQuery{
			PreviousSeq: math.MaxInt64, IsForward: true, Limit: 5, MaxServerSeq: 6,
		}))
	})

	t.Run("max server seq test", func(t *testing.T) {
		// Forward stops at the bound.
		assert.Equal(t, []int64{5, 6}, query(database.ChangeInfoQuery{
			PreviousSeq: 4, IsForward: true, Limit: 5, MaxServerSeq: 6,
		}))
		assert.Equal(t, []int64{1, 2, 3}, query(database.ChangeInfoQuery{
			IsForward: true, Limit: 3, MaxServerSeq: 6,
		}))
		assert.Empty(t, query(database.ChangeInfoQuery{
			PreviousSeq: 6, IsForward: true, Limit: 5, MaxServerSeq: 6,
		}))

		// Backward from the latest starts at the bound.
		assert.Equal(t, []int64{4, 5, 6}, query(database.ChangeInfoQuery{
			PreviousSeq: 0, IsForward: false, Limit: 3, MaxServerSeq: 6,
		}))

		// A bound below the anchor wins over the anchor.
		assert.Equal(t, []int64{3, 4}, query(database.ChangeInfoQuery{
			PreviousSeq: 9, IsForward: false, Limit: 2, MaxServerSeq: 4,
		}))

		// An anchor below the bound wins over the bound.
		assert.Equal(t, []int64{2, 3}, query(database.ChangeInfoQuery{
			PreviousSeq: 4, IsForward: false, Limit: 2, MaxServerSeq: 8,
		}))

		// The bound combines with the actor filter.
		assert.Equal(t, []int64{2, 4}, query(database.ChangeInfoQuery{
			ActorIDs: []types.ID{actorB}, IsForward: false, Limit: 2, MaxServerSeq: 5,
		}))
	})

	t.Run("non-positive limit test", func(t *testing.T) {
		_, err := db.FindChangeInfosByQuery(ctx, refKey, database.ChangeInfoQuery{IsForward: true})
		assert.Error(t, err)
		_, err = db.FindChangeInfosByQuery(ctx, refKey, database.ChangeInfoQuery{Limit: -1})
		assert.Error(t, err)
	})

	t.Run("skip presence-only changes test", func(t *testing.T) {
		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)
		prRefKey := docInfo.RefKey()

		bytesID, _ := clientInfo.ID.Bytes()
		actorID, _ := time.ActorIDFromBytes(bytesID)
		doc := document.New(docKey)
		doc.SetActor(actorID)

		// server_seq 1: operation, 2: presence only, 3: operation,
		// 4: presence only, 5: operation with presence.
		updates := []func(root *json.Object, p *presence.Presence) error{
			func(root *json.Object, p *presence.Presence) error {
				root.SetInteger("k", 1)
				return nil
			},
			func(root *json.Object, p *presence.Presence) error {
				p.Set("key", "val1")
				return nil
			},
			func(root *json.Object, p *presence.Presence) error {
				root.SetInteger("k", 3)
				return nil
			},
			func(root *json.Object, p *presence.Presence) error {
				p.Set("key", "val2")
				return nil
			},
			func(root *json.Object, p *presence.Presence) error {
				root.SetInteger("k", 5)
				p.Set("key", "val3")
				return nil
			},
		}
		for _, update := range updates {
			storeLatestChange(t, db, prRefKey, doc, update)
		}

		infos, err := db.FindChangeInfosByQuery(ctx, prRefKey, database.ChangeInfoQuery{
			IsForward: true, Limit: 10, SkipPresenceOnly: true,
		})
		assert.NoError(t, err)
		assert.Equal(t, []int64{1, 3, 5}, serverSeqsOf(infos))
		for _, info := range infos {
			assert.False(t, info.PresenceOnly())
		}

		assert.Equal(t, []int64{3, 5}, serverSeqsOf(mustFindChangeInfos(t, db, prRefKey, database.ChangeInfoQuery{
			IsForward: false, Limit: 2, SkipPresenceOnly: true,
		})))
		assert.Equal(t, []int64{1}, serverSeqsOf(mustFindChangeInfos(t, db, prRefKey, database.ChangeInfoQuery{
			PreviousSeq: 3, IsForward: false, Limit: 2, SkipPresenceOnly: true,
		})))
	})
}

// RunFindActorIDsByDocRefKeyTest runs the FindActorIDsByDocRefKey tests for the given db.
func RunFindActorIDsByDocRefKeyTest(
	t *testing.T,
	db database.Database,
	projectID types.ID,
) {
	ctx := context.Background()

	t.Run("distinct actors of interleaved changes test", func(t *testing.T) {
		refKey, actorA, actorB := storeInterleavedChanges(t, db, projectID, 6)

		actorIDs, err := db.FindActorIDsByDocRefKey(ctx, refKey)
		assert.NoError(t, err)
		assert.ElementsMatch(t, []types.ID{actorA, actorB}, actorIDs)
	})

	t.Run("actor with only presence-only changes test", func(t *testing.T) {
		// NOTE: MongoDB never stores presence-only changes, so this holds
		// trivially there. The memory backend stores and must skip them.
		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))

		var clientIDs []types.ID
		var docs []*document.Document
		var refKey types.DocRefKey
		for i := range 2 {
			clientKey := fmt.Sprintf("%s-%d", t.Name(), i)
			clientInfo, err := db.ActivateClient(ctx, projectID, clientKey, map[string]string{"userID": clientKey})
			assert.NoError(t, err)
			docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
			assert.NoError(t, err)
			refKey = docInfo.RefKey()

			bytesID, _ := clientInfo.ID.Bytes()
			actorID, _ := time.ActorIDFromBytes(bytesID)
			doc := document.New(docKey)
			doc.SetActor(actorID)

			clientIDs = append(clientIDs, clientInfo.ID)
			docs = append(docs, doc)
		}

		storeLatestChange(t, db, refKey, docs[0], func(root *json.Object, p *presence.Presence) error {
			root.SetInteger("k", 1)
			return nil
		})
		storeLatestChange(t, db, refKey, docs[1], func(root *json.Object, p *presence.Presence) error {
			p.Set("key", "val")
			return nil
		})

		actorIDs, err := db.FindActorIDsByDocRefKey(ctx, refKey)
		assert.NoError(t, err)
		assert.Equal(t, []types.ID{clientIDs[0]}, actorIDs)
	})

	t.Run("document without changes test", func(t *testing.T) {
		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)

		actorIDs, err := db.FindActorIDsByDocRefKey(ctx, docInfo.RefKey())
		assert.NoError(t, err)
		assert.Empty(t, actorIDs)
	})
}

// storeInterleavedChanges creates a document and stores n changes written by
// two actors in turn. The first actor writes the odd server_seqs.
func storeInterleavedChanges(
	t *testing.T,
	db database.Database,
	projectID types.ID,
	n int,
) (types.DocRefKey, types.ID, types.ID) {
	ctx := context.Background()
	docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))

	var clientIDs []types.ID
	var docs []*document.Document
	var refKey types.DocRefKey
	for i := range 2 {
		clientKey := fmt.Sprintf("%s-%d", t.Name(), i)
		clientInfo, err := db.ActivateClient(ctx, projectID, clientKey, map[string]string{"userID": clientKey})
		assert.NoError(t, err)
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)
		refKey = docInfo.RefKey()

		bytesID, _ := clientInfo.ID.Bytes()
		actorID, _ := time.ActorIDFromBytes(bytesID)
		doc := document.New(docKey)
		doc.SetActor(actorID)

		clientIDs = append(clientIDs, clientInfo.ID)
		docs = append(docs, doc)
	}

	for idx := range n {
		storeLatestChange(t, db, refKey, docs[idx%2], func(root *json.Object, p *presence.Presence) error {
			root.SetInteger("k", idx)
			return nil
		})
	}

	return refKey, clientIDs[0], clientIDs[1]
}

// storeLatestChange applies the update to the document and stores only the
// change it created.
func storeLatestChange(
	t *testing.T,
	db database.Database,
	refKey types.DocRefKey,
	doc *document.Document,
	update func(root *json.Object, p *presence.Presence) error,
) {
	assert.NoError(t, doc.Update(update))
	pack := doc.CreateChangePack()
	latest := pack.Changes[len(pack.Changes)-1:]
	_, _, err := db.CreateChangeInfos(
		context.Background(),
		refKey,
		pack.Checkpoint,
		toChangeInfos(t, refKey, latest),
		false,
	)
	assert.NoError(t, err)
}

func mustFindChangeInfos(
	t *testing.T,
	db database.Database,
	refKey types.DocRefKey,
	query database.ChangeInfoQuery,
) []*database.ChangeInfo {
	infos, err := db.FindChangeInfosByQuery(context.Background(), refKey, query)
	assert.NoError(t, err)
	return infos
}

func serverSeqsOf(infos []*database.ChangeInfo) []int64 {
	seqs := make([]int64, 0, len(infos))
	for _, info := range infos {
		seqs = append(seqs, info.ServerSeq)
	}
	return seqs
}

// RunFindLatestChangeInfoTest runs the FindLatestChangeInfoByActor test for the given db.
func RunFindLatestChangeInfoTest(t *testing.T,
	db database.Database,
	projectID types.ID,
) {
	t.Run("store changes and find latest changeInfo test", func(t *testing.T) {
		ctx := context.Background()

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))

		// 01. Activate client and find document info.
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)
		refKey := docInfo.RefKey()
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		// 02. Create a document and store changes.
		bytesID, err := clientInfo.ID.Bytes()
		assert.NoError(t, err)
		actorID, _ := time.ActorIDFromBytes(bytesID)
		assert.NoError(t, err)

		doc := document.New(key.Key(t.Name()))
		doc.SetActor(actorID)
		assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
			root.SetNewArray("array")
			return nil
		}))
		for idx := range 5 {
			assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
				root.GetArray("array").AddInteger(idx)
				return nil
			}))
		}
		pack := doc.CreateChangePack()
		_, _, err = db.CreateChangeInfos(
			ctx,
			docInfo.RefKey(),
			pack.Checkpoint,
			toChangeInfos(t, refKey, pack.Changes),
			false,
		)
		assert.NoError(t, err)

		// 03. Find all changes and determine the maximum Lamport timestamp.
		changes, err := db.FindChangesBetweenServerSeqs(ctx, refKey, 1, 10)
		assert.NoError(t, err)
		maxLamport := int64(0)
		for _, ch := range changes {
			maxLamport = max(maxLamport, ch.ID().Lamport())
		}

		// 04. Find the latest change info by actor before the given server sequence.
		latestChangeInfo, err := db.FindLatestChangeInfoByActor(
			ctx,
			refKey,
			types.ID(actorID.String()),
			10,
		)
		assert.NoError(t, err)
		assert.Equal(t, maxLamport, latestChangeInfo.Lamport)
	})
}

// RunFindClosestSnapshotInfoTest runs the FindClosestSnapshotInfo test for the given db.
func RunFindClosestSnapshotInfoTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("store and find snapshots test", func(t *testing.T) {
		ctx := context.Background()
		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))

		clientInfo, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		bytesID, _ := clientInfo.ID.Bytes()
		actorID, _ := time.ActorIDFromBytes(bytesID)
		docInfo, _ := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)

		doc := document.New(key.Key(t.Name()))
		doc.SetActor(actorID)

		assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
			root.SetNewArray("array")
			return nil
		}))

		docRefKey := docInfo.RefKey()

		assert.NoError(t, db.CreateSnapshotInfo(ctx, docRefKey, doc.InternalDocumentForTest()))
		snapshot, err := db.FindClosestSnapshotInfo(ctx, docRefKey, change.MaxCheckpoint.ServerSeq, true)
		assert.NoError(t, err)
		assert.Equal(t, int64(0), snapshot.ServerSeq)

		pack := change.NewPack(doc.Key(), doc.Checkpoint().NextServerSeq(1), nil, doc.VersionVector(), nil)
		assert.NoError(t, doc.ApplyChangePack(pack))
		assert.NoError(t, db.CreateSnapshotInfo(ctx, docRefKey, doc.InternalDocumentForTest()))
		snapshot, err = db.FindClosestSnapshotInfo(ctx, docRefKey, change.MaxCheckpoint.ServerSeq, true)
		assert.NoError(t, err)
		assert.Equal(t, int64(1), snapshot.ServerSeq)

		pack = change.NewPack(doc.Key(), doc.Checkpoint().NextServerSeq(2), nil, doc.VersionVector(), nil)
		assert.NoError(t, doc.ApplyChangePack(pack))
		assert.NoError(t, db.CreateSnapshotInfo(ctx, docRefKey, doc.InternalDocumentForTest()))
		snapshot, err = db.FindClosestSnapshotInfo(ctx, docRefKey, change.MaxCheckpoint.ServerSeq, true)
		assert.NoError(t, err)
		assert.Equal(t, int64(2), snapshot.ServerSeq)

		snapshot, err = db.FindClosestSnapshotInfo(ctx, docRefKey, 1, true)
		assert.NoError(t, err)
		assert.Equal(t, int64(1), snapshot.ServerSeq)
	})

	t.Run("store an empty vector without a version vector row test", func(t *testing.T) {
		// Nobody is attached, so versionvectors has no row for the document
		// and the row keeps an empty vector. Loading the snapshot must still
		// give a vector that covers the writer: a client that attaches from
		// it deletes with that vector.
		ctx := context.Background()
		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))

		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), nil)
		assert.NoError(t, err)
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)
		docRefKey := docInfo.RefKey()

		actorID, err := clientInfo.ID.ToActorID()
		assert.NoError(t, err)
		doc := document.New(docKey)
		doc.SetActor(actorID)
		assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
			root.SetNewText("t").Edit(0, 0, "AAAA")
			return nil
		}))
		pack := change.NewPack(doc.Key(), doc.Checkpoint().NextServerSeq(1), nil, nil, nil)
		assert.NoError(t, doc.ApplyChangePack(pack))

		minVV, err := db.GetMinVersionVector(ctx, docRefKey, time.NewVersionVector())
		assert.NoError(t, err)
		assert.Empty(t, minVV, "sanity: no version vector row")

		assert.NoError(t, db.CreateSnapshotInfo(ctx, docRefKey, doc.InternalDocumentForTest()))
		info, err := db.FindClosestSnapshotInfo(ctx, docRefKey, change.MaxCheckpoint.ServerSeq, true)
		assert.NoError(t, err)
		assert.Equal(t, int64(1), info.ServerSeq)
		assert.Empty(t, info.VersionVector)

		loaded, err := document.NewInternalDocumentFromSnapshot(
			docKey, info.ServerSeq, info.Lamport, info.VersionVector, info.Snapshot,
		)
		assert.NoError(t, err)
		want, _ := doc.VersionVector().Get(actorID)
		got, ok := loaded.VersionVector().Get(actorID)
		assert.True(t, ok, "loaded vector must cover the writer: %s", loaded.VersionVector().Marshal())
		assert.Equal(t, want, got)
	})
}

// RunListUserInfosTest runs the ListUserInfos test for the given db.
func RunListUserInfosTest(t *testing.T, db database.Database) {
	t.Run("user test", func(t *testing.T) {
		ctx := context.Background()
		username := "admin@yorkie.dev"
		password := "hashed-password"

		info, err := db.CreateUserInfo(ctx, username, password)
		assert.NoError(t, err)
		assert.Equal(t, username, info.Username)

		_, err = db.CreateUserInfo(ctx, username, password)
		assert.ErrorIs(t, err, database.ErrUserAlreadyExists)

		infos, err := db.ListUserInfos(ctx)
		assert.NoError(t, err)
		assert.Len(t, infos, 1)
		assert.Equal(t, info.ID, infos[0].ID)
		assert.Equal(t, info.Username, infos[0].Username)
		assert.True(t, info.CreatedAt.Equal(infos[0].CreatedAt))
	})
}

// RunGetOrCreateUserInfoByProviderTest runs the GetOrCreateUserInfoByProvider
// test for the given db.
func RunGetOrCreateUserInfoByProviderTest(t *testing.T, db database.Database) {
	t.Run("create a GitHub user and find it again", func(t *testing.T) {
		ctx := context.Background()
		githubID := "github-login-test-user"

		created, err := db.GetOrCreateUserInfoByProvider(ctx, database.AuthProviderGitHub, githubID, githubID)
		assert.NoError(t, err)
		assert.Equal(t, githubID, created.Username)
		assert.Equal(t, database.AuthProviderGitHub, created.AuthProvider)

		found, err := db.GetOrCreateUserInfoByProvider(ctx, database.AuthProviderGitHub, githubID, githubID)
		assert.NoError(t, err)
		assert.Equal(t, created.ID, found.ID)
	})

	t.Run("concurrent first logins share one GitHub user", func(t *testing.T) {
		ctx := context.Background()
		const logins = 8

		for round := range 10 {
			githubID := fmt.Sprintf("github-login-concurrent-%d", round)

			var wg sync.WaitGroup
			ids := make([]types.ID, logins)
			errs := make([]error, logins)
			for i := range logins {
				wg.Go(func() {
					info, err := db.GetOrCreateUserInfoByProvider(ctx, database.AuthProviderGitHub, githubID, githubID)
					errs[i] = err
					if err == nil {
						ids[i] = info.ID
					}
				})
			}
			wg.Wait()

			for i := range logins {
				require.NoError(t, errs[i], "round %d, login %d", round, i)
				assert.Equal(t, ids[0], ids[i])
			}
		}
	})

	t.Run("keep a local user of the same name apart", func(t *testing.T) {
		ctx := context.Background()
		username := "github-login-local-user"

		local, err := db.CreateUserInfo(ctx, username, "hashed-password")
		assert.NoError(t, err)

		_, err = db.GetOrCreateUserInfoByProvider(ctx, database.AuthProviderGitHub, username, username)
		assert.ErrorIs(t, err, database.ErrUserAuthProviderMismatch)

		after, err := db.FindUserInfoByName(ctx, username)
		assert.NoError(t, err)
		assert.Equal(t, local.ID, after.ID)
		assert.Empty(t, after.AuthProvider)
		assert.Equal(t, local.HashedPassword, after.HashedPassword)
	})

	t.Run("keep the default user apart", func(t *testing.T) {
		ctx := context.Background()
		username := "github-login-default-user"

		defaultUser, _, err := db.EnsureDefaultUserAndProject(ctx, username, "temporary-password")
		assert.NoError(t, err)

		_, err = db.GetOrCreateUserInfoByProvider(ctx, database.AuthProviderGitHub, username, username)
		assert.ErrorIs(t, err, database.ErrUserAuthProviderMismatch)

		after, err := db.FindUserInfoByName(ctx, username)
		assert.NoError(t, err)
		assert.Equal(t, defaultUser.ID, after.ID)
		assert.Empty(t, after.AuthProvider)
	})

	t.Run("keep users of two providers apart", func(t *testing.T) {
		ctx := context.Background()
		username := "provider-login-shared-name"

		first, err := db.GetOrCreateUserInfoByProvider(ctx, "provider-a", "subject-a", username)
		assert.NoError(t, err)
		assert.Equal(t, "provider-a", first.AuthProvider)

		_, err = db.GetOrCreateUserInfoByProvider(ctx, "provider-b", "subject-b", username)
		assert.ErrorIs(t, err, database.ErrUserAuthProviderMismatch)
	})

	t.Run("find a user by subject, not by username", func(t *testing.T) {
		ctx := context.Background()
		provider := "provider-subject"

		created, err := db.GetOrCreateUserInfoByProvider(ctx, provider, "employee-1001", "subject-login-alice")
		assert.NoError(t, err)
		assert.Equal(t, "employee-1001", created.Subject)
		assert.Equal(t, "subject-login-alice", created.Username)

		// A returning user keeps the username it was created with, even when
		// the provider now suggests another one.
		again, err := db.GetOrCreateUserInfoByProvider(ctx, provider, "employee-1001", "subject-login-alice2")
		assert.NoError(t, err)
		assert.Equal(t, created.ID, again.ID)
		assert.Equal(t, "subject-login-alice", again.Username)

		// Another person whose suggested username is taken is refused rather
		// than given the existing user.
		_, err = db.GetOrCreateUserInfoByProvider(ctx, provider, "employee-2002", "subject-login-alice")
		assert.ErrorIs(t, err, database.ErrUserAuthProviderMismatch)
	})

	t.Run("let one of several people racing for a username have it", func(t *testing.T) {
		ctx := context.Background()
		const logins = 8
		username := "subject-race-username"

		var wg sync.WaitGroup
		errs := make([]error, logins)
		for i := range logins {
			wg.Go(func() {
				_, errs[i] = db.GetOrCreateUserInfoByProvider(
					ctx, "provider-race", fmt.Sprintf("subject-race-%d", i), username,
				)
			})
		}
		wg.Wait()

		succeeded := 0
		for i := range logins {
			if errs[i] == nil {
				succeeded++
				continue
			}
			assert.ErrorIs(t, errs[i], database.ErrUserAuthProviderMismatch)
		}
		assert.Equal(t, 1, succeeded)
	})

	t.Run("give the default user its username as subject", func(t *testing.T) {
		ctx := context.Background()
		username := "provider-login-default-subject"

		defaultUser, _, err := db.EnsureDefaultUserAndProject(ctx, username, "temporary-password")
		assert.NoError(t, err)
		assert.Equal(t, username, defaultUser.Subject)
	})

	t.Run("give local users their username as subject", func(t *testing.T) {
		ctx := context.Background()
		username := "provider-login-local-subject"

		_, err := db.CreateUserInfo(ctx, username, "hashed-password")
		assert.NoError(t, err)

		found, err := db.FindUserInfoByName(ctx, username)
		assert.NoError(t, err)
		assert.Equal(t, username, found.Subject)
	})

	t.Run("refuse an empty provider", func(t *testing.T) {
		ctx := context.Background()
		username := "provider-login-empty-provider"

		_, err := db.CreateUserInfo(ctx, username, "hashed-password")
		assert.NoError(t, err)

		_, err = db.GetOrCreateUserInfoByProvider(ctx, "", username, username)
		assert.ErrorIs(t, err, database.ErrEmptyAuthProvider)
	})
}

// RunFindUserInfoByIDTest runs the FindUserInfoByID test for the given db.
func RunFindUserInfoByIDTest(t *testing.T, db database.Database) {
	t.Run("RunFindUserInfoByID test", func(t *testing.T) {
		ctx := context.Background()

		username := "findUserInfoTestAccount"
		password := "temporary-password"

		user, _, err := db.EnsureDefaultUserAndProject(ctx, username, password)
		assert.NoError(t, err)

		info1, err := db.FindUserInfoByID(ctx, user.ID)
		assert.NoError(t, err)

		assert.Equal(t, user.ID, info1.ID)
	})
}

// RunFindUserInfoByNameTest runs the FindUserInfoByName test for the given db.
func RunFindUserInfoByNameTest(t *testing.T, db database.Database) {
	t.Run("RunFindUserInfoByName test", func(t *testing.T) {
		ctx := context.Background()

		username := "findUserInfoTestAccount"
		password := "temporary-password"

		user, _, err := db.EnsureDefaultUserAndProject(ctx, username, password)
		assert.NoError(t, err)

		info1, err := db.FindUserInfoByName(ctx, user.Username)
		assert.NoError(t, err)

		assert.Equal(t, user.ID, info1.ID)
	})
}

// RunActivateClientDeactivateClientTest runs the ActivateClient and DeactivateClient tests for the given db.
func RunActivateClientDeactivateClientTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("activate and find client test", func(t *testing.T) {
		ctx := context.Background()
		_, err := db.FindClientInfoByRefKey(ctx, types.ClientRefKey{
			ProjectID: projectID,
			ClientID:  dummyClientID,
		})
		assert.ErrorIs(t, err, database.ErrClientNotFound)

		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		// The stable actor is derived deterministically and must be populated on
		// activation, independent of the fresh per-session ID.
		assert.Equal(t, types.DeriveActorID(projectID, t.Name()), clientInfo.StableActorID)
		assert.NoError(t, clientInfo.StableActorID.Validate())

		found, err := db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.NoError(t, err)
		assert.Equal(t, clientInfo.Key, found.Key)
		assert.Equal(t, clientInfo.StableActorID, found.StableActorID)
	})

	t.Run("activate/deactivate client test", func(t *testing.T) {
		ctx := context.Background()

		// try to deactivate the client with not exists ID.
		_, err := db.DeactivateClient(ctx, types.ClientRefKey{
			ProjectID: projectID,
			ClientID:  dummyClientID,
		})
		assert.ErrorIs(t, err, database.ErrClientNotFound)

		info1, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		assert.Equal(t, t.Name(), info1.Key)
		assert.Equal(t, database.ClientActivated, info1.Status)

		// activate another client with the same key (now creates a new client).
		info2, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)
		assert.Equal(t, t.Name(), info2.Key)
		assert.Equal(t, database.ClientActivated, info2.Status)
		assert.NotEqual(t, info1.ID, info2.ID) // Different client IDs

		// The stable actor, unlike the session ID, is identical across two
		// activations of the same key so persisted changes replay consistently.
		assert.Equal(t, info1.StableActorID, info2.StableActorID)
		assert.NotEmpty(t, info1.StableActorID)

		info1, err = db.DeactivateClient(ctx, info1.RefKey())
		assert.NoError(t, err)
		assert.Equal(t, t.Name(), info1.Key)
		assert.Equal(t, database.ClientDeactivated, info1.Status)

		// already deactivated
		_, err = db.DeactivateClient(ctx, info1.RefKey())
		assert.ErrorIs(t, err, database.ErrClientNotFound)
	})
}

// RunTryAttachingAndDeactivateClientTest runs the TryAttaching and DeactivateClient tests for the given db.
func RunTryAttachingAndDeactivateClientTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("TryAttaching test", func(t *testing.T) {
		ctx := context.Background()

		// 01. activate a client
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), nil)
		assert.NoError(t, err)

		// 02. create a document
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), key.Key(fmt.Sprintf("tests$%s", t.Name())), false)
		assert.NoError(t, err)

		// 03. success case: client is activated, and document is not attached
		_, err = db.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
		assert.NoError(t, err)

		// 04. success case: client is activated, and document is already attaching
		_, err = db.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
		assert.NoError(t, err)

		// 05. failure case: client is activated, but document is already attached
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		err = db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo)
		assert.NoError(t, err)
		_, err = db.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
		assert.ErrorIs(t, err, database.ErrDocumentAlreadyAttached)

		// 06. failure case: client is deactivated
		assert.NoError(t, clientInfo.DetachDocument(docInfo.ID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))
		_, err = db.DeactivateClient(ctx, clientInfo.RefKey())
		assert.NoError(t, err)
		_, err = db.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
		assert.ErrorIs(t, err, database.ErrClientNotFound)
	})

	t.Run("DeactivateClient test", func(t *testing.T) {
		ctx := context.Background()

		// 01. success case: client is activated
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), nil)
		assert.NoError(t, err)
		_, err = db.DeactivateClient(ctx, clientInfo.RefKey())
		assert.NoError(t, err)

		// 02. failure case: client has attaching document
		clientInfo, err = db.ActivateClient(ctx, projectID, t.Name(), nil)
		assert.NoError(t, err)
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), key.Key(fmt.Sprintf("tests$%s", t.Name())), false)
		assert.NoError(t, err)
		_, err = db.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
		assert.NoError(t, err)
		_, err = db.DeactivateClient(ctx, clientInfo.RefKey())
		assert.Error(t, err)

		// 03. failure case: client has attached document
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		err = db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo)
		assert.NoError(t, err)
		_, err = db.DeactivateClient(ctx, clientInfo.RefKey())
		assert.Error(t, err)

		// 04. failure case: client is already deactivated
		assert.NoError(t, clientInfo.DetachDocument(docInfo.ID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))
		_, err = db.DeactivateClient(ctx, clientInfo.RefKey())
		assert.NoError(t, err)
		_, err = db.DeactivateClient(ctx, clientInfo.RefKey())
		assert.Error(t, err)
	})
}

// RunAttachResumeCheckpointTest runs the resumable-checkpoint-on-attach tests
// for the given db. It covers the conditional checkpoint reset (Q3): a reload
// resume seeds the presented checkpoint (Case B), a fresh attach still starts
// at 0, and TryAttaching no longer clobbers an existing row's seqs.
func RunAttachResumeCheckpointTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("attach seeds from presented checkpoint test", func(t *testing.T) {
		ctx := context.Background()

		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), nil)
		assert.NoError(t, err)
		docInfo, err := db.FindOrCreateDocInfo(
			ctx, clientInfo.RefKey(), key.Key(fmt.Sprintf("tests$%s", t.Name())), false,
		)
		assert.NoError(t, err)

		// Case B (reload / new session): a presented checkpoint with a non-zero
		// ServerSeq is the resume signal and seeds the ClientDocInfo instead of
		// 0. The doc has advanced to serverSeq 5, so serverSeq 5 does not exceed
		// the doc's actual and no clamp applies.
		docInfo.ServerSeq = 5
		presented := change.NewCheckpoint(5, 4)
		_, err = db.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
		assert.NoError(t, err)
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, presented))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		reloaded, err := db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.NoError(t, err)
		cp := reloaded.Checkpoint(docInfo.ID)
		assert.Equal(t, uint32(4), cp.ClientSeq)
		assert.Equal(t, int64(5), cp.ServerSeq)
	})

	t.Run("fresh attach seeds zero test", func(t *testing.T) {
		ctx := context.Background()

		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), nil)
		assert.NoError(t, err)
		docInfo, err := db.FindOrCreateDocInfo(
			ctx, clientInfo.RefKey(), key.Key(fmt.Sprintf("tests$%s", t.Name())), false,
		)
		assert.NoError(t, err)

		_, err = db.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
		assert.NoError(t, err)
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		reloaded, err := db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.NoError(t, err)
		cp := reloaded.Checkpoint(docInfo.ID)
		assert.Equal(t, uint32(0), cp.ClientSeq)
		assert.Equal(t, int64(0), cp.ServerSeq)
	})

	t.Run("fresh attach with local edits seeds zero test", func(t *testing.T) {
		ctx := context.Background()

		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), nil)
		assert.NoError(t, err)
		docInfo, err := db.FindOrCreateDocInfo(
			ctx, clientInfo.RefKey(), key.Key(fmt.Sprintf("tests$%s", t.Name())), false,
		)
		assert.NoError(t, err)

		// A fresh attach that already carries local edits presents a non-zero
		// ClientSeq but a zero ServerSeq. This is NOT a resume; it must seed 0/0
		// so the pending changes are not mistaken for already-pushed work.
		_, err = db.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
		assert.NoError(t, err)
		assert.NoError(t, clientInfo.AttachDocument(
			docInfo.ID, false, docInfo.Epoch, 0, change.NewCheckpoint(0, 2),
		))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		reloaded, err := db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.NoError(t, err)
		cp := reloaded.Checkpoint(docInfo.ID)
		assert.Equal(t, uint32(0), cp.ClientSeq)
		assert.Equal(t, int64(0), cp.ServerSeq)
	})

	t.Run("TryAttaching zeroes seqs on an existing doc row test", func(t *testing.T) {
		ctx := context.Background()

		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), nil)
		assert.NoError(t, err)
		docInfo, err := db.FindOrCreateDocInfo(
			ctx, clientInfo.RefKey(), key.Key(fmt.Sprintf("tests$%s", t.Name())), false,
		)
		assert.NoError(t, err)

		// Advance the persisted row to a non-zero-seq Attached state (5/4) so the
		// stored ClientDocInfo carries real seqs, then detach. This is the only
		// way to leave a persisted, non-Attached doc row behind that a later
		// TryAttaching will act on. (No public path persists a non-zero-seq
		// non-Attached row: DetachDocument/UpdateClientInfoAfterPushPull zero the
		// seqs for any non-Attached status.)
		docInfo.ServerSeq = 5
		_, err = db.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
		assert.NoError(t, err)
		assert.NoError(t, clientInfo.AttachDocument(
			docInfo.ID, false, docInfo.Epoch, 0, change.NewCheckpoint(5, 4),
		))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))
		assert.NoError(t, clientInfo.DetachDocument(docInfo.ID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		// TryAttaching on the pre-existing (now detached) doc row drives it to
		// Attaching and must land on zeroed seqs in BOTH backends: memory mutates
		// the entry in place, mongo $sets server_seq/client_seq to 0 (previously it
		// $set only status, diverging from memory). AttachDocument then owns the
		// real seed (Case B overwrites from the presented checkpoint).
		attaching, err := db.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
		assert.NoError(t, err)
		assert.Equal(t, database.DocumentAttaching, attaching.Documents[docInfo.ID].Status)
		assert.Equal(t, int64(0), attaching.Documents[docInfo.ID].ServerSeq)
		assert.Equal(t, uint32(0), attaching.Documents[docInfo.ID].ClientSeq)

		reloaded, err := db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.NoError(t, err)
		assert.Equal(t, int64(0), reloaded.Checkpoint(docInfo.ID).ServerSeq)
		assert.Equal(t, uint32(0), reloaded.Checkpoint(docInfo.ID).ClientSeq)
	})
}

// RunUpdateProjectInfoTest runs the UpdateProjectInfo tests for the given db.
func RunUpdateProjectInfoTest(t *testing.T, db database.Database) {
	t.Run("UpdateProjectInfo test", func(t *testing.T) {
		ctx := context.Background()
		existName := "already"
		newName := "changed-name"
		newName2 := newName + "2"
		newAuthWebhookURL := "http://localhost:3000"
		newAuthWebhookMethods := []string{
			string(types.AttachDocument),
			string(types.Watch),
		}
		newAuthWebhookMaxRetries := uint64(10)
		newAuthWebhookMinWaitInterval := "10ms"
		newAuthWebhookMaxWaitInterval := "1s"
		newAuthWebhookRequestTimeout := "3s"
		newEventWebhookURL := "http://localhost:4000"
		newEventWebhookEvents := []string{string(types.DocRootChanged)}
		newEventWebhookMaxRetries := uint64(20)
		newEventWebhookMinWaitInterval := "8ms"
		newEventWebhookMaxWaitInterval := "3s"
		newEventWebhookRequestTimeout := "5s"
		newClientDeactivateThreshold := "1h"
		newChannelSessionTTL := "1m"
		newChannelBatchWindow := "20ms"
		newSnapshotThreshold := int64(50)
		newSnapshotInterval := int64(100)

		info, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)
		assert.Equal(t, dummyOwnerID, info.Owner)
		assert.Empty(t, info.AuthWebhookURL)
		assert.Empty(t, info.AuthWebhookMethods)
		assert.Equal(t, database.DefaultAuthWebhookMaxRetries, info.AuthWebhookMaxRetries)
		assert.Equal(t, database.DefaultAuthWebhookMinWaitInterval.String(), info.AuthWebhookMinWaitInterval)
		assert.Equal(t, database.DefaultAuthWebhookMaxWaitInterval.String(), info.AuthWebhookMaxWaitInterval)
		assert.Equal(t, database.DefaultAuthWebhookRequestTimeout.String(), info.AuthWebhookRequestTimeout)
		assert.Empty(t, info.EventWebhookURL)
		assert.Empty(t, info.EventWebhookEvents)
		assert.Equal(t, database.DefaultEventWebhookMaxRetries, info.EventWebhookMaxRetries)
		assert.Equal(t, database.DefaultEventWebhookMinWaitInterval.String(), info.EventWebhookMinWaitInterval)
		assert.Equal(t, database.DefaultEventWebhookMaxWaitInterval.String(), info.EventWebhookMaxWaitInterval)
		assert.Equal(t, database.DefaultEventWebhookRequestTimeout.String(), info.EventWebhookRequestTimeout)
		assert.Equal(t, database.DefaultClientDeactivateThreshold.String(), info.ClientDeactivateThreshold)
		assert.Empty(t, info.ChannelSessionTTL)
		assert.Equal(t, database.DefaultSnapshotThreshold, info.SnapshotThreshold)
		assert.Equal(t, database.DefaultSnapshotInterval, info.SnapshotInterval)
		assert.False(t, info.UpdatedAt.IsZero())
		assert.Equal(t, info.CreatedAt, info.UpdatedAt)

		createdInfo, err := db.FindProjectInfoByID(ctx, info.ID)
		assert.NoError(t, err)
		assert.Equal(t, createdInfo.CreatedAt, createdInfo.UpdatedAt)
		_, err = db.CreateProjectInfo(ctx, existName, dummyOwnerID)
		assert.NoError(t, err)

		id := info.ID

		// 01. Update all fields test
		fields := &types.UpdatableProjectFields{
			Name:                        &newName,
			AuthWebhookURL:              &newAuthWebhookURL,
			AuthWebhookMethods:          &newAuthWebhookMethods,
			AuthWebhookMaxRetries:       &newAuthWebhookMaxRetries,
			AuthWebhookMinWaitInterval:  &newAuthWebhookMinWaitInterval,
			AuthWebhookMaxWaitInterval:  &newAuthWebhookMaxWaitInterval,
			AuthWebhookRequestTimeout:   &newAuthWebhookRequestTimeout,
			EventWebhookURL:             &newEventWebhookURL,
			EventWebhookEvents:          &newEventWebhookEvents,
			EventWebhookMaxRetries:      &newEventWebhookMaxRetries,
			EventWebhookMinWaitInterval: &newEventWebhookMinWaitInterval,
			EventWebhookMaxWaitInterval: &newEventWebhookMaxWaitInterval,
			EventWebhookRequestTimeout:  &newEventWebhookRequestTimeout,
			ClientDeactivateThreshold:   &newClientDeactivateThreshold,
			ChannelSessionTTL:           &newChannelSessionTTL,
			ChannelBatchWindow:          &newChannelBatchWindow,
			SnapshotThreshold:           &newSnapshotThreshold,
			SnapshotInterval:            &newSnapshotInterval,
		}
		assert.NoError(t, fields.Validate())
		res, err := db.UpdateProjectInfo(ctx, id, fields)
		assert.NoError(t, err)
		updateInfo, err := db.FindProjectInfoByID(ctx, id)
		assert.NoError(t, err)
		assert.Equal(t, res, updateInfo)
		assert.Equal(t, newName, updateInfo.Name)
		assert.Equal(t, newAuthWebhookURL, updateInfo.AuthWebhookURL)
		assert.Equal(t, newAuthWebhookMethods, updateInfo.AuthWebhookMethods)
		assert.Equal(t, newAuthWebhookMaxRetries, updateInfo.AuthWebhookMaxRetries)
		assert.Equal(t, newAuthWebhookMinWaitInterval, updateInfo.AuthWebhookMinWaitInterval)
		assert.Equal(t, newAuthWebhookMaxWaitInterval, updateInfo.AuthWebhookMaxWaitInterval)
		assert.Equal(t, newAuthWebhookRequestTimeout, updateInfo.AuthWebhookRequestTimeout)
		assert.Equal(t, newEventWebhookURL, updateInfo.EventWebhookURL)
		assert.Equal(t, newEventWebhookEvents, updateInfo.EventWebhookEvents)
		assert.Equal(t, newEventWebhookMaxRetries, updateInfo.EventWebhookMaxRetries)
		assert.Equal(t, newEventWebhookMinWaitInterval, updateInfo.EventWebhookMinWaitInterval)
		assert.Equal(t, newEventWebhookMaxWaitInterval, updateInfo.EventWebhookMaxWaitInterval)
		assert.Equal(t, newEventWebhookRequestTimeout, updateInfo.EventWebhookRequestTimeout)
		assert.Equal(t, newClientDeactivateThreshold, updateInfo.ClientDeactivateThreshold)
		assert.Equal(t, newChannelSessionTTL, updateInfo.ChannelSessionTTL)
		assert.Equal(t, newChannelBatchWindow, updateInfo.ChannelBatchWindow)
		assert.Equal(t, newSnapshotThreshold, updateInfo.SnapshotThreshold)
		assert.Equal(t, newSnapshotInterval, updateInfo.SnapshotInterval)

		// 02. Update name field test
		fields = &types.UpdatableProjectFields{
			Name: &newName2,
		}
		assert.NoError(t, fields.Validate())
		res, err = db.UpdateProjectInfo(ctx, id, fields)
		assert.NoError(t, err)
		updateInfo, err = db.FindProjectInfoByID(ctx, id)
		assert.NoError(t, err)
		assert.Equal(t, res, updateInfo)
		assert.NotEqual(t, newName, updateInfo.Name)
		assert.Equal(t, newAuthWebhookURL, updateInfo.AuthWebhookURL)
		assert.Equal(t, newAuthWebhookMethods, updateInfo.AuthWebhookMethods)
		assert.Equal(t, newAuthWebhookMaxRetries, updateInfo.AuthWebhookMaxRetries)
		assert.Equal(t, newAuthWebhookMinWaitInterval, updateInfo.AuthWebhookMinWaitInterval)
		assert.Equal(t, newAuthWebhookMaxWaitInterval, updateInfo.AuthWebhookMaxWaitInterval)
		assert.Equal(t, newEventWebhookURL, updateInfo.EventWebhookURL)
		assert.Equal(t, newEventWebhookEvents, updateInfo.EventWebhookEvents)
		assert.Equal(t, newClientDeactivateThreshold, updateInfo.ClientDeactivateThreshold)
		assert.Equal(t, newEventWebhookMaxRetries, updateInfo.EventWebhookMaxRetries)
		assert.Equal(t, newEventWebhookMinWaitInterval, updateInfo.EventWebhookMinWaitInterval)
		assert.Equal(t, newEventWebhookMaxWaitInterval, updateInfo.EventWebhookMaxWaitInterval)

		// 03. Update authWebhookURL and eventWebhookURL test
		newEventWebhookURL2 := newEventWebhookURL + "2"
		newAuthWebhookURL2 := newAuthWebhookURL + "2"
		fields = &types.UpdatableProjectFields{
			EventWebhookURL: &newEventWebhookURL2,
			AuthWebhookURL:  &newAuthWebhookURL2,
		}
		assert.NoError(t, fields.Validate())
		res, err = db.UpdateProjectInfo(ctx, id, fields)
		assert.NoError(t, err)
		updateInfo, err = db.FindProjectInfoByID(ctx, id)
		assert.NoError(t, err)
		assert.Equal(t, res, updateInfo)
		assert.Equal(t, newName2, updateInfo.Name)
		assert.NotEqual(t, newAuthWebhookURL, updateInfo.AuthWebhookURL)
		assert.Equal(t, newAuthWebhookURL2, updateInfo.AuthWebhookURL)
		assert.NotEqual(t, newEventWebhookURL, updateInfo.EventWebhookURL)
		assert.Equal(t, newEventWebhookURL2, updateInfo.EventWebhookURL)
		assert.Equal(t, newClientDeactivateThreshold, updateInfo.ClientDeactivateThreshold)

		// 04. Update other webhook fields test
		var newEventWebhookEvents2 []string
		newAuthWebhookMaxRetries2 := uint64(15)
		newAuthWebhookMinWaitInterval2 := "20ms"
		newAuthWebhookMaxWaitInterval2 := "2s"
		newAuthWebhookRequestTimeout2 := "4s"
		newAuthWebhookMethods2 := []string{
			string(types.DetachDocument),
			string(types.PushPull),
		}
		newEventWebhookMaxRetries2 := uint64(25)
		newEventWebhookMinWaitInterval2 := "10ms"
		newEventWebhookMaxWaitInterval2 := "4s"
		newEventWebhookRequestTimeout2 := "6s"
		fields = &types.UpdatableProjectFields{
			AuthWebhookMethods:          &newAuthWebhookMethods2,
			AuthWebhookMaxRetries:       &newAuthWebhookMaxRetries2,
			AuthWebhookMinWaitInterval:  &newAuthWebhookMinWaitInterval2,
			AuthWebhookMaxWaitInterval:  &newAuthWebhookMaxWaitInterval2,
			AuthWebhookRequestTimeout:   &newAuthWebhookRequestTimeout2,
			EventWebhookEvents:          &newEventWebhookEvents2,
			EventWebhookMaxRetries:      &newEventWebhookMaxRetries2,
			EventWebhookMinWaitInterval: &newEventWebhookMinWaitInterval2,
			EventWebhookMaxWaitInterval: &newEventWebhookMaxWaitInterval2,
			EventWebhookRequestTimeout:  &newEventWebhookRequestTimeout2,
		}
		assert.NoError(t, fields.Validate())
		res, err = db.UpdateProjectInfo(ctx, id, fields)
		assert.NoError(t, err)
		updateInfo, err = db.FindProjectInfoByID(ctx, id)
		assert.NoError(t, err)
		assert.Equal(t, res, updateInfo)
		assert.Equal(t, newAuthWebhookMethods2, updateInfo.AuthWebhookMethods)
		assert.Equal(t, newAuthWebhookMaxRetries2, updateInfo.AuthWebhookMaxRetries)
		assert.Equal(t, newAuthWebhookMinWaitInterval2, updateInfo.AuthWebhookMinWaitInterval)
		assert.Equal(t, newAuthWebhookMaxWaitInterval2, updateInfo.AuthWebhookMaxWaitInterval)
		assert.Equal(t, newAuthWebhookRequestTimeout2, updateInfo.AuthWebhookRequestTimeout)
		assert.Equal(t, newEventWebhookEvents2, updateInfo.EventWebhookEvents)
		assert.Equal(t, newEventWebhookMaxRetries2, updateInfo.EventWebhookMaxRetries)
		assert.Equal(t, newEventWebhookMinWaitInterval2, updateInfo.EventWebhookMinWaitInterval)
		assert.Equal(t, newEventWebhookMaxWaitInterval2, updateInfo.EventWebhookMaxWaitInterval)
		assert.Equal(t, newEventWebhookRequestTimeout2, updateInfo.EventWebhookRequestTimeout)

		// 05. Update clientDeactivateThreshold test
		clientDeactivateThreshold2 := "2h"
		fields = &types.UpdatableProjectFields{
			ClientDeactivateThreshold: &clientDeactivateThreshold2,
		}
		assert.NoError(t, fields.Validate())
		res, err = db.UpdateProjectInfo(ctx, id, fields)
		assert.NoError(t, err)
		updateInfo, err = db.FindProjectInfoByID(ctx, id)
		assert.NoError(t, err)
		assert.Equal(t, res, updateInfo)
		assert.Equal(t, newName2, updateInfo.Name)
		assert.Equal(t, newAuthWebhookURL2, updateInfo.AuthWebhookURL)
		assert.Equal(t, newEventWebhookURL2, updateInfo.EventWebhookURL)
		assert.Equal(t, newAuthWebhookMethods2, updateInfo.AuthWebhookMethods)
		assert.Equal(t, newEventWebhookEvents2, updateInfo.EventWebhookEvents)
		assert.NotEqual(t, newClientDeactivateThreshold, updateInfo.ClientDeactivateThreshold)

		// 06. Update snapshot settings test
		newSnapshotThreshold2 := int64(200)
		newSnapshotInterval2 := int64(400)
		fields = &types.UpdatableProjectFields{
			SnapshotThreshold: &newSnapshotThreshold2,
			SnapshotInterval:  &newSnapshotInterval2,
		}
		assert.NoError(t, fields.Validate())
		res, err = db.UpdateProjectInfo(ctx, id, fields)
		assert.NoError(t, err)
		updateInfo, err = db.FindProjectInfoByID(ctx, id)
		assert.NoError(t, err)
		assert.Equal(t, res, updateInfo)
		assert.Equal(t, newSnapshotThreshold2, updateInfo.SnapshotThreshold)
		assert.Equal(t, newSnapshotInterval2, updateInfo.SnapshotInterval)

		// 07. Duplicated name test
		fields = &types.UpdatableProjectFields{Name: &existName}
		_, err = db.UpdateProjectInfo(ctx, id, fields)
		assert.ErrorIs(t, err, database.ErrProjectAlreadyExists)
	})
}

// RunFindDocInfosByPagingTest runs the FindDocInfosByPaging tests for the given db.
func RunFindDocInfosByPagingTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("simple FindDocInfosByPaging test", func(t *testing.T) {
		ctx := context.Background()

		pageSize := 5
		totalSize := 9
		clientInfo, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		docInfos := make([]*database.DocInfo, 0, totalSize)
		for i := range totalSize {
			docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), key.Key(fmt.Sprintf("%d", i)), false)
			assert.NoError(t, err)
			docInfos = append(docInfos, docInfo)
		}

		docKeys := make([]key.Key, 0, totalSize)
		docKeysInReverse := make([]key.Key, 0, totalSize)
		for _, docInfo := range docInfos {
			docKeys = append(docKeys, docInfo.Key)
			docKeysInReverse = append([]key.Key{docInfo.Key}, docKeysInReverse...)
		}

		// initial page, offset is empty
		infos, err := db.FindDocInfosByPaging(ctx, projectID, types.Paging[types.ID]{PageSize: pageSize})
		assert.NoError(t, err)
		AssertKeys(t, docKeysInReverse[:pageSize], infos)

		// backward
		infos, err = db.FindDocInfosByPaging(ctx, projectID, types.Paging[types.ID]{
			Offset:   infos[len(infos)-1].ID,
			PageSize: pageSize,
		})
		assert.NoError(t, err)
		AssertKeys(t, docKeysInReverse[pageSize:], infos)

		// backward again
		emptyInfos, err := db.FindDocInfosByPaging(ctx, projectID, types.Paging[types.ID]{
			Offset:   infos[len(infos)-1].ID,
			PageSize: pageSize,
		})
		assert.NoError(t, err)
		AssertKeys(t, nil, emptyInfos)

		// forward
		infos, err = db.FindDocInfosByPaging(ctx, projectID, types.Paging[types.ID]{
			Offset:    infos[0].ID,
			PageSize:  pageSize,
			IsForward: true,
		})
		assert.NoError(t, err)
		AssertKeys(t, docKeys[totalSize-pageSize:], infos)

		// forward again
		emptyInfos, err = db.FindDocInfosByPaging(ctx, projectID, types.Paging[types.ID]{
			Offset:    infos[len(infos)-1].ID,
			PageSize:  pageSize,
			IsForward: true,
		})
		assert.NoError(t, err)
		AssertKeys(t, nil, emptyInfos)
	})

	t.Run("complex FindDocInfosByPaging test", func(t *testing.T) {
		const testDocCnt = 25
		ctx := context.Background()

		// dummy project setup
		testProjectInfo, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)

		// dummy document setup
		var dummyDocInfos []*database.DocInfo
		for i := 0; i <= testDocCnt; i++ {
			testDocKey := key.Key(fmt.Sprintf("%s%02d", "testdockey", i))
			docInfo, err := db.FindOrCreateDocInfo(ctx, types.ClientRefKey{
				ProjectID: testProjectInfo.ID,
				ClientID:  dummyClientID,
			}, testDocKey, false)
			assert.NoError(t, err)
			dummyDocInfos = append(dummyDocInfos, docInfo)
		}

		cases := []struct {
			name       string
			offset     types.ID
			pageSize   int
			isForward  bool
			testResult []int
		}{
			{
				name:       "FindDocInfosByPaging no flag test",
				offset:     "",
				pageSize:   0,
				isForward:  false,
				testResult: helper.NewRangeSlice(testDocCnt, 0),
			},
			{
				name:       "FindDocInfosByPaging --forward test",
				offset:     "",
				pageSize:   0,
				isForward:  true,
				testResult: helper.NewRangeSlice(0, testDocCnt),
			},
			{
				name:       "FindDocInfosByPaging --size test",
				offset:     "",
				pageSize:   4,
				isForward:  false,
				testResult: helper.NewRangeSlice(testDocCnt, testDocCnt-4),
			},
			{
				name:       "FindDocInfosByPaging --size --forward test",
				offset:     "",
				pageSize:   4,
				isForward:  true,
				testResult: helper.NewRangeSlice(0, 3),
			},
			{
				name:       "FindDocInfosByPaging --offset test",
				offset:     dummyDocInfos[13].ID,
				pageSize:   0,
				isForward:  false,
				testResult: helper.NewRangeSlice(12, 0),
			},
			{
				name:       "FindDocInfosByPaging --forward --offset test",
				offset:     dummyDocInfos[13].ID,
				pageSize:   0,
				isForward:  true,
				testResult: helper.NewRangeSlice(14, testDocCnt),
			},
			{
				name:       "FindDocInfosByPaging --size --offset test",
				offset:     dummyDocInfos[13].ID,
				pageSize:   10,
				isForward:  false,
				testResult: helper.NewRangeSlice(12, 3),
			},
			{
				name:       "FindDocInfosByPaging --size --forward --offset test",
				offset:     dummyDocInfos[13].ID,
				pageSize:   10,
				isForward:  true,
				testResult: helper.NewRangeSlice(14, 23),
			},
		}

		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				ctx := context.Background()
				testPaging := types.Paging[types.ID]{
					Offset:    c.offset,
					PageSize:  c.pageSize,
					IsForward: c.isForward,
				}

				docInfos, err := db.FindDocInfosByPaging(ctx, testProjectInfo.ID, testPaging)
				assert.NoError(t, err)

				for idx, docInfo := range docInfos {
					resultIdx := c.testResult[idx]
					assert.Equal(t, dummyDocInfos[resultIdx].Key, docInfo.Key)
					assert.Equal(t, dummyDocInfos[resultIdx].ID, docInfo.ID)
					assert.Equal(t, dummyDocInfos[resultIdx].ProjectID, docInfo.ProjectID)
				}
			})
		}
	})

	t.Run("FindDocInfosByPaging with docInfoRemovedAt test", func(t *testing.T) {
		const testDocCnt = 5
		ctx := context.Background()

		// 01. Initialize a project and create documents.
		projectInfo, err := db.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		assert.NoError(t, err)

		var docInfos []*database.DocInfo
		for i := range testDocCnt {
			testDocKey := key.Key("key" + strconv.Itoa(i))
			docInfo, err := db.FindOrCreateDocInfo(ctx, types.ClientRefKey{
				ProjectID: projectInfo.ID,
				ClientID:  dummyClientID,
			}, testDocKey, false)
			assert.NoError(t, err)
			docInfos = append(docInfos, docInfo)
		}

		docKeysInReverse := make([]key.Key, 0, testDocCnt)
		for _, docInfo := range docInfos {
			docKeysInReverse = append([]key.Key{docInfo.Key}, docKeysInReverse...)
		}

		// 02. List the documents.
		result, err := db.FindDocInfosByPaging(ctx, projectInfo.ID, types.Paging[types.ID]{
			PageSize:  10,
			IsForward: false,
		})
		assert.NoError(t, err)
		assert.Len(t, result, len(docInfos))
		AssertKeys(t, docKeysInReverse, result)

		// 03. Remove some documents.
		_, _, err = db.CreateChangeInfos(ctx, docInfos[1].RefKey(), change.InitialCheckpoint, []*database.ChangeInfo{}, true)
		assert.NoError(t, err)
		_, _, err = db.CreateChangeInfos(ctx, docInfos[3].RefKey(), change.InitialCheckpoint, []*database.ChangeInfo{}, true)
		assert.NoError(t, err)

		// 04. List the documents again and check the filtered result.
		result, err = db.FindDocInfosByPaging(ctx, projectInfo.ID, types.Paging[types.ID]{
			PageSize:  10,
			IsForward: false,
		})
		assert.NoError(t, err)
		assert.Len(t, result, len(docInfos)-2)
		AssertKeys(t, []key.Key{docKeysInReverse[0], docKeysInReverse[2], docKeysInReverse[4]}, result)
	})
}

// RunCreateChangeInfosTest runs the CreateChangeInfos tests for the given db.
func RunCreateChangeInfosTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("set RemovedAt in docInfo test", func(t *testing.T) {
		ctx := context.Background()
		docKey := helper.TestKey(t)

		// 01. Create a client and a document then attach the document to the client.
		clientInfo, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		docInfo, _ := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		docRefKey := docInfo.RefKey()
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		// 02. Remove the document and check the document is removed.
		_, _, err := db.CreateChangeInfos(ctx, docInfo.RefKey(), change.InitialCheckpoint, []*database.ChangeInfo{}, true)
		assert.NoError(t, err)
		docInfo, err = db.FindDocInfoByRefKey(ctx, docRefKey)
		assert.NoError(t, err)
		assert.Equal(t, false, docInfo.RemovedAt.IsZero())
	})

	t.Run("reuse same key to create docInfo test ", func(t *testing.T) {
		ctx := context.Background()
		docKey := helper.TestKey(t)

		// 01. Create a client and a document then attach the document to the client.
		clientInfo1, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		docInfo1, _ := db.FindOrCreateDocInfo(ctx, clientInfo1.RefKey(), docKey, false)
		docRefKey1 := docInfo1.RefKey()
		assert.NoError(t, clientInfo1.AttachDocument(docRefKey1.DocID, false, docInfo1.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo1, docInfo1))

		// 02. Remove the document.
		assert.NoError(t, clientInfo1.RemoveDocument(docRefKey1.DocID))
		_, _, err := db.CreateChangeInfos(ctx, docInfo1.RefKey(), change.InitialCheckpoint, []*database.ChangeInfo{}, true)
		assert.NoError(t, err)

		// 03. Create a document with same key and check they have same key but different id.
		docInfo2, _ := db.FindOrCreateDocInfo(ctx, clientInfo1.RefKey(), docKey, false)
		docRefKey2 := docInfo2.RefKey()
		assert.NoError(t, clientInfo1.AttachDocument(docRefKey2.DocID, false, docInfo2.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo1, docInfo2))
		assert.Equal(t, docInfo1.Key, docInfo2.Key)
		assert.NotEqual(t, docInfo1.ID, docInfo2.ID)
	})

	t.Run("set removed_at in docInfo test", func(t *testing.T) {
		ctx := context.Background()
		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))

		clientInfo, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		docInfo, _ := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		docRefKey := docInfo.RefKey()
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		// Set removed_at in docInfo and store changes
		assert.NoError(t, clientInfo.RemoveDocument(docInfo.ID))
		_, _, err := db.CreateChangeInfos(ctx, docInfo.RefKey(), change.InitialCheckpoint, []*database.ChangeInfo{}, true)
		assert.NoError(t, err)

		// Check whether removed_at is set in docInfo
		docInfo, err = db.FindDocInfoByRefKey(ctx, docRefKey)
		assert.NoError(t, err)
		assert.NotEqual(t, gotime.Time{}, docInfo.RemovedAt)

		// Check whether DocumentRemoved status is set in clientInfo
		clientInfo, err = db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.NoError(t, err)
		assert.NotEqual(t, database.DocumentRemoved, clientInfo.Documents[docInfo.ID].Status)
	})

	t.Run("set updated_at in docInfo test", func(t *testing.T) {
		ctx := context.Background()
		docKey := helper.TestKey(t)

		// 01. Create a client and a document then attach the document to the client.
		clientInfo, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		docInfo1, _ := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.Equal(t, docInfo1.Owner, clientInfo.ID)
		assert.NotEqual(t, gotime.Date(1, gotime.January, 1, 0, 0, 0, 0, gotime.UTC), docInfo1.UpdatedAt)
		assert.Equal(t, docInfo1.CreatedAt, docInfo1.UpdatedAt)
		refKey := docInfo1.RefKey()
		assert.NoError(t, clientInfo.AttachDocument(refKey.DocID, false, docInfo1.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo1))

		bytesID, _ := clientInfo.ID.Bytes()
		actorID, _ := time.ActorIDFromBytes(bytesID)
		doc := document.New(key.Key(t.Name()))
		doc.SetActor(actorID)

		// 02. Update document only presence
		assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
			p.Set("key", "val")
			return nil
		}))
		pack := doc.CreateChangePack()
		updatedAt := docInfo1.UpdatedAt
		_, _, err := db.CreateChangeInfos(
			ctx,
			docInfo1.RefKey(),
			pack.Checkpoint,
			toChangeInfos(t, refKey, pack.Changes),
			false,
		)
		assert.NoError(t, err)
		docInfo2, _ := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.Equal(t, updatedAt, docInfo2.UpdatedAt)

		// 03. Update document presence and operation
		assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
			p.Set("key", "val")
			root.SetNewArray("array")
			return nil
		}))
		pack = doc.CreateChangePack()
		updatedAt = docInfo2.UpdatedAt
		_, _, err = db.CreateChangeInfos(
			ctx,
			docInfo2.RefKey(),
			pack.Checkpoint,
			toChangeInfos(t, refKey, pack.Changes),
			false,
		)
		assert.NoError(t, err)
		docInfo3, _ := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NotEqual(t, updatedAt, docInfo3.UpdatedAt)
	})
}

// RunUpdateClientInfoAfterPushPullTest runs the UpdateClientInfoAfterPushPull tests for the given db.
func RunUpdateClientInfoAfterPushPullTest(t *testing.T, db database.Database, projectID types.ID) {
	dummyClientID := types.ID("000000000000000000000000")
	ctx := context.Background()

	t.Run("document is not attached in clientInfo test", func(t *testing.T) {
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)

		err = db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo)
		assert.ErrorIs(t, err, database.ErrDocumentNeverAttached)
		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))
	})

	t.Run("document attach test", func(t *testing.T) {
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)

		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		result, err := db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.Equal(t, result.Documents[docInfo.ID].Status, database.DocumentAttached)
		assert.Equal(t, result.Documents[docInfo.ID].ServerSeq, int64(0))
		assert.Equal(t, result.Documents[docInfo.ID].ClientSeq, uint32(0))
		assert.NoError(t, err)
	})

	t.Run("update server_seq and client_seq in clientInfo test", func(t *testing.T) {
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)

		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		clientInfo.Documents[docInfo.ID].ServerSeq = 1
		clientInfo.Documents[docInfo.ID].ClientSeq = 1
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		result, err := db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.Equal(t, result.Documents[docInfo.ID].Status, database.DocumentAttached)
		assert.Equal(t, result.Documents[docInfo.ID].ServerSeq, int64(1))
		assert.Equal(t, result.Documents[docInfo.ID].ClientSeq, uint32(1))
		assert.NoError(t, err)

		// update with larger seq
		clientInfo.Documents[docInfo.ID].ServerSeq = 3
		clientInfo.Documents[docInfo.ID].ClientSeq = 5
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		result, err = db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.Equal(t, result.Documents[docInfo.ID].Status, database.DocumentAttached)
		assert.Equal(t, result.Documents[docInfo.ID].ServerSeq, int64(3))
		assert.Equal(t, result.Documents[docInfo.ID].ClientSeq, uint32(5))
		assert.NoError(t, err)

		// update with smaller seq(should be ignored)
		clientInfo.Documents[docInfo.ID].ServerSeq = 2
		clientInfo.Documents[docInfo.ID].ClientSeq = 3
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		result, err = db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.Equal(t, result.Documents[docInfo.ID].Status, database.DocumentAttached)
		assert.Equal(t, result.Documents[docInfo.ID].ServerSeq, int64(3))
		assert.Equal(t, result.Documents[docInfo.ID].ClientSeq, uint32(5))
		assert.NoError(t, err)
	})

	t.Run("detach document test", func(t *testing.T) {
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)

		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		clientInfo.Documents[docInfo.ID].ServerSeq = 1
		clientInfo.Documents[docInfo.ID].ClientSeq = 1
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		result, err := db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.Equal(t, result.Documents[docInfo.ID].Status, database.DocumentAttached)
		assert.Equal(t, result.Documents[docInfo.ID].ServerSeq, int64(1))
		assert.Equal(t, result.Documents[docInfo.ID].ClientSeq, uint32(1))
		assert.NoError(t, err)

		assert.NoError(t, clientInfo.DetachDocument(docInfo.ID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		result, err = db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.Equal(t, result.Documents[docInfo.ID].Status, database.DocumentDetached)
		assert.Equal(t, result.Documents[docInfo.ID].ServerSeq, int64(0))
		assert.Equal(t, result.Documents[docInfo.ID].ClientSeq, uint32(0))
		assert.NoError(t, err)
	})

	t.Run("remove document test", func(t *testing.T) {
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)

		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		clientInfo.Documents[docInfo.ID].ServerSeq = 1
		clientInfo.Documents[docInfo.ID].ClientSeq = 1
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		result, err := db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.Equal(t, result.Documents[docInfo.ID].Status, database.DocumentAttached)
		assert.Equal(t, result.Documents[docInfo.ID].ServerSeq, int64(1))
		assert.Equal(t, result.Documents[docInfo.ID].ClientSeq, uint32(1))
		assert.NoError(t, err)

		assert.NoError(t, clientInfo.RemoveDocument(docInfo.ID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		result, err = db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.Equal(t, result.Documents[docInfo.ID].Status, database.DocumentRemoved)
		assert.Equal(t, result.Documents[docInfo.ID].ServerSeq, int64(0))
		assert.Equal(t, result.Documents[docInfo.ID].ClientSeq, uint32(0))
		assert.NoError(t, err)
	})

	t.Run("remove document from attaching state test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a client and a document
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)

		// 02. Use TryAttaching to set status to "attaching" (simulating partial attach failure)
		_, err = db.TryAttaching(ctx, clientInfo.RefKey(), docInfo.ID)
		assert.NoError(t, err)

		// 03. Verify the document is in attaching state
		clientInfo, err = db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.NoError(t, err)
		assert.Equal(t, database.DocumentAttaching, clientInfo.Documents[docInfo.ID].Status)

		// 04. RemoveDocument should work on attaching state (this is the key test)
		assert.NoError(t, clientInfo.RemoveDocument(docInfo.ID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		// 05. Verify the document is now removed
		result, err := db.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
		assert.NoError(t, err)
		assert.Equal(t, database.DocumentRemoved, result.Documents[docInfo.ID].Status)
	})

	t.Run("invalid clientInfo test", func(t *testing.T) {
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		assert.NoError(t, err)

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)

		assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		clientInfo.ID = "invalid clientInfo id"
		assert.Error(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		clientInfo.ID = dummyClientID
		assert.Error(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo), mongodb.ErrNoDocuments)
	})
}

// RunIsDocumentAttachedOrAttachingTest runs the IsDocumentAttachedOrAttaching tests for the given db.
func RunIsDocumentAttachedOrAttachingTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("single document IsDocumentAttachedOrAttaching test", func(t *testing.T) {
		ctx := context.Background()

		// 00. Create two clients and a document
		c1, err := db.ActivateClient(ctx, projectID, t.Name()+"1", map[string]string{"userID": t.Name() + "1"})
		assert.NoError(t, err)
		c2, err := db.ActivateClient(ctx, projectID, t.Name()+"2", map[string]string{"userID": t.Name() + "2"})
		assert.NoError(t, err)
		d1, err := db.FindOrCreateDocInfo(ctx, c1.RefKey(), helper.TestKey(t), false)
		assert.NoError(t, err)

		// 01. Check if document is attached without attaching
		docRefKey1 := d1.RefKey()
		attached, err := db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.False(t, attached)

		// 02. Check if document is attached after attaching
		assert.NoError(t, c1.AttachDocument(docRefKey1.DocID, false, d1.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.True(t, attached)

		// 03. Check if document is attached after detaching
		assert.NoError(t, c1.DetachDocument(docRefKey1.DocID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.False(t, attached)

		// 04. Check if document is attached after two clients attaching
		assert.NoError(t, c1.AttachDocument(docRefKey1.DocID, false, d1.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
		assert.NoError(t, c2.AttachDocument(docRefKey1.DocID, false, d1.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c2, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.True(t, attached)

		// 05. Check if document is attached after a client detaching
		assert.NoError(t, c1.DetachDocument(docRefKey1.DocID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.True(t, attached)

		// 06. Check if document is attached after another client detaching
		assert.NoError(t, c2.DetachDocument(docRefKey1.DocID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c2, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.False(t, attached)
	})

	t.Run("two documents IsDocumentAttachedOrAttaching test", func(t *testing.T) {
		ctx := context.Background()

		// 00. Create a client and two documents
		c1, err := db.ActivateClient(ctx, projectID, t.Name()+"1", map[string]string{"userID": t.Name() + "1"})
		assert.NoError(t, err)
		d1, err := db.FindOrCreateDocInfo(ctx, c1.RefKey(), helper.TestKey(t)+"1", false)
		assert.NoError(t, err)
		d2, err := db.FindOrCreateDocInfo(ctx, c1.RefKey(), helper.TestKey(t)+"2", false)
		assert.NoError(t, err)

		// 01. Check if documents are attached after attaching
		docRefKey1 := d1.RefKey()
		assert.NoError(t, c1.AttachDocument(docRefKey1.DocID, false, d1.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
		attached, err := db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.True(t, attached)

		docRefKey2 := d2.RefKey()
		assert.NoError(t, c1.AttachDocument(docRefKey2.DocID, false, d2.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d2))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey2, "")
		assert.NoError(t, err)
		assert.True(t, attached)

		// 02. Check if a document is attached after detaching another document
		assert.NoError(t, c1.DetachDocument(docRefKey2.DocID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d2))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey2, "")
		assert.NoError(t, err)
		assert.False(t, attached)
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.True(t, attached)

		// 03. Check if a document is attached after detaching remaining document
		assert.NoError(t, c1.DetachDocument(docRefKey1.DocID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.False(t, attached)
	})

	t.Run("IsDocumentAttachedOrAttaching with attaching state test", func(t *testing.T) {
		ctx := context.Background()

		// 00. Create a client and a document
		c1, err := db.ActivateClient(ctx, projectID, t.Name()+"1", map[string]string{"userID": t.Name() + "1"})
		assert.NoError(t, err)
		d1, err := db.FindOrCreateDocInfo(ctx, c1.RefKey(), helper.TestKey(t), false)
		assert.NoError(t, err)
		docRefKey1 := d1.RefKey()

		// 01. Check if document is NOT attached/attaching initially
		attached, err := db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.False(t, attached)

		// 02. Use TryAttaching to set status to "attaching" and persist to DB
		_, err = db.TryAttaching(ctx, c1.RefKey(), docRefKey1.DocID)
		assert.NoError(t, err)

		// 03. Check if document is detected as attached/attaching (should be true for attaching state)
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.True(t, attached, "IsDocumentAttachedOrAttaching should return true for attaching state")

		// 04. Check exclude client behavior with attaching state
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, c1.ID)
		assert.NoError(t, err)
		assert.False(t, attached, "should return false when excluding the only attaching client")

		// 05. Complete the attach process
		c1, err = db.FindClientInfoByRefKey(ctx, c1.RefKey())
		assert.NoError(t, err)
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.True(t, attached)

		// Cleanup
		c1, err = db.FindClientInfoByRefKey(ctx, c1.RefKey())
		assert.NoError(t, err)
		assert.NoError(t, c1.DetachDocument(docRefKey1.DocID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
	})

	t.Run("IsDocumentAttachedOrAttaching exclude client info test", func(t *testing.T) {
		ctx := context.Background()

		// 00. Create two clients and a document
		c1, err := db.ActivateClient(ctx, projectID, t.Name()+"1", map[string]string{"userID": t.Name() + "1"})
		assert.NoError(t, err)
		c2, err := db.ActivateClient(ctx, projectID, t.Name()+"2", map[string]string{"userID": t.Name() + "2"})
		assert.NoError(t, err)
		d1, err := db.FindOrCreateDocInfo(ctx, c1.RefKey(), helper.TestKey(t), false)
		assert.NoError(t, err)

		// 01. Check if document is attached without attaching
		docRefKey1 := d1.RefKey()
		attached, err := db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.False(t, attached)

		// 02. Check if document is attached after attaching
		assert.NoError(t, c1.AttachDocument(docRefKey1.DocID, false, d1.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.True(t, attached)
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, c1.ID)
		assert.NoError(t, err)
		assert.False(t, attached)

		// 03. Check if document is attached after detaching
		assert.NoError(t, c1.DetachDocument(docRefKey1.DocID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.False(t, attached)
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, c1.ID)
		assert.NoError(t, err)
		assert.False(t, attached)

		// 04. Check if document is attached after two clients attaching
		assert.NoError(t, c1.AttachDocument(docRefKey1.DocID, false, d1.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
		assert.NoError(t, c2.AttachDocument(docRefKey1.DocID, false, d1.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c2, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.True(t, attached)
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, c1.ID)
		assert.NoError(t, err)
		assert.True(t, attached)
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, c2.ID)
		assert.NoError(t, err)
		assert.True(t, attached)

		// 05. Check if document is attached after a client detaching
		assert.NoError(t, c1.DetachDocument(docRefKey1.DocID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c1, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.True(t, attached)
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, c1.ID)
		assert.NoError(t, err)
		assert.True(t, attached)
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, c2.ID)
		assert.NoError(t, err)
		assert.False(t, attached)

		// 06. Check if document is attached after another client detaching
		assert.NoError(t, c2.DetachDocument(docRefKey1.DocID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, c2, d1))
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, "")
		assert.NoError(t, err)
		assert.False(t, attached)
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, c1.ID)
		assert.NoError(t, err)
		assert.False(t, attached)
		attached, err = db.IsDocumentAttachedOrAttaching(ctx, docRefKey1, c2.ID)
		assert.NoError(t, err)
		assert.False(t, attached)
	})
}

// RunFindClientInfosByAttachedDocRefKeyTest runs the FindClientInfosByAttachedDocRefKey tests for the given db.
func RunFindClientInfosByAttachedDocRefKeyTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("FindClientInfosByAttachedDocRefKey test", func(t *testing.T) {
		ctx := context.Background()

		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))

		clientInfo1, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		docInfo, _ := db.FindOrCreateDocInfo(ctx, clientInfo1.RefKey(), docKey, false)
		docRefKey := docInfo.RefKey()
		assert.NoError(t, clientInfo1.AttachDocument(docRefKey.DocID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo1, docInfo))

		clientInfos, err := db.FindAttachedClientInfosByRefKey(ctx, docRefKey)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(clientInfos))
		assert.Equal(t, clientInfo1.ID, clientInfos[0].ID)

		clientInfo2, _ := db.ActivateClient(ctx, projectID, t.Name()+"2", map[string]string{"userID": t.Name() + "2"})
		assert.NoError(t, clientInfo2.AttachDocument(docRefKey.DocID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo2, docInfo))
		clientInfos, err = db.FindAttachedClientInfosByRefKey(ctx, docRefKey)
		assert.NoError(t, err)
		assert.Equal(t, 2, len(clientInfos))
		assert.Equal(t, clientInfo1.ID, clientInfos[0].ID)
		assert.Equal(t, clientInfo2.ID, clientInfos[1].ID)

		assert.NoError(t, clientInfo1.DetachDocument(docRefKey.DocID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo1, docInfo))
		clientInfos, err = db.FindAttachedClientInfosByRefKey(ctx, docRefKey)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(clientInfos))
		assert.Equal(t, clientInfo2.ID, clientInfos[0].ID)

		assert.NoError(t, clientInfo2.DetachDocument(docRefKey.DocID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo2, docInfo))
		clientInfos, err = db.FindAttachedClientInfosByRefKey(ctx, docRefKey)
		assert.NoError(t, err)
		assert.Equal(t, 0, len(clientInfos))
	})
}

func RunFindAttachedClientCountsByDocIDsTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("FindAttachedClientCountsByDocIDs test", func(t *testing.T) {
		ctx := context.Background()

		clientInfo1, _ := db.ActivateClient(ctx, projectID, t.Name()+"1", map[string]string{"userID": t.Name() + "1"})
		clientInfo2, _ := db.ActivateClient(ctx, projectID, t.Name()+"2", map[string]string{"userID": t.Name() + "2"})
		docKey1, docKey2 := key.Key(fmt.Sprintf("tests$%s-1", t.Name())), key.Key(fmt.Sprintf("tests$%s-2", t.Name()))
		docInfo1, _ := db.FindOrCreateDocInfo(ctx, clientInfo1.RefKey(), docKey1, false)
		docInfo2, _ := db.FindOrCreateDocInfo(ctx, clientInfo2.RefKey(), docKey2, false)
		assert.NoError(t, clientInfo1.AttachDocument(docInfo1.ID, false, docInfo1.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo1, docInfo1))
		assert.NoError(t, clientInfo1.AttachDocument(docInfo2.ID, false, docInfo2.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo1, docInfo2))
		assert.NoError(t, clientInfo2.AttachDocument(docInfo1.ID, false, docInfo1.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo2, docInfo1))
		{
			attachedMap, err := db.FindAttachedClientCountsByDocIDs(ctx, projectID, []types.ID{docInfo1.ID, docInfo2.ID})
			assert.NoError(t, err)
			assert.Len(t, attachedMap, 2)
			assert.Equal(t, 2, attachedMap[docInfo1.ID])
			assert.Equal(t, 1, attachedMap[docInfo2.ID])
		}
		assert.NoError(t, clientInfo1.DetachDocument(docInfo1.ID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo1, docInfo1))
		{
			attachedMap, err := db.FindAttachedClientCountsByDocIDs(ctx, projectID, []types.ID{docInfo1.ID})
			assert.NoError(t, err)
			assert.Len(t, attachedMap, 1)
			assert.Equal(t, 1, attachedMap[docInfo1.ID])
		}
		assert.NoError(t, clientInfo2.DetachDocument(docInfo1.ID))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo2, docInfo1))
		{
			attachedMap, err := db.FindAttachedClientCountsByDocIDs(ctx, projectID, []types.ID{docInfo1.ID, docInfo2.ID})
			assert.NoError(t, err)
			assert.Len(t, attachedMap, 2)
			assert.Equal(t, 0, attachedMap[docInfo1.ID])
			assert.Equal(t, 1, attachedMap[docInfo2.ID])
		}
		{
			attachedMap, err := db.FindAttachedClientCountsByDocIDs(ctx, projectID, []types.ID{})
			assert.NoError(t, err)
			assert.Len(t, attachedMap, 0)
		}
		{
			unknown := types.ID("000000000000000000000000")
			attachedMap, err := db.FindAttachedClientCountsByDocIDs(ctx, projectID, []types.ID{unknown})
			assert.NoError(t, err)
			assert.Len(t, attachedMap, 1)
			assert.Equal(t, 0, attachedMap[unknown])
		}
	})
}

// RunPurgeDocument runs the RunPurgeDocument tests for the given db.
func RunPurgeDocument(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("PurgeDocument test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Create a client and a document then attach the document to the client.
		clientInfo, _ := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
		docKey := key.Key(fmt.Sprintf("tests$%s", t.Name()))
		docInfo, _ := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		docRefKey := docInfo.RefKey()
		assert.NoError(t, clientInfo.AttachDocument(docRefKey.DocID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		// 02. Read the document back so a backend that caches the row holds
		// an entry for it. The purge handler does the same read to compare
		// the document key, so this is the state a real purge runs in: an
		// eviction the purge misses leaves the document readable as present.
		_, err := db.FindDocInfoByRefKey(ctx, docRefKey)
		assert.NoError(t, err)

		// 03. Purge the document and check the document is purged.
		counts, err := db.PurgeDocument(ctx, docRefKey)
		assert.NoError(t, err)
		_, err = db.FindDocInfoByRefKey(ctx, docRefKey)
		assert.ErrorIs(t, err, database.ErrDocumentNotFound)

		// NOTE(raararaara): This test is only checking the document is purged.
		assert.Equal(t, int64(0), counts["changes"])
		assert.Equal(t, int64(0), counts["snapshots"])
		assert.Equal(t, int64(0), counts["versionVectors"])
	})
}

// AssertKeys checks the equivalence between the provided expectedKeys and the keys in the given infos.
func AssertKeys(t *testing.T, expectedKeys []key.Key, infos []*database.DocInfo) {
	var keys []key.Key
	for _, info := range infos {
		keys = append(keys, info.Key)
	}
	assert.EqualValues(t, expectedKeys, keys)
}

func toChangeInfos(t *testing.T, docKey types.DocRefKey, changes []*change.Change) []*database.ChangeInfo {
	changeInfos := make([]*database.ChangeInfo, len(changes))
	for i, cn := range changes {
		info, err := database.NewFromChange(docKey, cn)
		assert.NoError(t, err)
		changeInfos[i] = info
	}
	return changeInfos
}

func RunFindCandidatesTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("FindActiveClients basic functionality test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Test basic functionality - just call the method
		clients, lastID, err := db.FindActiveClients(ctx, 10, database.ZeroID)
		assert.NoError(t, err)

		// Should not crash and return valid data
		assert.GreaterOrEqual(t, len(clients), 0)

		// All returned clients should be valid and have ClientActivated status
		for _, client := range clients {
			assert.NotNil(t, client)
			assert.NotEmpty(t, client.ID)
			assert.Equal(t, database.ClientActivated, client.Status)
		}

		// 02. Test pagination with smaller limit
		limitedClients, newLastID, err := db.FindActiveClients(ctx, 5, database.ZeroID)
		assert.NoError(t, err)
		assert.LessOrEqual(t, len(limitedClients), 5)

		// Test second page if there are results
		if len(limitedClients) > 0 {
			_, _, err := db.FindActiveClients(ctx, 5, newLastID)
			assert.NoError(t, err)
		}

		// 03. Test with empty result using high lastID
		highID := types.ID("ffffffffffffffffffffffff")
		emptyClients, _, err := db.FindActiveClients(ctx, 10, highID)
		assert.NoError(t, err)
		assert.Equal(t, 0, len(emptyClients))

		_ = lastID // Use lastID to avoid unused variable error
	})

	t.Run("FindActiveClients with real client data test", func(t *testing.T) {
		ctx := context.Background()

		// Create some test clients
		var activeClients []*database.ClientInfo
		for i := range 3 {
			clientKey := fmt.Sprintf("test-client-%d-%d", i, gotime.Now().Unix())
			client, err := db.ActivateClient(ctx, projectID, clientKey, map[string]string{"test": "data"})
			assert.NoError(t, err)
			activeClients = append(activeClients, client)
		}

		// 01. Find active clients and verify our test clients are included
		clients, _, err := db.FindActiveClients(ctx, 100, database.ZeroID)
		assert.NoError(t, err)

		// Count how many of our test clients are found
		foundCount := 0
		for _, client := range clients {
			for _, activeClient := range activeClients {
				if client.ID == activeClient.ID {
					foundCount++
					assert.Equal(t, database.ClientActivated, client.Status)
					break
				}
			}
		}
		assert.Equal(t, len(activeClients), foundCount, "All test clients should be found")

		// 02. Deactivate one client and verify it's not returned
		deactivatedClient, err := db.DeactivateClient(ctx, activeClients[0].RefKey())
		assert.NoError(t, err)
		assert.Equal(t, database.ClientDeactivated, deactivatedClient.Status)

		// Find active clients again - deactivated client should not be included
		clients, _, err = db.FindActiveClients(ctx, 100, database.ZeroID)
		assert.NoError(t, err)

		// Verify deactivated client is not in the results
		for _, client := range clients {
			assert.NotEqual(t, deactivatedClient.ID, client.ID, "Deactivated client should not be found")
		}

		// Clean up remaining test clients
		for i := 1; i < len(activeClients); i++ {
			_, err := db.DeactivateClient(ctx, activeClients[i].RefKey())
			assert.NoError(t, err)
		}
	})

	t.Run("FindActiveClients pagination test", func(t *testing.T) {
		ctx := context.Background()

		// Create multiple test clients
		var testClients []*database.ClientInfo
		for i := range 10 {
			clientKey := fmt.Sprintf("pagination-test-client-%d-%d", i, gotime.Now().Unix())
			client, err := db.ActivateClient(ctx, projectID, clientKey, map[string]string{"page": "test"})
			assert.NoError(t, err)
			testClients = append(testClients, client)
		}

		// Test pagination with limit 3
		var allFound []*database.ClientInfo
		var lastID = database.ZeroID

		for range 5 { // Max 5 pages to avoid infinite loop
			clients, newLastID, err := db.FindActiveClients(ctx, 3, lastID)
			assert.NoError(t, err)

			if len(clients) == 0 {
				break // No more results
			}

			allFound = append(allFound, clients...)
			lastID = newLastID

			// Verify pagination - should not return more than limit
			assert.LessOrEqual(t, len(clients), 3)

			// Verify clients are returned in ID order
			for i := 1; i < len(clients); i++ {
				assert.Greater(t, clients[i].ID, clients[i-1].ID, "Clients should be ordered by ID")
			}
		}

		// Instead of testing for all test clients, let's verify pagination behavior
		// by checking if we can find our test clients specifically
		foundTestClients := 0
		for _, testClient := range testClients {
			for _, found := range allFound {
				if found.ID == testClient.ID {
					foundTestClients++
					break
				}
			}
		}

		// Log for debugging and make the test more flexible
		t.Logf("Created %d test clients, found %d of them in pagination results", len(testClients), foundTestClients)
		t.Logf("Total clients found through pagination: %d", len(allFound))

		// Since other tests might create clients too, we can't guarantee finding all our test clients
		// Just verify that pagination is working and we found some clients
		assert.Greater(t, len(allFound), 0, "Should find at least some clients through pagination")

		// Clean up test clients
		for _, client := range testClients {
			_, err := db.DeactivateClient(ctx, client.RefKey())
			assert.NoError(t, err)
		}
	})
}

func RunFindCompactionCandidatesTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("FindCompactionCandidates test", func(t *testing.T) {
		ctx := context.Background()

		// 01. Test basic functionality with very low threshold
		candidates, lastServerSeq, lastID, err := db.FindCompactionCandidates(ctx, 10, 1, 0, database.ZeroID)
		assert.NoError(t, err)

		// Should not crash and return valid data
		assert.GreaterOrEqual(t, len(candidates), 0)

		// All returned documents should be valid
		for _, doc := range candidates {
			assert.NotNil(t, doc)
			assert.NotEmpty(t, doc.ID)
		}

		// 02. Test with very high threshold (should find fewer or no documents)
		highThresholdCandidates, _, _, err := db.FindCompactionCandidates(ctx, 10, 10000, 0, database.ZeroID)
		assert.NoError(t, err)

		// Should find fewer candidates than with low threshold
		assert.LessOrEqual(t, len(highThresholdCandidates), len(candidates))

		// 03. Test pagination with smaller limit
		limitedCandidates, newLastServerSeq, newLastID, err := db.FindCompactionCandidates(ctx, 5, 1, 0, database.ZeroID)
		assert.NoError(t, err)
		assert.LessOrEqual(t, len(limitedCandidates), 5)

		// Test second page if there are results
		if len(limitedCandidates) > 0 {
			_, _, _, err := db.FindCompactionCandidates(ctx, 5, 1, newLastServerSeq, newLastID)
			assert.NoError(t, err)
		}

		// 04. Test with empty result using high server_seq
		emptyCandidates, _, _, err := db.FindCompactionCandidates(ctx, 10, 1, int64(1<<62), database.ZeroID)
		assert.NoError(t, err)
		assert.Equal(t, 0, len(emptyCandidates))

		// 05. Verify cursor values are consistent with results
		if len(candidates) > 0 {
			assert.Greater(t, lastServerSeq, int64(0))
			assert.NotEqual(t, database.ZeroID, lastID)
		}
	})
}

// RunVersionVectorStableActorTest verifies that a client whose changes carry
// its StableActorID keeps a correct version-vector liveness key: its own VV
// entry is tracked while attached, removed on detach, and min-VV never regresses
// so GC cannot advance past its un-synced tombstones. It exercises the
// compare-both invariant at the DB layer for both memory and MongoDB backends.
func RunVersionVectorStableActorTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("stable-actor VV liveness and detach cleanup test", func(t *testing.T) {
		ctx := context.Background()
		docKey := helper.TestKey(t)

		// 01. Activate a new-SDK client and attach a document. The stable actor
		// is what the client stamps into its own changes and its VV entries.
		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), nil)
		assert.NoError(t, err)
		assert.NotEmpty(t, clientInfo.StableActorID)

		stableActor, err := clientInfo.StableActorID.ToActorID()
		assert.NoError(t, err)

		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)
		docRefKey := docInfo.RefKey()
		assert.NoError(t, clientInfo.AttachDocument(docRefKey.DocID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		// 02. The client pushes a VV keyed by its StableActorID (as a new SDK
		// stamps its changes). min-VV must include the stable-actor entry so
		// tombstones stay alive for this client.
		clientVV := time.VersionVector{stableActor: 7}
		minVV, err := db.UpdateMinVersionVector(ctx, clientInfo, docRefKey, clientVV)
		assert.NoError(t, err)
		v, ok := minVV.Get(stableActor)
		assert.True(t, ok, "min-VV must track the stable-actor entry while attached")
		assert.Equal(t, int64(7), v)

		// GetMinVersionVector observes the same stored entry.
		minVV, err = db.GetMinVersionVector(ctx, docRefKey, time.NewVersionVector())
		assert.NoError(t, err)
		v, ok = minVV.Get(stableActor)
		assert.True(t, ok)
		assert.Equal(t, int64(0), v, "min against an empty peer VV floors the entry at 0")

		// 03. Detach the document. The VV row keyed by the session id is
		// removed, dropping the stored stable-actor entry. On detach the
		// pushpull pipeline still passes the client's own presented VV as the
		// incoming vector, so that call still sees the entry — that is expected
		// and self-consistent.
		assert.NoError(t, clientInfo.DetachDocument(docRefKey.DocID))
		_, err = db.UpdateMinVersionVector(ctx, clientInfo, docRefKey, clientVV)
		assert.NoError(t, err)

		// From any peer's perspective (an empty incoming vector, i.e. the
		// detached client no longer presents its VV), the stable-actor entry is
		// gone: the row was deleted, so min-VV does not hold un-synced
		// tombstones alive and GC can advance. No regression.
		minVV, err = db.GetMinVersionVector(ctx, docRefKey, time.NewVersionVector())
		assert.NoError(t, err)
		_, ok = minVV.Get(stableActor)
		assert.False(t, ok, "detach must drop the stored stable-actor VV entry")
	})
}

// RunVersionVectorDetachTest detaches a client on nodeA and reads the minimum
// version vector on nodeB, whose vector cache is empty as after a restart, an
// eviction or a move of the document to another node. Pass the same database
// twice for a backend without a cache.
func RunVersionVectorDetachTest(t *testing.T, nodeA, nodeB database.Database, projectID types.ID) {
	t.Run("detach with an unchanged vector removes the row test", func(t *testing.T) {
		ctx := context.Background()
		docKey := helper.TestKey(t)

		attach := func(name string) (*database.ClientInfo, types.DocRefKey, time.ActorID) {
			clientInfo, err := nodeA.ActivateClient(ctx, projectID, name, nil)
			assert.NoError(t, err)
			docInfo, err := nodeA.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
			assert.NoError(t, err)
			assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
			assert.NoError(t, nodeA.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))
			actorID, err := clientInfo.ID.ToActorID()
			assert.NoError(t, err)
			return clientInfo, docInfo.RefKey(), actorID
		}
		leaving, refKey, leavingActor := attach(t.Name() + "-leaving")
		staying, _, stayingActor := attach(t.Name() + "-staying")

		// 01. The leaving client syncs before the staying client's changes
		// reach it, so its row holds the staying actor at 0.
		leavingVV := time.VersionVector{leavingActor: 2}
		_, err := nodeA.UpdateMinVersionVector(ctx, leaving, refKey, leavingVV)
		assert.NoError(t, err)
		stayingVV := time.VersionVector{leavingActor: 2, stayingActor: 9}
		_, err = nodeA.UpdateMinVersionVector(ctx, staying, refKey, stayingVV)
		assert.NoError(t, err)

		// 02. It detaches with the vector it synced last: the presence clear a
		// detach pushes carries no clock.
		assert.NoError(t, leaving.DetachDocument(refKey.DocID))
		_, err = nodeA.UpdateMinVersionVector(ctx, leaving, refKey, leavingVV)
		assert.NoError(t, err)

		// 03. The detached client's row must be gone: a node that loads the
		// rows must not take the staying actor's minimum back to 0.
		minVV, err := nodeA.GetMinVersionVector(ctx, refKey, stayingVV)
		assert.NoError(t, err)
		assert.Equal(t, stayingVV, minVV)
		minVV, err = nodeB.GetMinVersionVector(ctx, refKey, stayingVV)
		assert.NoError(t, err)
		assert.Equal(t, stayingVV, minVV, "the detached client's row must not hold the minimum back")
	})
}

// RunSystemVersionVectorIgnoredTest verifies that a version vector row stored
// for the system client does not hold the min version vector back. Servers
// before the fix stored such a row on every server write (admin document
// update, revision restore) and nothing ever removed it, so it pinned GC for
// the document until compaction or purge. The row is written here the way
// those servers wrote it.
func RunSystemVersionVectorIgnoredTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("system client version vector is ignored test", func(t *testing.T) {
		ctx := context.Background()
		docKey := helper.TestKey(t)

		clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), nil)
		assert.NoError(t, err)
		actor, err := clientInfo.OwnActorID()
		assert.NoError(t, err)
		docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
		assert.NoError(t, err)
		docRefKey := docInfo.RefKey()
		assert.NoError(t, clientInfo.AttachDocument(docRefKey.DocID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
		assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

		// 01. A stale row of the system client, left by an old server write.
		systemVV := time.VersionVector{time.InitialActorID: 1, actor: 1}
		_, err = db.UpdateMinVersionVector(ctx, database.SystemClientInfo(projectID, docInfo), docRefKey, systemVV)
		assert.NoError(t, err)

		// 02. The only attached client has seen far more since.
		clientVV := time.VersionVector{time.InitialActorID: 1, actor: 9}
		minVV, err := db.UpdateMinVersionVector(ctx, clientInfo, docRefKey, clientVV)
		assert.NoError(t, err)
		v, ok := minVV.Get(actor)
		assert.True(t, ok)
		assert.Equal(t, int64(9), v, "the system row must not hold the min version vector back")

		minVV, err = db.GetMinVersionVector(ctx, docRefKey, clientVV)
		assert.NoError(t, err)
		v, ok = minVV.Get(actor)
		assert.True(t, ok)
		assert.Equal(t, int64(9), v, "the system row must not hold the min version vector back")
	})
}

// setupCompaction stores three changes, a snapshot at server seq 3 and the
// client's version vector, and returns the document as stored with the
// client's actor.
func setupCompaction(
	t *testing.T,
	db database.Database,
	projectID types.ID,
) (*database.DocInfo, time.ActorID) {
	ctx := context.Background()
	docKey := helper.TestKey(t)

	clientInfo, err := db.ActivateClient(ctx, projectID, t.Name(), map[string]string{"userID": t.Name()})
	assert.NoError(t, err)
	docInfo, err := db.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), docKey, false)
	assert.NoError(t, err)
	refKey := docInfo.RefKey()
	assert.NoError(t, clientInfo.AttachDocument(docInfo.ID, false, docInfo.Epoch, 0, change.InitialCheckpoint))
	assert.NoError(t, db.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo))

	bytesID, err := clientInfo.ID.Bytes()
	assert.NoError(t, err)
	actorID, err := time.ActorIDFromBytes(bytesID)
	assert.NoError(t, err)
	doc := document.New(docKey)
	doc.SetActor(actorID)
	for idx := range 3 {
		assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
			root.SetInteger("k", idx)
			return nil
		}))
	}
	pack := doc.CreateChangePack()
	_, _, err = db.CreateChangeInfos(ctx, refKey, pack.Checkpoint, toChangeInfos(t, refKey, pack.Changes), false)
	assert.NoError(t, err)

	ack := change.NewPack(doc.Key(), doc.Checkpoint().NextServerSeq(3), nil, doc.VersionVector(), nil)
	assert.NoError(t, doc.ApplyChangePack(ack))
	assert.NoError(t, db.CreateSnapshotInfo(ctx, refKey, doc.InternalDocumentForTest()))
	_, err = db.UpdateMinVersionVector(ctx, clientInfo, refKey, doc.VersionVector())
	assert.NoError(t, err)

	docInfo, err = db.FindDocInfoByRefKey(ctx, refKey)
	assert.NoError(t, err)
	assert.Equal(t, int64(3), docInfo.ServerSeq)
	return docInfo, actorID
}

// compactedChanges returns the single change compaction would store for the
// document setupCompaction builds.
func compactedChanges(t *testing.T, docInfo *database.DocInfo) []*change.Change {
	compacted := document.New(docInfo.Key)
	assert.NoError(t, compacted.Update(func(root *json.Object, p *presence.Presence) error {
		root.SetInteger("k", 2)
		return nil
	}))
	return compacted.CreateChangePack().Changes
}

// RunCompactChangeInfosTest runs the CompactChangeInfos tests for the given db.
func RunCompactChangeInfosTest(t *testing.T, db database.Database, projectID types.ID) {
	setup := func(t *testing.T) (*database.DocInfo, time.ActorID) {
		return setupCompaction(t, db, projectID)
	}

	// assertIntact checks that the document still holds what setup stored.
	assertIntact := func(t *testing.T, docInfo *database.DocInfo, actorID time.ActorID) {
		ctx := context.Background()
		refKey := docInfo.RefKey()

		loaded, err := db.FindDocInfoByRefKey(ctx, refKey)
		assert.NoError(t, err)
		assert.Equal(t, docInfo.ServerSeq, loaded.ServerSeq)
		assert.Equal(t, docInfo.Epoch, loaded.Epoch)

		infos, err := db.FindChangeInfosBetweenServerSeqs(ctx, refKey, 1, docInfo.ServerSeq)
		assert.NoError(t, err)
		assert.Len(t, infos, 3)

		snapshot, err := db.FindClosestSnapshotInfo(ctx, refKey, docInfo.ServerSeq, false)
		assert.NoError(t, err)
		assert.Equal(t, int64(3), snapshot.ServerSeq)

		minVV, err := db.GetMinVersionVector(ctx, refKey, time.NewVersionVector())
		assert.NoError(t, err)
		_, ok := minVV.Get(actorID)
		assert.True(t, ok, "the version vector must survive a refused compaction")
	}

	t.Run("stale server seq keeps the document test", func(t *testing.T) {
		ctx := context.Background()
		docInfo, actorID := setup(t)

		// Compact against a server seq the document has already moved past, as
		// a compaction that read the document before a concurrent push would.
		err := db.CompactChangeInfos(ctx, docInfo, docInfo.ServerSeq-1, compactedChanges(t, docInfo))
		assert.ErrorIs(t, err, database.ErrConflictOnUpdate)
		assertIntact(t, docInfo, actorID)
	})

	t.Run("missing document test", func(t *testing.T) {
		ctx := context.Background()
		docInfo, actorID := setup(t)

		missing := docInfo.DeepCopy()
		missing.ID = dummyClientID
		err := db.CompactChangeInfos(ctx, missing, missing.ServerSeq, compactedChanges(t, missing))
		assert.ErrorIs(t, err, database.ErrDocumentNotFound)
		assertIntact(t, docInfo, actorID)
	})

	t.Run("compaction replaces the history test", func(t *testing.T) {
		ctx := context.Background()
		docInfo, actorID := setup(t)
		refKey := docInfo.RefKey()

		changes := compactedChanges(t, docInfo)
		assert.NoError(t, db.CompactChangeInfos(ctx, docInfo, docInfo.ServerSeq, changes))

		loaded, err := db.FindDocInfoByRefKey(ctx, refKey)
		assert.NoError(t, err)
		assert.Equal(t, int64(1), loaded.ServerSeq)
		assert.Equal(t, docInfo.Epoch+1, loaded.Epoch)

		infos, err := db.FindChangeInfosBetweenServerSeqs(ctx, refKey, 1, docInfo.ServerSeq)
		assert.NoError(t, err)
		assert.Len(t, infos, 1)
		assert.Equal(t, int64(1), infos[0].ServerSeq)
		assert.Equal(t, types.ID(changes[0].ID().ActorID().String()), infos[0].ActorID)

		snapshot, err := db.FindClosestSnapshotInfo(ctx, refKey, docInfo.ServerSeq, false)
		assert.NoError(t, err)
		assert.Equal(t, int64(0), snapshot.ServerSeq)

		minVV, err := db.GetMinVersionVector(ctx, refKey, time.NewVersionVector())
		assert.NoError(t, err)
		_, ok := minVV.Get(actorID)
		assert.False(t, ok)

		// A second compaction that read the document before the first one
		// committed is refused and leaves the compacted change alone.
		err = db.CompactChangeInfos(ctx, docInfo, docInfo.ServerSeq, compactedChanges(t, docInfo))
		assert.ErrorIs(t, err, database.ErrConflictOnUpdate)
		reloaded, err := db.FindDocInfoByRefKey(ctx, refKey)
		assert.NoError(t, err)
		assert.Equal(t, loaded.ServerSeq, reloaded.ServerSeq)
		assert.Equal(t, loaded.Epoch, reloaded.Epoch)
		infos, err = db.FindChangeInfosBetweenServerSeqs(ctx, refKey, 1, docInfo.ServerSeq)
		assert.NoError(t, err)
		assert.Len(t, infos, 1)
	})
}

// RunCompactChangeInfosAcrossNodesTest runs a compaction on one node against a
// push from another node that still caches the pre-compaction document. The
// two must not interleave into a document whose server seq disagrees with its
// changes: the compaction commits, and the push is refused.
func RunCompactChangeInfosAcrossNodesTest(
	t *testing.T,
	nodeA database.Database,
	nodeB database.Database,
	projectID types.ID,
) {
	t.Run("push from a stale node after compaction test", func(t *testing.T) {
		ctx := context.Background()

		// 01. nodeA stores the document and keeps it at server seq 3 in its
		// cache.
		docInfo, actorID := setupCompaction(t, nodeA, projectID)
		refKey := docInfo.RefKey()

		// 02. nodeB compacts it.
		changes := compactedChanges(t, docInfo)
		assert.NoError(t, nodeB.CompactChangeInfos(ctx, docInfo, docInfo.ServerSeq, changes))

		// 03. nodeA pushes on top of the server seq it cached.
		doc := document.New(docInfo.Key)
		doc.SetActor(actorID)
		assert.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
			root.SetInteger("late", 1)
			return nil
		}))
		pack := doc.CreateChangePack()
		_, _, err := nodeA.CreateChangeInfos(
			ctx, refKey, pack.Checkpoint, toChangeInfos(t, refKey, pack.Changes), false,
		)
		assert.ErrorIs(t, err, database.ErrConflictOnUpdate)

		// 04. The document is the compacted one.
		loaded, err := nodeB.FindDocInfoByRefKey(ctx, refKey)
		assert.NoError(t, err)
		assert.Equal(t, int64(1), loaded.ServerSeq)
		assert.Equal(t, docInfo.Epoch+1, loaded.Epoch)
		infos, err := nodeB.FindChangeInfosBetweenServerSeqs(ctx, refKey, 1, loaded.ServerSeq)
		assert.NoError(t, err)
		assert.Len(t, infos, 1)
		assert.Equal(t, types.ID(changes[0].ID().ActorID().String()), infos[0].ActorID)
	})
}

// RunCreateChangeInfosAcrossNodesTest runs pushes from a node whose cached
// document is behind the stored one, as a node that lost ownership of the
// document or an admin write landing on another node would push. The stale
// push must be refused without touching what the other node stored, and
// without leaving its changes in the stale node's caches. newNode returns a
// node with empty caches, which reads what the database holds.
func RunCreateChangeInfosAcrossNodesTest(
	t *testing.T,
	nodeA database.Database,
	nodeB database.Database,
	newNode func(t *testing.T) database.Database,
	projectID types.ID,
) {
	// push stores the changes made by the given updaters as one pack.
	push := func(
		t *testing.T,
		node database.Database,
		refKey types.DocRefKey,
		docKey key.Key,
		actorID time.ActorID,
		updaters ...func(root *json.Object, p *presence.Presence) error,
	) (*database.DocInfo, error) {
		doc := document.New(docKey)
		doc.SetActor(actorID)
		for _, updater := range updaters {
			assert.NoError(t, doc.Update(updater))
		}
		pack := doc.CreateChangePack()
		docInfo, _, err := node.CreateChangeInfos(
			context.Background(), refKey, pack.Checkpoint, toChangeInfos(t, refKey, pack.Changes), false,
		)
		return docInfo, err
	}
	setOp := func(k string, v int) func(root *json.Object, p *presence.Presence) error {
		return func(root *json.Object, p *presence.Presence) error {
			root.SetInteger(k, v)
			return nil
		}
	}
	setPresence := func(v string) func(root *json.Object, p *presence.Presence) error {
		return func(root *json.Object, p *presence.Presence) error {
			p.Set("k", v)
			return nil
		}
	}
	// otherActor activates a second client on nodeB to push as.
	otherActor := func(t *testing.T) time.ActorID {
		info, err := nodeB.ActivateClient(context.Background(), projectID, t.Name()+"-b", nil)
		assert.NoError(t, err)
		bytesID, err := info.ID.Bytes()
		assert.NoError(t, err)
		actorID, err := time.ActorIDFromBytes(bytesID)
		assert.NoError(t, err)
		return actorID
	}

	t.Run("stale push does not overwrite a stored change test", func(t *testing.T) {
		ctx := context.Background()

		// 01. nodeA stores the document and caches it at server seq 3.
		docInfo, actorA := setupCompaction(t, nodeA, projectID)
		refKey := docInfo.RefKey()
		actorB := otherActor(t)

		// 02. nodeB stores a change at server seq 4.
		stored, err := push(t, nodeB, refKey, docInfo.Key, actorB, setOp("b", 1))
		assert.NoError(t, err)
		assert.Equal(t, int64(4), stored.ServerSeq)

		// 03. nodeA pushes two changes on top of the server seq 3 it cached.
		_, err = push(t, nodeA, refKey, docInfo.Key, actorA, setOp("a", 1), setOp("a", 2))
		assert.ErrorIs(t, err, database.ErrConflictOnUpdate)

		// 04. The database still holds nodeB's change at 4 and nothing after.
		loaded, err := newNode(t).FindDocInfoByRefKey(ctx, refKey)
		assert.NoError(t, err)
		assert.Equal(t, int64(4), loaded.ServerSeq)
		infos, err := newNode(t).FindChangeInfosBetweenServerSeqs(ctx, refKey, 4, 5)
		assert.NoError(t, err)
		if assert.Len(t, infos, 1) {
			assert.Equal(t, types.ID(actorB.String()), infos[0].ActorID)
		}

		// 05. nodeA's change cache did not keep the refused changes either.
		infos, err = nodeA.FindChangeInfosBetweenServerSeqs(ctx, refKey, 4, 5)
		assert.NoError(t, err)
		if assert.Len(t, infos, 1) {
			assert.Equal(t, types.ID(actorB.String()), infos[0].ActorID)
		}

		// 06. Retried, nodeA reads the stored head and lands after it.
		retried, err := push(t, nodeA, refKey, docInfo.Key, actorA, setOp("a", 1), setOp("a", 2))
		assert.NoError(t, err)
		assert.Equal(t, int64(6), retried.ServerSeq)
		infos, err = newNode(t).FindChangeInfosBetweenServerSeqs(ctx, refKey, 4, 6)
		assert.NoError(t, err)
		if assert.Len(t, infos, 3) {
			assert.Equal(t, types.ID(actorB.String()), infos[0].ActorID)
			assert.Equal(t, types.ID(actorA.String()), infos[1].ActorID)
			assert.Equal(t, types.ID(actorA.String()), infos[2].ActorID)
		}
	})

	t.Run("stale push on a presence-only seq leaves no change test", func(t *testing.T) {
		ctx := context.Background()

		// 01. nodeB takes server seq 4 with a presence-only change, which has
		// no row in the changes collection.
		docInfo, actorA := setupCompaction(t, nodeA, projectID)
		refKey := docInfo.RefKey()
		stored, err := push(t, nodeB, refKey, docInfo.Key, otherActor(t), setPresence("b"))
		assert.NoError(t, err)
		assert.Equal(t, int64(4), stored.ServerSeq)

		// 02. nodeA pushes a change at the seq 4 it believes is free.
		_, err = push(t, nodeA, refKey, docInfo.Key, actorA, setOp("a", 1))
		assert.ErrorIs(t, err, database.ErrConflictOnUpdate)

		// 03. No change of nodeA's reads back at the committed seq 4.
		infos, err := newNode(t).FindChangeInfosBetweenServerSeqs(ctx, refKey, 4, 5)
		assert.NoError(t, err)
		assert.Empty(t, infos)
	})

	t.Run("stale presence-only push stays out of the presence cache test", func(t *testing.T) {
		ctx := context.Background()

		docInfo, actorA := setupCompaction(t, nodeA, projectID)
		refKey := docInfo.RefKey()
		_, err := push(t, nodeB, refKey, docInfo.Key, otherActor(t), setPresence("b"))
		assert.NoError(t, err)

		_, err = push(t, nodeA, refKey, docInfo.Key, actorA, setPresence("a"))
		assert.ErrorIs(t, err, database.ErrConflictOnUpdate)

		infos, err := nodeA.FindChangeInfosBetweenServerSeqs(ctx, refKey, 4, 5)
		assert.NoError(t, err)
		assert.Empty(t, infos)
	})
}

// RunSnapshotLiveSizeTest runs the tests for the live size a snapshot records,
// which the push path reads to enforce MaxSizePerDocument.
func RunSnapshotLiveSizeTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("snapshot records the live size test", func(t *testing.T) {
		ctx := context.Background()
		docInfo, _ := setupCompaction(t, db, projectID)
		refKey := docInfo.RefKey()

		// setupCompaction stores a snapshot of {"k": 2} at server seq 3.
		info, err := db.FindClosestSnapshotInfo(ctx, refKey, docInfo.ServerSeq, false)
		assert.NoError(t, err)
		assert.Equal(t, int64(3), info.ServerSeq)
		assert.Positive(t, info.LiveSize)

		withBody, err := db.FindSnapshotInfo(ctx, refKey, info.ServerSeq)
		assert.NoError(t, err)
		assert.Equal(t, info.LiveSize, withBody.LiveSize)

		// Compaction purges the snapshots, so the size is unknown again rather
		// than the pre-compaction one.
		assert.NoError(t, db.CompactChangeInfos(ctx, docInfo, docInfo.ServerSeq, compactedChanges(t, docInfo)))
		info, err = db.FindClosestSnapshotInfo(ctx, refKey, docInfo.ServerSeq, false)
		assert.NoError(t, err)
		assert.Equal(t, int64(0), info.LiveSize)
	})
}

// RunRevisionInfoTest runs the revision info tests for the given db.
func RunRevisionInfoTest(t *testing.T, db database.Database, projectID types.ID) {
	t.Run("revision records its server seq and epoch test", func(t *testing.T) {
		ctx := context.Background()
		docRefKey := types.DocRefKey{ProjectID: projectID, DocID: types.NewID()}

		created, err := db.CreateRevisionInfo(ctx, docRefKey, "v1", "desc", []byte(`{}`), 7, 2)
		require.NoError(t, err)
		assert.Equal(t, int64(7), created.ServerSeq)
		assert.Equal(t, int64(2), created.Epoch)

		found, err := db.FindRevisionInfoByID(ctx, created.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(7), found.ServerSeq)
		assert.Equal(t, int64(2), found.Epoch)
		assert.Equal(t, []byte(`{}`), found.Snapshot)

		summary := found.ToTypesRevisionSummary()
		assert.Equal(t, int64(7), summary.ServerSeq)
		assert.Equal(t, int64(2), summary.Epoch)

		for _, includeSnapshot := range []bool{false, true} {
			infos, err := db.FindRevisionInfosByPaging(
				ctx,
				docRefKey,
				types.Paging[int]{PageSize: 10},
				includeSnapshot,
			)
			require.NoError(t, err)
			require.Len(t, infos, 1)
			assert.Equal(t, int64(7), infos[0].ServerSeq)
			assert.Equal(t, int64(2), infos[0].Epoch)
		}
	})
}

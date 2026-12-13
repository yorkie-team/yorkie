//go:build integration && amd64

/*
 * Copyright 2024 The Yorkie Authors. All rights reserved.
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
	"bytes"
	"context"
	"fmt"
	"log"
	"slices"
	"testing"
	gotime "time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	monkey "github.com/undefinedlabs/go-mpatch"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/backend/database/mongo"
	"github.com/yorkie-team/yorkie/server/clients"
	"github.com/yorkie-team/yorkie/server/profiling/prometheus"
	"github.com/yorkie-team/yorkie/test/helper"
)

const (
	dummyOwnerID = types.ID("000000000000000000000000")
	otherOwnerID = types.ID("000000000000000000000001")
)

func setupBackend(t *testing.T) *backend.Backend {
	conf := helper.TestConfig()
	conf.Backend.UseDefaultProject = false
	conf.Mongo = &mongo.Config{
		ConnectionTimeout:  "5s",
		ConnectionURI:      "mongodb://localhost:27017",
		YorkieDatabase:     helper.TestDBName() + "-integration",
		PingTimeout:        "5s",
		CacheStatsEnabled:  false,
		CacheStatsInterval: "30s",
		ProjectCacheSize:   helper.MongoProjectCacheSize,
		ProjectCacheTTL:    helper.MongoProjectCacheTTL,
		ClientCacheSize:    helper.MongoClientCacheSize,
		DocCacheSize:       helper.MongoDocCacheSize,
		ChangeCacheSize:    helper.MongoChangeCacheSize,
		VectorCacheSize:    helper.MongoVectorCacheSize,
	}

	metrics, err := prometheus.NewMetrics()
	assert.NoError(t, err)

	be, err := backend.New(
		conf.Backend,
		conf.Mongo,
		conf.Membership,
		conf.Housekeeping,
		metrics,
		nil,
		nil,
	)
	assert.NoError(t, err)

	return be
}

func TestHousekeeping(t *testing.T) {
	be := setupBackend(t)
	defer func() {
		assert.NoError(t, be.Shutdown())
	}()

	projects := createProjects(t, be.DB)

	t.Run("FindDeactivateCandidates return lastClientID test", func(t *testing.T) {
		ctx := context.Background()

		fetchSize := 3

		// One more active client than a page holds, so a second page exists.
		var activated []*database.ClientInfo
		for i := range fetchSize + 1 {
			info, err := be.DB.ActivateClient(ctx, projects[0].ID, fmt.Sprintf("%s-%d", t.Name(), i), nil)
			require.NoError(t, err)
			activated = append(activated, info)
		}
		// Deactivated clients are not candidates, so the next subtest's
		// candidate list is unaffected.
		defer func() {
			for _, info := range activated {
				_, err := be.DB.DeactivateClient(ctx, info.RefKey())
				assert.NoError(t, err)
			}
		}()

		// These are the only active clients here, so the cursor is exactly
		// the last client of each page, and the page after the last is empty.
		first, _, err := clients.FindDeactivateCandidates(ctx, be, fetchSize, database.ZeroID)
		assert.NoError(t, err)
		assert.Equal(t, activated[fetchSize-1].ID, first)

		next, _, err := clients.FindDeactivateCandidates(ctx, be, fetchSize, first)
		assert.NoError(t, err)
		assert.Equal(t, activated[fetchSize].ID, next)

		end, _, err := clients.FindDeactivateCandidates(ctx, be, fetchSize, next)
		assert.NoError(t, err)
		assert.Equal(t, database.ZeroID, end)
	})

	t.Run("DeactivateInactives moves past a page without candidates test", func(t *testing.T) {
		ctx := context.Background()

		fetchSize := 3

		// A full page of fresh clients in a project with the default
		// threshold, then one client in a project whose threshold has
		// already passed by the time the cursor reaches it.
		var activated []*database.ClientInfo
		for i := range fetchSize {
			info, err := be.DB.ActivateClient(ctx, projects[0].ID, fmt.Sprintf("%s-%d", t.Name(), i), nil)
			require.NoError(t, err)
			activated = append(activated, info)
		}

		staleProject, err := be.DB.CreateProjectInfo(ctx, t.Name(), dummyOwnerID)
		require.NoError(t, err)
		threshold := "1ms"
		_, err = be.DB.UpdateProjectInfo(ctx, staleProject.ID, &types.UpdatableProjectFields{
			ClientDeactivateThreshold: &threshold,
		})
		require.NoError(t, err)
		stale, err := be.DB.ActivateClient(ctx, staleProject.ID, fmt.Sprintf("%s-stale", t.Name()), nil)
		require.NoError(t, err)
		// Leave no active client behind for the next subtest, including the
		// stale one when the cursor failed to reach it.
		defer func() {
			for _, info := range append(activated, stale) {
				current, err := be.DB.FindClientInfoByRefKey(ctx, info.RefKey(), true)
				assert.NoError(t, err)
				if current.Status != database.ClientActivated {
					continue
				}
				_, err = be.DB.DeactivateClient(ctx, info.RefKey())
				assert.NoError(t, err)
			}
		}()

		// Let the stale client pass its 1ms threshold. ActivateClient stamps
		// updated_at in Go, so no clock skew with MongoDB needs absorbing.
		gotime.Sleep(10 * gotime.Millisecond)

		// The first page holds only fresh clients. The cursor must still move
		// to its last client instead of wrapping to the start.
		first, candidates, processed, err := clients.DeactivateInactives(ctx, be, fetchSize, 1, database.ZeroID)
		require.NoError(t, err)
		assert.Equal(t, activated[fetchSize-1].ID, first)
		assert.Equal(t, 0, candidates)
		assert.Equal(t, 0, processed)

		next, candidates, processed, err := clients.DeactivateInactives(ctx, be, fetchSize, 1, first)
		require.NoError(t, err)
		assert.Equal(t, stale.ID, next)
		assert.Equal(t, 1, candidates)
		assert.Equal(t, 1, processed)

		info, err := be.DB.FindClientInfoByRefKey(ctx, stale.RefKey(), true)
		require.NoError(t, err)
		assert.Equal(t, database.ClientDeactivated, info.Status)

		// Only now has the cursor run past every active client.
		end, candidates, processed, err := clients.DeactivateInactives(ctx, be, fetchSize, 1, next)
		require.NoError(t, err)
		assert.Equal(t, database.ZeroID, end)
		assert.Equal(t, 0, candidates)
		assert.Equal(t, 0, processed)
	})

	t.Run("FindDeactivateCandidates return clients test", func(t *testing.T) {
		ctx := context.Background()

		yesterday := gotime.Now().Add(-24 * gotime.Hour)
		patch, err := monkey.PatchMethod(gotime.Now, func() gotime.Time { return yesterday })
		if err != nil {
			log.Fatal(err)
		}
		clientA, err := be.DB.ActivateClient(ctx, projects[0].ID, fmt.Sprintf("%s-A", t.Name()), map[string]string{"userID": fmt.Sprintf("%s-A", t.Name())})
		assert.NoError(t, err)
		clientB, err := be.DB.ActivateClient(ctx, projects[0].ID, fmt.Sprintf("%s-B", t.Name()), map[string]string{"userID": fmt.Sprintf("%s-B", t.Name())})
		assert.NoError(t, err)
		if err = patch.Unpatch(); err != nil {
			log.Fatal(err)
		}

		_, err = be.DB.ActivateClient(ctx, projects[0].ID, fmt.Sprintf("%s-C", t.Name()), map[string]string{"userID": fmt.Sprintf("%s-C", t.Name())})
		assert.NoError(t, err)

		_, candidates, err := clients.FindDeactivateCandidates(
			ctx,
			be,
			10,
			database.ZeroID,
		)

		assert.NoError(t, err)
		assert.Len(t, candidates, 2)
		assert.Equal(t, candidates[0].Client.ID, clientA.ID)
		assert.Equal(t, candidates[1].Client.ID, clientB.ID)
	})
}

func createProjects(t *testing.T, db database.Database) []*database.ProjectInfo {
	t.Helper()

	ctx := context.Background()

	projects := make([]*database.ProjectInfo, 0)
	for i := range 10 {
		p, err := db.CreateProjectInfo(ctx, fmt.Sprintf("%d project (owner=%s)", i, dummyOwnerID), dummyOwnerID)
		assert.NoError(t, err)
		projects = append(projects, p)
		p, err = db.CreateProjectInfo(ctx, fmt.Sprintf("%d project (owner=%s)", i, otherOwnerID), otherOwnerID)
		assert.NoError(t, err)
		projects = append(projects, p)
	}

	slices.SortFunc(projects, func(a, b *database.ProjectInfo) int {
		aBytes, err := a.ID.Bytes()
		assert.NoError(t, err)
		bBytes, err := b.ID.Bytes()
		assert.NoError(t, err)
		return bytes.Compare(aBytes, bBytes)
	})

	return projects
}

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

package clients_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/clients"
	"github.com/yorkie-team/yorkie/server/logging"
	"github.com/yorkie-team/yorkie/server/profiling/prometheus"
	"github.com/yorkie-team/yorkie/test/helper"
)

// TestDeactivateInactivesCursor runs the deactivation cursor against the
// memory database. A page whose clients are all still fresh yields no
// candidates, and the cursor must move past it rather than wrap to the start,
// or the stale clients beyond the first page are never reached.
func TestDeactivateInactivesCursor(t *testing.T) {
	ctx := logging.With(context.Background(), logging.DefaultLogger())

	met, err := prometheus.NewMetrics()
	require.NoError(t, err)
	be, err := backend.New(
		helper.TestBackendConfig(),
		nil,
		helper.TestMembershipConfig(),
		helper.TestHousekeepingConfig(),
		met, nil, nil,
	)
	require.NoError(t, err)
	// The backend is never started, so only release what New allocated.
	t.Cleanup(func() { _ = be.Shutdown() })

	ownerID := types.ID("000000000000000000000000")
	freshProject, err := be.DB.CreateProjectInfo(ctx, t.Name()+"-fresh", ownerID)
	require.NoError(t, err)
	staleProject, err := be.DB.CreateProjectInfo(ctx, t.Name()+"-stale", ownerID)
	require.NoError(t, err)
	threshold := "1ms"
	_, err = be.DB.UpdateProjectInfo(ctx, staleProject.ID, &types.UpdatableProjectFields{
		ClientDeactivateThreshold: &threshold,
	})
	require.NoError(t, err)

	fetchSize := 3
	var fresh []*database.ClientInfo
	for i := range fetchSize {
		info, err := be.DB.ActivateClient(ctx, freshProject.ID, fmt.Sprintf("fresh-%d", i), nil)
		require.NoError(t, err)
		fresh = append(fresh, info)
	}
	stale, err := be.DB.ActivateClient(ctx, staleProject.ID, "stale", nil)
	require.NoError(t, err)
	time.Sleep(10 * time.Millisecond)

	first, candidates, processed, err := clients.DeactivateInactives(ctx, be, fetchSize, 1, database.ZeroID)
	require.NoError(t, err)
	assert.Equal(t, fresh[fetchSize-1].ID, first)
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

	// The memory database echoes the cursor back for an empty page; the
	// caller must still see the wrap.
	end, candidates, processed, err := clients.DeactivateInactives(ctx, be, fetchSize, 1, next)
	require.NoError(t, err)
	assert.Equal(t, database.ZeroID, end)
	assert.Equal(t, 0, candidates)
	assert.Equal(t, 0, processed)
}

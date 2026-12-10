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
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/admin"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/client"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/test/helper"
)

// TestGCPurgesTombstoneALateClientAnchorsOn is #2443. A client that attaches
// after the server purged a tombstone still receives that tombstone through
// the change log and appends after it. The server's cached build and the
// replica that purged it must both apply the result.
//
// Step 05 needs the server to stop collecting the document it caches (phase
// 1); step 06 needs the Array producer rule (phase 3). Both fail on main.
func TestGCPurgesTombstoneALateClientAnchorsOn(t *testing.T) {
	ctx := context.Background()
	clients := activeClients(t, 2)
	c1, c2 := clients[0], clients[1]
	defer deactivateAndCloseClients(t, clients)

	adminCli, err := admin.Dial(defaultServer.RPCAddr(), admin.WithInsecure(true))
	require.NoError(t, err)
	defer adminCli.Close()
	_, err = adminCli.LogIn(ctx, "admin", "admin")
	require.NoError(t, err)
	project, err := adminCli.GetProject(ctx, "default")
	require.NoError(t, err)

	getRoot := func() (int, string) {
		req, err := http.NewRequest("POST",
			fmt.Sprintf("http://%s/yorkie.v1.AdminService/GetDocuments", defaultServer.RPCAddr()),
			strings.NewReader(fmt.Sprintf(`{"project_name": "%s", "document_keys": ["%s"], "include_root": true}`,
				project.Name, helper.TestKey(t))))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(types.AuthorizationKey, fmt.Sprintf("%s %s", types.AuthSchemeAPIKey, project.SecretKey))
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return res.StatusCode, string(body)
	}

	// 01. c1 appends "x" to an array and removes it. "x" stays as a tombstone
	// at the tail of the array.
	d1 := document.New(helper.TestKey(t))
	require.NoError(t, c1.Attach(ctx, d1, client.WithRealtimeSync()))
	require.NoError(t, d1.Update(func(root *json.Object, p *presence.Presence) error {
		root.SetNewArray("list").AddString("x")
		return nil
	}))
	require.NoError(t, c1.Sync(ctx))
	require.NoError(t, d1.Update(func(root *json.Object, p *presence.Presence) error {
		root.GetArray("list").Delete(0)
		return nil
	}))
	require.NoError(t, c1.Sync(ctx))
	require.NoError(t, c1.Sync(ctx))

	// 02. The server builds the document, e.g. for an admin read. c1 is the
	// only attached client and has seen the removal, so the min version
	// vector covers it.
	status, body := getRoot()
	require.Equal(t, http.StatusOK, status, body)

	// 03. c2 attaches. The document is below the snapshot threshold, so c2
	// receives the change log and holds the tombstone "x". It has not
	// garbage-collected yet.
	d2 := document.New(helper.TestKey(t))
	require.NoError(t, c2.Attach(ctx, d2, client.WithRealtimeSync()))
	assert.Equal(t, 1, d2.GarbageLen())

	// 04. c2 appends "y". It has seen "x" removed, so the append must not
	// anchor on it.
	require.NoError(t, d2.Update(func(root *json.Object, p *presence.Presence) error {
		root.GetArray("list").AddString("y")
		return nil
	}))
	require.NoError(t, c2.Sync(ctx))

	// 05. The server's cached document applies c2's change.
	status, body = getRoot()
	assert.Equal(t, http.StatusOK, status, body)

	// 06. c1 purged "x" and applies c2's change too.
	assert.NoError(t, c1.Sync(ctx))
	assert.Equal(t, `{"list":["y"]}`, d1.Marshal())
	assert.Equal(t, `{"list":["y"]}`, d2.Marshal())
}

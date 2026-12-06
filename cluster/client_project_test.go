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

package cluster

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	gotime "time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/types"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/api/yorkie/v1/v1connect"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/key"
)

// projectRecorder is a ClusterService handler that records the project each
// request carries.
type projectRecorder struct {
	v1connect.UnimplementedClusterServiceHandler

	mu       sync.Mutex
	projects []*api.Project
}

func (r *projectRecorder) record(project *api.Project) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.projects = append(r.projects, project)
}

func (r *projectRecorder) DetachDocument(
	_ context.Context,
	req *connect.Request[api.ClusterServiceDetachDocumentRequest],
) (*connect.Response[api.ClusterServiceDetachDocumentResponse], error) {
	r.record(req.Msg.Project)
	return connect.NewResponse(&api.ClusterServiceDetachDocumentResponse{}), nil
}

func (r *projectRecorder) GetDocument(
	_ context.Context,
	req *connect.Request[api.ClusterServiceGetDocumentRequest],
) (*connect.Response[api.ClusterServiceGetDocumentResponse], error) {
	r.record(req.Msg.Project)
	return connect.NewResponse(&api.ClusterServiceGetDocumentResponse{
		Document: &api.DocumentSummary{DocumentSize: &api.DocSize{Live: &api.DataSize{}, Gc: &api.DataSize{}}},
	}), nil
}

func TestProjectOnTheWire(t *testing.T) {
	recorder := &projectRecorder{}
	path, handler := v1connect.NewClusterServiceHandler(recorder)
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	srv := httptest.NewUnstartedServer(mux)
	// The cluster client speaks HTTP/2 without TLS (h2c) by default.
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	defer srv.Close()

	cli, err := Dial(srv.URL, WithRPCTimeout(5*gotime.Second))
	require.NoError(t, err)
	defer cli.Close()

	project := &types.Project{
		ID:        types.ID("000000000000000000000001"),
		Name:      "test-project",
		PublicKey: "public-key",
		SecretKey: "secret-key",

		WebhookSigningKey: "signing-key",
	}
	ctx := context.Background()

	require.NoError(t, cli.DetachDocument(
		ctx, project, time.InitialActorID, types.ID("000000000000000000000002"), key.Key("doc"),
	))
	_, err = cli.GetDocument(ctx, project, "doc", false, false)
	require.NoError(t, err)

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	require.Len(t, recorder.projects, 2)
	for _, sent := range recorder.projects {
		assert.Equal(t, project.ID.String(), sent.Id)
		assert.Empty(t, sent.SecretKey)
		assert.Empty(t, sent.WebhookSigningKey)
	}

	// The caller's project is left as it was.
	assert.Equal(t, "secret-key", project.SecretKey)
	assert.Equal(t, "signing-key", project.WebhookSigningKey)
}

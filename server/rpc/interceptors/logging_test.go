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

package interceptors

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/yorkie-team/yorkie/api/types"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/server/projects"
	"github.com/yorkie-team/yorkie/server/rpc/auth"
)

// fieldMap encodes the given fields into a map for comparison.
func fieldMap(fields []zap.Field) map[string]any {
	enc := zapcore.NewMapObjectEncoder()
	for _, f := range fields {
		f.AddTo(enc)
	}
	return enc.Fields
}

// fixtureProject is the project name every fixture in this file uses.
const fixtureProject = "edu"

func TestRequestFields(t *testing.T) {
	withProject := projects.With(context.Background(), &types.Project{Name: fixtureProject})

	tests := []struct {
		name string
		ctx  context.Context
		msg  any
		want map[string]any
	}{{
		name: "yorkie request names project, client and document ID",
		ctx:  withProject,
		msg:  &api.PushPullChangesRequest{ClientId: "c1", DocumentId: "d1"},
		want: map[string]any{"project": fixtureProject, "client": "c1", "doc_id": "d1"},
	}, {
		name: "attach names the document key only in its change pack",
		ctx:  withProject,
		msg: &api.AttachDocumentRequest{
			ClientId:   "c1",
			ChangePack: &api.ChangePack{DocumentKey: "k1"},
		},
		want: map[string]any{"project": fixtureProject, "client": "c1", "doc_key": "k1"},
	}, {
		name: "cluster request carries its project in the message",
		ctx:  context.Background(),
		msg: &api.ClusterServiceGetDocumentRequest{
			Project:     &api.Project{Name: fixtureProject},
			DocumentKey: "k1",
		},
		want: map[string]any{"project": fixtureProject, "doc_key": "k1"},
	}, {
		name: "admin request names several document keys",
		ctx:  withProject,
		msg:  &api.GetDocumentsRequest{DocumentKeys: []string{"k1", "k2"}},
		want: map[string]any{"project": fixtureProject, "doc_keys": []any{"k1", "k2"}},
	}, {
		name: "admin request naming many keys logs only their count",
		ctx:  withProject,
		msg:  &api.GetDocumentsRequest{DocumentKeys: []string{"k1", "k2", "k3", "k4", "k5", "k6"}},
		want: map[string]any{"project": fixtureProject, "doc_key_count": int64(6)},
	}, {
		name: "streaming handler has only the project",
		ctx:  withProject,
		msg:  nil,
		want: map[string]any{"project": fixtureProject},
	}, {
		name: "unauthenticated admin request names nothing",
		ctx:  context.Background(),
		msg:  &api.GetServerVersionRequest{},
		want: map[string]any{},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, fieldMap(requestFields(tt.ctx, tt.msg)))
		})
	}
}

// TestLogRPCWebhookReason pins that the reason an auth webhook gave for a
// denial is logged with the RPC error, not only sent to the client.
func TestLogRPCWebhookReason(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core).Sugar()
	procedure := "/yorkie.v1.YorkieService/PushPullChanges"

	denied := fmt.Errorf("verify access: %w", errors.WithMetadata(
		auth.ErrUnauthenticated, map[string]string{"reason": "token expired"},
	))
	logRPCError(logger, procedure, time.Millisecond, denied)

	logRPCError(logger, procedure, time.Millisecond, auth.ErrUnauthenticated)

	entries := logs.All()
	assert.Len(t, entries, 2)
	assert.Contains(t, entries[0].Message, `(reason: "token expired")`)
	assert.NotContains(t, entries[1].Message, "reason")
}

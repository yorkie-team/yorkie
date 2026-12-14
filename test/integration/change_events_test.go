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
	gojson "encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/rs/xid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/api/yorkie/v1/v1connect"
	"github.com/yorkie-team/yorkie/client"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/test/helper"
)

// changeEventReceiver records the DocumentChangeEvent webhooks it receives,
// after checking their signature.
type changeEventReceiver struct {
	mu     sync.Mutex
	bodies []map[string]any
}

func (r *changeEventReceiver) received() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]map[string]any(nil), r.bodies...)
}

func newChangeEventReceiver(t *testing.T, signingKey string) (*changeEventReceiver, *httptest.Server) {
	r := &changeEventReceiver{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		assert.NoError(t, err)
		assert.NoError(t, helper.VerifySignature(req.Header.Get("X-Signature-256"), signingKey, body))

		var m map[string]any
		assert.NoError(t, gojson.Unmarshal(body, &m))
		if m["type"] == string(types.DocChangeEvent) {
			r.mu.Lock()
			r.bodies = append(r.bodies, m)
			r.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return r, srv
}

// newSubjectAuthServer allows every request and answers with the subject
// mapped to its token, none for a token not in the map.
func newSubjectAuthServer(t *testing.T, subjects map[string]string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := types.NewAuthWebhookRequest(r.Body)
		assert.NoError(t, err)

		w.WriteHeader(http.StatusOK)
		_, err = (&types.AuthWebhookResponse{Allowed: true, Subject: subjects[req.Token]}).Write(w)
		assert.NoError(t, err)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestChangeEvents(t *testing.T) {
	ctx := context.Background()
	const (
		userWithSubject = "alice"
		userNoSubject   = "guest"
		subject         = "user:42"
	)

	svr := newYorkieServer(t, "5s")
	defer func() { assert.NoError(t, svr.Shutdown(true)) }()
	adminCli := helper.CreateAdminCli(t, svr.RPCAddr())
	defer adminCli.Close()

	project, err := adminCli.CreateProject(ctx, "ce-"+xid.New().String())
	require.NoError(t, err)

	receiver, eventSrv := newChangeEventReceiver(t, project.WebhookSigningKey)
	authSrv := newSubjectAuthServer(t, map[string]string{userWithSubject: subject})
	_, err = adminCli.UpdateProject(ctx, project.ID.String(), &types.UpdatableProjectFields{
		AuthWebhookURL:     &authSrv.URL,
		AuthWebhookMethods: allWebhookMethods,
		EventWebhookURL:    &eventSrv.URL,
		EventWebhookEvents: &[]string{string(types.DocChangeEvent)},
	})
	require.NoError(t, err)

	docKey := helper.TestKey(t)

	// raw sends requests the Go client cannot: a replayed push and an attach
	// whose pulled changes the test reads.
	raw := v1connect.NewYorkieServiceClient(http.DefaultClient, "http://"+svr.RPCAddr())
	withHeaders := func(req connect.AnyRequest, token string) {
		req.Header().Set(types.APIKeyKey, project.PublicKey)
		req.Header().Set(types.AuthorizationKey, token)
		req.Header().Set(types.ShardKey, project.PublicKey+"/"+docKey.String())
	}

	cli, err := client.Dial(
		svr.RPCAddr(),
		client.WithAPIKey(project.PublicKey),
		client.WithToken(userWithSubject),
	)
	require.NoError(t, err)
	defer func() { assert.NoError(t, cli.Close()) }()
	require.NoError(t, cli.Activate(ctx))
	defer func() { assert.NoError(t, cli.Deactivate(ctx)) }()

	doc := document.New(docKey)
	require.NoError(t, cli.Attach(ctx, doc))

	mention := `{"threadId":"t1","recipientUserIds":[7,8],"preview":"hi"}`
	reply := `{"threadId":"t1","commentId":"c2"}`

	// 01. A change with two events delivers two webhooks.
	require.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
		root.SetString("comment", "hi")
		return nil
	}, document.UpdateOptions{Events: []change.Event{
		{Type: "comment.mention", Payload: mention},
		{Type: "comment.reply", Payload: reply},
	}}))
	pending, err := converter.ToChangePack(doc.CreateChangePack())
	require.NoError(t, err)
	require.NoError(t, cli.Sync(ctx))

	require.Eventually(t, func() bool { return len(receiver.received()) == 2 }, 5*time.Second, 10*time.Millisecond)

	serverSeq := doc.Checkpoint().ServerSeq
	clientSeq := doc.Checkpoint().ClientSeq
	actor := doc.ActorID().String()
	bodies := receiver.received()
	for i, want := range []struct {
		eventType string
		payload   string
	}{{"comment.mention", mention}, {"comment.reply", reply}} {
		attrs := bodies[i]["attributes"].(map[string]any)
		assert.Equal(t, docKey.String(), attrs["key"])
		assert.NotEmpty(t, attrs["issuedAt"])
		assert.Equal(t, fmt.Sprintf("%s:%s:%d:%d", docKey, actor, clientSeq, i), attrs["id"])
		assert.Equal(t, float64(serverSeq), attrs["serverSeq"])
		assert.Equal(t, float64(clientSeq), attrs["clientSeq"])
		assert.Equal(t, actor, attrs["actor"])
		assert.Equal(t, subject, attrs["subject"])

		var payload any
		require.NoError(t, gojson.Unmarshal([]byte(want.payload), &payload))
		assert.Equal(t, map[string]any{"type": want.eventType, "payload": payload}, attrs["event"])
	}

	// 02. Replaying the same push, as a client does when it lost the response,
	// stores nothing and delivers nothing.
	docs, err := adminCli.ListDocuments(ctx, project.Name, "", 10, true, false)
	require.NoError(t, err)
	require.Len(t, docs, 1)
	replay := connect.NewRequest(&api.PushPullChangesRequest{
		ClientId:   cli.ID().String(),
		DocumentId: docs[0].ID.String(),
		ChangePack: pending,
	})
	withHeaders(replay, userWithSubject)
	_, err = raw.PushPullChanges(ctx, replay)
	require.NoError(t, err)

	// A later change is delivered, so the replay had its chance to deliver.
	require.NoError(t, doc.Update(func(root *json.Object, p *presence.Presence) error {
		root.SetString("comment", "bye")
		return nil
	}, document.UpdateOptions{Events: []change.Event{{Type: "thread.resolved", Payload: `{"threadId":"t1"}`}}}))
	require.NoError(t, cli.Sync(ctx))
	require.Eventually(t, func() bool { return len(receiver.received()) >= 3 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	bodies = receiver.received()
	require.Len(t, bodies, 3)
	assert.Equal(t, fmt.Sprintf("%s:%s:%d:0", docKey, actor, clientSeq+1), bodies[2]["attributes"].(map[string]any)["id"])

	// 03. Another client pulls the changes without their events.
	activateReq := connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()})
	withHeaders(activateReq, userNoSubject)
	activated, err := raw.ActivateClient(ctx, activateReq)
	require.NoError(t, err)
	attachReq := connect.NewRequest(&api.AttachDocumentRequest{
		ClientId:   activated.Msg.ClientId,
		ChangePack: &api.ChangePack{DocumentKey: docKey.String(), Checkpoint: &api.Checkpoint{}},
	})
	withHeaders(attachReq, userNoSubject)
	attached, err := raw.AttachDocument(ctx, attachReq)
	require.NoError(t, err)
	withOps := 0
	for _, c := range attached.Msg.ChangePack.Changes {
		if len(c.Operations) > 0 {
			withOps++
		}
		assert.Empty(t, c.Events)
	}
	assert.Equal(t, 2, withOps, "the pull must carry both edits, just not their events")

	// 04. A push whose events break the limits is refused before it is stored.
	// The Go client refuses them in Update, so they are set on the pack.
	bad := []change.Event{{Type: "Bad Type", Payload: "{}"}}
	invalid := document.New(docKey)
	set := func(root *json.Object, p *presence.Presence) error {
		root.SetString("x", "y")
		return nil
	}
	assert.ErrorIs(t, invalid.Update(set, document.UpdateOptions{Events: bad}), change.ErrInvalidChangeEvent)
	require.NoError(t, invalid.Update(set))
	invalidPack := invalid.CreateChangePack()
	invalidPack.Changes[0].SetEvents(bad)
	pb, err := converter.ToChangePack(invalidPack)
	require.NoError(t, err)
	pushReq := connect.NewRequest(&api.PushPullChangesRequest{
		ClientId:   activated.Msg.ClientId,
		DocumentId: attached.Msg.DocumentId,
		ChangePack: pb,
	})
	withHeaders(pushReq, userNoSubject)
	_, err = raw.PushPullChanges(ctx, pushReq)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, "ErrInvalidChangeEvent", converter.ErrorCodeOf(err))
	assert.Len(t, receiver.received(), 3)
}

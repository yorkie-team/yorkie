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

// Package testcases contains testcases for server
package testcases

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	gotime "time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/yorkie-team/yorkie/admin"
	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/api/yorkie/v1/v1connect"
	"github.com/yorkie-team/yorkie/client"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/clients"
	"github.com/yorkie-team/yorkie/server/projects"
	"github.com/yorkie-team/yorkie/server/rpc"
	"github.com/yorkie-team/yorkie/test/helper"
)

var (
	defaultProjectName = "default"
	invalidSlugName    = "@#$%^&*()_+"

	nilClientID     = "000000000000000000000000"
	emptyClientID   = ""
	invalidClientID = "invalid"

	invalidChangePack = &api.ChangePack{
		DocumentKey: "invalid",
		Checkpoint:  nil,
	}
)

// RunActivateAndDeactivateClientTest runs the ActivateClient and DeactivateClient test.
func RunActivateAndDeactivateClientTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
) {
	activateResp, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}))
	assert.NoError(t, err)

	_, err = testClient.DeactivateClient(
		context.Background(),
		connect.NewRequest(&api.DeactivateClientRequest{ClientId: activateResp.Msg.ClientId, Synchronous: true}))
	assert.NoError(t, err)

	// invalid argument
	_, err = testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: ""}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, clients.ErrInvalidClientKey.Code(), converter.ErrorCodeOf(err))

	_, err = testClient.DeactivateClient(
		context.Background(),
		connect.NewRequest(&api.DeactivateClientRequest{ClientId: emptyClientID, Synchronous: true}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, time.ErrInvalidHexString.Code(), converter.ErrorCodeOf(err))

	// client not found
	_, err = testClient.DeactivateClient(
		context.Background(),
		connect.NewRequest(&api.DeactivateClientRequest{ClientId: nilClientID, Synchronous: true}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Equal(t, database.ErrClientNotFound.Code(), converter.ErrorCodeOf(err))
}

// RunAttachAndDetachDocumentTest runs the AttachDocument and DetachDocument test.
func RunAttachAndDetachDocumentTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
) {
	activateResp, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}))
	assert.NoError(t, err)

	packWithNoChanges := &api.ChangePack{
		DocumentKey: helper.TestKey(t).String(),
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
	}

	resPack, err := testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	// try to attach with invalid client ID
	_, err = testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   invalidClientID,
			ChangePack: packWithNoChanges,
		},
		))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, time.ErrInvalidHexString.Code(), converter.ErrorCodeOf(err))

	// try to attach with invalid client
	_, err = testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   nilClientID,
			ChangePack: packWithNoChanges,
		},
		))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Equal(t, database.ErrClientNotFound.Code(), converter.ErrorCodeOf(err))

	// try to attach already attached document
	_, err = testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, database.ErrDocumentAlreadyAttached.Code(), converter.ErrorCodeOf(err))

	// try to attach invalid change pack
	_, err = testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: invalidChangePack,
		},
		))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, converter.ErrCheckpointRequired.Code(), converter.ErrorCodeOf(err))

	_, err = testClient.DetachDocument(
		context.Background(),
		connect.NewRequest(&api.DetachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	// try to detach already detached document
	_, err = testClient.DetachDocument(
		context.Background(),
		connect.NewRequest(&api.DetachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, database.ErrDocumentNotAttached.Code(), converter.ErrorCodeOf(err))

	_, err = testClient.DetachDocument(
		context.Background(),
		connect.NewRequest(&api.DetachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: invalidChangePack,
		},
		))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, converter.ErrCheckpointRequired.Code(), converter.ErrorCodeOf(err))

	// document not found
	_, err = testClient.DetachDocument(
		context.Background(),
		connect.NewRequest(&api.DetachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: "000000000000000000000000",
			ChangePack: &api.ChangePack{
				Checkpoint: &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
			},
		},
		))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Equal(t, database.ErrDocumentNotFound.Code(), converter.ErrorCodeOf(err))

	_, err = testClient.DeactivateClient(
		context.Background(),
		connect.NewRequest(&api.DeactivateClientRequest{ClientId: activateResp.Msg.ClientId, Synchronous: true}))
	assert.NoError(t, err)

	// try to attach the document with a deactivated client
	_, err = testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, database.ErrClientNotActivated.Code(), converter.ErrorCodeOf(err))
}

// RunAttachAndDetachRemovedDocumentTest runs the AttachDocument and DetachDocument test on a removed document.
func RunAttachAndDetachRemovedDocumentTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
) {
	activateResp, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}))
	assert.NoError(t, err)

	packWithNoChanges := &api.ChangePack{
		DocumentKey: helper.TestKey(t).String(),
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
	}

	packWithRemoveRequest := &api.ChangePack{
		DocumentKey: helper.TestKey(t).String(),
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
		IsRemoved:   true,
	}

	resPack, err := testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	_, err = testClient.RemoveDocument(
		context.Background(),
		connect.NewRequest(&api.RemoveDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithRemoveRequest,
		},
		))
	assert.NoError(t, err)

	// try to detach document with same ID as removed document
	// FailedPrecondition because document is not attached.
	_, err = testClient.DetachDocument(
		context.Background(),
		connect.NewRequest(&api.DetachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, database.ErrDocumentNotAttached.Code(), converter.ErrorCodeOf(err))

	// try to create new document with same key as removed document
	resPack, err = testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	_, err = testClient.RemoveDocument(
		context.Background(),
		connect.NewRequest(&api.RemoveDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithRemoveRequest,
		},
		))
	assert.NoError(t, err)
}

// RunPushPullChangeTest runs the PushChange and PullChange test.
func RunPushPullChangeTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
) {
	packWithNoChanges := &api.ChangePack{
		DocumentKey: helper.TestKey(t).String(),
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
	}

	activateResp, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: helper.TestKey(t).String()}))
	assert.NoError(t, err)

	actorID, _ := hex.DecodeString(activateResp.Msg.ClientId)
	pbVector, _ := converter.ToVersionVector(time.NewVersionVector())
	resPack, err := testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId: activateResp.Msg.ClientId,
			ChangePack: &api.ChangePack{
				DocumentKey: helper.TestKey(t).String(),
				Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 1},
				Changes: []*api.Change{{
					Id: &api.ChangeID{
						ClientSeq:     1,
						Lamport:       1,
						ActorId:       actorID,
						VersionVector: pbVector,
					},
				}},
			},
		},
		))
	assert.NoError(t, err)

	_, err = testClient.PushPullChanges(
		context.Background(),
		connect.NewRequest(&api.PushPullChangesRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: &api.ChangePack{
				DocumentKey: helper.TestKey(t).String(),
				Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 2},
				Changes: []*api.Change{{
					Id: &api.ChangeID{
						ClientSeq:     2,
						Lamport:       2,
						ActorId:       actorID,
						VersionVector: pbVector,
					},
				}},
			},
		},
		))
	assert.NoError(t, err)

	_, err = testClient.DetachDocument(
		context.Background(),
		connect.NewRequest(&api.DetachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: &api.ChangePack{
				DocumentKey: helper.TestKey(t).String(),
				Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 3},
				Changes: []*api.Change{{
					Id: &api.ChangeID{
						ClientSeq:     3,
						Lamport:       3,
						ActorId:       actorID,
						VersionVector: pbVector,
					},
				}},
			},
		},
		))
	assert.NoError(t, err)

	// try to push/pull with detached document
	_, err = testClient.PushPullChanges(
		context.Background(),
		connect.NewRequest(&api.PushPullChangesRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, database.ErrDocumentNotAttached.Code(), converter.ErrorCodeOf(err))

	// try to push/pull with invalid pack
	_, err = testClient.PushPullChanges(
		context.Background(),
		connect.NewRequest(&api.PushPullChangesRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: invalidChangePack,
		},
		))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, converter.ErrCheckpointRequired.Code(), converter.ErrorCodeOf(err))

	_, err = testClient.DeactivateClient(
		context.Background(),
		connect.NewRequest(&api.DeactivateClientRequest{ClientId: activateResp.Msg.ClientId, Synchronous: true}))
	assert.NoError(t, err)

	// try to push/pull with deactivated client
	_, err = testClient.PushPullChanges(
		context.Background(),
		connect.NewRequest(&api.PushPullChangesRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, database.ErrClientNotActivated.Code(), converter.ErrorCodeOf(err))
}

// RunPushPullChangeOnRemovedDocumentTest runs the PushChange and PullChange test on a removed document.
func RunPushPullChangeOnRemovedDocumentTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
) {
	packWithNoChanges := &api.ChangePack{
		DocumentKey: helper.TestKey(t).String(),
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
	}

	packWithRemoveRequest := &api.ChangePack{
		DocumentKey: helper.TestKey(t).String(),
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
		IsRemoved:   true,
	}

	activateResp, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: helper.TestKey(t).String()}))
	assert.NoError(t, err)

	resPack, err := testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	_, err = testClient.RemoveDocument(
		context.Background(),
		connect.NewRequest(&api.RemoveDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithRemoveRequest,
		},
		))
	assert.NoError(t, err)

	// try to push/pull on removed document
	_, err = testClient.PushPullChanges(
		context.Background(),
		connect.NewRequest(&api.PushPullChangesRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, database.ErrDocumentNotAttached.Code(), converter.ErrorCodeOf(err))
}

// RunRemoveDocumentTest runs the RemoveDocument test.
func RunRemoveDocumentTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
) {
	activateResp, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}))
	assert.NoError(t, err)

	packWithNoChanges := &api.ChangePack{
		DocumentKey: helper.TestKey(t).String(),
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
	}

	packWithRemoveRequest := &api.ChangePack{
		DocumentKey: helper.TestKey(t).String(),
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
		IsRemoved:   true,
	}

	resPack, err := testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	_, err = testClient.RemoveDocument(
		context.Background(),
		connect.NewRequest(&api.RemoveDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithRemoveRequest,
		},
		))
	assert.NoError(t, err)

	// try to remove removed document
	_, err = testClient.RemoveDocument(
		context.Background(),
		connect.NewRequest(&api.RemoveDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithRemoveRequest,
		},
		))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, database.ErrDocumentNotAttached.Code(), converter.ErrorCodeOf(err))
}

// RunRemoveDocumentWithInvalidClientStateTest runs the RemoveDocument test with an invalid client state.
func RunRemoveDocumentWithInvalidClientStateTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
) {
	activateResp, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}))
	assert.NoError(t, err)

	packWithNoChanges := &api.ChangePack{
		DocumentKey: helper.TestKey(t).String(),
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
	}

	packWithRemoveRequest := &api.ChangePack{
		DocumentKey: helper.TestKey(t).String(),
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
		IsRemoved:   true,
	}

	resPack, err := testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	_, err = testClient.DetachDocument(
		context.Background(),
		connect.NewRequest(&api.DetachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	// try to remove detached document
	_, err = testClient.RemoveDocument(
		context.Background(),
		connect.NewRequest(&api.RemoveDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithRemoveRequest,
		},
		))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, database.ErrDocumentNotAttached.Code(), converter.ErrorCodeOf(err))

	_, err = testClient.DeactivateClient(
		context.Background(),
		connect.NewRequest(&api.DeactivateClientRequest{ClientId: activateResp.Msg.ClientId, Synchronous: true}))
	assert.NoError(t, err)

	// try to remove document with a deactivated client
	_, err = testClient.RemoveDocument(
		context.Background(),
		connect.NewRequest(&api.RemoveDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			DocumentId: resPack.Msg.DocumentId,
			ChangePack: packWithRemoveRequest,
		},
		))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, database.ErrClientNotActivated.Code(), converter.ErrorCodeOf(err))
}

// RunWatchDocumentTest runs the WatchDocument test.
func RunWatchDocumentTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
) {
	activateResp, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}))
	assert.NoError(t, err)

	docKey := helper.TestKey(t).String()

	packWithNoChanges := &api.ChangePack{
		DocumentKey: docKey,
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
	}

	resPack, err := testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	// watch document
	watchResp, err := testClient.Watch(
		context.Background(),
		connect.NewRequest(&api.WatchRequest{
			ClientId: activateResp.Msg.ClientId,
			Resources: []*api.ResourceDescriptor{{
				Resource: &api.ResourceDescriptor_Document{
					Document: &api.DocumentDescriptor{
						DocumentId: resPack.Msg.DocumentId,
					},
				},
			}},
		},
		))
	assert.NoError(t, err)

	// check if stream is open
	for watchResp.Receive() {
		resp := watchResp.Msg()
		assert.NotNil(t, resp)
		break
	}

	// TODO(krapie): find a way to set timeout for stream
	//// wait for MaxConnectionAge + MaxConnectionAgeGrace
	//time.Sleep(helper.RPCMaxConnectionAge + helper.RPCMaxConnectionAgeGrace)
	//
	//// check if stream has closed by server (EOF)
	//_ = watchResp.Msg()
	//assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	//assert.Contains(t, err.Error(), "EOF")
}

// RunWatchDocumentActorMismatchTest verifies that Watch rejects a declared
// actor_id that is not the authenticated client's own stable actor, while
// accepting the client's own actor.
func RunWatchDocumentActorMismatchTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
) {
	ctx := context.Background()

	// Two distinct clients: A watches; B's actor is the spoof target.
	respA, err := testClient.ActivateClient(
		ctx, connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name() + "-a"}))
	assert.NoError(t, err)
	respB, err := testClient.ActivateClient(
		ctx, connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name() + "-b"}))
	assert.NoError(t, err)
	assert.NotEqual(t, respA.Msg.ActorId, respB.Msg.ActorId)

	resPack, err := testClient.AttachDocument(
		ctx, connect.NewRequest(&api.AttachDocumentRequest{
			ClientId: respA.Msg.ClientId,
			ChangePack: &api.ChangePack{
				DocumentKey: helper.TestKey(t).String(),
				Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
			},
		}))
	assert.NoError(t, err)

	docResources := []*api.ResourceDescriptor{{
		Resource: &api.ResourceDescriptor_Document{
			Document: &api.DocumentDescriptor{DocumentId: resPack.Msg.DocumentId},
		},
	}}

	// 01. A declares B's actor -> rejected with ErrActorMismatch.
	spoof, err := testClient.Watch(ctx, connect.NewRequest(&api.WatchRequest{
		ClientId:  respA.Msg.ClientId,
		ActorId:   respB.Msg.ActorId,
		Resources: docResources,
	}))
	assert.NoError(t, err)
	assert.False(t, spoof.Receive())
	assert.Equal(t, "ErrActorMismatch", converter.ErrorCodeOf(spoof.Err()))

	// 02. A declares its own actor -> accepted.
	own, err := testClient.Watch(ctx, connect.NewRequest(&api.WatchRequest{
		ClientId:  respA.Msg.ClientId,
		ActorId:   respA.Msg.ActorId,
		Resources: docResources,
	}))
	assert.NoError(t, err)
	assert.True(t, own.Receive())
	assert.NotNil(t, own.Msg())
}

// RunWatchResourceRejectionTest verifies that Watch rejects a request it
// cannot serve in full, through the RPC rather than through the helper that
// implements the check.
//
// The rejection has to reach the client as a status. Accepting the request and
// then ending the stream would look the same from the handler's side and
// entirely different from the client's: an empty initialization followed by a
// close, which reads as an unexpected termination and is retried.
func RunWatchResourceRejectionTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
) {
	ctx := context.Background()

	resp, err := testClient.ActivateClient(
		ctx, connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}))
	assert.NoError(t, err)

	resPack, err := testClient.AttachDocument(
		ctx, connect.NewRequest(&api.AttachDocumentRequest{
			ClientId: resp.Msg.ClientId,
			ChangePack: &api.ChangePack{
				DocumentKey: helper.TestKey(t).String(),
				Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
			},
		}))
	assert.NoError(t, err)

	validDesc := &api.ResourceDescriptor{
		Resource: &api.ResourceDescriptor_Document{
			Document: &api.DocumentDescriptor{DocumentId: resPack.Msg.DocumentId},
		},
	}

	// One descriptor over the server's maxWatchResources, which the proto
	// documents as the upper bound of the resources field.
	oversized := make([]*api.ResourceDescriptor, 101)
	for i := range oversized {
		oversized[i] = validDesc
	}

	tests := []struct {
		name      string
		resources []*api.ResourceDescriptor
		code      string
	}{
		{"no resource at all", nil, "ErrNoResources"},
		{"a descriptor naming no resource", []*api.ResourceDescriptor{{}}, "ErrUnsupportedResource"},
		{
			"a descriptor naming no resource beside a valid one",
			[]*api.ResourceDescriptor{validDesc, {}},
			"ErrUnsupportedResource",
		},
		{"more resources than the server accepts", oversized, "ErrTooManyResources"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stream, err := testClient.Watch(ctx, connect.NewRequest(&api.WatchRequest{
				ClientId:  resp.Msg.ClientId,
				Resources: tc.resources,
			}))
			assert.NoError(t, err)

			assert.False(t, stream.Receive())
			assert.Equal(t, tc.code, converter.ErrorCodeOf(stream.Err()))
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(stream.Err()))
		})
	}
}

// RunMaxSubscribersPerDocumentConcurrencyTest runs the MaxSubscribersPerDocument test.
func RunMaxSubscribersPerDocumentConcurrencyTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
	testAdminClient v1connect.AdminServiceClient,
	testAdminAuthInterceptor *admin.AuthInterceptor,
) {
	testCount := 100

	// 00. log in to admin
	resp, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		},
		))
	assert.NoError(t, err)
	testAdminAuthInterceptor.SetToken(resp.Msg.Token)

	// 01. update project to set max subscribers per document
	maxSubscribersPerDocument := int32(testCount / 2)
	updateResp, err := testAdminClient.UpdateProject(
		context.Background(),
		connect.NewRequest(&api.UpdateProjectRequest{
			Id: "000000000000000000000000",
			Fields: &api.UpdatableProjectFields{
				MaxSubscribersPerDocument: &wrapperspb.Int32Value{Value: maxSubscribersPerDocument},
			},
		},
		))
	defer func() {
		resp, err := testAdminClient.UpdateProject(
			context.Background(),
			connect.NewRequest(&api.UpdateProjectRequest{
				Id: "000000000000000000000000",
				Fields: &api.UpdatableProjectFields{
					MaxSubscribersPerDocument: &wrapperspb.Int32Value{Value: 0},
				},
			},
			))
		assert.NoError(t, err)
		assert.Equal(t, int32(0), resp.Msg.Project.MaxSubscribersPerDocument)
		// evict project cache
		gotime.Sleep(gotime.Second * 6)

	}()
	assert.NoError(t, err)
	assert.Equal(t, maxSubscribersPerDocument, updateResp.Msg.Project.MaxSubscribersPerDocument)

	// 02. evict project cache
	gotime.Sleep(gotime.Second * 6)

	// 03. activate clients
	clientIds := make([]string, testCount)
	for i := range testCount {
		activateResp, err := testClient.ActivateClient(
			context.Background(),
			connect.NewRequest(&api.ActivateClientRequest{ClientKey: fmt.Sprintf("%s-%d", t.Name(), i)}))
		assert.NoError(t, err)
		clientIds[i] = activateResp.Msg.ClientId
	}

	// 04. client attach with document
	docKey := helper.TestKey(t).String()
	var successCount atomic.Int32
	var wg sync.WaitGroup
	for _, id := range clientIds {
		wg.Go(func() {
			resPack, err := testClient.AttachDocument(
				context.Background(),
				connect.NewRequest(&api.AttachDocumentRequest{
					ClientId: id,
					ChangePack: &api.ChangePack{
						DocumentKey: docKey,
						Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
					},
				},
				))
			assert.NoError(t, err)

			watchResp, err := testClient.Watch(
				context.Background(),
				connect.NewRequest(&api.WatchRequest{
					ClientId: id,
					Resources: []*api.ResourceDescriptor{{
						Resource: &api.ResourceDescriptor_Document{
							Document: &api.DocumentDescriptor{
								DocumentId: resPack.Msg.DocumentId,
							},
						},
					}},
				},
				))
			assert.NoError(t, err)

			// check if stream is open
			for watchResp.Receive() {
				resp := watchResp.Msg()
				assert.NotNil(t, resp)
				successCount.Add(1)
				break
			}
		})
	}
	wg.Wait()

	assert.Equal(t, int32(testCount/2), successCount.Load())
}

// RunMaxAttachmentsPerDocumentConcurrencyTest runs the MaxAttachmentsPerDocument test.
func RunMaxAttachmentsPerDocumentConcurrencyTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
	testAdminClient v1connect.AdminServiceClient,
	testAdminAuthInterceptor *admin.AuthInterceptor,
) {
	testCount := 100

	// 00. log in to admin
	resp, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		},
		))
	assert.NoError(t, err)
	testAdminAuthInterceptor.SetToken(resp.Msg.Token)

	// 01. update project to set max attachments per document
	maxAttachmentsPerDocument := int32(testCount / 2)
	updateResp, err := testAdminClient.UpdateProject(
		context.Background(),
		connect.NewRequest(&api.UpdateProjectRequest{
			Id: "000000000000000000000000",
			Fields: &api.UpdatableProjectFields{
				MaxAttachmentsPerDocument: &wrapperspb.Int32Value{Value: maxAttachmentsPerDocument},
			},
		},
		))
	defer func() {
		resp, err := testAdminClient.UpdateProject(
			context.Background(),
			connect.NewRequest(&api.UpdateProjectRequest{
				Id: "000000000000000000000000",
				Fields: &api.UpdatableProjectFields{
					MaxAttachmentsPerDocument: &wrapperspb.Int32Value{Value: 0},
				},
			},
			))
		assert.NoError(t, err)
		assert.Equal(t, int32(0), resp.Msg.Project.MaxAttachmentsPerDocument)
		// evict project cache
		gotime.Sleep(gotime.Second * 6)
	}()
	assert.NoError(t, err)
	assert.Equal(t, maxAttachmentsPerDocument, updateResp.Msg.Project.MaxAttachmentsPerDocument)

	// 02. evict project cache
	gotime.Sleep(gotime.Second * 6)

	// 03. activate clients
	clientIds := make([]string, testCount)
	for i := range testCount {
		activateResp, err := testClient.ActivateClient(
			context.Background(),
			connect.NewRequest(&api.ActivateClientRequest{ClientKey: fmt.Sprintf("%s-%d", t.Name(), i)}))
		assert.NoError(t, err)
		clientIds[i] = activateResp.Msg.ClientId
	}

	// 04. client attach with document
	docKey := helper.TestKey(t).String()
	var successCount, failCount atomic.Int32
	var wg sync.WaitGroup
	for _, id := range clientIds {
		wg.Go(func() {
			_, err := testClient.AttachDocument(
				context.Background(),
				connect.NewRequest(&api.AttachDocumentRequest{
					ClientId: id,
					ChangePack: &api.ChangePack{
						DocumentKey: docKey,
						Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
					},
				},
				))
			if err == nil {
				successCount.Add(1)
			} else {
				failCount.Add(1)
			}
		})
	}
	wg.Wait()

	assert.Equal(t, int32(testCount/2), successCount.Load())
	assert.Equal(t, int32(testCount/2), failCount.Load())
}

// RunAdminSignUpTest runs the SignUp test in admin.
func RunAdminSignUpTest(
	t *testing.T,
	testAdminClient v1connect.AdminServiceClient,
) {
	adminUser := helper.TestSlugName(t)
	adminPassword := helper.AdminPasswordForSignUp

	_, err := testAdminClient.SignUp(
		context.Background(),
		connect.NewRequest(&api.SignUpRequest{
			Username: adminUser,
			Password: adminPassword,
		},
		))
	assert.NoError(t, err)

	// try to sign up with existing username
	_, err = testAdminClient.SignUp(
		context.Background(),
		connect.NewRequest(&api.SignUpRequest{
			Username: adminUser,
			Password: adminPassword,
		},
		))
	assert.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(err))
	assert.Equal(t, database.ErrUserAlreadyExists.Code(), converter.ErrorCodeOf(err))
}

// RunAdminLoginTest runs the Admin Login test.
func RunAdminLoginTest(
	t *testing.T,
	testAdminClient v1connect.AdminServiceClient,
) {
	_, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		},
		))
	assert.NoError(t, err)

	// try to log in with invalid password
	_, err = testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: invalidSlugName,
		},
		))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	assert.Equal(t, database.ErrMismatchedPassword.Code(), converter.ErrorCodeOf(err))
}

// RunAdminDeleteAccountTest runs the admin delete user test.
func RunAdminDeleteAccountTest(
	t *testing.T,
	testAdminClient v1connect.AdminServiceClient,
) {
	adminUser := helper.TestSlugName(t)
	adminPassword := helper.AdminPasswordForSignUp

	_, err := testAdminClient.SignUp(
		context.Background(),
		connect.NewRequest(&api.SignUpRequest{
			Username: adminUser,
			Password: adminPassword,
		},
		))
	assert.NoError(t, err)

	_, err = testAdminClient.DeleteAccount(
		context.Background(),
		connect.NewRequest(&api.DeleteAccountRequest{
			Username: adminUser,
			Password: adminPassword,
		},
		))
	assert.NoError(t, err)

	// try to delete user with not existing username
	_, err = testAdminClient.DeleteAccount(
		context.Background(),
		connect.NewRequest(&api.DeleteAccountRequest{
			Username: adminUser,
			Password: adminPassword,
		},
		))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Equal(t, database.ErrUserNotFound.Code(), converter.ErrorCodeOf(err))
}

// RunAdminChangePasswordTest runs the admin change password user test.
func RunAdminChangePasswordTest(
	t *testing.T,
	testAdminClient v1connect.AdminServiceClient,
) {
	adminUser := helper.TestSlugName(t)
	adminPassword := helper.AdminPasswordForSignUp

	_, err := testAdminClient.SignUp(
		context.Background(),
		connect.NewRequest(&api.SignUpRequest{
			Username: adminUser,
			Password: adminPassword,
		},
		))
	assert.NoError(t, err)

	_, err = testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: adminUser,
			Password: adminPassword,
		},
		))
	assert.NoError(t, err)

	newAdminPassword := helper.AdminPassword + "12345!"
	_, err = testAdminClient.ChangePassword(
		context.Background(),
		connect.NewRequest(&api.ChangePasswordRequest{
			Username:        adminUser,
			CurrentPassword: adminPassword,
			NewPassword:     newAdminPassword,
		},
		))
	assert.NoError(t, err)

	// log in fail when try to log in with old password
	_, err = testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: adminUser,
			Password: adminPassword,
		},
		))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	assert.Equal(t, database.ErrMismatchedPassword.Code(), converter.ErrorCodeOf(err))

	_, err = testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: adminUser,
			Password: newAdminPassword,
		},
		))
	assert.NoError(t, err)

	// try to change password with invalid password
	_, err = testAdminClient.ChangePassword(
		context.Background(),
		connect.NewRequest(&api.ChangePasswordRequest{
			Username:        adminUser,
			CurrentPassword: adminPassword,
			NewPassword:     invalidSlugName,
		},
		))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// RunAdminCreateProjectTest runs the CreateProject test in admin.
func RunAdminCreateProjectTest(
	t *testing.T,
	testAdminClient v1connect.AdminServiceClient,
	testAdminAuthInterceptor *admin.AuthInterceptor,
) {
	projectName := helper.TestSlugName(t)

	resp, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		},
		))
	assert.NoError(t, err)

	testAdminAuthInterceptor.SetToken(resp.Msg.Token)

	resp2, err := testAdminClient.CreateProject(
		context.Background(),
		connect.NewRequest(&api.CreateProjectRequest{
			Name: projectName,
		},
		))
	assert.NoError(t, err)
	project := converter.FromProject(resp2.Msg.Project)
	assert.Equal(t, projectName, project.Name)
	assert.Empty(t, project.AuthWebhookURL)
	assert.Equal(t, database.DefaultAuthWebhookMaxRetries, project.AuthWebhookMaxRetries)
	assert.Equal(t, database.DefaultAuthWebhookMinWaitInterval.String(), project.AuthWebhookMinWaitInterval)
	assert.Equal(t, database.DefaultAuthWebhookMaxWaitInterval.String(), project.AuthWebhookMaxWaitInterval)
	assert.Equal(t, database.DefaultAuthWebhookRequestTimeout.String(), project.AuthWebhookRequestTimeout)
	assert.Empty(t, project.EventWebhookURL)
	assert.Equal(t, database.DefaultEventWebhookMaxRetries, project.EventWebhookMaxRetries)
	assert.Equal(t, database.DefaultEventWebhookMinWaitInterval.String(), project.EventWebhookMinWaitInterval)
	assert.Equal(t, database.DefaultEventWebhookMaxWaitInterval.String(), project.EventWebhookMaxWaitInterval)
	assert.Equal(t, database.DefaultEventWebhookRequestTimeout.String(), project.EventWebhookRequestTimeout)
	assert.Equal(t, database.DefaultClientDeactivateThreshold.String(), project.ClientDeactivateThreshold)
	assert.Equal(t, database.DefaultSnapshotThreshold, project.SnapshotThreshold)
	assert.Equal(t, database.DefaultSnapshotInterval, project.SnapshotInterval)
	assert.Equal(t, 0, project.MaxAttachmentsPerDocument)
	assert.Equal(t, 0, project.MaxSubscribersPerDocument)

	// try to create project with existing name
	_, err = testAdminClient.CreateProject(
		context.Background(),
		connect.NewRequest(&api.CreateProjectRequest{
			Name: projectName,
		},
		))
	assert.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(err))
	assert.Equal(t, database.ErrProjectAlreadyExists.Code(), converter.ErrorCodeOf(err))
}

// RunAdminListProjectsTest runs the ListProjects test in admin.
func RunAdminListProjectsTest(
	t *testing.T,
	testAdminClient v1connect.AdminServiceClient,
	testAdminAuthInterceptor *admin.AuthInterceptor,
) {
	resp, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		},
		))
	assert.NoError(t, err)

	testAdminAuthInterceptor.SetToken(resp.Msg.Token)

	_, err = testAdminClient.CreateProject(
		context.Background(),
		connect.NewRequest(&api.CreateProjectRequest{
			Name: helper.TestSlugName(t),
		},
		))
	assert.NoError(t, err)

	_, err = testAdminClient.ListProjects(
		context.Background(),
		connect.NewRequest(&api.ListProjectsRequest{}))
	assert.NoError(t, err)
}

// RunAdminGetProjectTest runs the GetProject test in admin.
func RunAdminGetProjectTest(
	t *testing.T,
	testAdminClient v1connect.AdminServiceClient,
	testAdminAuthInterceptor *admin.AuthInterceptor,
) {
	projectName := helper.TestSlugName(t)

	resp, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		},
		))
	assert.NoError(t, err)

	testAdminAuthInterceptor.SetToken(resp.Msg.Token)

	_, err = testAdminClient.CreateProject(
		context.Background(),
		connect.NewRequest(&api.CreateProjectRequest{
			Name: projectName,
		},
		))
	assert.NoError(t, err)

	_, err = testAdminClient.GetProject(
		context.Background(),
		connect.NewRequest(&api.GetProjectRequest{
			Name: projectName,
		},
		))
	assert.NoError(t, err)

	// try to get project with non-existing name
	_, err = testAdminClient.GetProject(
		context.Background(),
		connect.NewRequest(&api.GetProjectRequest{
			Name: invalidSlugName,
		},
		))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Equal(t, database.ErrProjectNotFound.Code(), converter.ErrorCodeOf(err))
}

// RunAdminUpdateProjectTest runs the UpdateProject test in admin.
func RunAdminUpdateProjectTest(
	t *testing.T,
	testAdminClient v1connect.AdminServiceClient,
	testAdminAuthInterceptor *admin.AuthInterceptor,
) {
	projectName := helper.TestSlugName(t)

	resp, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		},
		))
	assert.NoError(t, err)

	testAdminAuthInterceptor.SetToken(resp.Msg.Token)

	createResp, err := testAdminClient.CreateProject(
		context.Background(),
		connect.NewRequest(&api.CreateProjectRequest{
			Name: projectName,
		},
		))
	assert.NoError(t, err)

	_, err = testAdminClient.UpdateProject(
		context.Background(),
		connect.NewRequest(&api.UpdateProjectRequest{
			Id: createResp.Msg.Project.Id,
			Fields: &api.UpdatableProjectFields{
				Name: &wrapperspb.StringValue{Value: "updated"},
			},
		},
		))
	assert.NoError(t, err)

	// try to update project with invalid field
	_, err = testAdminClient.UpdateProject(
		context.Background(),
		connect.NewRequest(&api.UpdateProjectRequest{
			Id: projectName,
			Fields: &api.UpdatableProjectFields{
				Name: &wrapperspb.StringValue{Value: invalidSlugName},
			},
		},
		))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// RunAdminListDocumentsTest runs the ListDocuments test in admin.
func RunAdminListDocumentsTest(
	t *testing.T,
	testAdminClient v1connect.AdminServiceClient,
	testAdminAuthInterceptor *admin.AuthInterceptor,
) {
	resp, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		},
		))
	assert.NoError(t, err)

	testAdminAuthInterceptor.SetToken(resp.Msg.Token)

	resp1, err := testAdminClient.GetProject(
		context.Background(),
		connect.NewRequest(&api.GetProjectRequest{
			Name: defaultProjectName,
		},
		))
	assert.NoError(t, err)

	project := converter.FromProject(resp1.Msg.Project)
	ctx := projects.With(context.Background(), project)

	_, err = testAdminClient.ListDocuments(
		ctx,
		connect.NewRequest(&api.ListDocumentsRequest{}))
	assert.NoError(t, err)
}

// RunAdminGetDocumentTest runs the GetDocument test in admin.
func RunAdminGetDocumentTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
	testAdminClient v1connect.AdminServiceClient,
	testAdminAuthInterceptor *admin.AuthInterceptor,
) {
	testDocumentKey := helper.TestKey(t).String()

	resp, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		},
		))
	assert.NoError(t, err)

	testAdminAuthInterceptor.SetToken(resp.Msg.Token)

	activateResp, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}))
	assert.NoError(t, err)

	packWithNoChanges := &api.ChangePack{
		DocumentKey: testDocumentKey,
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
	}

	_, err = testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	resp1, err := testAdminClient.GetProject(
		context.Background(),
		connect.NewRequest(&api.GetProjectRequest{
			Name: defaultProjectName,
		},
		))
	assert.NoError(t, err)

	project := converter.FromProject(resp1.Msg.Project)
	ctx := projects.With(context.Background(), project)

	_, err = testAdminClient.GetDocument(
		ctx,
		connect.NewRequest(&api.GetDocumentRequest{
			DocumentKey: testDocumentKey,
		},
		))
	assert.NoError(t, err)

	// try to get document with non-existing document name
	_, err = testAdminClient.GetDocument(
		ctx,
		connect.NewRequest(&api.GetDocumentRequest{
			DocumentKey: invalidChangePack.DocumentKey,
		},
		))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Equal(t, database.ErrDocumentNotFound.Code(), converter.ErrorCodeOf(err))
}

// RunAdminGetDocumentsTest runs the GetDocuments test in admin.
func RunAdminGetDocumentsTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
	testAdminClient v1connect.AdminServiceClient,
	testAdminAuthInterceptor *admin.AuthInterceptor,
) {
	testDocumentKey := helper.TestKey(t).String()

	resp, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		},
		))
	assert.NoError(t, err)

	testAdminAuthInterceptor.SetToken(resp.Msg.Token)

	activateResp, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}))
	assert.NoError(t, err)

	packWithNoChanges := &api.ChangePack{
		DocumentKey: testDocumentKey,
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
	}

	_, err = testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	resp1, err := testAdminClient.GetProject(
		context.Background(),
		connect.NewRequest(&api.GetProjectRequest{
			Name: defaultProjectName,
		},
		))
	assert.NoError(t, err)

	project := converter.FromProject(resp1.Msg.Project)
	ctx := projects.With(context.Background(), project)

	resp2, err := testAdminClient.GetDocuments(
		ctx,
		connect.NewRequest(&api.GetDocumentsRequest{
			DocumentKeys:     []string{testDocumentKey},
			IncludeRoot:      true,
			IncludePresences: true,
		},
		))
	assert.NoError(t, err)
	assert.Len(t, resp2.Msg.Documents, 1)

	// try to get document with non-existing document name
	resp3, err := testAdminClient.GetDocuments(
		ctx,
		connect.NewRequest(&api.GetDocumentsRequest{
			DocumentKeys:     []string{invalidChangePack.DocumentKey},
			IncludeRoot:      true,
			IncludePresences: true,
		},
		))
	assert.NoError(t, err)
	assert.Len(t, resp3.Msg.Documents, 0)

	// try to get documents with as many keys as the limit allows
	keys := make([]string, helper.MaxGetDocumentsKeys)
	for i := range keys {
		keys[i] = fmt.Sprintf("%s-%d", testDocumentKey, i)
	}
	resp4, err := testAdminClient.GetDocuments(
		ctx,
		connect.NewRequest(&api.GetDocumentsRequest{
			DocumentKeys:     keys,
			IncludePresences: true,
		},
		))
	assert.NoError(t, err)
	assert.Len(t, resp4.Msg.Documents, 0)

	// try to get documents with more keys than the limit allows
	_, err = testAdminClient.GetDocuments(
		ctx,
		connect.NewRequest(&api.GetDocumentsRequest{
			DocumentKeys:     append(keys, testDocumentKey),
			IncludePresences: true,
		},
		))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, rpc.ErrTooManyDocumentKeys.Code(), converter.ErrorCodeOf(err))

	// the limit does not apply without the root or presences, which cost no
	// cluster RPC
	resp5, err := testAdminClient.GetDocuments(
		ctx,
		connect.NewRequest(&api.GetDocumentsRequest{
			DocumentKeys: append(keys, testDocumentKey),
		},
		))
	assert.NoError(t, err)
	assert.Len(t, resp5.Msg.Documents, 1)
	assert.Equal(t, testDocumentKey, resp5.Msg.Documents[0].Key)
}

// RunAdminListChangesTest runs the ListChanges test in admin.
func RunAdminListChangesTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
	testAdminClient v1connect.AdminServiceClient,
	testAdminAuthInterceptor *admin.AuthInterceptor,
) {
	testDocumentKey := helper.TestKey(t).String()

	resp, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		},
		))
	assert.NoError(t, err)

	testAdminAuthInterceptor.SetToken(resp.Msg.Token)

	activateResp, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}))
	assert.NoError(t, err)

	packWithNoChanges := &api.ChangePack{
		DocumentKey: testDocumentKey,
		Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 0},
	}

	_, err = testClient.AttachDocument(
		context.Background(),
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId:   activateResp.Msg.ClientId,
			ChangePack: packWithNoChanges,
		},
		))
	assert.NoError(t, err)

	resp1, err := testAdminClient.GetProject(
		context.Background(),
		connect.NewRequest(&api.GetProjectRequest{
			Name: defaultProjectName,
		},
		))
	assert.NoError(t, err)

	project := converter.FromProject(resp1.Msg.Project)
	ctx := projects.With(context.Background(), project)

	_, err = testAdminClient.ListChanges(
		ctx,
		connect.NewRequest(&api.ListChangesRequest{
			DocumentKey: testDocumentKey,
		},
		))
	assert.NoError(t, err)

	// try to list changes with non-existing document name
	_, err = testAdminClient.ListChanges(
		ctx,
		connect.NewRequest(&api.ListChangesRequest{
			DocumentKey: invalidChangePack.DocumentKey,
		}),
	)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Equal(t, database.ErrDocumentNotFound.Code(), converter.ErrorCodeOf(err))
}

// RunAdminGetServerVersionTest runs the GetServerVersion test in admin.
func RunAdminGetServerVersionTest(
	t *testing.T,
	testAdminClient v1connect.AdminServiceClient,
) {
	versionResponse, err := testAdminClient.GetServerVersion(
		context.Background(),
		connect.NewRequest(&api.GetServerVersionRequest{}),
	)

	assert.NoError(t, err)
	assert.NotNil(t, versionResponse)

	responseMsg := versionResponse.Msg

	assert.NotEmpty(t, responseMsg.YorkieVersion)
	assert.NotEmpty(t, responseMsg.GoVersion)
	assert.Regexp(t, `^\d+\.\d+\.\d+$`, responseMsg.YorkieVersion)
	assert.Regexp(t, `^go\d+\.\d+(\.\d+)?$`, responseMsg.GoVersion)
}

// RunAdminRotateProjectKeysTest runs the RotateProjectKeys test in admin.
func RunAdminRotateProjectKeysTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
	testAdminClient v1connect.AdminServiceClient,
	testAdminAuthInterceptor *admin.AuthInterceptor,
) {
	// 01. Log in as admin
	resp, err := testAdminClient.LogIn(
		context.Background(),
		connect.NewRequest(&api.LogInRequest{
			Username: helper.AdminUser,
			Password: helper.AdminPassword,
		}),
	)
	assert.NoError(t, err)
	testAdminAuthInterceptor.SetToken(resp.Msg.Token)

	// 02. Create a new project
	projectName := helper.TestSlugName(t)
	createResp, err := testAdminClient.CreateProject(
		context.Background(),
		connect.NewRequest(&api.CreateProjectRequest{
			Name: projectName,
		}),
	)
	assert.NoError(t, err)
	oldPublicKey := createResp.Msg.Project.PublicKey
	oldSecretKey := createResp.Msg.Project.SecretKey

	// 03. Create a client with the old API key
	oldAuthInterceptor := client.NewAuthInterceptor(oldPublicKey, "")
	oldClient := v1connect.NewYorkieServiceClient(
		http.DefaultClient,
		fmt.Sprintf("http://localhost:%d", helper.RPCPort),
		connect.WithInterceptors(oldAuthInterceptor),
	)

	// 04. Activate client with old key (should work)
	_, err = oldClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{
			ClientKey: helper.TestSlugName(t),
		}),
	)
	assert.NoError(t, err)

	// 05. Rotate project keys
	rotateResp, err := testAdminClient.RotateProjectKeys(
		context.Background(),
		connect.NewRequest(&api.RotateProjectKeysRequest{
			Id: createResp.Msg.Project.Id,
		}),
	)
	assert.NoError(t, err)
	assert.NotEqual(t, oldPublicKey, rotateResp.Msg.Project.PublicKey)
	assert.NotEqual(t, oldSecretKey, rotateResp.Msg.Project.SecretKey)

	// 06. Try to activate client with old key (should fail)
	_, err = oldClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{
			ClientKey: helper.TestSlugName(t),
		}),
	)
	assert.Error(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// 07. Create a client with the new API key
	newAuthInterceptor := client.NewAuthInterceptor(rotateResp.Msg.Project.PublicKey, "")
	newClient := v1connect.NewYorkieServiceClient(
		http.DefaultClient,
		fmt.Sprintf("http://localhost:%d", helper.RPCPort),
		connect.WithInterceptors(newAuthInterceptor),
	)

	// 08. Activate client with new key (should work)
	_, err = newClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{
			ClientKey: helper.TestSlugName(t),
		}),
	)
	assert.NoError(t, err)
}

// RunDeactivateClientWithAttachingDocumentTest ensures that even if a client has
// a document in attaching state, deactivation succeeds and the document becomes detached.
func RunDeactivateClientWithAttachingDocumentTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
	be *backend.Backend,
) {
	ctx := context.Background()

	// 01. Activate a client via RPC
	activateResp, err := testClient.ActivateClient(
		ctx,
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}),
	)
	assert.NoError(t, err)

	// 02. Prepare an attaching state via DB
	projectInfo, err := be.DB.FindProjectInfoByID(ctx, database.DefaultProjectID)
	assert.NoError(t, err)

	actorID, err := time.ActorIDFromHex(activateResp.Msg.ClientId)
	assert.NoError(t, err)
	refKey := types.ClientRefKey{
		ProjectID: projectInfo.ID,
		ClientID:  types.IDFromActorID(actorID),
	}

	docKey := helper.TestKey(t)
	docInfo, err := be.DB.FindOrCreateDocInfo(ctx, refKey, docKey, false)
	assert.NoError(t, err)

	_, err = be.DB.TryAttaching(ctx, refKey, docInfo.ID)
	assert.NoError(t, err)

	ci, err := be.DB.FindClientInfoByRefKey(ctx, refKey)
	assert.NoError(t, err)
	if assert.NotNil(t, ci.Documents[docInfo.ID]) {
		assert.Equal(t, database.DocumentAttaching, ci.Documents[docInfo.ID].Status)
	}

	// 03. Deactivate via RPC
	_, err = testClient.DeactivateClient(
		ctx,
		connect.NewRequest(&api.DeactivateClientRequest{ClientId: activateResp.Msg.ClientId, Synchronous: true}),
	)
	assert.NoError(t, err)

	// 04. Verify client is deactivated and doc is detached
	ci2, err := be.DB.FindClientInfoByRefKey(ctx, refKey)
	assert.NoError(t, err)
	assert.Equal(t, database.ClientDeactivated, ci2.Status)
	if assert.NotNil(t, ci2.Documents[docInfo.ID]) {
		assert.Equal(t, database.DocumentDetached, ci2.Documents[docInfo.ID].Status)
	}
}

// RunDeactivateClientWithAttachedDocumentTest ensures that deactivating a client
// that still has an attached document succeeds through the server-side detach path.
// This covers the ClientSeq continuity of the presence-clear change created by
// cluster DetachDocument (must be checkpoint.ClientSeq+1, not +2).
func RunDeactivateClientWithAttachedDocumentTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
	be *backend.Backend,
) {
	ctx := context.Background()

	activateResp, err := testClient.ActivateClient(
		ctx,
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name()}),
	)
	assert.NoError(t, err)

	clientID, err := hex.DecodeString(activateResp.Msg.ClientId)
	assert.NoError(t, err)

	attachResp, err := testClient.AttachDocument(
		ctx,
		connect.NewRequest(&api.AttachDocumentRequest{
			ClientId: activateResp.Msg.ClientId,
			ChangePack: &api.ChangePack{
				DocumentKey: helper.TestKey(t).String(),
				Checkpoint:  &api.Checkpoint{ServerSeq: 0, ClientSeq: 1},
				Changes: []*api.Change{
					{
						Id: &api.ChangeID{
							ClientSeq: 1,
							Lamport:   1,
							ActorId:   clientID,
						},
					},
				},
			},
		}),
	)
	assert.NoError(t, err)

	projectInfo, err := be.DB.FindProjectInfoByID(ctx, database.DefaultProjectID)
	assert.NoError(t, err)

	actorID, err := time.ActorIDFromHex(activateResp.Msg.ClientId)
	assert.NoError(t, err)
	refKey := types.ClientRefKey{
		ProjectID: projectInfo.ID,
		ClientID:  types.IDFromActorID(actorID),
	}
	docID := types.ID(attachResp.Msg.DocumentId)
	docRefKey := types.DocRefKey{
		ProjectID: projectInfo.ID,
		DocID:     docID,
	}

	clientInfo, err := be.DB.FindClientInfoByRefKey(ctx, refKey)
	assert.NoError(t, err)
	if assert.NotNil(t, clientInfo.Documents[docID]) {
		assert.Equal(t, database.DocumentAttached, clientInfo.Documents[docID].Status)
	}
	cpBeforeDeactivate := clientInfo.Checkpoint(docID)

	_, err = testClient.DeactivateClient(
		ctx,
		connect.NewRequest(&api.DeactivateClientRequest{
			ClientId:    activateResp.Msg.ClientId,
			Synchronous: true,
		}),
	)
	assert.NoError(t, err)

	clientInfoAfter, err := be.DB.FindClientInfoByRefKey(ctx, refKey)
	assert.NoError(t, err)
	assert.Equal(t, database.ClientDeactivated, clientInfoAfter.Status)
	if assert.NotNil(t, clientInfoAfter.Documents[docID]) {
		assert.Equal(t, database.DocumentDetached, clientInfoAfter.Documents[docID].Status)
	}

	// Detach resets the client's checkpoint, so assert ClientSeq continuity on
	// the persisted server-built presence-clear change instead.
	docInfo, err := be.DB.FindDocInfoByRefKey(ctx, docRefKey)
	assert.NoError(t, err)
	changes, err := be.DB.FindChangeInfosBetweenServerSeqs(ctx, docRefKey, 1, docInfo.ServerSeq)
	assert.NoError(t, err)
	var latestByActor *database.ChangeInfo
	for _, info := range changes {
		if info.ActorID == types.ID(actorID.String()) {
			latestByActor = info
		}
	}
	if assert.NotNil(t, latestByActor) {
		assert.Equal(t, cpBeforeDeactivate.ClientSeq+1, latestByActor.ClientSeq)
	}
}

// RunAdminGetChannelsTest runs the GetChannels test in admin.
func RunAdminGetChannelsTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
	testAdminClient v1connect.AdminServiceClient,
) {
	testChannelKey := "test-channel-key"

	resp1, err := testAdminClient.GetProject(
		context.Background(),
		connect.NewRequest(&api.GetProjectRequest{
			Name: defaultProjectName,
		},
		))
	assert.NoError(t, err)

	project := converter.FromProject(resp1.Msg.Project)
	ctx := projects.With(context.Background(), project)

	activateResp1, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name() + "1"}))
	assert.NoError(t, err)

	_, err = testClient.AttachChannel(
		context.Background(),
		connect.NewRequest(&api.AttachChannelRequest{
			ClientId:   activateResp1.Msg.ClientId,
			ChannelKey: testChannelKey,
		},
		))
	assert.NoError(t, err)

	resp, err := testAdminClient.GetChannels(
		ctx,
		connect.NewRequest(&api.GetChannelsRequest{
			ChannelKeys:    []string{testChannelKey},
			IncludeSubPath: true,
		}),
	)
	assert.NoError(t, err)
	assert.NotNil(t, resp.Msg.Channels)
	assert.Equal(t, 1, len(resp.Msg.Channels))
	assert.Equal(t, testChannelKey, resp.Msg.Channels[0].Key)
	assert.Equal(t, 1, int(resp.Msg.Channels[0].SessionCount))

	activateResp2, err := testClient.ActivateClient(
		context.Background(),
		connect.NewRequest(&api.ActivateClientRequest{ClientKey: t.Name() + "2"}))
	assert.NoError(t, err)

	_, err = testClient.AttachChannel(
		context.Background(),
		connect.NewRequest(&api.AttachChannelRequest{
			ClientId:   activateResp2.Msg.ClientId,
			ChannelKey: testChannelKey,
		},
		))
	assert.NoError(t, err)

	resp2, err := testAdminClient.GetChannels(
		ctx,
		connect.NewRequest(&api.GetChannelsRequest{
			ChannelKeys:    []string{testChannelKey},
			IncludeSubPath: true,
		}),
	)
	assert.NoError(t, err)
	assert.NotNil(t, resp2.Msg.Channels)
	assert.Equal(t, 1, len(resp2.Msg.Channels))
	assert.Equal(t, testChannelKey, resp2.Msg.Channels[0].Key)
	// Because the session count is cached, it should be 1.
	assert.Equal(t, 1, int(resp2.Msg.Channels[0].SessionCount))
}

// RunAdminGetChannelsMultiPathTest tests GetChannels with multiple channel keys
// that have different first key paths, exercising the fan-out grouping logic.
func RunAdminGetChannelsMultiPathTest(
	t *testing.T,
	testClient v1connect.YorkieServiceClient,
	testAdminClient v1connect.AdminServiceClient,
) {
	resp1, err := testAdminClient.GetProject(
		context.Background(),
		connect.NewRequest(&api.GetProjectRequest{
			Name: defaultProjectName,
		}),
	)
	assert.NoError(t, err)

	project := converter.FromProject(resp1.Msg.Project)
	ctx := projects.With(context.Background(), project)

	t.Run("multiple keys with different first paths", func(t *testing.T) {
		channelKeys := []string{
			"room-1.section-1",
			"room-2.section-1",
			"room-3.section-1",
		}

		for i, channelKey := range channelKeys {
			activateResp, err := testClient.ActivateClient(
				context.Background(),
				connect.NewRequest(&api.ActivateClientRequest{
					ClientKey: fmt.Sprintf("%s-diffpath-%d", t.Name(), i),
				}),
			)
			assert.NoError(t, err)

			_, err = testClient.AttachChannel(
				context.Background(),
				connect.NewRequest(&api.AttachChannelRequest{
					ClientId:   activateResp.Msg.ClientId,
					ChannelKey: channelKey,
				}),
			)
			assert.NoError(t, err)
		}

		resp, err := testAdminClient.GetChannels(
			ctx,
			connect.NewRequest(&api.GetChannelsRequest{
				ChannelKeys:    channelKeys,
				IncludeSubPath: true,
			}),
		)
		assert.NoError(t, err)
		assert.NotNil(t, resp.Msg.Channels)
		assert.Equal(t, 3, len(resp.Msg.Channels))

		channelMap := make(map[string]int32)
		for _, ch := range resp.Msg.Channels {
			channelMap[ch.Key] = ch.SessionCount
		}
		for _, ck := range channelKeys {
			count, ok := channelMap[ck]
			assert.True(t, ok, "channel %s should be in response", ck)
			assert.Equal(t, int32(1), count, "channel %s should have session count 1", ck)
		}
	})

	t.Run("multiple keys with same first path", func(t *testing.T) {
		channelKeys := []string{
			"room-4.section-1",
			"room-4.section-2",
			"room-4.section-3",
		}

		for i, channelKey := range channelKeys {
			activateResp, err := testClient.ActivateClient(
				context.Background(),
				connect.NewRequest(&api.ActivateClientRequest{
					ClientKey: fmt.Sprintf("%s-samepath-%d", t.Name(), i),
				}),
			)
			assert.NoError(t, err)

			_, err = testClient.AttachChannel(
				context.Background(),
				connect.NewRequest(&api.AttachChannelRequest{
					ClientId:   activateResp.Msg.ClientId,
					ChannelKey: channelKey,
				}),
			)
			assert.NoError(t, err)
		}

		resp, err := testAdminClient.GetChannels(
			ctx,
			connect.NewRequest(&api.GetChannelsRequest{
				ChannelKeys:    channelKeys,
				IncludeSubPath: true,
			}),
		)
		assert.NoError(t, err)
		assert.NotNil(t, resp.Msg.Channels)
		assert.Equal(t, 3, len(resp.Msg.Channels))

		for _, ch := range resp.Msg.Channels {
			assert.Equal(t, int32(1), ch.SessionCount)
		}
	})

	t.Run("mixed first paths with multiple keys each", func(t *testing.T) {
		channelKeys := []string{
			"room-5.section-1",
			"room-5.section-2",
			"room-6.section-1",
			"room-6.section-2",
		}

		for i, channelKey := range channelKeys {
			activateResp, err := testClient.ActivateClient(
				context.Background(),
				connect.NewRequest(&api.ActivateClientRequest{
					ClientKey: fmt.Sprintf("%s-mixed-%d", t.Name(), i),
				}),
			)
			assert.NoError(t, err)

			_, err = testClient.AttachChannel(
				context.Background(),
				connect.NewRequest(&api.AttachChannelRequest{
					ClientId:   activateResp.Msg.ClientId,
					ChannelKey: channelKey,
				}),
			)
			assert.NoError(t, err)
		}

		resp, err := testAdminClient.GetChannels(
			ctx,
			connect.NewRequest(&api.GetChannelsRequest{
				ChannelKeys:    channelKeys,
				IncludeSubPath: true,
			}),
		)
		assert.NoError(t, err)
		assert.NotNil(t, resp.Msg.Channels)
		assert.Equal(t, 4, len(resp.Msg.Channels))
	})
}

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

package packs

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"

	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/key"
)

// TestValidateRestoreOps pins that the push path refuses a Tree identity op
// that TreeEdit.Execute would refuse at replay. Push stores changes without
// executing them, so without this gate such a change is stored and then fails
// every later rebuild of the document.
func TestValidateRestoreOps(t *testing.T) {
	actor := actorOf(t, sessionActorHex)
	vv := time.NewVersionVector()
	vv.Set(actor, 10)

	packWith := func(clientSeq uint32, offset int, executedAt int64) *change.Pack {
		at := time.NewTicket(5, 0, actor)
		span := &crdt.TreeRestoreSpan{ID: crdt.NewTreeNodeID(at, offset), NodeType: "p"}
		op := operations.NewRestoreTreeEdit(at, nil, nil, time.NewTicket(executedAt, 0, actor),
			[]*crdt.TreeRestoreSpan{span}, crdt.RestoreModeRestore, nil)
		id := change.NewID(clientSeq, 0, 10, actor, vv)
		changes := []*change.Change{change.New(id, "", []operations.Operation{op}, nil)}
		return change.NewPack(key.Key("doc"), change.InitialCheckpoint, changes, nil, nil)
	}
	assertInvalid := func(t *testing.T, err error) {
		t.Helper()
		assert.Error(t, err)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	}

	assert.NoError(t, validateRestoreOps(change.InitialCheckpoint, packWith(1, 0, 10)))
	assertInvalid(t, validateRestoreOps(change.InitialCheckpoint, packWith(1, -1, 10)))
	assertInvalid(t, validateRestoreOps(change.InitialCheckpoint, packWith(1, 0, 11)))

	// A FlatTree identity op is held to the same bound.
	flatWith := func(start int, executedAt int64) *change.Pack {
		at := time.NewTicket(5, 0, actor)
		pos := crdt.NewRGATreeSplitNodePos(crdt.NewRGATreeSplitNodeID(at, 0), 0)
		span := &crdt.FlatRestoreSpan{CreatedAt: at, Start: start, End: start + 1,
			Value: crdt.NewFlatTokens([]crdt.FlatToken{{Char: 'a'}}, nil)}
		op := operations.NewFlatTreeEdit(at, pos, pos, nil, time.NewTicket(executedAt, 0, actor),
			[]*crdt.FlatRestoreSpan{span}, crdt.RestoreModeRestore, nil)
		id := change.NewID(1, 0, 10, actor, vv)
		changes := []*change.Change{change.New(id, "", []operations.Operation{op}, nil)}
		return change.NewPack(key.Key("doc"), change.InitialCheckpoint, changes, nil, nil)
	}
	assert.NoError(t, validateRestoreOps(change.InitialCheckpoint, flatWith(0, 10)))
	assertInvalid(t, validateRestoreOps(change.InitialCheckpoint, flatWith(-1, 10)))
	assertInvalid(t, validateRestoreOps(change.InitialCheckpoint, flatWith(0, 11)))

	// A change the server already acknowledged is not re-validated, as in
	// validateClientSeqContinuity and validateChangeActors.
	acked := change.InitialCheckpoint.NextClientSeq()
	assert.NoError(t, validateRestoreOps(acked, packWith(1, -1, 10)))
}

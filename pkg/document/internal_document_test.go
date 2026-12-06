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

package document_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// TestInternalDocumentResetPresences pins the contract used by the server
// to enforce disable_presence: ResetPresences must drop every cached
// presence entry so a subsequent serialization carries an empty map.
func TestInternalDocumentResetPresences(t *testing.T) {
	doc := document.New("test-doc")
	assert.NoError(t, doc.Update(func(_ *json.Object, p *presence.Presence) error {
		p.Set("name", "alice")
		return nil
	}))
	assert.NotEmpty(t, doc.AllPresences(), "expected presence to be populated before reset")

	doc.InternalDocumentForTest().ResetPresences()

	assert.Empty(t, doc.AllPresences(),
		"ResetPresences should clear the presence map and online-clients set")
}

// TestApplyChangeErrorNamesChange pins that a stored change the server fails
// to replay is named in the error, so a change log that no longer replays can
// be traced to the change that broke it, and that the cause stays matchable.
func TestApplyChangeErrorNamesChange(t *testing.T) {
	actor, err := time.ActorIDFromHex("000000000000000000000002")
	require.NoError(t, err)

	// A change whose only operation sets a key on an object that does not
	// exist, as stored by the server at serverSeq 7.
	missing := time.NewTicket(100, 0, actor)
	value, err := crdt.NewPrimitive("x", time.NewTicket(101, 0, actor))
	require.NoError(t, err)
	id := change.NewID(1, 7, 101, actor, time.NewVersionVector())
	broken := change.New(id, "", []operations.Operation{
		operations.NewSet(missing, "x", value, value.CreatedAt()),
	}, nil)

	target := document.NewInternalDocument("d")
	err = target.ApplyChangePack(change.NewPack(
		"d", change.InitialCheckpoint, []*change.Change{broken}, nil, nil,
	), false)
	assert.ErrorIs(t, err, operations.ErrNotApplicableDataType)
	assert.ErrorContains(t, err, "apply change serverSeq=7 clientSeq=1 actor="+actor.String())
}

// TestApplyChangeErrorOmitsUnsetServerSeq pins that a change not yet stored,
// such as one a client just pushed, is not reported at server seq 0.
func TestApplyChangeErrorOmitsUnsetServerSeq(t *testing.T) {
	actor, err := time.ActorIDFromHex("000000000000000000000002")
	require.NoError(t, err)

	missing := time.NewTicket(100, 0, actor)
	value, err := crdt.NewPrimitive("x", time.NewTicket(101, 0, actor))
	require.NoError(t, err)
	id := change.NewID(1, change.InitialServerSeq, 101, actor, time.NewVersionVector())
	broken := change.New(id, "", []operations.Operation{
		operations.NewSet(missing, "x", value, value.CreatedAt()),
	}, nil)

	target := document.NewInternalDocument("d")
	err = target.ApplyChangePack(change.NewPack(
		"d", change.InitialCheckpoint, []*change.Change{broken}, nil, nil,
	), false)
	assert.ErrorIs(t, err, operations.ErrNotApplicableDataType)
	assert.ErrorContains(t, err, "apply change clientSeq=1 actor="+actor.String())
	assert.NotContains(t, err.Error(), "serverSeq")
}

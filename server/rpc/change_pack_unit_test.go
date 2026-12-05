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

package rpc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// TestFromChangePackPresenceChangeType checks that a request pack carrying a
// presence change of a type no client sends is refused. The converter decodes
// UNSPECIFIED and DELETE into an empty change for stored rows, and storing
// that from a request would replace the sender's presence with nil.
func TestFromChangePackPresenceChangeType(t *testing.T) {
	packWith := func(pbPresenceChange *api.PresenceChange) *api.ChangePack {
		return &api.ChangePack{
			DocumentKey: "doc",
			Checkpoint:  &api.Checkpoint{},
			Changes: []*api.Change{{
				Id: &api.ChangeID{
					ClientSeq: 1,
					Lamport:   1,
					ActorId:   time.InitialActorID.Bytes(),
				},
				PresenceChange: pbPresenceChange,
			}},
		}
	}

	for _, tc := range []struct {
		desc       string
		changeType api.PresenceChange_ChangeType
	}{
		{"unspecified", api.PresenceChange_CHANGE_TYPE_UNSPECIFIED},
		{"delete", api.PresenceChange_CHANGE_TYPE_DELETE},
	} {
		t.Run(tc.desc+" is refused", func(t *testing.T) {
			_, err := fromChangePack(packWith(&api.PresenceChange{Type: tc.changeType}), false)
			assert.ErrorIs(t, err, converter.ErrUnsupportedPresenceChangeType)
		})
	}

	t.Run("clear is accepted", func(t *testing.T) {
		pack, err := fromChangePack(packWith(&api.PresenceChange{
			Type: api.PresenceChange_CHANGE_TYPE_CLEAR,
		}), false)
		require.NoError(t, err)
		require.Len(t, pack.Changes, 1)
	})

	t.Run("no presence change is accepted", func(t *testing.T) {
		pack, err := fromChangePack(packWith(nil), false)
		require.NoError(t, err)
		require.Len(t, pack.Changes, 1)
	})
}

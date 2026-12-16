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
package packs_test

import (
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yorkie-team/yorkie/api/converter"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/packs"
)

// TestBuildKeepsStoredArraySets: the server builds stored changes into the
// document their producers saw, whatever version recorded them, from seq 0 and
// from a stored snapshot at every seq. v0.7.33 changes hold an ArraySet on a
// moved element, which must keep meaning the element's first slot, so stored
// documents need no migration. See pkg/document/gc_set_fixture_test.go.
func TestBuildKeepsStoredArraySets(t *testing.T) {
	for _, file := range []string{"array_set_v0.7.33.txt", "array_set_lowered.txt"} {
		data, err := os.ReadFile("../../pkg/document/testdata/" + file) //nolint:gosec // a testdata path
		require.NoError(t, err)
		for line := range strings.Lines(string(data)) {
			fields := strings.Fields(line)
			require.Len(t, fields, 4)
			name, want := fields[1], fields[2]
			raw, err := base64.StdEncoding.DecodeString(fields[3])
			require.NoError(t, err)
			pb := &api.ChangePack{}
			require.NoError(t, proto.Unmarshal(raw, pb))

			// snapshotAt 0 builds from seq 0.
			for snapshotAt := range len(pb.Changes) {
				ctx := context.Background()
				be := newMemoryBackend(t)
				clientInfo, err := be.DB.ActivateClient(ctx, database.DefaultProjectID, t.Name(), nil)
				require.NoError(t, err)
				docInfo, err := be.DB.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), key.Key("stored-sets"), false)
				require.NoError(t, err)
				changes, err := converter.FromChanges(pb.Changes)
				require.NoError(t, err)

				if snapshotAt > 0 {
					docInfo = storeChanges(t, be, docInfo, changes[:snapshotAt]...)
					doc, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
					require.NoError(t, err)
					require.NoError(t, be.DB.CreateSnapshotInfo(ctx, docInfo.RefKey(), doc))
					be.Cache.Snapshot.Remove(docInfo.RefKey())
				}
				docInfo = storeChanges(t, be, docInfo, changes[snapshotAt:]...)
				doc, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
				require.NoError(t, err)
				require.Equal(t, want, doc.Marshal(), "%s %s, snapshot at %d", file, name, snapshotAt)
			}
		}
	}
}

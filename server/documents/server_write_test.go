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

package documents_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/document/yson"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/documents"
	"github.com/yorkie-team/yorkie/server/packs"
	"github.com/yorkie-team/yorkie/server/profiling/prometheus"
	"github.com/yorkie-team/yorkie/server/revisions"
	"github.com/yorkie-team/yorkie/test/helper"
)

func newServerWriteBackend(t *testing.T) (*backend.Backend, *types.Project) {
	met, err := prometheus.NewMetrics()
	require.NoError(t, err)
	be, err := backend.New(
		helper.TestBackendConfig(),
		nil,
		helper.TestMembershipConfig(),
		helper.TestHousekeepingConfig(),
		met,
		nil,
		nil,
	)
	require.NoError(t, err)
	// Shutdown deregisters a cluster node the memory database never stored,
	// so its error says nothing about the test.
	t.Cleanup(func() { _ = be.Shutdown() })

	info, err := be.DB.FindProjectInfoByID(context.Background(), database.DefaultProjectID)
	require.NoError(t, err)
	return be, info.ToProject()
}

// newServerWriteDoc creates a document with a client and returns the client
// and the document as stored.
func newServerWriteDoc(
	t *testing.T,
	be *backend.Backend,
	project *types.Project,
) (*database.ClientInfo, *database.DocInfo) {
	ctx := context.Background()
	clientInfo, err := be.DB.ActivateClient(ctx, project.ID, t.Name(), nil)
	require.NoError(t, err)
	docInfo, err := be.DB.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), helper.TestKey(t), false)
	require.NoError(t, err)
	return clientInfo, docInfo
}

func latestDocInfo(t *testing.T, be *backend.Backend, docInfo *database.DocInfo) *database.DocInfo {
	info, err := be.DB.FindDocInfoByRefKey(context.Background(), docInfo.RefKey())
	require.NoError(t, err)
	return info
}

// assertUniqueServerTickets fails when two stored changes in (from, to] were
// both made by the system actor at the same lamport. Their operations then
// carry the same tickets, so two different elements share one identity.
func assertUniqueServerTickets(t *testing.T, be *backend.Backend, refKey types.DocRefKey, from, to int64) {
	changes, err := be.DB.FindChangesBetweenServerSeqs(context.Background(), refKey, from+1, to)
	require.NoError(t, err)

	seen := make(map[int64]int64)
	for _, cn := range changes {
		if cn.ID().ActorID() != time.InitialActorID {
			continue
		}
		lamport := cn.ID().Lamport()
		if seq, ok := seen[lamport]; ok {
			assert.Failf(t, "server writes share tickets",
				"changes at serverSeq %d and %d are both %d@system", seq, cn.ServerSeq(), lamport)
		}
		seen[lamport] = cn.ServerSeq()
	}
}

// assertSnapshotRoundTrip fails when the stored document does not survive a
// snapshot round trip, which is how duplicate tickets lose elements.
func assertSnapshotRoundTrip(t *testing.T, be *backend.Backend, docInfo *database.DocInfo) {
	doc, err := packs.BuildUncollectedDoc(context.Background(), be, docInfo, docInfo.ServerSeq)
	require.NoError(t, err)
	snapshot, err := converter.SnapshotToBytes(doc.RootObject(), doc.AllPresences())
	require.NoError(t, err)
	restored, err := document.NewInternalDocumentFromSnapshot(
		docInfo.Key, docInfo.ServerSeq, doc.Lamport(), doc.VersionVector(), snapshot,
	)
	require.NoError(t, err)
	assert.Equal(t, doc.Marshal(), restored.Marshal())
}

// Two admin updates that read the document at the same head, as the shared
// document lock lets them, must not store two changes with the same tickets.
// The second one is built at a head the first has already moved past.
func TestUpdateDocumentFromStaleHead(t *testing.T) {
	ctx := context.Background()
	be, project := newServerWriteBackend(t)
	_, docInfo := newServerWriteDoc(t, be, project)

	_, err := documents.UpdateDocument(ctx, be, project, docInfo,
		yson.Object{"base": int32(0)}, nil, documents.UpdateModeRootOnly)
	require.NoError(t, err)
	head := latestDocInfo(t, be, docInfo)

	for _, k := range []string{"a", "b"} {
		_, err := documents.UpdateDocument(ctx, be, project, head.DeepCopy(),
			yson.Object{k: yson.Object{"x": int32(1)}}, nil, documents.UpdateModeRootOnly)
		require.NoError(t, err)
	}

	final := latestDocInfo(t, be, docInfo)
	assert.Equal(t, head.ServerSeq+2, final.ServerSeq)
	assertUniqueServerTickets(t, be, docInfo.RefKey(), head.ServerSeq, final.ServerSeq)
	assertSnapshotRoundTrip(t, be, final)
}

// Admin updates and revision restores running at once, each reading the
// document the way its RPC does, must all land with distinct tickets.
func TestConcurrentServerWrites(t *testing.T) {
	ctx := context.Background()
	be, project := newServerWriteBackend(t)
	_, docInfo := newServerWriteDoc(t, be, project)
	refKey := docInfo.RefKey()

	_, err := documents.UpdateDocument(ctx, be, project, docInfo,
		yson.Object{"base": yson.Object{"x": int32(0)}}, nil, documents.UpdateModeRootOnly)
	require.NoError(t, err)
	revision, err := revisions.Create(ctx, be, refKey, "base", "")
	require.NoError(t, err)
	head := latestDocInfo(t, be, docInfo)

	const writers = 4
	start := make(chan struct{})
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			<-start
			if i%2 == 1 {
				errs[i] = revisions.Restore(ctx, be, project, refKey, revision.ID)
				return
			}
			info, err := be.DB.FindDocInfoByRefKey(ctx, refKey)
			if err != nil {
				errs[i] = err
				return
			}
			root := yson.Object{fmt.Sprintf("w%d", i): yson.Object{"x": int32(i)}}
			_, errs[i] = documents.UpdateDocument(ctx, be, project, info, root, nil, documents.UpdateModeRootOnly)
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		assert.NoError(t, err, "writer %d", i)
	}

	final := latestDocInfo(t, be, docInfo)
	assert.Equal(t, head.ServerSeq+writers, final.ServerSeq)
	assertUniqueServerTickets(t, be, refKey, head.ServerSeq, final.ServerSeq)
	assertSnapshotRoundTrip(t, be, final)
}

// A compaction that lands between the build and the push of a server write
// moves the document to a new epoch. The write must be rebuilt there, not
// dropped while its caller reports success.
func TestServerWriteAcrossCompaction(t *testing.T) {
	ctx := context.Background()
	be, project := newServerWriteBackend(t)
	_, docInfo := newServerWriteDoc(t, be, project)

	_, err := documents.UpdateDocument(ctx, be, project, docInfo,
		yson.Object{"base": int32(0)}, nil, documents.UpdateModeRootOnly)
	require.NoError(t, err)
	head := latestDocInfo(t, be, docInfo)

	attempts := 0
	_, err = packs.WriteAsServer(ctx, be, project, head.DeepCopy(), func(doc *document.Document) error {
		attempts++
		if err := doc.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetInteger("kept", 1)
			return nil
		}); err != nil {
			return err
		}
		if attempts > 1 {
			return nil
		}
		return packs.Compact(ctx, be, project.ID, latestDocInfo(t, be, docInfo), true)
	})
	require.NoError(t, err)
	assert.Equal(t, 2, attempts)

	final := latestDocInfo(t, be, docInfo)
	assert.Equal(t, head.Epoch+1, final.Epoch)
	built, err := packs.BuildUncollectedDoc(ctx, be, final, final.ServerSeq)
	require.NoError(t, err)
	assert.Equal(t, `{"base":0,"kept":1}`, built.Marshal())
}

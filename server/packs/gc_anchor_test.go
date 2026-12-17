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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/packs"
	"github.com/yorkie-team/yorkie/server/profiling/prometheus"
	"github.com/yorkie-team/yorkie/test/helper"
)

// tombstoneAnchorChanges returns the changes of yorkie#2443 in their
// smallest form: A creates ["x","y"] and removes "y", then B appends "z"
// after the tombstone of "y". B had seen the removal but had not purged
// "y", as SDKs before the producer rule do, so its change anchors on a node
// that the minimum version vector already covers.
func tombstoneAnchorChanges(t *testing.T, docKey key.Key) []*change.Change {
	actorA, err := time.ActorIDFromHex("0000000000000000000000aa")
	assert.NoError(t, err)
	actorB, err := time.ActorIDFromHex("0000000000000000000000bb")
	assert.NoError(t, err)

	docA := document.New(docKey)
	docA.SetActor(actorA)
	assert.NoError(t, docA.Update(func(r *json.Object, p *presence.Presence) error {
		r.SetNewArray("list").AddString("x", "y")
		return nil
	}))
	list := docA.Root().GetArray("list")
	listCreatedAt, yCreatedAt := list.CreatedAt(), list.Get(1).CreatedAt()
	assert.NoError(t, docA.Update(func(r *json.Object, p *presence.Presence) error {
		r.GetArray("list").Delete(1)
		return nil
	}))
	changes := docA.CreateChangePack().Changes
	assert.Len(t, changes, 2)

	lamport := changes[1].ID().Lamport() + 1
	vector := time.NewVersionVector()
	vector.Set(actorA, changes[1].ID().Lamport())
	vector.Set(actorB, lamport)
	ticket := time.NewTicket(lamport, 1, actorB)
	z, err := crdt.NewPrimitive("z", ticket)
	assert.NoError(t, err)
	appendZ := change.New(
		change.NewID(1, change.InitialServerSeq, lamport, actorB, vector),
		"",
		[]operations.Operation{operations.NewAdd(listCreatedAt, yCreatedAt, z, ticket)},
		nil,
	)

	return append(changes, appendZ)
}

func newMemoryBackend(t *testing.T) *backend.Backend {
	met, err := prometheus.NewMetrics()
	assert.NoError(t, err)
	be, err := backend.New(
		helper.TestBackendConfig(),
		nil,
		helper.TestMembershipConfig(),
		helper.TestHousekeepingConfig(),
		met, nil, nil,
	)
	assert.NoError(t, err)
	// The backend is never started, so only release what New allocated.
	t.Cleanup(func() { _ = be.Shutdown() })

	return be
}

// rebuilds returns how many times a base was dropped for the reason.
func rebuilds(t *testing.T, be *backend.Backend, reason string) int {
	families, err := be.Metrics.Registry().Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "yorkie_snapshot_rebuilds_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			if metric.GetLabel()[0].GetValue() == reason {
				return int(metric.GetCounter().GetValue())
			}
		}
	}
	return 0
}

// storeChanges stores the given changes as pushed, bypassing PushPull.
func storeChanges(
	t *testing.T,
	be *backend.Backend,
	docInfo *database.DocInfo,
	changes ...*change.Change,
) *database.DocInfo {
	ctx := context.Background()
	for _, c := range changes {
		info, err := database.NewFromChange(docInfo.RefKey(), c)
		assert.NoError(t, err)
		docInfo, _, err = be.DB.CreateChangeInfos(
			ctx, docInfo.RefKey(), change.InitialCheckpoint, []*database.ChangeInfo{info}, false,
		)
		assert.NoError(t, err)
	}

	return docInfo
}

// gapDB reads stored changes as the MongoDB backend does once its per-node
// presence cache no longer holds them: a presence-only change takes a server
// seq but is not stored, so the stored changes have server_seq gaps.
type gapDB struct {
	database.Database
}

func (d *gapDB) FindChangeInfosBetweenServerSeqs(
	ctx context.Context,
	docRefKey types.DocRefKey,
	from, to int64,
) ([]*database.ChangeInfo, error) {
	infos, err := d.Database.FindChangeInfosBetweenServerSeqs(ctx, docRefKey, from, to)
	if err != nil {
		return nil, err
	}
	var stored []*database.ChangeInfo
	for _, info := range infos {
		if !info.PresenceOnly() {
			stored = append(stored, info)
		}
	}
	return stored, nil
}

func (d *gapDB) FindChangesBetweenServerSeqs(
	ctx context.Context,
	docRefKey types.DocRefKey,
	from, to int64,
) ([]*change.Change, error) {
	infos, err := d.FindChangeInfosBetweenServerSeqs(ctx, docRefKey, from, to)
	if err != nil {
		return nil, err
	}
	var changes []*change.Change
	for _, info := range infos {
		c, err := info.ToChange()
		if err != nil {
			return nil, err
		}
		changes = append(changes, c)
	}
	return changes, nil
}

// presenceOnlyChanges returns n presence-only changes of a third client.
func presenceOnlyChanges(t *testing.T, n int) []*change.Change {
	actorC, err := time.ActorIDFromHex("0000000000000000000000cc")
	assert.NoError(t, err)
	var changes []*change.Change
	for i := 1; i <= n; i++ {
		vector := time.NewVersionVector()
		vector.Set(actorC, int64(i))
		changes = append(changes, change.New(
			change.NewID(uint32(i), change.InitialServerSeq, int64(i), actorC, vector),
			"",
			nil,
			&presence.Change{ChangeType: presence.Put, Presence: presence.Data{"cursor": "1"}},
		))
	}
	return changes
}

func TestBuildSurvivesStoredTombstoneAnchors(t *testing.T) {
	const expected = `{"list":["x","z"]}`

	setup := func(t *testing.T) (*backend.Backend, *database.DocInfo, []*change.Change) {
		ctx := context.Background()
		be := newMemoryBackend(t)
		clientInfo, err := be.DB.ActivateClient(ctx, database.DefaultProjectID, t.Name(), nil)
		assert.NoError(t, err)
		docInfo, err := be.DB.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), helper.TestKey(t), false)
		assert.NoError(t, err)
		return be, docInfo, tombstoneAnchorChanges(t, docInfo.Key)
	}

	t.Run("build on a cached document test", func(t *testing.T) {
		ctx := context.Background()
		be, docInfo, changes := setup(t)

		// 01. Build after the removal. No client row holds the vector back,
		// so the build purges "y" from the cached document.
		docInfo = storeChanges(t, be, docInfo, changes[:2]...)
		_, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		assert.NoError(t, err)

		// 02. The append anchored on the tombstone cannot apply there, so the
		// document is rebuilt from what is stored.
		docInfo = storeChanges(t, be, docInfo, changes[2])
		doc, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		assert.Equal(t, expected, doc.Marshal())
		assert.Equal(t, 0, doc.GarbageLen())
		assert.Equal(t, 1, rebuilds(t, be, prometheus.SnapshotRebuildCache))

		// 03. A document the server edits as a producer is still collected.
		producer, err := packs.BuildDocForCheckpoint(ctx, be, docInfo, change.Checkpoint{
			ServerSeq: docInfo.ServerSeq,
		}, time.InitialActorID)
		require.NoError(t, err)
		assert.Equal(t, expected, producer.Marshal())
		assert.Equal(t, 0, producer.GarbageLen())
	})

	t.Run("build on a collected stored snapshot test", func(t *testing.T) {
		ctx := context.Background()
		be, docInfo, changes := setup(t)

		// 01. Store a snapshot collected after the removal, as servers
		// before v0.6.13 did, and drop the cache so builds read it.
		docInfo = storeChanges(t, be, docInfo, changes[:2]...)
		doc, err := packs.BuildUncollectedDoc(ctx, be, docInfo, docInfo.ServerSeq)
		assert.NoError(t, err)
		purged, err := doc.GarbageCollect(doc.VersionVector())
		assert.NoError(t, err)
		assert.Equal(t, 1, purged)
		assert.NoError(t, be.DB.CreateSnapshotInfo(ctx, docInfo.RefKey(), doc))
		be.Cache.Snapshot.Remove(docInfo.RefKey())

		// 02. The build falls back to serverSeq 0.
		docInfo = storeChanges(t, be, docInfo, changes[2])
		doc, err = packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		assert.Equal(t, expected, doc.Marshal())

		// 03. So does storing the next snapshot.
		be.Cache.Snapshot.Remove(docInfo.RefKey())
		require.NoError(t, packs.StoreSnapshot(ctx, be, 1, docInfo))
		info, err := be.DB.FindClosestSnapshotInfo(ctx, docInfo.RefKey(), docInfo.ServerSeq, true)
		assert.NoError(t, err)
		assert.Equal(t, docInfo.ServerSeq, info.ServerSeq)
		stored, err := document.NewInternalDocumentFromSnapshot(
			docInfo.Key, info.ServerSeq, info.Lamport, info.VersionVector, info.Snapshot,
		)
		assert.NoError(t, err)
		assert.Equal(t, expected, stored.Marshal())
	})
	t.Run("rebuild with server_seq gaps test", func(t *testing.T) {
		ctx := context.Background()
		be, docInfo, changes := setup(t)
		be.DB = &gapDB{Database: be.DB}
		pr := presenceOnlyChanges(t, 6)

		// 01. Presence-only changes take server seqs between the stored ones,
		// as in the #2443 document (server_seq 407, 83 stored changes).
		docInfo = storeChanges(t, be, docInfo, pr[0], changes[0], pr[1], pr[2], changes[1], pr[3])
		doc, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)

		// 02. Store it collected, as servers before v0.6.13 did, and drop the
		// cache so the next build starts from that snapshot.
		_, err = doc.GarbageCollect(doc.VersionVector())
		assert.NoError(t, err)
		assert.NoError(t, be.DB.CreateSnapshotInfo(ctx, docInfo.RefKey(), doc))
		be.Cache.Snapshot.Remove(docInfo.RefKey())

		docInfo = storeChanges(t, be, docInfo, pr[4], changes[2], pr[5])
		stored, err := be.DB.FindChangesBetweenServerSeqs(ctx, docInfo.RefKey(), 1, docInfo.ServerSeq)
		assert.NoError(t, err)
		assert.Len(t, stored, 3)
		assert.Equal(t, int64(9), docInfo.ServerSeq)

		// 03. The append cannot apply on the collected snapshot, so the build
		// falls back to serverSeq 0 and must accept the gaps.
		doc, err = packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		assert.Equal(t, expected, doc.Marshal())
		assert.Equal(t, docInfo.ServerSeq, doc.Checkpoint().ServerSeq)

		// 04. So does storing the next snapshot.
		be.Cache.Snapshot.Remove(docInfo.RefKey())
		require.NoError(t, packs.StoreSnapshot(ctx, be, 1, docInfo))
		info, err := be.DB.FindClosestSnapshotInfo(ctx, docInfo.RefKey(), docInfo.ServerSeq, true)
		assert.NoError(t, err)
		assert.Equal(t, docInfo.ServerSeq, info.ServerSeq)
		snap, err := document.NewInternalDocumentFromSnapshot(
			docInfo.Key, info.ServerSeq, info.Lamport, info.VersionVector, info.Snapshot,
		)
		assert.NoError(t, err)
		assert.Equal(t, expected, snap.Marshal())
	})
}

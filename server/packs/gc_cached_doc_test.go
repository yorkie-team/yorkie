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
	"fmt"
	"math/rand"
	"testing"
	gotime "time"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/clients"
	"github.com/yorkie-team/yorkie/server/documents"
	"github.com/yorkie-team/yorkie/server/packs"
	"github.com/yorkie-team/yorkie/server/profiling/prometheus"
	"github.com/yorkie-team/yorkie/server/revisions"
	"github.com/yorkie-team/yorkie/test/helper"
)

// cacheWrongDoc puts a document whose content differs from the stored changes
// in the snapshot cache, as a collection that moved a later change would.
func cacheWrongDoc(t *testing.T, be *backend.Backend, docInfo *database.DocInfo, at int64) {
	ctx := context.Background()
	doc, err := packs.BuildUncollectedDoc(ctx, be, docInfo, at)
	require.NoError(t, err)
	wrong := doc.ToDocument()
	require.NoError(t, wrong.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetString("wrong", "yes")
		return nil
	}))
	snapshot, err := converter.SnapshotToBytes(wrong.RootObject(), nil)
	require.NoError(t, err)
	cached, err := document.NewInternalDocumentFromSnapshot(docInfo.Key, at, doc.Lamport(), doc.VersionVector(), snapshot)
	require.NoError(t, err)
	be.Cache.Snapshot.Add(docInfo.RefKey(), cached)
}

func TestCachedDocIsCollected(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*backend.Backend, *database.DocInfo, []*change.Change) {
		be := newMemoryBackend(t)
		clientInfo, err := be.DB.ActivateClient(ctx, database.DefaultProjectID, t.Name(), nil)
		require.NoError(t, err)
		docInfo, err := be.DB.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), helper.TestKey(t), false)
		require.NoError(t, err)
		return be, docInfo, tombstoneAnchorChanges(t, docInfo.Key)
	}
	cachedGarbage := func(t *testing.T, be *backend.Backend, docInfo *database.DocInfo) int {
		cached, ok := be.Cache.Snapshot.Get(docInfo.RefKey())
		require.True(t, ok)
		return cached.GarbageLen()
	}

	t.Run("collects the cached copy only test", func(t *testing.T) {
		be, docInfo, changes := setup(t)
		docInfo = storeChanges(t, be, docInfo, changes[:2]...)

		_, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		require.Equal(t, 0, cachedGarbage(t, be, docInfo))

		doc, err := packs.BuildUncollectedDoc(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		require.Equal(t, 1, doc.GarbageLen())
	})

	t.Run("SnapshotDisableGC keeps the cached copy whole test", func(t *testing.T) {
		be, docInfo, changes := setup(t)
		be.Config.SnapshotDisableGC = true
		docInfo = storeChanges(t, be, docInfo, changes[:2]...)

		_, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		require.Equal(t, 1, cachedGarbage(t, be, docInfo))
	})

	t.Run("does not collect behind a stored change test", func(t *testing.T) {
		be, docInfo, changes := setup(t)
		docInfo = storeChanges(t, be, docInfo, changes...)

		// The append at 3 names "y", which the vector already covers.
		_, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, 2)
		require.NoError(t, err)
		require.Equal(t, 1, cachedGarbage(t, be, docInfo))

		_, err = packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		require.Equal(t, 0, rebuilds(t, be, prometheus.SnapshotRebuildCache))
	})

	t.Run("storing a snapshot evicts a cached copy that differs test", func(t *testing.T) {
		for _, at := range []int64{2, 3} {
			be, docInfo, changes := setup(t)
			docInfo = storeChanges(t, be, docInfo, changes...)
			cacheWrongDoc(t, be, docInfo, at)

			require.NoError(t, packs.StoreSnapshot(ctx, be, 1, docInfo))
			require.Equal(t, 1, rebuilds(t, be, prometheus.SnapshotRebuildMismatch))
			_, ok := be.Cache.Snapshot.Get(docInfo.RefKey())
			require.False(t, ok)
		}
	})

	t.Run("storing a snapshot keeps a cached copy that matches test", func(t *testing.T) {
		for _, at := range []int64{2, 3} {
			be, docInfo, changes := setup(t)
			docInfo = storeChanges(t, be, docInfo, changes...)
			_, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, at)
			require.NoError(t, err)

			require.NoError(t, packs.StoreSnapshot(ctx, be, 1, docInfo))
			require.Equal(t, 0, rebuilds(t, be, prometheus.SnapshotRebuildMismatch))
			_, ok := be.Cache.Snapshot.Get(docInfo.RefKey())
			require.True(t, ok)
		}
	})

	t.Run("compaction and revisions ignore the cached copy test", func(t *testing.T) {
		be, docInfo, changes := setup(t)
		docInfo = storeChanges(t, be, docInfo, changes...)

		cacheWrongDoc(t, be, docInfo, docInfo.ServerSeq)
		revision, err := revisions.Create(ctx, be, docInfo.RefKey(), "label", "")
		require.NoError(t, err)
		stored, err := be.DB.FindRevisionInfoByID(ctx, revision.ID)
		require.NoError(t, err)
		require.NotContains(t, string(stored.Snapshot), "wrong")

		require.NoError(t, packs.Compact(ctx, be, docInfo.ProjectID, docInfo, true))
		docInfo, err = be.DB.FindDocInfoByRefKey(ctx, docInfo.RefKey())
		require.NoError(t, err)
		doc, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		require.Equal(t, `{"list":["x","z"]}`, doc.Marshal())
	})
}

// cacheFuzzSeeds is the number of documents TestCachedDocServesEveryBuild edits.
const cacheFuzzSeeds = 200

// cacheFuzzClient is a client that talks to packs.PushPull directly.
type cacheFuzzClient struct {
	doc  *document.Document
	info *database.ClientInfo

	attached bool
}

// sync pushes and pulls. Only applying the reply may fail, and only that error
// is returned: the server has to answer whatever its cached document is.
func (c *cacheFuzzClient) sync(
	t *testing.T,
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	ref types.DocRefKey,
) error {
	// The first push stores the attachment that only c.info holds so far.
	info := c.info
	if c.attached {
		var err error
		info, err = clients.FindActiveClientInfo(ctx, be, c.info.RefKey())
		require.NoError(t, err)
	}
	c.attached = true
	res, err := packs.PushPull(ctx, be, project, info, ref, c.doc.CreateChangePack(),
		packs.PushPullOptions{Mode: types.SyncModePushPull, Status: document.StatusAttached})
	require.NoError(t, err)
	pb, err := res.ToPBChangePack()
	require.NoError(t, err)
	pack, err := converter.FromChangePack(pb)
	require.NoError(t, err)
	return c.doc.ApplyChangePack(pack)
}

// edit makes one random edit, or an undo or a redo.
func (c *cacheFuzzClient) edit(rnd *rand.Rand, tag string) error {
	switch k := rnd.Intn(100); {
	case k < 20 && c.doc.CanUndo():
		return c.doc.Undo()
	case k < 30 && c.doc.CanRedo():
		return c.doc.Redo()
	}
	return c.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		list, text := r.GetArray("a"), r.GetText("t")
		n, size := list.Len(), len([]rune(text.String()))
		switch k := rnd.Intn(8); {
		case n == 0 || k == 0:
			list.AddString(tag)
		case k == 1:
			list.InsertStringAfter(rnd.Intn(n), tag)
		case k == 2:
			list.Delete(rnd.Intn(n))
		case k == 3:
			if from, to := rnd.Intn(n), rnd.Intn(n); from != to {
				list.MoveAfterByIndex(from, to)
			}
		case k == 4:
			list.SetString(rnd.Intn(n), tag)
		case k < 7 || size == 0:
			at := rnd.Intn(size + 1)
			text.Edit(at, at, string(rune('A'+rnd.Intn(26))))
		default:
			from := rnd.Intn(size)
			text.Edit(from, min(size, from+1+rnd.Intn(3)), "")
		}
		return nil
	})
}

// TestCachedDocServesEveryBuild lets clients edit one document while the server
// builds it at random moments. Whatever the clients send, a build must never
// fail because the cached document was collected, and storing a snapshot must
// leave no cached document that differs from the stored changes.
func TestCachedDocServesEveryBuild(t *testing.T) {
	ctx := context.Background()
	be := newMemoryBackend(t)
	projectInfo, err := be.DB.FindProjectInfoByID(ctx, database.DefaultProjectID)
	require.NoError(t, err)
	project := projectInfo.ToProject()
	project.SnapshotThreshold = 12
	project.SnapshotInterval = 1 << 40 // stored by hand below

	stopped := 0
	for seed := range cacheFuzzSeeds {
		rnd := rand.New(rand.NewSource(int64(seed))) //nolint:gosec // a reproducible test
		docKey := key.Key(fmt.Sprintf("cache-fuzz-%d", seed))
		var ref types.DocRefKey
		var all []*cacheFuzzClient
		attach := func() *cacheFuzzClient {
			info, err := clients.Activate(ctx, be, project, fmt.Sprintf("%s-%d", docKey, len(all)), nil)
			require.NoError(t, err)
			docInfo, err := documents.FindOrCreateDocInfo(ctx, be, info, docKey, false)
			require.NoError(t, err)
			info, err = clients.AttachDocument(ctx, be, info, docInfo, false, 0, change.InitialCheckpoint)
			require.NoError(t, err)
			ref = docInfo.RefKey()
			actor, err := info.ID.ToActorID()
			require.NoError(t, err)
			c := &cacheFuzzClient{doc: document.New(docKey), info: info}
			c.doc.SetActor(actor)
			all = append(all, c)
			return c
		}

		first := attach()
		require.NoError(t, first.doc.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetNewArray("a").AddString("0", "1", "2")
			r.SetNewText("t").Edit(0, 0, "abcdef")
			return nil
		}))
		require.NoError(t, first.doc.ClearHistory())
		require.NoError(t, first.sync(t, ctx, be, project, ref))
		require.NoError(t, attach().sync(t, ctx, be, project, ref))

		for step := range 60 {
			if step == 30 {
				if err := attach().sync(t, ctx, be, project, ref); err != nil {
					t.Logf("seed %d step %d attach: %v", seed, step, err)
					stopped++
					break
				}
			}
			c := all[rnd.Intn(len(all))]
			err := error(nil)
			if rnd.Intn(3) > 0 {
				err = c.edit(rnd, fmt.Sprintf("s%d", step))
			} else {
				err = c.sync(t, ctx, be, project, ref)
			}
			if err != nil {
				// The client itself had collected a node an undo or a peer
				// named. This test is about the server.
				t.Logf("seed %d step %d: %v", seed, step, err)
				stopped++
				break
			}

			docInfo, err := be.DB.FindDocInfoByRefKey(ctx, ref)
			require.NoError(t, err)
			switch rnd.Intn(10) {
			case 0, 1:
				_, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
				require.NoError(t, err, "seed %d step %d", seed, step)
			case 2:
				// PushPull starts the same work in the background, and a call that
				// finds it running does nothing.
				require.Eventually(t, func() bool {
					require.NoError(t, packs.StoreSnapshot(ctx, be, 1, docInfo))
					info, err := be.DB.FindClosestSnapshotInfo(ctx, ref, docInfo.ServerSeq, false)
					return err == nil && info.ServerSeq == docInfo.ServerSeq
				}, 10*gotime.Second, gotime.Millisecond)
				got, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
				require.NoError(t, err)
				want, err := packs.BuildUncollectedDoc(ctx, be, docInfo, docInfo.ServerSeq)
				require.NoError(t, err)
				require.Equal(t, want.Marshal(), got.Marshal(), "seed %d step %d", seed, step)
			}
		}
	}

	t.Logf("%d seeds, %d clients stopped, rebuilds: cache %d, stored %d, mismatch %d", cacheFuzzSeeds, stopped,
		rebuilds(t, be, prometheus.SnapshotRebuildCache),
		rebuilds(t, be, prometheus.SnapshotRebuildStored),
		rebuilds(t, be, prometheus.SnapshotRebuildMismatch),
	)
	require.Zero(t, rebuilds(t, be, prometheus.SnapshotRebuildStored))
}

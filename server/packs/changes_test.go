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
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/packs"
	"github.com/yorkie-team/yorkie/server/rpc/connecthelper"
	"github.com/yorkie-team/yorkie/test/helper"
)

// changeQueryFixture is a document whose changes were made by a session
// actor ("user:a"), an unrequested session actor ("user:b"), the stable
// actor of "agent:x" and the system actor.
type changeQueryFixture struct {
	be      *backend.Backend
	project *types.Project
	docInfo *database.DocInfo

	sessionA time.ActorID
	sessionB time.ActorID
	stable   time.ActorID
}

// changesBy returns n changes made by the given actor. Each sets one
// integer.
func changesBy(t *testing.T, docInfo *database.DocInfo, actor time.ActorID, n int) []*change.Change {
	doc := document.New(docInfo.Key)
	doc.SetActor(actor)
	for i := range n {
		require.NoError(t, doc.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetInteger(fmt.Sprintf("k%d", i), i)
			return nil
		}))
	}
	return doc.CreateChangePack().Changes
}

func newChangeQueryFixture(t *testing.T) *changeQueryFixture {
	ctx := context.Background()
	be := newMemoryBackend(t)

	projectInfo, err := be.DB.FindProjectInfoByID(ctx, database.DefaultProjectID)
	require.NoError(t, err)
	project := projectInfo.ToProject()

	clientA, err := be.DB.ActivateClient(ctx, project.ID, "user:a", nil)
	require.NoError(t, err)
	clientB, err := be.DB.ActivateClient(ctx, project.ID, "user:b", nil)
	require.NoError(t, err)
	docInfo, err := be.DB.FindOrCreateDocInfo(ctx, clientA.RefKey(), helper.TestKey(t), false)
	require.NoError(t, err)

	sessionA, err := clientA.ID.ToActorID()
	require.NoError(t, err)
	sessionB, err := clientB.ID.ToActorID()
	require.NoError(t, err)
	stableID := types.DeriveActorID(project.ID, "agent:x")
	stable, err := stableID.ToActorID()
	require.NoError(t, err)

	// seq 1: system, 2-3: user:a, 4-5: agent:x, 6: user:b.
	docInfo = storeChanges(t, be, docInfo, changesBy(t, docInfo, time.InitialActorID, 1)...)
	docInfo = storeChanges(t, be, docInfo, changesBy(t, docInfo, sessionA, 2)...)
	docInfo = storeChanges(t, be, docInfo, changesBy(t, docInfo, stable, 2)...)
	docInfo = storeChanges(t, be, docInfo, changesBy(t, docInfo, sessionB, 1)...)
	require.Equal(t, int64(6), docInfo.ServerSeq)

	return &changeQueryFixture{
		be:       be,
		project:  project,
		docInfo:  docInfo,
		sessionA: sessionA,
		sessionB: sessionB,
		stable:   stable,
	}
}

func (f *changeQueryFixture) query(t *testing.T, query types.ChangeQuery) *packs.ChangeQueryResult {
	result, err := packs.QueryChanges(context.Background(), f.be, f.project, f.docInfo, query)
	require.NoError(t, err)
	return result
}

func seqsOf(result *packs.ChangeQueryResult) []int64 {
	var seqs []int64
	for _, info := range result.Infos {
		seqs = append(seqs, info.ServerSeq)
	}
	for _, digest := range result.Digests {
		seqs = append(seqs, digest.ServerSeq)
	}
	return seqs
}

// compactingDB compacts the document right after the change query runs, so
// QueryChanges sees the old epoch before the query and a new one after it.
type compactingDB struct {
	database.Database
	t *testing.T
}

func (d *compactingDB) FindChangeInfosByQuery(
	ctx context.Context,
	docRefKey types.DocRefKey,
	query database.ChangeInfoQuery,
) ([]*database.ChangeInfo, error) {
	infos, err := d.Database.FindChangeInfosByQuery(ctx, docRefKey, query)
	if err != nil {
		return nil, err
	}

	docInfo, err := d.Database.FindDocInfoByRefKey(ctx, docRefKey)
	require.NoError(d.t, err)
	require.NoError(d.t, d.Database.CompactChangeInfos(
		ctx, docInfo, docInfo.ServerSeq, changesBy(d.t, docInfo, time.InitialActorID, 1),
	))
	return infos, nil
}

func TestQueryChanges(t *testing.T) {
	t.Run("expected epoch mismatch test", func(t *testing.T) {
		f := newChangeQueryFixture(t)
		stale := f.docInfo.Epoch + 1

		_, err := packs.QueryChanges(context.Background(), f.be, f.project, f.docInfo, types.ChangeQuery{
			IsForward:     true,
			ExpectedEpoch: &stale,
		})
		assert.ErrorIs(t, err, packs.ErrHistoryCompacted)
		assert.Contains(t, err.Error(), fmt.Sprintf("expected epoch %d, current epoch %d", stale, f.docInfo.Epoch))
		assert.Equal(t, "ErrHistoryCompacted", converter.ErrorCodeOf(connecthelper.ToConnectError(err)))

		current := f.docInfo.Epoch
		result := f.query(t, types.ChangeQuery{IsForward: true, ExpectedEpoch: &current})
		assert.Equal(t, []int64{1, 2, 3, 4, 5, 6}, seqsOf(result))
		assert.Equal(t, packs.HistoryRangeOf(f.docInfo), result.History)
	})

	t.Run("compaction during the query test", func(t *testing.T) {
		f := newChangeQueryFixture(t)
		f.be.DB = &compactingDB{Database: f.be.DB, t: t}
		epoch := f.docInfo.Epoch

		_, err := packs.QueryChanges(context.Background(), f.be, f.project, f.docInfo, types.ChangeQuery{
			IsForward:     true,
			ExpectedEpoch: &epoch,
		})
		assert.ErrorIs(t, err, packs.ErrHistoryCompacted)
		assert.Contains(t, err.Error(), "compacted or recreated during the query")
	})

	t.Run("empty client key test", func(t *testing.T) {
		f := newChangeQueryFixture(t)
		_, err := packs.QueryChanges(context.Background(), f.be, f.project, f.docInfo, types.ChangeQuery{
			IsForward:  true,
			ClientKeys: []string{"user:a", ""},
		})
		assert.ErrorIs(t, err, packs.ErrInvalidChangeFilter)
		assert.Equal(t, "ErrInvalidChangeFilter", converter.ErrorCodeOf(connecthelper.ToConnectError(err)))
	})

	t.Run("bounded by the reported last seq test", func(t *testing.T) {
		f := newChangeQueryFixture(t)
		read := f.docInfo

		// Changes pushed after the document was read are not returned under
		// its last_seq, in either direction.
		f.docInfo = storeChanges(t, f.be, f.docInfo, changesBy(t, f.docInfo, f.sessionA, 2)...)
		require.Equal(t, int64(8), f.docInfo.ServerSeq)

		forward, err := packs.QueryChanges(context.Background(), f.be, f.project, read, types.ChangeQuery{
			IsForward: true,
			ActorIDs:  []time.ActorID{f.sessionA},
		})
		require.NoError(t, err)
		assert.Equal(t, []int64{2, 3}, seqsOf(forward))
		assert.Zero(t, forward.NextSeq)
		assert.Equal(t, int64(6), forward.History.LastSeq)

		backward, err := packs.QueryChanges(context.Background(), f.be, f.project, read, types.ChangeQuery{
			ActorIDs: []time.ActorID{f.sessionA},
		})
		require.NoError(t, err)
		assert.Equal(t, []int64{2, 3}, seqsOf(backward))

		// An anchor at or past last_seq has nothing after it.
		past, err := packs.QueryChanges(context.Background(), f.be, f.project, read, types.ChangeQuery{
			IsForward:   true,
			PreviousSeq: math.MaxInt64,
		})
		require.NoError(t, err)
		assert.Empty(t, seqsOf(past))
	})

	t.Run("compaction before an empty page test", func(t *testing.T) {
		f := newChangeQueryFixture(t)
		read := f.docInfo
		require.NoError(t, f.be.DB.CompactChangeInfos(
			context.Background(), read, read.ServerSeq, changesBy(t, read, time.InitialActorID, 1),
		))

		// The anchor is at last_seq, so no rows are read, but the page would
		// still claim the pre-compaction epoch.
		_, err := packs.QueryChanges(context.Background(), f.be, f.project, read, types.ChangeQuery{
			IsForward:     true,
			PreviousSeq:   read.ServerSeq,
			ExpectedEpoch: &read.Epoch,
		})
		assert.ErrorIs(t, err, packs.ErrHistoryCompacted)

		// Without a compaction the same request is an empty page.
		latest, err := f.be.DB.FindDocInfoByRefKey(context.Background(), read.RefKey())
		require.NoError(t, err)
		result, err := packs.QueryChanges(context.Background(), f.be, f.project, latest, types.ChangeQuery{
			IsForward:     true,
			PreviousSeq:   latest.ServerSeq,
			ExpectedEpoch: &latest.Epoch,
		})
		require.NoError(t, err)
		assert.Empty(t, seqsOf(result))
		assert.Zero(t, result.NextSeq)
	})

	t.Run("too many filters test", func(t *testing.T) {
		f := newChangeQueryFixture(t)
		keys := make([]string, types.MaxChangeQueryFilters)
		for i := range keys {
			keys[i] = fmt.Sprintf("user:%d", i)
		}

		// At the cap the query runs.
		f.query(t, types.ChangeQuery{IsForward: true, ClientKeys: keys})

		// One over the cap, split across actors and keys, is refused.
		_, err := packs.QueryChanges(context.Background(), f.be, f.project, f.docInfo, types.ChangeQuery{
			IsForward:  true,
			ActorIDs:   []time.ActorID{f.sessionA},
			ClientKeys: keys,
		})
		assert.ErrorIs(t, err, packs.ErrTooManyChangeFilters)
		assert.Equal(t, "ErrTooManyChangeFilters", converter.ErrorCodeOf(connecthelper.ToConnectError(err)))
	})

	t.Run("too many actors to resolve test", func(t *testing.T) {
		f := newChangeQueryFixture(t)
		var changes []*change.Change
		for i := range types.MaxChangeQueryActorScan {
			actor, err := time.ActorIDFromHex(fmt.Sprintf("%024x", i+1000))
			require.NoError(t, err)
			changes = append(changes, changesBy(t, f.docInfo, actor, 1)...)
		}
		f.docInfo = storeChanges(t, f.be, f.docInfo, changes...)

		_, err := packs.QueryChanges(context.Background(), f.be, f.project, f.docInfo, types.ChangeQuery{
			IsForward:  true,
			ClientKeys: []string{"user:a"},
		})
		assert.ErrorIs(t, err, packs.ErrTooManyActorsToResolve)

		// Actor-ID filters do not resolve keys, so they still work.
		result := f.query(t, types.ChangeQuery{IsForward: true, ActorIDs: []time.ActorID{f.sessionA}})
		assert.Equal(t, []int64{2, 3}, seqsOf(result))
	})

	t.Run("page size clamp test", func(t *testing.T) {
		f := newChangeQueryFixture(t)
		var changes []*change.Change
		for range types.MaxChangeQueryPageSize {
			changes = append(changes, changesBy(t, f.docInfo, f.sessionA, 1)...)
		}
		f.docInfo = storeChanges(t, f.be, f.docInfo, changes...)

		result := f.query(t, types.ChangeQuery{IsForward: true, PageSize: types.MaxChangeQueryPageSize + 500})
		assert.Len(t, result.Infos, types.MaxChangeQueryPageSize)
		assert.Equal(t, int64(types.MaxChangeQueryPageSize), result.NextSeq)

		result = f.query(t, types.ChangeQuery{IsForward: true})
		assert.Len(t, result.Infos, types.DefaultChangeQueryPageSize)
	})

	t.Run("client key resolution test", func(t *testing.T) {
		f := newChangeQueryFixture(t)

		stable := f.query(t, types.ChangeQuery{IsForward: true, ClientKeys: []string{"agent:x"}})
		assert.Equal(t, []int64{4, 5}, seqsOf(stable))

		session := f.query(t, types.ChangeQuery{IsForward: true, ClientKeys: []string{"user:a"}})
		assert.Equal(t, []int64{2, 3}, seqsOf(session))

		union := f.query(t, types.ChangeQuery{
			IsForward:  true,
			ActorIDs:   []time.ActorID{f.sessionB},
			ClientKeys: []string{"agent:x", "user:a"},
			View:       types.ChangeViewDigest,
		})
		assert.Equal(t, []int64{2, 3, 4, 5, 6}, seqsOf(union))
		keys := make(map[int64]string)
		for _, d := range union.Digests {
			keys[d.ServerSeq] = d.ClientKey
		}
		assert.Equal(t, map[int64]string{
			2: "user:a", 3: "user:a", 4: "agent:x", 5: "agent:x", 6: "user:b",
		}, keys)
	})

	t.Run("filters resolving to nothing return an empty page test", func(t *testing.T) {
		f := newChangeQueryFixture(t)
		unknown, err := time.ActorIDFromHex("0000000000000000000000ff")
		require.NoError(t, err)

		for _, query := range []types.ChangeQuery{
			{IsForward: true, ClientKeys: []string{"nobody"}},
			{IsForward: true, ActorIDs: []time.ActorID{unknown}},
			{IsForward: false, ClientKeys: []string{"nobody"}, View: types.ChangeViewDigest},
		} {
			result := f.query(t, query)
			assert.Empty(t, seqsOf(result))
			assert.Zero(t, result.NextSeq)
			assert.Equal(t, int64(6), result.History.LastSeq)
		}
	})

	t.Run("paging test", func(t *testing.T) {
		f := newChangeQueryFixture(t)
		epoch := f.docInfo.Epoch

		type page struct {
			seqs []int64
			next int64
		}
		walk := func(isForward bool) []page {
			var pages []page
			prev := int64(0)
			for {
				result := f.query(t, types.ChangeQuery{
					PreviousSeq:   prev,
					PageSize:      2,
					IsForward:     isForward,
					ExpectedEpoch: &epoch,
				})
				pages = append(pages, page{seqs: seqsOf(result), next: result.NextSeq})
				if result.NextSeq == 0 {
					return pages
				}
				prev = result.NextSeq
			}
		}

		assert.Equal(t, []page{
			{seqs: []int64{1, 2}, next: 2},
			{seqs: []int64{3, 4}, next: 4},
			{seqs: []int64{5, 6}, next: 0},
		}, walk(true))
		assert.Equal(t, []page{
			{seqs: []int64{5, 6}, next: 5},
			{seqs: []int64{3, 4}, next: 3},
			{seqs: []int64{1, 2}, next: 0},
		}, walk(false))

		// A filtered page counts only matching changes.
		filtered := f.query(t, types.ChangeQuery{
			PageSize:   1,
			IsForward:  true,
			ClientKeys: []string{"user:a"},
		})
		assert.Equal(t, []int64{2}, seqsOf(filtered))
		assert.Equal(t, int64(2), filtered.NextSeq)
	})

	t.Run("digest fields test", func(t *testing.T) {
		f := newChangeQueryFixture(t)

		// seq 7: one change with two operations by an unrequested stable
		// actor, which cannot be reversed to its key.
		unrequestedID := types.DeriveActorID(f.project.ID, "agent:y")
		unrequested, err := unrequestedID.ToActorID()
		require.NoError(t, err)
		doc := document.New(f.docInfo.Key)
		doc.SetActor(unrequested)
		require.NoError(t, doc.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetNewText("t").Edit(0, 0, "ab")
			return nil
		}))
		f.docInfo = storeChanges(t, f.be, f.docInfo, doc.CreateChangePack().Changes...)

		result := f.query(t, types.ChangeQuery{IsForward: true, View: types.ChangeViewDigest})
		require.Len(t, result.Digests, 7)
		assert.Nil(t, result.Infos)

		system := result.Digests[0]
		assert.True(t, system.System)
		assert.False(t, system.CompactedBase)
		assert.Equal(t, time.InitialActorID, system.ActorID)
		assert.Empty(t, system.ClientKey)
		assert.Equal(t, map[string]int32{"set": 1}, system.OperationCounts)

		session := result.Digests[1]
		assert.False(t, session.System)
		assert.Equal(t, f.sessionA, session.ActorID)
		assert.Equal(t, "user:a", session.ClientKey)
		assert.Equal(t, uint32(1), session.ClientSeq)
		assert.False(t, session.CreatedAt.IsZero())

		// Without client_keys a stable actor is not resolved.
		assert.Empty(t, result.Digests[3].ClientKey)

		last := result.Digests[6]
		assert.Equal(t, unrequested, last.ActorID)
		assert.Empty(t, last.ClientKey)
		assert.Equal(t, map[string]int32{"set": 1, "edit": 1}, last.OperationCounts)
	})
}

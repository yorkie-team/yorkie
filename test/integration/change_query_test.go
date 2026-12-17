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
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/admin"
	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/client"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/server/revisions"
	"github.com/yorkie-team/yorkie/test/helper"
)

const (
	changeQueryAgentKey = "agent:writer"
	changeQueryUserKey  = "user:alice"
)

// TestChangeQuery covers the filtered change digests of the admin
// ListChanges. See docs/design/actor-change-query.md.
func TestChangeQuery(t *testing.T) {
	agent := activeKeyedClient(t, changeQueryAgentKey)
	alice := activeKeyedClient(t, changeQueryUserKey)
	defer deactivateAndCloseClients(t, []*client.Client{agent, alice})

	adminCli := helper.CreateAdminCli(t, defaultServer.RPCAddr())
	defer func() { adminCli.Close() }()

	setText := map[string]int32{"set": 1}
	editText := map[string]int32{"edit": 1}

	// writeInterleaved makes the agent and alice edit the same document in
	// turns. The agent makes three changes: set, edit, edit. Alice makes two:
	// set, edit. Attach and detach only touch presence, which the digest view
	// skips.
	writeInterleaved := func(t *testing.T, ctx context.Context) (*document.Document, *document.Document) {
		dAgent := document.New(helper.TestKey(t))
		require.NoError(t, agent.Attach(ctx, dAgent))
		require.NoError(t, dAgent.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetNewText("text")
			return nil
		}, "agent creates text"))
		require.NoError(t, agent.Sync(ctx))

		dAlice := document.New(dAgent.Key())
		require.NoError(t, alice.Attach(ctx, dAlice))
		require.NoError(t, dAlice.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetString("title", "draft")
			return nil
		}))
		require.NoError(t, alice.Sync(ctx))

		require.NoError(t, agent.Sync(ctx))
		require.NoError(t, dAgent.Update(func(r *json.Object, p *presence.Presence) error {
			r.GetText("text").Edit(0, 0, "a")
			return nil
		}))
		require.NoError(t, agent.Sync(ctx))

		require.NoError(t, alice.Sync(ctx))
		require.NoError(t, dAlice.Update(func(r *json.Object, p *presence.Presence) error {
			r.GetText("text").Edit(1, 1, "b")
			return nil
		}))
		require.NoError(t, alice.Sync(ctx))

		require.NoError(t, agent.Sync(ctx))
		require.NoError(t, dAgent.Update(func(r *json.Object, p *presence.Presence) error {
			r.GetText("text").Edit(2, 2, "c")
			return nil
		}))
		require.NoError(t, agent.Sync(ctx))
		require.NoError(t, alice.Sync(ctx))
		require.Equal(t, dAgent.Marshal(), dAlice.Marshal())

		return dAgent, dAlice
	}

	assertAgentDigests := func(t *testing.T, digests []*types.ChangeDigest) {
		require.Len(t, digests, 3)
		for i, d := range digests {
			assert.Equal(t, changeQueryAgentKey, d.ClientKey)
			assert.Equal(t, agent.ID(), d.ActorID)
			assert.False(t, d.System)
			assert.False(t, d.CompactedBase)
			assert.False(t, d.CreatedAt.IsZero())
			assert.Positive(t, d.ServerSeq)
			if i > 0 {
				assert.Greater(t, d.ServerSeq, digests[i-1].ServerSeq)
				assert.Greater(t, d.ClientSeq, digests[i-1].ClientSeq)
			}
		}
		assert.Equal(t, setText, digests[0].OperationCounts)
		assert.Equal(t, editText, digests[1].OperationCounts)
		assert.Equal(t, editText, digests[2].OperationCounts)
		assert.Equal(t, "agent creates text", digests[0].Message)
	}

	t.Run("filter by client key", func(t *testing.T) {
		ctx := context.Background()
		dAgent, dAlice := writeInterleaved(t, ctx)
		defer func() {
			assert.NoError(t, agent.Detach(ctx, dAgent))
			assert.NoError(t, alice.Detach(ctx, dAlice))
		}()

		page, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			IsForward:  true,
			ClientKeys: []string{changeQueryAgentKey},
		})
		require.NoError(t, err)
		assertAgentDigests(t, page.Digests)
		assert.Zero(t, page.NextSeq)
		assert.GreaterOrEqual(t, page.History.LastSeq, page.Digests[2].ServerSeq)

		page, err = adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			IsForward:  true,
			ClientKeys: []string{changeQueryUserKey},
		})
		require.NoError(t, err)
		require.Len(t, page.Digests, 2)
		for _, d := range page.Digests {
			assert.Equal(t, changeQueryUserKey, d.ClientKey)
			assert.Equal(t, alice.ID(), d.ActorID)
		}
		assert.Equal(t, setText, page.Digests[0].OperationCounts)
		assert.Equal(t, editText, page.Digests[1].OperationCounts)

		// Both keys: a change matches when it belongs to any of them.
		page, err = adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			IsForward:  true,
			ClientKeys: []string{changeQueryAgentKey, changeQueryUserKey},
		})
		require.NoError(t, err)
		assert.Len(t, page.Digests, 5)
	})

	t.Run("filter by actor ID", func(t *testing.T) {
		ctx := context.Background()
		dAgent, dAlice := writeInterleaved(t, ctx)
		defer func() {
			assert.NoError(t, agent.Detach(ctx, dAgent))
			assert.NoError(t, alice.Detach(ctx, dAlice))
		}()

		byActor, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			IsForward: true,
			ActorIDs:  []time.ActorID{agent.ID()},
		})
		require.NoError(t, err)
		// The Go SDK stamps the session actor, which the server resolves to
		// its client key.
		assertAgentDigests(t, byActor.Digests)

		byKey, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			IsForward:  true,
			ClientKeys: []string{changeQueryAgentKey},
		})
		require.NoError(t, err)
		assert.Equal(t, serverSeqsOf(byKey.Digests), serverSeqsOf(byActor.Digests))
	})

	t.Run("unknown client key returns an empty page", func(t *testing.T) {
		ctx := context.Background()
		dAgent, dAlice := writeInterleaved(t, ctx)
		defer func() {
			assert.NoError(t, agent.Detach(ctx, dAgent))
			assert.NoError(t, alice.Detach(ctx, dAlice))
		}()

		for _, isForward := range []bool{true, false} {
			page, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
				IsForward:  isForward,
				ClientKeys: []string{"agent:nobody"},
			})
			require.NoError(t, err)
			assert.Empty(t, page.Digests)
			assert.Zero(t, page.NextSeq)
			assert.Positive(t, page.History.LastSeq)
		}
	})

	t.Run("too many filters are refused", func(t *testing.T) {
		ctx := context.Background()
		dAgent, dAlice := writeInterleaved(t, ctx)
		defer func() {
			assert.NoError(t, agent.Detach(ctx, dAgent))
			assert.NoError(t, alice.Detach(ctx, dAlice))
		}()

		keys := make([]string, types.MaxChangeQueryFilters+1)
		for i := range keys {
			keys[i] = fmt.Sprintf("user:%d", i)
		}
		_, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			IsForward:  true,
			ClientKeys: keys,
		})
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		assert.Equal(t, "ErrTooManyChangeFilters", converter.ErrorCodeOf(err))
	})

	t.Run("paging forward and backward", func(t *testing.T) {
		ctx := context.Background()
		d := document.New(helper.TestKey(t))
		require.NoError(t, agent.Attach(ctx, d))
		defer func() { assert.NoError(t, agent.Detach(ctx, d)) }()

		require.NoError(t, d.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetNewText("text")
			return nil
		}))
		for i := range 5 {
			require.NoError(t, d.Update(func(r *json.Object, p *presence.Presence) error {
				r.GetText("text").Edit(i, i, "x")
				return nil
			}))
		}
		require.NoError(t, agent.Sync(ctx))

		filter := admin.ListChangeDigestsOptions{IsForward: true, ClientKeys: []string{changeQueryAgentKey}}
		all, err := adminCli.ListChangeDigests(ctx, "default", d.Key(), filter)
		require.NoError(t, err)
		require.Len(t, all.Digests, 6)
		assert.Zero(t, all.NextSeq)
		want := serverSeqsOf(all.Digests)

		// Without filters the digest view lists the same six changes: the
		// attach's presence-only change is skipped.
		unfiltered, err := adminCli.ListChangeDigests(ctx, "default", d.Key(), admin.ListChangeDigestsOptions{
			IsForward: true,
		})
		require.NoError(t, err)
		assert.Equal(t, want, serverSeqsOf(unfiltered.Digests))

		// Forward: follow NextSeq until 0.
		var forward []int64
		opts := filter
		opts.PageSize = 2
		for range 10 {
			page, err := adminCli.ListChangeDigests(ctx, "default", d.Key(), opts)
			require.NoError(t, err)
			assert.LessOrEqual(t, len(page.Digests), 2)
			forward = append(forward, serverSeqsOf(page.Digests)...)
			if page.NextSeq == 0 {
				break
			}
			require.NotEmpty(t, page.Digests)
			assert.Equal(t, page.Digests[len(page.Digests)-1].ServerSeq, page.NextSeq)
			opts.PreviousSeq = page.NextSeq
		}
		assert.Equal(t, want, forward)

		// Backward from 0: the latest page, sorted ascending, with NextSeq
		// pointing at the oldest change of the page.
		opts = filter
		opts.IsForward = false
		opts.PageSize = 2
		latest, err := adminCli.ListChangeDigests(ctx, "default", d.Key(), opts)
		require.NoError(t, err)
		assert.Equal(t, want[4:], serverSeqsOf(latest.Digests))
		assert.Equal(t, want[4], latest.NextSeq)

		var backward []int64
		for range 10 {
			page, err := adminCli.ListChangeDigests(ctx, "default", d.Key(), opts)
			require.NoError(t, err)
			backward = append(serverSeqsOf(page.Digests), backward...)
			if page.NextSeq == 0 {
				break
			}
			require.NotEmpty(t, page.Digests)
			assert.Equal(t, page.Digests[0].ServerSeq, page.NextSeq)
			opts.PreviousSeq = page.NextSeq
		}
		assert.Equal(t, want, backward)
	})

	t.Run("anchor flow returns only changes after the anchor", func(t *testing.T) {
		ctx := context.Background()
		dAgent, dAlice := writeInterleaved(t, ctx)
		defer func() {
			assert.NoError(t, agent.Detach(ctx, dAgent))
			assert.NoError(t, alice.Detach(ctx, dAlice))
		}()

		// 1. Store the anchor before the agent runs.
		anchor, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			PageSize: 1,
		})
		require.NoError(t, err)
		assert.LessOrEqual(t, len(anchor.Digests), 1)
		epoch, lastSeq := anchor.History.Epoch, anchor.History.LastSeq
		require.Positive(t, lastSeq)

		// 2. The agent edits twice, alice once.
		require.NoError(t, agent.Sync(ctx))
		require.NoError(t, dAgent.Update(func(r *json.Object, p *presence.Presence) error {
			r.GetText("text").Edit(0, 0, "1")
			return nil
		}))
		require.NoError(t, dAgent.Update(func(r *json.Object, p *presence.Presence) error {
			r.GetText("text").Edit(0, 0, "2")
			return nil
		}))
		require.NoError(t, agent.Sync(ctx))
		require.NoError(t, dAlice.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetString("title", "final")
			return nil
		}))
		require.NoError(t, alice.Sync(ctx))

		// 3. The agent's changes since the anchor.
		page, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			PreviousSeq:   lastSeq,
			IsForward:     true,
			ClientKeys:    []string{changeQueryAgentKey},
			ExpectedEpoch: &epoch,
		})
		require.NoError(t, err)
		require.Len(t, page.Digests, 2)
		for _, d := range page.Digests {
			assert.Greater(t, d.ServerSeq, lastSeq)
			assert.Equal(t, changeQueryAgentKey, d.ClientKey)
			assert.Equal(t, editText, d.OperationCounts)
		}
		assert.Equal(t, epoch, page.History.Epoch)
		assert.Greater(t, page.History.LastSeq, lastSeq)

		// 4. Everything else in the window.
		page, err = adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			PreviousSeq:   lastSeq,
			IsForward:     true,
			ExpectedEpoch: &epoch,
		})
		require.NoError(t, err)
		require.Len(t, page.Digests, 3)
		for _, d := range page.Digests {
			assert.Greater(t, d.ServerSeq, lastSeq)
			assert.False(t, d.System)
		}
		assert.Equal(t, changeQueryUserKey, page.Digests[2].ClientKey)
		assert.Equal(t, setText, page.Digests[2].OperationCounts)
	})

	t.Run("epoch mismatch returns ErrHistoryCompacted", func(t *testing.T) {
		ctx := context.Background()
		dAgent, dAlice := writeInterleaved(t, ctx)

		before, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			PageSize: 1,
		})
		require.NoError(t, err)
		epoch := before.History.Epoch
		assert.True(t, before.History.CompactedAt.IsZero())

		// An epoch the document does not have yet.
		future := epoch + 1
		_, err = adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			IsForward:     true,
			ClientKeys:    []string{changeQueryAgentKey},
			ExpectedEpoch: &future,
		})
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		assert.Equal(t, "ErrHistoryCompacted", converter.ErrorCodeOf(err))

		// A real compaction. Housekeeping also compacts detached documents, so
		// force it while the clients are attached to raise the epoch just once.
		defer func() {
			assert.NoError(t, agent.Detach(ctx, dAgent))
			assert.NoError(t, alice.Detach(ctx, dAlice))
		}()
		require.NoError(t, defaultServer.CompactDocument(ctx, dAgent.Key(), true))

		_, err = adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			PreviousSeq:   before.History.LastSeq,
			IsForward:     true,
			ClientKeys:    []string{changeQueryAgentKey},
			ExpectedEpoch: &epoch,
		})
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		assert.Equal(t, "ErrHistoryCompacted", converter.ErrorCodeOf(err))

		// Without an expected epoch the caller learns the new epoch, and
		// the compacted base change is a system change at server_seq 1.
		after, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			IsForward: true,
		})
		require.NoError(t, err)
		assert.Equal(t, epoch+1, after.History.Epoch)
		assert.False(t, after.History.CompactedAt.IsZero())
		require.Len(t, after.Digests, 1)
		base := after.Digests[0]
		assert.Equal(t, int64(1), base.ServerSeq)
		assert.True(t, base.CompactedBase)
		assert.True(t, base.System)
		assert.Empty(t, base.ClientKey)
		assert.False(t, base.CreatedAt.IsZero())

		// The new epoch is accepted, and per-actor history is gone.
		newEpoch := after.History.Epoch
		page, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			IsForward:     true,
			ClientKeys:    []string{changeQueryAgentKey},
			ExpectedEpoch: &newEpoch,
		})
		require.NoError(t, err)
		assert.Empty(t, page.Digests)
		assert.Zero(t, page.NextSeq)
	})

	t.Run("legacy ListChangeSummaries is unchanged", func(t *testing.T) {
		ctx := context.Background()
		dAgent, dAlice := writeInterleaved(t, ctx)
		defer func() {
			assert.NoError(t, agent.Detach(ctx, dAgent))
			assert.NoError(t, alice.Detach(ctx, dAlice))
		}()

		page, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			IsForward: true,
		})
		require.NoError(t, err)
		require.Len(t, page.Digests, 5)

		// The legacy request still returns every change, presence-only ones
		// included, newest first.
		summaries, err := adminCli.ListChangeSummaries(ctx, "default", dAgent.Key(), 0, 0, true)
		require.NoError(t, err)
		require.Len(t, summaries, int(page.History.LastSeq))
		assert.Greater(t, len(summaries), len(page.Digests))
		assert.Equal(t, page.History.LastSeq, summaries[0].ID.ServerSeq())
		assert.Equal(t, dAgent.Marshal(), summaries[0].Snapshot)

		var found bool
		for _, s := range summaries {
			if s.Message == "agent creates text" {
				found = true
			}
		}
		assert.True(t, found)
	})

	t.Run("revision anchor lists the changes made after the revision", func(t *testing.T) {
		ctx := context.Background()
		dAgent, dAlice := writeInterleaved(t, ctx)
		defer func() {
			assert.NoError(t, agent.Detach(ctx, dAgent))
			assert.NoError(t, alice.Detach(ctx, dAlice))
		}()

		// 1. Take a revision before the agent runs.
		be := defaultServer.Backend()
		project, err := defaultServer.DefaultProject(ctx)
		require.NoError(t, err)
		docInfo, err := be.DB.FindDocInfoByKey(ctx, project.ID, dAgent.Key())
		require.NoError(t, err)
		rev, err := revisions.Create(ctx, be, docInfo.RefKey(), "before agent", "")
		require.NoError(t, err)
		require.Positive(t, rev.ServerSeq)

		before, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			IsForward: true,
		})
		require.NoError(t, err)

		// 2. The agent edits twice, alice once.
		require.NoError(t, agent.Sync(ctx))
		require.NoError(t, dAgent.Update(func(r *json.Object, p *presence.Presence) error {
			r.GetText("text").Edit(0, 0, "1")
			return nil
		}))
		require.NoError(t, dAgent.Update(func(r *json.Object, p *presence.Presence) error {
			r.GetText("text").Edit(0, 0, "2")
			return nil
		}))
		require.NoError(t, agent.Sync(ctx))
		require.NoError(t, dAlice.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetString("title", "final")
			return nil
		}))
		require.NoError(t, alice.Sync(ctx))

		// 3. The revision is the anchor: exactly the three new changes.
		page, err := adminCli.ListChangeDigests(ctx, "default", dAgent.Key(), admin.ListChangeDigestsOptions{
			PreviousSeq:   rev.ServerSeq,
			IsForward:     true,
			ExpectedEpoch: &rev.Epoch,
		})
		require.NoError(t, err)
		require.Len(t, page.Digests, 3)
		for _, d := range page.Digests {
			assert.Greater(t, d.ServerSeq, rev.ServerSeq)
		}
		assert.Equal(t, changeQueryAgentKey, page.Digests[0].ClientKey)
		assert.Equal(t, changeQueryAgentKey, page.Digests[1].ClientKey)
		assert.Equal(t, changeQueryUserKey, page.Digests[2].ClientKey)
		assert.Equal(t, rev.Epoch, page.History.Epoch)

		// 4. Every change listed before the revision is at or below its seq.
		for _, d := range before.Digests {
			assert.LessOrEqual(t, d.ServerSeq, rev.ServerSeq)
		}
	})
}

// activeKeyedClient creates and activates a client with the given key.
func activeKeyedClient(t *testing.T, k string) *client.Client {
	c, err := client.Dial(defaultServer.RPCAddr(), func(o *client.Options) { o.Key = k })
	require.NoError(t, err)
	require.NoError(t, c.Activate(context.Background()))
	assert.Equal(t, k, c.Key())
	return c
}

// serverSeqsOf returns the server sequences of the given digests.
func serverSeqsOf(digests []*types.ChangeDigest) []int64 {
	seqs := make([]int64, 0, len(digests))
	for _, d := range digests {
		seqs = append(seqs, d.ServerSeq)
	}
	return seqs
}

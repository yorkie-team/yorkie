/*
 * Copyright 2021 The Yorkie Authors. All rights reserved.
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
	"context"
	stderrors "errors"
	"fmt"
	"strconv"
	gotime "time"

	"connectrpc.com/connect"
	"go.uber.org/zap"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/api/types/events"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/pkg/units"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/backend/sync"
	"github.com/yorkie-team/yorkie/server/clients"
	"github.com/yorkie-team/yorkie/server/logging"
)

// DocKey generates document-wide sync key.
func DocKey(projectID types.ID, docKey key.Key) sync.Key {
	return sync.NewKey(fmt.Sprintf("doc-%s-%s", projectID, docKey))
}

// DocPushKey generates a sync key for pushing changes to the document.
func DocPushKey(docKey types.DocRefKey) sync.Key {
	return sync.NewKey(fmt.Sprintf("doc-push-%s-%s", docKey.ProjectID, docKey.DocID))
}

// DocPullKey generates a sync key for pulling changes from the document.
func DocPullKey(clientID time.ActorID, docKey key.Key) sync.Key {
	return sync.NewKey(fmt.Sprintf("doc-pull-%s-%s", clientID, docKey))
}

// PushPullOptions represents the options for PushPull.
type PushPullOptions struct {
	// Mode represents the sync mode.
	Mode types.SyncMode

	// Status represents the status of the document to be updated.
	Status document.StatusType

	// DisableGC, when true, makes the server skip minVV tracking for this
	// client and omit the response VersionVector. Set per-request by the
	// RPC handler from the matching wire field. See
	// docs/design/disable-gc-on-attach.md.
	DisableGC bool

	// DisablePresence forwards the document-scope opt-out persisted on
	// DocInfo. When true, the PushPull pipeline strips presence on both
	// the write and read paths so the response carries an empty presence
	// map regardless of what any client sends.
	DisablePresence bool

	// SizeChecked marks a push whose caller has already measured the
	// resulting document against the project's MaxSizePerDocument with
	// packs.CheckLiveSize. The server-side repair paths (admin document
	// update, revision restore) rebuild the whole root, so they know the
	// exact result; the snapshot-based push gate only knows the document is
	// over quota and would refuse them, leaving an over-quota document with
	// no way back under the limit. Never set from a client request.
	SizeChecked bool

	// serverWrite is what a server write names among the nodes that existed
	// at its build head, set by WriteAsServer. See checkServerWriteHead.
	serverWrite *writeNames

	// Subject is the end user the auth webhook verified for the request that
	// pushes these changes, empty when there is none. It stamps the
	// DocumentChangeEvent webhooks of the pushed changes and is never stored.
	Subject string
}

var (
	// ErrInvalidServerSeq is returned when the given server seq greater than
	// the initial server seq.
	ErrInvalidServerSeq = errors.Internal("invalid server seq").WithCode("ErrInvalidServerSeq")

	// ErrEpochMismatch is returned when the client's epoch does not match the
	// document's epoch. This happens after compaction resets the document — the
	// client must detach and re-attach to receive the compacted state.
	ErrEpochMismatch = errors.FailedPrecond("epoch mismatch").WithCode("ErrEpochMismatch")
)

// PushPull stores the given changes and returns accumulated changes of the
// given document.
func PushPull(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	clientInfo *database.ClientInfo,
	docKey types.DocRefKey,
	reqPack *change.Pack,
	opts PushPullOptions,
) (*ServerPack, error) {
	start := gotime.Now()
	hostname := be.Config.Hostname

	// 00. Validate ClientSeq continuity against the original request.
	// Presence stripping must not run first: presence-only changes also
	// occupy ClientSeq, and dropping them early would hide gaps.
	if err := validateClientSeqContinuity(clientInfo.Checkpoint(docKey.DocID), reqPack); err != nil {
		be.Metrics.AddPushPullErrors(hostname, project, 1)
		return nil, err
	}
	if err := validateChangeActors(ctx, clientInfo, clientInfo.Checkpoint(docKey.DocID), docKey, reqPack); err != nil {
		be.Metrics.AddPushPullErrors(hostname, project, 1)
		return nil, err
	}
	if err := validateRestoreOps(clientInfo.Checkpoint(docKey.DocID), reqPack); err != nil {
		be.Metrics.AddPushPullErrors(hostname, project, 1)
		return nil, err
	}
	if err := validateChangeEvents(clientInfo.Checkpoint(docKey.DocID), reqPack); err != nil {
		be.Metrics.AddPushPullErrors(hostname, project, 1)
		return nil, err
	}

	// 01. Strip presence on the way in when the document opted out. Doing
	// this before pushPack means no presence-only change ever reaches the
	// changes collection, regardless of which SDK version sent it.
	if opts.DisablePresence {
		reqPack.Changes = stripPresenceChanges(reqPack.Changes)
	}

	// 01b. Fold presence patches into full puts, so only puts are stored and
	// every client keeps pulling the full presence, and bound the puts the
	// client sent, which no document size gate measures. A presence-disabled
	// document has none left after the strip above.
	var fold *presenceFold
	if !opts.DisablePresence {
		var err error
		if fold, err = foldPresencePatches(be, clientInfo, docKey, reqPack); err != nil {
			// A missing base is the expected fallback signal after an
			// eviction, a restart or a shard move, not a failure.
			return nil, err
		}
	}

	// 02. push the change pack to the database.
	// ServerSeq checks need a DocInfo snapshot under DocPushKey and must
	// run after epoch mismatch handling, so they live in pushPack.
	statusChange := opts.Status == document.StatusDetached || opts.Status == document.StatusRemoved
	maxSize := project.MaxSizePerDocument
	if opts.SizeChecked {
		maxSize = 0
	}
	pushedChanges, docInfo, initialSeq, cpAfterPush, err := pushPack(
		ctx, be, clientInfo, docKey, reqPack, maxSize, statusChange, opts.serverWrite,
	)
	if err != nil {
		be.Metrics.AddPushPullErrors(hostname, project, 1)
		return nil, err
	}

	// 02b. Deliver the events of the changes just stored, each as its own
	// webhook, before the pull so a pull that fails below does not skip them.
	// Delivery is best effort: an event may be lost on a crash, and may be
	// delivered again with the same id when a step after the store fails and
	// the client's retry stores the change anew, possibly at another
	// serverSeq. Receivers dedupe on the id. In a goroutine of its own, so a
	// slow receiver does not delay the snapshot in step 04.
	if project.RequireEventWebhook(types.DocChangeEvent) {
		pending, dropped := storedChangeEvents(reqPack, pushedChanges)
		if dropped > 0 {
			logging.From(ctx).Warnf(
				"dropping %d change events of doc(%s) beyond %d per push",
				dropped, docInfo.Key, MaxChangeEventsPerPush,
			)
		}
		if len(pending) > 0 {
			docKeyStr, subject := docInfo.Key.String(), opts.Subject
			be.Go(func(ctx context.Context) {
				sendChangeEvents(ctx, be, project, docKeyStr, subject, pending)
			}, "change-events")
		}
	}

	// 03. pull the pack from the database.
	resPack, err := pullPack(ctx, be, clientInfo, project.SnapshotThreshold,
		docInfo, reqPack, pushedChanges, cpAfterPush, initialSeq, opts)

	if err != nil {
		be.Metrics.AddPushPullErrors(hostname, project, 1)
		return nil, err
	}

	// 03b. Keep the client's presence for folding its next patch, keyed to
	// the checkpoint the store now holds, which is what the next push reads.
	fold.commit(be, func() (*database.ClientInfo, error) {
		return storedClientInfo(ctx, be, clientInfo)
	}, docKey.DocID, cpAfterPush, pushedChanges)

	if logging.Enabled(zap.DebugLevel) {
		pullLog := strconv.Itoa(resPack.ChangesLen())
		if resPack.SnapshotLen() > 0 {
			pullLog = units.HumanSize(float64(resPack.SnapshotLen()))
		}
		logging.From(ctx).Debugf(
			"SYNC: '%s' is synced by '%s', push: %d, pull: %s, elapsed: %s",
			docInfo.Key,
			clientInfo.Key,
			len(pushedChanges),
			pullLog,
			gotime.Since(start),
		)
	}

	be.Metrics.AddPushPullReceivedChanges(hostname, project, reqPack.ChangesLen())
	be.Metrics.AddPushPullReceivedOperations(hostname, project, reqPack.OperationsLen())
	be.Metrics.AddPushPullSentChanges(hostname, project, resPack.ChangesLen())
	be.Metrics.AddPushPullSentOperations(hostname, project, resPack.OperationsLen())
	be.Metrics.AddPushPullSnapshotBytes(hostname, project, resPack.SnapshotLen())
	be.Metrics.ObservePushPullResponseSeconds(gotime.Since(start).Seconds())

	// 04. publish document event and store the snapshot if needed.
	if len(pushedChanges) > 0 || reqPack.IsRemoved {
		be.Go(func(ctx context.Context) {
			// Publish under the actor of an accepted change so the pubsub
			// self-echo filter (doc_subscription.go drops events whose Actor
			// equals the subscriber) recognizes the author's own event. Watch
			// subscribes under that same actor (WatchRequest.actor_id,
			// yorkie_server.go Watch): new SDKs under the stable actor, old SDKs
			// under the session id. Read it from an accepted change
			// (pushedChanges), not reqPack.Changes[0], which may be an
			// already-acknowledged change with a different actor in a malformed
			// pack. A remove-only pack has no accepted change, so fall back to the
			// session id; the client is detaching (its Watch is torn down), so a
			// missed self-echo is moot. OwnActorID() is not used for the fallback:
			// ActivateClient sets StableActorID for every client, so it would
			// return the stable actor even for old SDKs that subscribe under the
			// session id.
			publisher, err := clientInfo.ID.ToActorID()
			if err != nil {
				logging.From(ctx).Error(err)
				return
			}
			if len(pushedChanges) > 0 {
				publisher, err = pushedChanges[0].ActorID.ToActorID()
				if err != nil {
					logging.From(ctx).Error(err)
					return
				}
			}

			// TODO(hackerwins): For now, we are publishing the event to pubsub and
			// webhook manually. But we need to consider unified event handling system
			// to handle this with rate-limiter and retry mechanism.
			be.PubSub.Publish(ctx, publisher, events.DocEvent{
				Type:  events.DocChanged,
				Actor: publisher,
				Key:   docKey,
			})

			if reqPack.OperationsLen() > 0 && project.RequireEventWebhook(events.DocRootChanged.WebhookType()) {
				options, err := project.GetEventWebhookOptions()
				if err != nil {
					logging.From(ctx).Error(err)
					return
				}
				if err := be.EventWebhookManager.Send(ctx, types.NewEventWebhookInfo(
					docKey,
					events.DocRootChanged.WebhookType(),
					project.SigningKey(),
					project.EventWebhookURL,
					docInfo.Key.String(),
					options,
				)); err != nil {
					logging.From(ctx).Error(err)
					return
				}
			}
			if err := storeSnapshot(ctx, be, project.SnapshotInterval, docInfo); err != nil {
				logging.From(ctx).Error(err)
			}
		}, "pushpull")
	}

	return resPack, nil
}

func validateClientSeqContinuity(cpBeforePush change.Checkpoint, reqPack *change.Pack) error {
	// The clientSeq of the changes in the request pack must be continuous.
	expectedClientSeq := cpBeforePush.ClientSeq + 1
	for _, cn := range reqPack.Changes {
		if cn.ID().ClientSeq() <= cpBeforePush.ClientSeq {
			continue
		}

		if cn.ID().ClientSeq() != expectedClientSeq {
			return connect.NewError(
				connect.CodeInvalidArgument,
				errors.InvalidArgument("change clientSeq must increase by one").WithCode("ErrInvalidClientSeq"),
			)
		}

		expectedClientSeq++
	}

	return nil
}

// validateRestoreOps refuses a pushed change whose Tree identity-preserving
// edit TreeEdit.Execute would refuse. The push path stores changes without
// executing them, so a change that fails only at replay would be stored and
// then fail every later rebuild of the document: snapshots, compaction and
// pulls that build from the store. Running the same check here keeps it out.
func validateRestoreOps(cpBeforePush change.Checkpoint, reqPack *change.Pack) error {
	for _, cn := range reqPack.Changes {
		if cn.ID().ClientSeq() <= cpBeforePush.ClientSeq {
			continue
		}

		for _, op := range cn.Operations() {
			treeEdit, ok := op.(*operations.TreeEdit)
			if !ok {
				continue
			}
			if err := treeEdit.ValidateRestore(cn.ID().VersionVector()); err != nil {
				return connect.NewError(
					connect.CodeInvalidArgument,
					errors.InvalidArgument(
						fmt.Sprintf("invalid restore span: %v", err),
					).WithCode("ErrInvalidRestoreSpan"),
				)
			}
		}
	}

	return nil
}

// validateChangeActors refuses a pushed change stamped with an actor the
// pushing client row does not hold, with the ErrActorMismatch that the Watch
// path already returns for the same compare (yorkie_server.go Watch, "so a
// client cannot subscribe under another client's presence identity"). Without
// it a change stored under another client's actor is applied by every peer,
// with presence keyed on that actor, while the owner's pull drops it as its own
// echo (pullChangeInfos, IsOwnActor) and never converges (#2120).
//
// What the compare establishes: a peer learns a collaborator's actor off the
// wire — every pulled change carries it — but not the client_id or client key
// behind it, since StableActorID is a digest of (project, client key) with no
// preimage. Stamping a foreign actor is therefore the one identity move a
// plain collaborator can make, and it is what this refuses. What it does not
// establish: client_id is not a credential, so a caller that already holds a
// victim's identifier resolves a clientInfo for which the victim's actor is
// its own; and two honest sessions of one client key share a stable actor by
// design, so they are indistinguishable here. Those remain open and need an
// authenticated client identity, tracked in #2114.
//
// Only changes the server would store (clientSeq above the checkpoint) are
// checked; pushPack drops the others. The initial actor is accepted: it is the
// documented value of a pre-attach edit in a client that skipped SetActor and
// of the tickets a declined re-issue leaves behind (see
// docs/design/pre-attach-ticket-reissue.md), and it is no client's own actor on
// pull, so a change stamped with it reaches every client and suppresses none.
// The server's own writers hold it as their session id (IsServerClient), so
// IsOwnActor accepts them regardless.
//
// Only the change ID is refused on, which is what both the pull dedup
// (ChangeInfo.ActorID) and the presence keying read. An operation's executedAt
// ticket keeps the actor it was minted under when a document that synced
// before is attached under another actor, so a mismatch there is logged
// instead.
func validateChangeActors(
	ctx context.Context,
	clientInfo *database.ClientInfo,
	cpBeforePush change.Checkpoint,
	docKey types.DocRefKey,
	reqPack *change.Pack,
) error {
	foreign := func(actorID time.ActorID) bool {
		return actorID != time.InitialActorID && !clientInfo.IsOwnActor(types.IDFromActorID(actorID))
	}

	for _, cn := range reqPack.Changes {
		if cn.ID().ClientSeq() <= cpBeforePush.ClientSeq {
			continue
		}

		if foreign(cn.ID().ActorID()) {
			return clients.ErrActorMismatch
		}

		for _, op := range cn.Operations() {
			executedAt := op.ExecutedAt()
			if executedAt == nil || !foreign(executedAt.ActorID()) {
				continue
			}

			logging.From(ctx).Warnf(
				"foreign actor in pushed operation: doc(%s), client(%s), clientSeq(%d), actor(%s)",
				docKey.DocID, clientInfo.ID, cn.ID().ClientSeq(), executedAt.ActorID(),
			)
			break
		}
	}

	return nil
}

// storedClientInfo returns the client as the store holds it after the push
// and pull. A server-side client is not stored, so it is returned as given.
func storedClientInfo(
	ctx context.Context,
	be *backend.Backend,
	clientInfo *database.ClientInfo,
) (*database.ClientInfo, error) {
	if clientInfo.IsServerClient() {
		return clientInfo, nil
	}
	stored, err := be.DB.FindClientInfoByRefKey(ctx, clientInfo.RefKey())
	if err != nil {
		logging.From(ctx).Warnf("read client %s back for its presence base: %v", clientInfo.ID, err)
		return nil, err
	}
	return stored, nil
}

// pushPack pushes the given ChangePack to the database. maxSize is the
// project's MaxSizePerDocument, and statusChange marks a pack that detaches or
// removes the document, which must always go through.
func pushPack(
	ctx context.Context,
	be *backend.Backend,
	clientInfo *database.ClientInfo,
	docKey types.DocRefKey,
	reqPack *change.Pack,
	maxSize int,
	statusChange bool,
	serverWrite *writeNames,
) ([]*database.ChangeInfo, *database.DocInfo, int64, change.Checkpoint, error) {
	cpBeforePush := clientInfo.Checkpoint(docKey.DocID)

	// 01. Filter out changes that are already pushed.
	var pushables []*database.ChangeInfo
	var pushableChanges []*change.Change
	for _, cn := range reqPack.Changes {
		if cn.ID().ClientSeq() <= cpBeforePush.ClientSeq {
			logging.From(ctx).Warnf(
				"change already pushed, clientSeq: %d, cp: %d",
				cn.ID().ClientSeq(),
				cpBeforePush.ClientSeq,
			)
			continue
		}
		info, err := database.NewFromChange(docKey, cn)
		if err != nil {
			return nil, nil, time.InitialLamport, change.InitialCheckpoint, err
		}

		pushables = append(pushables, info)
		pushableChanges = append(pushableChanges, cn)
	}

	// 02. Push the changes to the database.
	// NOTE(hackerwins): The lock must be acquired before the epoch check
	// because FindDocInfoByRefKey populates the docCache. Without the lock,
	// a concurrent goroutine's stale MongoDB read can overwrite a fresher
	// cache entry, causing ErrConflictOnUpdate in CreateChangeInfos.
	// ServerSeq validation also belongs here so it observes the same locked
	// DocInfo snapshot and never runs ahead of epoch mismatch handling.
	if len(pushables) > 0 || reqPack.IsRemoved {
		locker := be.Lockers.Locker(DocPushKey(docKey))
		defer locker.Unlock()

		currentDocInfo, err := be.DB.FindDocInfoByRefKey(ctx, docKey)
		if err != nil {
			return nil, nil, time.InitialLamport, change.InitialCheckpoint, err
		}

		clientDocInfo := clientInfo.Documents[docKey.DocID]
		epochMismatch := clientDocInfo != nil && clientDocInfo.Epoch != currentDocInfo.Epoch
		if epochMismatch {
			// 03. Discard stale-epoch changes before storing them.
			// pushPack runs before preparePack. Without this check, stale-epoch
			// changes would be inserted into the in-memory changeCache, polluting
			// it with operations that reference pre-compaction CRDT node IDs.
			// preparePack will return ErrEpochMismatch to the client downstream.
			//
			// A server write pushes only, and a push-only reply skips that
			// check, so the write would be dropped while its caller reports
			// success. Refuse it instead, so it is rebuilt at the new epoch.
			if clientInfo.IsServerClient() && len(pushables) > 0 {
				return nil, nil, time.InitialLamport, change.InitialCheckpoint, fmt.Errorf(
					"server write built at epoch %d of %s, compacted to %d: %w",
					clientDocInfo.Epoch, docKey, currentDocInfo.Epoch, ErrServerWriteConflict,
				)
			}
			if len(pushables) > 0 {
				logging.From(ctx).Warnf(
					"discarding %d changes from stale epoch: client(%d) != doc(%d)",
					len(pushables),
					clientDocInfo.Epoch,
					currentDocInfo.Epoch,
				)
				pushables = nil
			}
		} else if reqPack.Checkpoint.ServerSeq > currentDocInfo.ServerSeq {
			return nil, nil, time.InitialLamport, change.InitialCheckpoint, connect.NewError(
				connect.CodeInvalidArgument,
				errors.InvalidArgument("checkpoint serverSeq exceeds server state").WithCode("ErrInvalidServerSeq"),
			)
		}

		// 03b. Refuse a server write another write, or a client edit that
		// may have removed a node it names, has overtaken. See
		// checkServerWriteHead.
		if clientInfo.IsServerClient() && len(pushables) > 0 && !epochMismatch {
			if err := checkServerWriteHead(
				ctx, be, docKey, cpBeforePush.ServerSeq, currentDocInfo.ServerSeq, serverWrite, pushableChanges,
			); err != nil {
				return nil, nil, time.InitialLamport, change.InitialCheckpoint, err
			}
		}

		// 04. Enforce MaxSizePerDocument. A detach or remove still goes
		// through, so a client is never stuck on an over-quota document, but
		// its changes are discarded when they would grow the document:
		// otherwise attach, push in the detach pack and re-attach would walk
		// around the gate.
		if len(pushables) > 0 {
			if err := checkDocumentSize(
				ctx, be, docKey, currentDocInfo.ServerSeq, maxSize, pushableChanges,
			); err != nil {
				if !statusChange || !stderrors.Is(err, document.ErrDocumentSizeExceedsLimit) {
					return nil, nil, time.InitialLamport, change.InitialCheckpoint, err
				}
				logging.From(ctx).Warnf("discarding %d changes from a detach or remove: %v", len(pushables), err)
				pushables = nil
			}
		}
	}
	docInfo, cpAfterPush, err := be.DB.CreateChangeInfos(
		ctx,
		docKey,
		cpBeforePush,
		pushables,
		reqPack.IsRemoved,
	)
	if err != nil {
		return nil, nil, time.InitialLamport, change.InitialCheckpoint, err
	}

	initialSeq := docInfo.ServerSeq - int64(len(pushables))
	if len(reqPack.Changes) > 0 {
		logging.From(ctx).Debugf(
			"PUSH: '%s' pushes %d changes into '%s', rejected %d changes, serverSeq: %d -> %d, cp: %s",
			clientInfo.Key,
			len(pushables),
			docInfo.Key,
			len(reqPack.Changes)-len(pushables),
			initialSeq,
			docInfo.ServerSeq,
			cpAfterPush,
		)
	}

	return pushables, docInfo, initialSeq, cpAfterPush, nil
}

func pullPack(
	ctx context.Context,
	be *backend.Backend,
	clientInfo *database.ClientInfo,
	snapshotThreshold int64,
	docInfo *database.DocInfo,
	reqPack *change.Pack,
	pushed []*database.ChangeInfo,
	cpAfterPush change.Checkpoint,
	initialSeq int64,
	opts PushPullOptions,
) (*ServerPack, error) {
	// 01. pull changes or a snapshot from the database and create a response pack.
	resPack, err := preparePack(ctx, be, clientInfo, snapshotThreshold,
		docInfo, reqPack, pushed, cpAfterPush, initialSeq, opts)

	if err != nil {
		// NOTE(hackerwins): When a client detaches after a compaction, the epoch
		// mismatch makes change sync impossible. But detach only needs to update
		// the client's status — syncing old-epoch changes is meaningless. So we
		// skip the pull and return an empty pack to let the detach proceed.
		isDetachOrRemove := opts.Status == document.StatusDetached ||
			opts.Status == document.StatusRemoved
		if stderrors.Is(err, ErrEpochMismatch) && isDetachOrRemove {
			resPack = NewServerPack(docInfo.Key, change.Checkpoint{
				ServerSeq: reqPack.Checkpoint.ServerSeq,
				ClientSeq: cpAfterPush.ClientSeq,
			}, nil, nil)
		} else {
			return nil, err
		}
	}
	resPack.ApplyDocInfo(docInfo)

	// 02. update the document's status in the client.
	if err := clientInfo.UpdateDocStatus(docInfo.ID, opts.Status, resPack.Checkpoint); err != nil {
		return nil, err
	}

	// 03. update client's vector and checkpoint to DB.
	// Skip both minVV tracking and response VV when this PushPull is
	// flagged as GC-free. The client never consumes the response VV for
	// tombstone GC, and excluding it from minVV is correct because
	// tombstones do not need to be kept alive for this client. See
	// docs/design/disable-gc-on-attach.md.
	if opts.DisableGC {
		if resPack.SnapshotLen() > 0 {
			// Snapshot pulls must still carry the doc's max lamport so the
			// opt-out client's change clock catches up; otherwise its
			// subsequent local Changes are produced with ticks far behind
			// the server's actual state. Truncate the full VV that
			// pullSnapshot populated down to a single entry keyed by the
			// requesting client's own actor: this preserves lamport
			// progression via SetClocks while keeping the size-1 invariant
			// the opt-out client maintains. Key on OwnActorID
			// (StableActorID for new SDKs) so the entry matches the actor
			// the client stamps into its own changes; otherwise its
			// SetClocks would write the lamport under the wrong actor and its
			// local clock would not advance.
			actorID, err := clientInfo.OwnActorID()
			if err != nil {
				return nil, err
			}
			maxLamport := resPack.VersionVector.MaxLamport()
			resPack.VersionVector = time.VersionVector{actorID: maxLamport}
		} else {
			// Change pulls do not need a pack-level lamport hint: each
			// Change.ID carries its own lamport that the client uses
			// directly via SyncLamport.
			resPack.VersionVector = nil
		}
	} else if !clientInfo.IsServerClient() {
		// The system client is not a replica: it is never stored and never
		// detaches, so a row stored for it would hold the min version vector
		// back for good. Its reply is discarded, so it needs no vector either.
		// See docs/design/server-writes.md.
		minVersionVector, err := be.DB.UpdateMinVersionVector(ctx, clientInfo, docInfo.RefKey(), reqPack.VersionVector)
		if err != nil {
			return nil, err
		}
		// Attach the vector only to a reply the client may collect with: one
		// that carries the changes the vector already accounts for. A snapshot
		// reply was collected server-side and carries the document's own
		// vector instead. A push-only reply pulls nothing, so the client has
		// not applied those remote changes; collecting with it would purge the
		// tombstones they anchor on and leave every retry of the next full
		// pull unable to apply them ("node not found"). That pull's reply
		// carries the vector, after its changes. See
		// docs/design/garbage-collection.md.
		if resPack.SnapshotLen() == 0 && opts.Mode != types.SyncModePushOnly {
			// The vector was read after the changes above. A producer's row
			// is written only after its changes are stored, so every change
			// made before its producer saw a removal this vector covers is
			// stored by now, but it may have landed after this request's
			// push. Pull up to the seq stored now so the vector never covers
			// a change the reply omits. A detaching or removing client
			// drops the document, so only an attached one needs this.
			if opts.Status == document.StatusAttached {
				cpBeforeLater := resPack.Checkpoint
				if err := pullLaterChanges(ctx, be, clientInfo, docInfo, reqPack, cpAfterPush, resPack); err != nil {
					return nil, err
				}
				if resPack.Checkpoint != cpBeforeLater {
					if err := clientInfo.UpdateDocStatus(docInfo.ID, opts.Status, resPack.Checkpoint); err != nil {
						return nil, err
					}
				}
			}
			resPack.VersionVector = minVersionVector
		}
	}
	if !clientInfo.IsServerClient() {
		if err := be.DB.UpdateClientInfoAfterPushPull(ctx, clientInfo, docInfo); err != nil {
			return nil, err
		}
	}

	return resPack, nil
}

// preparePack prepares the response pack for the given request pack. pushed
// are the changes of it that pushPack stored.
func preparePack(
	ctx context.Context,
	be *backend.Backend,
	clientInfo *database.ClientInfo,
	snapshotThreshold int64,
	docInfo *database.DocInfo,
	reqPack *change.Pack,
	pushed []*database.ChangeInfo,
	cpAfterPush change.Checkpoint,
	initialServerSeq int64,
	opts PushPullOptions,
) (*ServerPack, error) {
	// NOTE(hackerwins): If the client is push-only, it does not need to pull changes.
	// So, just return the checkpoint with server seq after pushing changes.
	if opts.Mode == types.SyncModePushOnly {
		return NewServerPack(docInfo.Key, change.Checkpoint{
			ServerSeq: reqPack.Checkpoint.ServerSeq,
			ClientSeq: cpAfterPush.ClientSeq,
		}, nil, nil), nil
	}

	// Compare epochs first: if the document has been compacted since the
	// client last synced, serverSeq values from different epochs cannot
	// be compared.
	if clientDocInfo := clientInfo.Documents[docInfo.ID]; clientDocInfo != nil && clientDocInfo.Epoch != docInfo.Epoch {
		return nil, fmt.Errorf(
			"client epoch(%d) != document epoch(%d): %w",
			clientDocInfo.Epoch,
			docInfo.Epoch,
			ErrEpochMismatch,
		)
	}

	if initialServerSeq < reqPack.Checkpoint.ServerSeq {
		return nil, errors.InvalidArgument(
			"checkpoint serverSeq exceeds server state",
		).WithCode("ErrInvalidServerSeq")
	}

	// Pull changes from DB if the size of changes for the response is less than the snapshot threshold.
	if initialServerSeq-reqPack.Checkpoint.ServerSeq < snapshotThreshold {
		cpAfterPull, pulledChanges, err := pullChangeInfos(
			ctx,
			be,
			clientInfo,
			docInfo,
			reqPack,
			cpAfterPush,
			reqPack.Checkpoint.ServerSeq+1,
			initialServerSeq,
			docInfo.ServerSeq,
		)
		if err != nil {
			return nil, err
		}

		return NewServerPack(docInfo.Key, cpAfterPull, pulledChanges, nil), nil
	}

	// NOTE(hackerwins): If the size of changes for the response is greater than the snapshot threshold,
	// we pull the snapshot from DB to reduce the size of the response.
	return pullSnapshot(ctx, be, clientInfo, docInfo, reqPack, pushed, cpAfterPush, initialServerSeq, opts)
}

// completePullSnapshot brings the document, built at the server seq before this
// request's push, up to the server seq of the response and collects it. pushed
// are the changes this request stored. It returns that server seq, or a
// baseApplyError if a change does not apply or, on a collected document, brings
// collected text back.
func completePullSnapshot(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	pushed []*change.Change,
	doc *document.InternalDocument,
	collected bool,
) (int64, error) {
	baseSeq := doc.Checkpoint().ServerSeq

	// Apply only the changes this request stored, not every change it carries:
	// a client whose reply was lost sends the stored ones again, and the
	// document already has them. The client drops its changes up to the
	// reply's client seq and applies the snapshot without them.
	if len(pushed) > 0 {
		if err := doc.ApplyChangePack(change.NewPack(
			docInfo.Key,
			doc.Checkpoint().NextServerSeq(docInfo.ServerSeq),
			pushed,
			nil,
			nil,
		), be.Config.SnapshotDisableGC); err != nil {
			return 0, &baseApplyError{baseSeq: baseSeq, err: err}
		}
	}

	serverSeq := docInfo.ServerSeq
	if !be.Config.SnapshotDisableGC {
		// Read the vector before fixing the server seq of the snapshot, then
		// bring the snapshot up to the seq stored now. A change pushed by
		// another client after this request's push may anchor on a node the
		// vector covers; it must be in the snapshot before the copy is
		// collected, or the client could never apply it.
		vector, err := be.DB.GetMinVersionVector(ctx, docInfo.RefKey(), doc.VersionVector())
		if err != nil {
			return 0, err
		}
		if serverSeq, err = latestServerSeq(ctx, be, docInfo); err != nil {
			return 0, err
		}
		if serverSeq > docInfo.ServerSeq {
			changes, err := be.DB.FindChangesBetweenServerSeqs(
				ctx,
				docInfo.RefKey(),
				docInfo.ServerSeq+1,
				serverSeq,
			)
			if err != nil {
				return 0, err
			}
			if err := doc.ApplyChangePack(change.NewPack(
				docInfo.Key,
				doc.Checkpoint().NextServerSeq(serverSeq),
				changes,
				nil,
				nil,
			), true); err != nil {
				return 0, &baseApplyError{baseSeq: baseSeq, err: err}
			}
		}

		if collected && doc.Root().NamedCollected() {
			return 0, &baseApplyError{baseSeq: baseSeq, err: errNamedCollected}
		}
		if _, err := doc.GarbageCollect(vector); err != nil {
			return 0, err
		}
	}

	return serverSeq, nil
}

// afterSnapshotBuild, when set, runs in pullSnapshot right after the build
// has cached its document. It is a test seam; production code never sets it.
var afterSnapshotBuild func(ctx context.Context, refKey types.DocRefKey)

// afterSnapshotPull, when set, runs in pullSnapshot after the answer is built
// and before it is cached. It is a test seam; production code never sets it.
var afterSnapshotPull func(ctx context.Context, refKey types.DocRefKey)

// pullSnapshot pulls the snapshot from DB.
func pullSnapshot(
	ctx context.Context,
	be *backend.Backend,
	clientInfo *database.ClientInfo,
	docInfo *database.DocInfo,
	reqPack *change.Pack,
	pushed []*database.ChangeInfo,
	cpAfterPush change.Checkpoint,
	initialServerSeq int64,
	opts PushPullOptions,
) (*ServerPack, error) {
	pushedChanges := make([]*change.Change, 0, len(pushed))
	for _, info := range pushed {
		cn, err := info.ToChange()
		if err != nil {
			return nil, err
		}
		pushedChanges = append(pushedChanges, cn)
	}

	// base is the document the build cached, which doc is a copy of. The
	// answer replaces it only if nothing has replaced or evicted it by then.
	// Take it from the build itself: reading the entry back could already see
	// another request's eviction or replacement.
	doc, base, err := buildInternalDocForServerSeq(ctx, be, docInfo, initialServerSeq)
	if err != nil {
		return nil, err
	}
	if afterSnapshotBuild != nil {
		afterSnapshotBuild(ctx, docInfo.RefKey())
	}

	serverSeq, err := completePullSnapshot(ctx, be, docInfo, pushedChanges, doc, true)
	var applyErr *baseApplyError
	if stderrors.As(err, &applyErr) {
		// The document came from the cache, which is collected, and a change
		// stored after it names or restores a node it no longer has. Start
		// over from the stored snapshot.
		logCacheRebuild(ctx, "PULL", docInfo, applyErr)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		be.Metrics.AddSnapshotRebuild(applyErr.cacheReason())
		be.Cache.Snapshot.Remove(docInfo.RefKey())
		base = nil
		if doc, err = BuildUncollectedDoc(ctx, be, docInfo, initialServerSeq); err != nil {
			return nil, err
		}
		serverSeq, err = completePullSnapshot(ctx, be, docInfo, pushedChanges, doc, false)
	}
	if err != nil {
		return nil, err
	}
	cpAfterPull := cpAfterPush.NextServerSeq(serverSeq)

	// Belt-and-suspenders for presenceless documents: clear the in-memory
	// presence map so any downstream branch sees no cached entries, and
	// pass a nil presence map into SnapshotToBytes so the wire bytes carry
	// an empty map regardless of what the doc has accumulated.
	presences := doc.AllPresences()
	if opts.DisablePresence {
		doc.ResetPresences()
		presences = nil
	}

	snapshot, err := converter.SnapshotToBytes(doc.RootObject(), presences)
	if err != nil {
		return nil, err
	}

	logging.From(ctx).Debugf(
		"PULL: '%s' build snapshot with changes(%d~%d) from '%s', cp: %s",
		clientInfo.Key,
		reqPack.Checkpoint.ServerSeq+1,
		initialServerSeq,
		docInfo.Key,
		cpAfterPull,
	)

	pack := NewServerPack(docInfo.Key, cpAfterPull, nil, snapshot)
	pack.VersionVector = doc.VersionVector()

	// Keep the document as the cached one. It holds every change stored up to
	// serverSeq and was collected with a vector read before that seq, so no
	// stored change names a node it purged, as for the client that gets it.
	// The build at initialServerSeq cannot be collected when this request
	// pushed a change, as every SDK attach does (see collectForCache). From
	// here on the document is only read.
	//
	// Keep it only while the entry is still base. Another request may have
	// evicted base as wrong, and doc, built on base, would be as wrong; or it
	// may have cached a later document. After the rebuild from the stored
	// snapshot base is nil, and doc is kept only if the slot is still empty.
	// A cancelled request keeps nothing, since some range readers ignore ctx
	// (see BuildInternalDocForServerSeq).
	if afterSnapshotPull != nil {
		afterSnapshotPull(ctx, docInfo.RefKey())
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	be.Cache.Snapshot.AddIf(docInfo.RefKey(), doc, func(current *document.InternalDocument, ok bool) bool {
		if base == nil {
			return !ok
		}
		return ok && current == base
	})
	return pack, nil
}

func pullChangeInfos(
	ctx context.Context,
	be *backend.Backend,
	clientInfo *database.ClientInfo,
	docInfo *database.DocInfo,
	reqPack *change.Pack,
	cpAfterPush change.Checkpoint,
	fromServerSeq int64,
	toServerSeq int64,
	cpServerSeq int64,
) (change.Checkpoint, []*database.ChangeInfo, error) {
	pulledChanges, err := be.DB.FindChangeInfosBetweenServerSeqs(
		ctx,
		docInfo.RefKey(),
		fromServerSeq,
		toServerSeq,
	)
	if err != nil {
		return change.InitialCheckpoint, nil, err
	}

	// NOTE(hackerwins, humdrum): Remove changes from the pulled if the client already has them.
	// This could happen when the client has pushed changes and the server receives the changes
	// and stores them in the DB, but fails to send the response to the client.
	// And it could also happen when the client sync with push-only mode and then sync with pull mode.
	//
	// See the following test case for more details:
	//   "sync option with mixed mode test" in integration/client_test.go
	var filteredChanges []*database.ChangeInfo
	for _, pulledChange := range pulledChanges {
		// Recognize the change as this client's own via compare-both: old SDKs
		// stamp the per-session ID, new SDKs stamp the StableActorID. Both must
		// dedup, or a stable-actor client's own changes echo back and re-apply
		// (non-idempotent ops double-count).
		if clientInfo.IsOwnActor(pulledChange.ActorID) && cpAfterPush.ClientSeq >= pulledChange.ClientSeq {
			continue
		}

		// Defensive: drop any stray presence from cached or older rows on
		// the way to the wire. Strip on a clone so the cache's shared
		// pointer stays untouched, and drop the change entirely if the
		// strip leaves it carrying no operations.
		if docInfo.DisablePresence && pulledChange.PresenceChange != nil {
			pulledChange = pulledChange.DeepCopy()
			pulledChange.PresenceChange = nil
			if !pulledChange.HasOperations() {
				continue
			}
		}

		filteredChanges = append(filteredChanges, pulledChange)
	}

	cpAfterPull := cpAfterPush.NextServerSeq(cpServerSeq)

	if len(pulledChanges) > 0 {
		logging.From(ctx).Debugf(
			"PULL: '%s' pulls %d changes(%d~%d) from '%s', cp: %s, filtered changes: %d",
			clientInfo.Key,
			len(pulledChanges),
			pulledChanges[0].ServerSeq,
			pulledChanges[len(pulledChanges)-1].ServerSeq,
			docInfo.Key,
			cpAfterPull,
			len(filteredChanges),
		)
	}

	return cpAfterPull, filteredChanges, nil
}

// latestServerSeq returns the server seq of the document as stored now. It
// returns docInfo's own seq when the document has moved to another epoch,
// since seqs of different epochs cannot be compared.
func latestServerSeq(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
) (int64, error) {
	latest, err := be.DB.FindDocInfoByRefKey(ctx, docInfo.RefKey())
	if err != nil {
		return 0, err
	}
	if latest.Epoch != docInfo.Epoch {
		return docInfo.ServerSeq, nil
	}

	return max(docInfo.ServerSeq, latest.ServerSeq), nil
}

// pullLaterChanges appends to resPack the changes stored after its checkpoint,
// i.e. those other clients pushed after this request's push.
func pullLaterChanges(
	ctx context.Context,
	be *backend.Backend,
	clientInfo *database.ClientInfo,
	docInfo *database.DocInfo,
	reqPack *change.Pack,
	cpAfterPush change.Checkpoint,
	resPack *ServerPack,
) error {
	serverSeq, err := latestServerSeq(ctx, be, docInfo)
	if err != nil {
		return err
	}
	if serverSeq <= resPack.Checkpoint.ServerSeq {
		return nil
	}

	cpAfterPull, changes, err := pullChangeInfos(
		ctx,
		be,
		clientInfo,
		docInfo,
		reqPack,
		cpAfterPush,
		resPack.Checkpoint.ServerSeq+1,
		serverSeq,
		serverSeq,
	)
	if err != nil {
		return err
	}
	resPack.ChangeInfos = append(resPack.ChangeInfos, changes...)
	resPack.Checkpoint = cpAfterPull

	return nil
}

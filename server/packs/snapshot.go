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
	"errors"
	"fmt"
	gotime "time"

	"go.uber.org/zap"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/document/yson"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/backend/sync"
	"github.com/yorkie-team/yorkie/server/logging"
	"github.com/yorkie-team/yorkie/server/profiling/prometheus"
)

var (
	// ErrUnexpectedRevisionType is returned when the revision type is unexpected.
	ErrUnexpectedRevisionType = fmt.Errorf("unexpected revision type")
)

// SnapshotKey creates a new sync.Key of Snapshot for the given document.
func SnapshotKey(projectID types.ID, docKey key.Key) sync.Key {
	return sync.NewKey(fmt.Sprintf("snapshot-%s-%s", projectID, docKey))
}

// BuildDocForCheckpoint returns a new document for the given checkpoint.
func BuildDocForCheckpoint(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	cp change.Checkpoint,
	actorID time.ActorID,
) (*document.Document, error) {
	internalDoc, err := BuildInternalDocForServerSeq(ctx, be, docInfo, cp.ServerSeq)
	if err != nil {
		return nil, err
	}

	// The caller edits this document and pushes the result as a change, so the
	// server is a producer here. Collect it as the cached document used to be
	// collected, so the server does not name a node that clients may already
	// have purged.
	if !be.Config.SnapshotDisableGC {
		vector, err := be.DB.GetMinVersionVector(ctx, docInfo.RefKey(), internalDoc.VersionVector())
		if err != nil {
			return nil, err
		}
		if _, err := internalDoc.GarbageCollect(vector); err != nil {
			return nil, err
		}
	}

	internalDoc.SetActor(actorID)
	internalDoc.SyncCheckpoint(cp.ServerSeq, cp.ClientSeq)
	return internalDoc.ToDocument(), nil
}

// BuildInternalDocForServerSeq returns a new document for the given serverSeq.
//
// The copy kept in the snapshot cache is garbage-collected with the minimum
// version vector, so a long-lived document does not hold every tombstone it
// ever had. Use BuildUncollectedDoc for a result that is stored.
//
// A stored change can still anchor on a node that vector covers: its producer
// had seen the node removed but had not purged it yet (yorkie#2443). Such a
// change cannot be applied on the collected copy, so the cache entry is
// evicted and the document is rebuilt from the closest stored snapshot, which
// is never collected. A cached document that cannot be copied, or on which an
// undo brings collected text back, is treated the same. Nothing else triggers
// the rebuild; database errors and a cancelled context are returned as is.
func BuildInternalDocForServerSeq(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	serverSeq int64,
) (*document.InternalDocument, error) {
	doc, _, err := buildInternalDocForServerSeq(ctx, be, docInfo, serverSeq)
	return doc, err
}

// buildInternalDocForServerSeq is BuildInternalDocForServerSeq that also
// returns the document it added to the snapshot cache, of which the first
// result is a copy. A caller that later replaces the entry compares against
// it: reading the entry back after the build can see an eviction or a
// replacement that happened in between.
func buildInternalDocForServerSeq(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	serverSeq int64,
) (*document.InternalDocument, *document.InternalDocument, error) {
	doc, err := buildFromCache(ctx, be, docInfo, serverSeq)
	var applyErr *baseApplyError
	if errors.As(err, &applyErr) {
		logCacheRebuild(ctx, "SNAP", docInfo, applyErr)
		// NOTE: A cancelled request must not evict the base or cache a
		// rebuild; some range readers ignore ctx, so check it at both
		// boundaries.
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		be.Metrics.AddSnapshotRebuild(applyErr.cacheReason())
		be.Cache.Snapshot.Remove(docInfo.RefKey())
		if doc, err = BuildUncollectedDoc(ctx, be, docInfo, serverSeq); err == nil {
			err = ctx.Err()
		}
	} else if err == nil && doc == nil {
		doc, err = BuildUncollectedDoc(ctx, be, docInfo, serverSeq)
	}
	if err != nil {
		return nil, nil, err
	}

	if err := collectForCache(ctx, be, docInfo, doc); err != nil {
		return nil, nil, err
	}

	// NOTE(hackerwins): Store the last accessed document in the cache.
	be.Cache.Snapshot.Add(docInfo.RefKey(), doc)

	if logging.Enabled(zap.DebugLevel) {
		logging.From(ctx).Debugf(
			"after build at %d: elements: %d removeds: %d, %s",
			serverSeq,
			doc.Root().ElementMapLen(),
			doc.Root().GarbageElementLen(),
			doc.RootObject().Marshal(),
		)
	}

	cp, err := doc.DeepCopy()
	if err != nil {
		return nil, nil, err
	}
	return cp, doc, nil
}

// collectForCache collects the document with the minimum version vector. It
// leaves the document alone if changes are already stored after it: one of
// them can name a node the vector covers, because the vector may count what
// its producer saw only after writing it.
func collectForCache(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	doc *document.InternalDocument,
) error {
	if be.Config.SnapshotDisableGC || doc.GarbageLen() == 0 {
		return nil
	}

	// Read the vector before the server seq, so that a change stored in
	// between is noticed.
	vector, err := be.DB.GetMinVersionVector(ctx, docInfo.RefKey(), doc.VersionVector())
	if err != nil {
		return err
	}
	latest, err := latestServerSeq(ctx, be, docInfo)
	if err != nil {
		return err
	}
	if latest > doc.Checkpoint().ServerSeq {
		return nil
	}

	_, err = doc.GarbageCollect(vector)
	return err
}

// errNamedCollected is the reason of a baseApplyError when a stored change
// named something the cached document collected (Root.NamedCollected). Nothing
// fails then, but the change can land elsewhere than the stored changes put it,
// and a client that gets the document would differ for good.
var errNamedCollected = errors.New("a change named what the cached document collected")

// baseApplyError is returned when stored changes cannot be applied on a
// non-empty base, the cached document or a stored snapshot, or when the cached
// document cannot be copied or a change named what it collected. A rebuild from
// serverSeq 0 may still succeed.
type baseApplyError struct {
	baseSeq int64
	err     error
}

func (e *baseApplyError) Error() string {
	return fmt.Sprintf("apply changes on base %d: %v", e.baseSeq, e.err)
}

func (e *baseApplyError) Unwrap() error {
	return e.err
}

// logCacheRebuild logs that the cached document is dropped for e: as a
// warning, unless it is the expected errNamedCollected.
func logCacheRebuild(ctx context.Context, op string, docInfo *database.DocInfo, e *baseApplyError) {
	logf := logging.From(ctx).Warnf
	if errors.Is(e, errNamedCollected) {
		logf = logging.From(ctx).Infof
	}
	logf("%s: rebuild '%s' after the cached document at %d failed: %v", op, docInfo.Key, e.baseSeq, e.err)
}

// cacheReason is the reason to count when the cached document is dropped for e.
func (e *baseApplyError) cacheReason() string {
	if errors.Is(e, errNamedCollected) {
		return prometheus.SnapshotRebuildCollected
	}
	return prometheus.SnapshotRebuildCache
}

// buildFromScratch builds the document at serverSeq by applying the stored
// changes from serverSeq 1 on an empty document, with the range query a build
// from the empty snapshot at serverSeq 0 uses. The stored changes can have
// server_seq gaps, so their count is not serverSeq: a presence-only change
// takes a server seq but is not stored (MongoDB keeps it only in a per-node
// cache), and it does not change the root.
func buildFromScratch(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	serverSeq int64,
) (*document.InternalDocument, error) {
	doc := document.NewInternalDocument(docInfo.Key)
	changes, err := be.DB.FindChangesBetweenServerSeqs(
		ctx,
		docInfo.RefKey(),
		doc.Checkpoint().ServerSeq+1,
		serverSeq,
	)
	if err != nil {
		return nil, err
	}

	if err := doc.ApplyChangePack(change.NewPack(
		docInfo.Key,
		change.InitialCheckpoint.NextServerSeq(serverSeq),
		changes,
		nil,
		nil,
	), true); err != nil {
		return nil, err
	}

	return doc, nil
}

// buildFromCache builds the document on the cached one. It returns nil if there
// is no cached document or if it is already past serverSeq.
func buildFromCache(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	serverSeq int64,
) (*document.InternalDocument, error) {
	cached, ok := be.Cache.Snapshot.Get(docInfo.RefKey())
	if !ok || serverSeq < cached.Checkpoint().ServerSeq {
		return nil, nil
	}

	doc, err := cached.DeepCopy()
	if err != nil {
		// The entry would fail every later build too. Let the caller evict it.
		return nil, &baseApplyError{baseSeq: cached.Checkpoint().ServerSeq, err: err}
	}
	if err := applyStoredChanges(ctx, be, docInfo, doc, serverSeq); err != nil {
		return nil, err
	}
	if doc.Root().NamedCollected() {
		return nil, &baseApplyError{baseSeq: cached.Checkpoint().ServerSeq, err: errNamedCollected}
	}

	return doc, nil
}

// BuildUncollectedDoc returns a new document for the given serverSeq, built
// from the closest stored snapshot without the cache and without garbage
// collection. It equals a replay of the stored changes from serverSeq 0, so
// what is written back to the database is built here.
//
// If the stored changes cannot be applied on the stored snapshot, for example
// one collected by a server before v0.6.13, the document is rebuilt once from
// serverSeq 0.
func BuildUncollectedDoc(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	serverSeq int64,
) (*document.InternalDocument, error) {
	info, err := be.DB.FindClosestSnapshotInfo(ctx, docInfo.RefKey(), serverSeq, true)
	if err != nil {
		return nil, err
	}
	doc, err := document.NewInternalDocumentFromSnapshot(
		docInfo.Key,
		info.ServerSeq,
		info.Lamport,
		info.VersionVector,
		info.Snapshot,
	)
	if err != nil {
		return nil, err
	}

	err = applyStoredChanges(ctx, be, docInfo, doc, serverSeq)
	var applyErr *baseApplyError
	if !errors.As(err, &applyErr) {
		if err != nil {
			return nil, err
		}
		return doc, nil
	}

	logging.From(ctx).Warnf(
		"SNAP: rebuild '%s' from serverSeq 0 after the snapshot at %d failed: %v",
		docInfo.Key, applyErr.baseSeq, applyErr.err,
	)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	be.Metrics.AddSnapshotRebuild(prometheus.SnapshotRebuildStored)
	return buildFromScratch(ctx, be, docInfo, serverSeq)
}

// applyStoredChanges brings the document up to serverSeq with the stored
// changes. It returns a baseApplyError if they do not apply on a document that
// is not empty.
func applyStoredChanges(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	doc *document.InternalDocument,
	serverSeq int64,
) error {
	baseSeq := doc.Checkpoint().ServerSeq
	changes, err := be.DB.FindChangesBetweenServerSeqs(ctx, docInfo.RefKey(), baseSeq+1, serverSeq)
	if err != nil {
		return err
	}

	if err := doc.ApplyChangePack(change.NewPack(
		docInfo.Key,
		change.InitialCheckpoint.NextServerSeq(serverSeq),
		changes,
		nil,
		nil,
	), true); err != nil {
		if baseSeq > 0 {
			return &baseApplyError{baseSeq: baseSeq, err: err}
		}
		return err
	}

	return nil
}

// storeSnapshot stores the snapshot for the given document if needed.
func storeSnapshot(
	ctx context.Context,
	be *backend.Backend,
	snapshotInterval int64,
	docInfo *database.DocInfo,
) error {
	// NOTE(hackerwins): If the snapshot is already being created by another routine,
	// it is not necessary to recreate it, so we can skip it.
	locker, ok := be.Lockers.LockerWithTryLock(SnapshotKey(docInfo.ProjectID, docInfo.Key))
	if !ok {
		return nil
	}
	defer locker.Unlock()

	start := gotime.Now()

	// 01. get the closest snapshot's metadata of this docInfo
	docRefKey := docInfo.RefKey()
	info, err := be.DB.FindClosestSnapshotInfo(
		ctx,
		docRefKey,
		docInfo.ServerSeq,
		false,
	)
	if err != nil {
		return err
	}
	if info.ServerSeq == docInfo.ServerSeq {
		return nil
	}
	if docInfo.ServerSeq-info.ServerSeq < snapshotInterval {
		return nil
	}

	// 02. retrieve the changes between last snapshot and current docInfo
	changes, err := be.DB.FindChangesBetweenServerSeqs(
		ctx,
		docRefKey,
		info.ServerSeq+1,
		docInfo.ServerSeq,
	)
	if err != nil {
		return err
	}

	// 03. Fetch the snapshot info including its snapshot.
	if info.ID != "" {
		info, err = be.DB.FindSnapshotInfo(ctx, info.DocRefKey(), info.ServerSeq)
		if err != nil {
			return err
		}
	}

	doc, err := document.NewInternalDocumentFromSnapshot(
		docInfo.Key,
		info.ServerSeq,
		info.Lamport,
		info.VersionVector,
		info.Snapshot,
	)
	if err != nil {
		return err
	}

	pack := change.NewPack(
		docInfo.Key,
		change.InitialCheckpoint.NextServerSeq(docInfo.ServerSeq),
		changes,
		nil,
		nil,
	)

	if err := doc.ApplyChangePack(pack, true); err != nil {
		// The stored snapshot cannot absorb the changes, for example one
		// collected by an older server. Rebuild from serverSeq 0 rather than
		// fail every later snapshot of this document.
		if info.ServerSeq == 0 {
			return err
		}
		logging.From(ctx).Warnf(
			"SNAP: rebuild '%s' from serverSeq 0 after the snapshot at %d failed: %v",
			docInfo.Key, info.ServerSeq, err,
		)
		be.Metrics.AddSnapshotRebuild(prometheus.SnapshotRebuildStored)
		if doc, err = buildFromScratch(ctx, be, docInfo, docInfo.ServerSeq); err != nil {
			return err
		}
	}
	verifyCachedDoc(ctx, be, docInfo, doc, info.ServerSeq, changes)

	// 04b. Drop presence before persisting when the document opted out.
	// Defensive against snapshot rows written before the flag existed: the
	// ApplyChangePack above can rehydrate cached presence onto the in-memory
	// doc, so reset right before CreateSnapshotInfo to keep the new
	// snapshots row clean.
	if docInfo.DisablePresence {
		doc.ResetPresences()
	}

	// 05. save the snapshot of the docInfo
	if err := be.DB.CreateSnapshotInfo(
		ctx,
		docRefKey,
		doc,
	); err != nil {
		logging.From(ctx).Errorf(
			"SNAP: failed to store snapshot '%s', serverSeq: %d: %v",
			docInfo.Key,
			doc.Checkpoint().ServerSeq,
			err,
		)
		return err
	}

	logging.From(ctx).Infof(
		"SNAP: '%s', serverSeq: %d",
		docInfo.Key,
		doc.Checkpoint().ServerSeq,
	)

	// 06. Store a revision of the snapshot, unless nothing but presence moved.
	// Presence-only changes take a server_seq without carrying operations, so
	// they can drive the snapshot interval on their own. When no operation ran
	// since the previous snapshot, this snapshot has the same root as that one
	// and its revision would duplicate the previous revision, so skip it.
	if hasOperations(changes) {
		if err := storeRevision(ctx, be, docInfo, doc); err != nil {
			return err
		}
	}

	be.Metrics.ObservePushPullSnapshotDurationSeconds(gotime.Since(start).Seconds())

	return nil
}

// verifyCachedDoc compares the cached document with the uncollected one built
// for the snapshot, and evicts it if they differ. Collection can make a stored
// change land elsewhere without an error, and nothing else would notice. An
// undo that brings collected text back evicts it too, as the next build from it
// would. changes are the stored changes since the previous snapshot at prevSeq.
func verifyCachedDoc(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	doc *document.InternalDocument,
	prevSeq int64,
	changes []*change.Change,
) {
	cached, ok := be.Cache.Snapshot.Get(docInfo.RefKey())
	if !ok || be.Config.SnapshotDisableGC {
		return
	}
	from, to := cached.Checkpoint().ServerSeq, doc.Checkpoint().ServerSeq
	if from > to {
		return
	}
	if from < prevSeq {
		// The changes do not reach back to it, and the next build is faster
		// from the new snapshot anyway.
		be.Cache.Snapshot.Remove(docInfo.RefKey())
		return
	}
	tail := changes
	for len(tail) > 0 && tail[0].ServerSeq() <= from {
		tail = tail[1:]
	}

	copied, err := cached.DeepCopy()
	if err == nil {
		err = copied.ApplyChangePack(change.NewPack(
			docInfo.Key,
			change.InitialCheckpoint.NextServerSeq(to),
			tail,
			nil,
			nil,
		), true)
	}
	if err == nil && copied.Root().NamedCollected() {
		logging.From(ctx).Infof(
			"SNAP: evict '%s' from the cache, a change after %d named what it collected",
			docInfo.Key, from,
		)
		be.Metrics.AddSnapshotRebuild(prometheus.SnapshotRebuildCollected)
		be.Cache.Snapshot.Remove(docInfo.RefKey())
		return
	}
	if err == nil && copied.RootObject().Marshal() == doc.RootObject().Marshal() {
		return
	}

	logging.From(ctx).Warnf(
		"SNAP: evict '%s' from the cache, the document at %d differs from the stored changes at %d: %v",
		docInfo.Key, from, to, err,
	)
	be.Metrics.AddSnapshotRebuild(prometheus.SnapshotRebuildMismatch)
	be.Cache.Snapshot.Remove(docInfo.RefKey())
}

// hasOperations returns true if any of the given changes carries an
// operation. A change without operations only moves presence, which the
// revision does not record.
func hasOperations(changes []*change.Change) bool {
	for _, cn := range changes {
		if cn.HasOperations() {
			return true
		}
	}

	return false
}

// storeRevision stores the revision for the given document if needed.
func storeRevision(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	doc *document.InternalDocument,
) error {
	docRefKey := docInfo.RefKey()
	projectInfo, err := be.DB.FindProjectInfoByID(ctx, docInfo.ProjectID)
	if err != nil {
		return fmt.Errorf("store revision: %w", err)
	}

	if !projectInfo.AutoRevisionEnabled {
		return nil
	}

	// Generate snapshot from the root object (YSON format)
	ysonRoot, err := yson.FromCRDT(doc.RootObject())
	if err != nil {
		return fmt.Errorf("store revision of %s: %w", docRefKey, err)
	}
	ysonObj, ok := ysonRoot.(yson.Object)
	if !ok {
		return fmt.Errorf("store revision of %s: %w", docRefKey, ErrUnexpectedRevisionType)
	}
	snapshot, err := ysonObj.Marshal()
	if err != nil {
		return fmt.Errorf("store revision of %s: %w", docRefKey, err)
	}

	// Create label and description for the revision.
	label := fmt.Sprintf("snapshot-%d", doc.Checkpoint().ServerSeq)
	description := fmt.Sprintf("Auto created revision of snapshot #%d", doc.Checkpoint().ServerSeq)

	if _, err := be.DB.CreateRevisionInfo(
		ctx,
		docRefKey,
		label,
		description,
		[]byte(snapshot),
		doc.Checkpoint().ServerSeq,
		docInfo.Epoch,
	); err != nil {
		return fmt.Errorf("store revision of %s: %w", docRefKey, err)
	}

	logging.From(ctx).Infof("REV : '%s', label: %s", docInfo.Key, label)

	return nil
}

/*
 * Copyright 2022 The Yorkie Authors. All rights reserved.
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
	"slices"

	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/proto"

	"github.com/yorkie-team/yorkie/api/types"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
)

// ErrHistoryCompacted is returned when a change query expects an epoch the
// document no longer has: the document was compacted, so server_seq values
// from the expected epoch no longer name the same changes.
var ErrHistoryCompacted = errors.FailedPrecond(
	"history compacted",
).WithCode("ErrHistoryCompacted")

// ErrTooManyChangeFilters is returned when a change query has more actor IDs
// and client keys than types.MaxChangeQueryFilters.
var ErrTooManyChangeFilters = errors.InvalidArgument(
	"too many change filters",
).WithCode("ErrTooManyChangeFilters")

// ErrTooManyActorsToResolve is returned when a client-key filter would have
// to resolve more distinct actors than types.MaxChangeQueryActorScan.
var ErrTooManyActorsToResolve = errors.FailedPrecond(
	"too many actors to resolve client keys",
).WithCode("ErrTooManyActorsToResolve")

// ErrInvalidChangeFilter is returned when a change query has an empty
// client key, which would match every actor without a client row.
var ErrInvalidChangeFilter = errors.InvalidArgument(
	"invalid change filter",
).WithCode("ErrInvalidChangeFilter")

// ChangeQueryResult is the result of QueryChanges.
type ChangeQueryResult struct {
	// Infos are the matching changes, sorted by server_seq ascending. Set
	// for ChangeViewFull.
	Infos []*database.ChangeInfo

	// Digests are the matching changes without operations, sorted by
	// server_seq ascending. Set for ChangeViewDigest.
	Digests []*types.ChangeDigest

	// History describes the document's available history.
	History types.HistoryRange

	// NextSeq is the anchor of the next page in the same direction, or 0
	// when there are no more changes.
	NextSeq int64
}

// FindChanges fetches changes of the given document.
func FindChanges(
	ctx context.Context,
	be *backend.Backend,
	docInfo *database.DocInfo,
	from int64,
	to int64,
) ([]*change.Change, error) {
	docRefKey := docInfo.RefKey()
	return be.DB.FindChangesBetweenServerSeqs(
		ctx,
		docRefKey,
		from,
		to,
	)
}

// HistoryRangeOf returns the history range of the given document.
func HistoryRangeOf(docInfo *database.DocInfo) types.HistoryRange {
	return types.HistoryRange{
		Epoch:       docInfo.Epoch,
		LastSeq:     docInfo.ServerSeq,
		CompactedAt: docInfo.CompactedAt,
	}
}

// QueryChanges returns the changes of the given document that match the
// query. See docs/design/actor-change-query.md.
func QueryChanges(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	docInfo *database.DocInfo,
	query types.ChangeQuery,
) (*ChangeQueryResult, error) {
	if n := len(query.ActorIDs) + len(query.ClientKeys); n > types.MaxChangeQueryFilters {
		return nil, fmt.Errorf(
			"query changes of %s: %d filters, at most %d: %w",
			docInfo.Key, n, types.MaxChangeQueryFilters, ErrTooManyChangeFilters,
		)
	}

	if query.ExpectedEpoch != nil && *query.ExpectedEpoch != docInfo.Epoch {
		return nil, fmt.Errorf(
			"query changes of %s: expected epoch %d, current epoch %d: %w",
			docInfo.Key, *query.ExpectedEpoch, docInfo.Epoch, ErrHistoryCompacted,
		)
	}

	pageSize := query.PageSize
	if pageSize <= 0 {
		pageSize = types.DefaultChangeQueryPageSize
	}
	if pageSize > types.MaxChangeQueryPageSize {
		pageSize = types.MaxChangeQueryPageSize
	}

	if slices.Contains(query.ClientKeys, "") {
		return nil, fmt.Errorf("query changes of %s: empty client key: %w", docInfo.Key, ErrInvalidChangeFilter)
	}

	result := &ChangeQueryResult{History: HistoryRangeOf(docInfo)}

	// The query is bounded by the server_seq this response reports, so a
	// change pushed after docInfo was read is not returned under an older
	// last_seq, and rows a running compaction has not purged yet keep their
	// larger, old server_seq and fall outside the bound.
	if docInfo.ServerSeq == 0 || (query.IsForward && query.PreviousSeq >= docInfo.ServerSeq) {
		// An empty page still claims the reported epoch, so it is rechecked
		// like any other page.
		if err := checkDocUnchanged(ctx, be, docInfo); err != nil {
			return nil, err
		}
		return result, nil
	}
	resolver := newActorResolver(be, project, query.ClientKeys)

	actorIDs, err := resolver.resolveFilter(ctx, docInfo.RefKey(), query)
	if err != nil {
		return nil, err
	}

	infos, err := be.DB.FindChangeInfosByQuery(ctx, docInfo.RefKey(), database.ChangeInfoQuery{
		ActorIDs:         actorIDs,
		PreviousSeq:      query.PreviousSeq,
		IsForward:        query.IsForward,
		Limit:            pageSize + 1,
		MaxServerSeq:     docInfo.ServerSeq,
		SkipPresenceOnly: true,
	})
	if err != nil {
		return nil, err
	}

	if err := checkDocUnchanged(ctx, be, docInfo); err != nil {
		return nil, err
	}

	// The extra row tells whether another page exists. Results are sorted
	// by server_seq ascending, so a backward page drops its first row, the
	// one farthest from the anchor.
	hasMore := len(infos) > pageSize
	if hasMore {
		if query.IsForward {
			infos = infos[:pageSize]
			result.NextSeq = infos[len(infos)-1].ServerSeq
		} else {
			infos = infos[len(infos)-pageSize:]
			result.NextSeq = infos[0].ServerSeq
		}
	}

	if query.View != types.ChangeViewDigest {
		result.Infos = infos
		return result, nil
	}

	result.Digests = make([]*types.ChangeDigest, 0, len(infos))
	for _, info := range infos {
		digest, err := resolver.digestOf(ctx, docInfo, info)
		if err != nil {
			return nil, err
		}
		result.Digests = append(result.Digests, digest)
	}

	return result, nil
}

// checkDocUnchanged fails with ErrHistoryCompacted when the document was
// compacted, or removed and recreated under the same key, since docInfo was
// read. A compaction renumbers server_seq, so a page read in between may
// belong to a newer epoch than the one the response reports.
// FindDocInfoByKey reads MongoDB directly; FindDocInfoByRefKey goes through
// the per-node document cache, which can still hold the old epoch when
// another node compacted.
func checkDocUnchanged(ctx context.Context, be *backend.Backend, docInfo *database.DocInfo) error {
	latest, err := be.DB.FindDocInfoByKey(ctx, docInfo.ProjectID, docInfo.Key)
	if err != nil {
		return err
	}
	if latest.ID != docInfo.ID || latest.Epoch != docInfo.Epoch {
		return fmt.Errorf(
			"query changes of %s: compacted or recreated during the query, epoch %d to %d: %w",
			docInfo.Key, docInfo.Epoch, latest.Epoch, ErrHistoryCompacted,
		)
	}
	return nil
}

// systemActorID is the actor of changes made without a client actor.
var systemActorID = types.IDFromActorID(time.InitialActorID)

// actorResolver maps actors to client keys within one change query. It
// caches every lookup, including misses, so each actor is resolved once.
type actorResolver struct {
	be        *backend.Backend
	projectID types.ID

	// keys are the requested client keys.
	keys map[string]bool

	// clientKeys caches actor -> client key. An empty key means the actor
	// has no client row and is not the stable actor of a requested key.
	clientKeys map[types.ID]string
}

func newActorResolver(
	be *backend.Backend,
	project *types.Project,
	clientKeys []string,
) *actorResolver {
	r := &actorResolver{
		be:         be,
		projectID:  project.ID,
		keys:       make(map[string]bool, len(clientKeys)),
		clientKeys: make(map[types.ID]string),
	}

	// Stable actors are derived from the key, so requested keys resolve
	// without a lookup. Unrequested stable actors cannot be reversed.
	for _, key := range clientKeys {
		r.keys[key] = true
		r.clientKeys[types.DeriveActorID(project.ID, key)] = key
	}

	return r
}

// resolveFilter returns the actor set of the query's filters: the given
// actors, the stable actors of the client keys, and the session actors of
// the document whose client has one of the client keys.
func (r *actorResolver) resolveFilter(
	ctx context.Context,
	docRefKey types.DocRefKey,
	query types.ChangeQuery,
) ([]types.ID, error) {
	seen := make(map[types.ID]bool)
	var actorIDs []types.ID
	add := func(id types.ID) {
		if !seen[id] {
			seen[id] = true
			actorIDs = append(actorIDs, id)
		}
	}

	for _, actorID := range query.ActorIDs {
		add(types.IDFromActorID(actorID))
	}
	if len(query.ClientKeys) == 0 {
		return actorIDs, nil
	}

	for _, key := range query.ClientKeys {
		add(types.DeriveActorID(r.projectID, key))
	}

	docActors, err := r.be.DB.FindActorIDsByDocRefKey(ctx, docRefKey)
	if err != nil {
		return nil, err
	}
	if len(docActors) > types.MaxChangeQueryActorScan {
		return nil, fmt.Errorf(
			"resolve client keys of %s: %d actors, at most %d; filter by actor_ids: %w",
			docRefKey, len(docActors), types.MaxChangeQueryActorScan, ErrTooManyActorsToResolve,
		)
	}
	for _, actor := range docActors {
		if actor == systemActorID {
			continue
		}
		key, err := r.clientKeyOf(ctx, actor)
		if err != nil {
			return nil, err
		}
		if r.keys[key] {
			add(actor)
		}
	}

	return actorIDs, nil
}

// clientKeyOf returns the client key of the given actor, or "" when the
// actor has no client row and is not a requested stable actor.
func (r *actorResolver) clientKeyOf(ctx context.Context, actor types.ID) (string, error) {
	if key, ok := r.clientKeys[actor]; ok {
		return key, nil
	}

	key := ""
	// Skip the client cache: these lookups are one-off reads and would
	// otherwise evict the entries push and pull rely on.
	clientInfo, err := r.be.DB.FindClientInfoByRefKey(ctx, types.ClientRefKey{
		ProjectID: r.projectID,
		ClientID:  actor,
	}, true)
	if err == nil {
		key = clientInfo.Key
	} else if !stderrors.Is(err, database.ErrClientNotFound) {
		return "", err
	}

	r.clientKeys[actor] = key
	return key, nil
}

// digestOf builds the digest of the given change.
func (r *actorResolver) digestOf(
	ctx context.Context,
	docInfo *database.DocInfo,
	info *database.ChangeInfo,
) (*types.ChangeDigest, error) {
	actorID, err := info.ActorID.ToActorID()
	if err != nil {
		return nil, err
	}

	counts, err := operationCountsOf(info.Operations)
	if err != nil {
		return nil, err
	}

	digest := &types.ChangeDigest{
		ServerSeq:       info.ServerSeq,
		ClientSeq:       info.ClientSeq,
		Lamport:         info.Lamport,
		ActorID:         actorID,
		System:          actorID == time.InitialActorID,
		Message:         info.Message,
		OperationCounts: counts,
	}

	// The compacted base keeps the _id of the change it replaced, so its
	// ObjectID time is not when it was written.
	digest.CompactedBase = digest.System &&
		info.ServerSeq == change.InitialServerSeq+1 &&
		!docInfo.CompactedAt.IsZero()
	if digest.CompactedBase {
		digest.CreatedAt = docInfo.CompactedAt
	} else if oid, err := bson.ObjectIDFromHex(info.ID.String()); err == nil {
		digest.CreatedAt = oid.Timestamp()
	}

	if !digest.System {
		if digest.ClientKey, err = r.clientKeyOf(ctx, info.ActorID); err != nil {
			return nil, err
		}
	}

	return digest, nil
}

// operationCountsOf counts the given encoded operations by type without
// building CRDT objects.
func operationCountsOf(encoded [][]byte) (map[string]int32, error) {
	counts := make(map[string]int32)
	for _, bytesOp := range encoded {
		pbOp := api.Operation{}
		if err := proto.Unmarshal(bytesOp, &pbOp); err != nil {
			return nil, fmt.Errorf("count operations: %w", database.ErrDecodeOperationFailed)
		}

		switch pbOp.Body.(type) {
		case *api.Operation_Set_:
			counts["set"]++
		case *api.Operation_Add_:
			counts["add"]++
		case *api.Operation_Move_:
			counts["move"]++
		case *api.Operation_Remove_:
			counts["remove"]++
		case *api.Operation_Edit_:
			counts["edit"]++
		case *api.Operation_Style_:
			counts["style"]++
		case *api.Operation_Increase_:
			counts["increase"]++
		case *api.Operation_TreeEdit_:
			counts["tree_edit"]++
		case *api.Operation_TreeStyle_:
			counts["tree_style"]++
		case *api.Operation_ArraySet_:
			counts["array_set"]++
		default:
			counts["unknown"]++
		}
	}
	return counts, nil
}

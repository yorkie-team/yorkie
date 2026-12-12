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

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document/change"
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
	panic("not implemented")
}

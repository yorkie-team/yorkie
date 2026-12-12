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

package database

import "github.com/yorkie-team/yorkie/api/types"

// ChangeInfoQuery is the filter and paging of FindChangeInfosByQuery.
type ChangeInfoQuery struct {
	// ActorIDs restricts results to changes made by these actors. Empty
	// means any actor.
	ActorIDs []types.ID

	// PreviousSeq is the exclusive anchor. 0 means the first change when
	// IsForward is true, and the latest change otherwise.
	PreviousSeq int64

	// IsForward selects changes after PreviousSeq (true) or before it
	// (false). For a backward query the Limit changes closest to the anchor
	// are returned, still sorted by server_seq ascending.
	IsForward bool

	// MaxServerSeq, when positive, excludes changes with a larger
	// server_seq. Callers bound the query by the server_seq they reported,
	// so a change pushed after that read is not returned under it, and rows
	// a compaction has not purged yet (which keep their old, larger
	// server_seq) are not returned under the new epoch. 0 means no bound.
	MaxServerSeq int64

	// Limit is the maximum number of changes to return. It must be positive.
	Limit int

	// SkipPresenceOnly excludes changes that carry a presence change and no
	// operations. The MongoDB backend never stores them, the memory backend
	// does, so this keeps both backends consistent.
	SkipPresenceOnly bool
}

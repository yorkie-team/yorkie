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

package types

import (
	gotime "time"

	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// ChangeView selects how a change query returns changes.
type ChangeView int

const (
	// ChangeViewFull returns changes with their operations.
	ChangeViewFull ChangeView = iota

	// ChangeViewDigest returns only the metadata of changes.
	ChangeViewDigest
)

// DefaultChangeQueryPageSize is the page size of a change query that sets
// no page size.
const DefaultChangeQueryPageSize = 100

// MaxChangeQueryPageSize caps the page size of a change query.
const MaxChangeQueryPageSize = 1000

// MaxChangeQueryFilters caps the number of actor IDs and client keys of a
// change query together.
const MaxChangeQueryFilters = 100

// MaxChangeQueryActorScan caps how many distinct actors of a document a
// client-key filter may resolve, since each one costs a client lookup.
const MaxChangeQueryActorScan = 1000

// ChangeQuery is the filter and paging of a change query on a document.
type ChangeQuery struct {
	// PreviousSeq is the exclusive anchor of the page. 0 means the first
	// change when IsForward is true, and the latest change otherwise.
	PreviousSeq int64

	// PageSize is the maximum number of changes in the page.
	PageSize int

	// IsForward selects the direction of the page.
	IsForward bool

	// ActorIDs and ClientKeys filter changes by who made them. A change
	// matches when its actor is in ActorIDs or belongs to one of ClientKeys.
	// Both empty means any actor.
	ActorIDs   []time.ActorID
	ClientKeys []string

	// ExpectedEpoch, when set, makes the query fail if the document's epoch
	// differs, which happens when the document has been compacted since.
	ExpectedEpoch *int64

	// View selects whether operations are returned.
	View ChangeView
}

// UsesQueryPath reports whether the query needs the filtered, limit-based
// path instead of the legacy server_seq range path.
func (q ChangeQuery) UsesQueryPath() bool {
	return len(q.ActorIDs) > 0 ||
		len(q.ClientKeys) > 0 ||
		q.ExpectedEpoch != nil ||
		q.View == ChangeViewDigest
}

// ChangeDigest is the metadata of a stored change without its operations.
type ChangeDigest struct {
	// ServerSeq is the server sequence of the change within its epoch.
	ServerSeq int64

	// ClientSeq is the client sequence of the change.
	ClientSeq uint32

	// Lamport is the lamport timestamp of the change.
	Lamport int64

	// ActorID is the actor that made the change.
	ActorID time.ActorID

	// ClientKey is the key of the client the actor belongs to, or empty when
	// it is unknown or the change is a system change.
	ClientKey string

	// System is true when the change is stamped with the initial actor.
	System bool

	// CompactedBase is true for the change compaction writes at server_seq 1.
	CompactedBase bool

	// Message is the message of the change.
	Message string

	// CreatedAt is when the server stored the change.
	CreatedAt gotime.Time

	// OperationCounts counts the change's operations by type.
	OperationCounts map[string]int32
}

// HistoryRange describes which part of a document's change history is
// available. A server_seq is only meaningful within its epoch.
type HistoryRange struct {
	// Epoch is the compaction epoch of the document.
	Epoch int64

	// LastSeq is the server sequence of the latest change.
	LastSeq int64

	// CompactedAt is when the document was last compacted, or zero.
	CompactedAt gotime.Time
}

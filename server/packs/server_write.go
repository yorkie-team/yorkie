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

package packs

import (
	"context"
	stderrors "errors"
	"fmt"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
)

// ErrServerWriteConflict is returned when another server write was stored
// after the head a server write was built at, or when the document was
// compacted to a new epoch since. Nothing of the refused write is stored, so
// it can be built again at the new head.
var ErrServerWriteConflict = errors.FailedPrecond(
	"concurrent server write",
).WithCode("ErrServerWriteConflict")

// maxServerWriteAttempts bounds how often WriteAsServer rebuilds a write that
// another server write or a compaction overtook. Each refusal means one of
// them was stored, so concurrent writers on one document all land within this
// many attempts as long as there are fewer of them, compactions included,
// than attempts.
const maxServerWriteAttempts = 5

// WriteAsServer builds the document at its head as the system client, lets
// edit change it, checks the result against the project's size limit and
// stores the edit as a change. It returns the edited document.
//
// Every server write is stamped with the system actor, so two of them built at
// the same head would share a lamport and with it every element ticket. The
// push refuses a write when another server write was stored after its head,
// and the write is then built again at the new head. See
// docs/design/server-writes.md.
func WriteAsServer(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	docInfo *database.DocInfo,
	edit func(doc *document.Document) error,
) (*document.Document, error) {
	for attempt := 1; ; attempt++ {
		doc, err := BuildDocForCheckpoint(ctx, be, docInfo, change.Checkpoint{
			ServerSeq: docInfo.ServerSeq,
			ClientSeq: 0,
		}, time.InitialActorID)
		if err != nil {
			return nil, err
		}

		if err := edit(doc); err != nil {
			return nil, err
		}

		// The whole root is known here, so measure it against the quota. The
		// push gate only knows the document is over quota and would refuse
		// this write, including one that brings the document back under it.
		if err := CheckLiveSize(docInfo.Key, doc.DocSize(), project.MaxSizePerDocument); err != nil {
			return nil, err
		}

		_, err = PushPull(
			ctx,
			be,
			project,
			database.SystemClientInfo(project.ID, docInfo),
			docInfo.RefKey(),
			doc.CreateChangePack(),
			PushPullOptions{
				Mode:            types.SyncModePushOnly,
				Status:          document.StatusAttached,
				DisablePresence: docInfo.DisablePresence,
				SizeChecked:     true,
			},
		)
		if err == nil {
			return doc, nil
		}
		if !stderrors.Is(err, ErrServerWriteConflict) || attempt == maxServerWriteAttempts {
			return nil, err
		}

		if docInfo, err = be.DB.FindDocInfoByRefKey(ctx, docInfo.RefKey()); err != nil {
			return nil, fmt.Errorf("write as server: %w", err)
		}
	}
}

// checkServerWriteHead returns ErrServerWriteConflict when a change of the
// system actor was stored after builtAt, the head a server write was built at,
// up to head, the head it is about to be stored on. Changes of clients may
// land in between: they carry their own actors, so the write is just a
// concurrent edit to them, like any client edit built at an older checkpoint.
//
// It runs under DocPushKey, so on one server it sees every write stored
// before this one. Across servers the head it reads can be stale; storing
// then relies on CreateChangeInfos refusing a write whose expected serverSeq
// has moved, instead of overwriting the changes stored there.
func checkServerWriteHead(
	ctx context.Context,
	be *backend.Backend,
	docKey types.DocRefKey,
	builtAt int64,
	head int64,
) error {
	if head <= builtAt {
		return nil
	}

	infos, err := be.DB.FindChangeInfosBetweenServerSeqs(ctx, docKey, builtAt+1, head)
	if err != nil {
		return fmt.Errorf("check server write head of %s: %w", docKey, err)
	}
	for _, info := range infos {
		if info.ActorID == database.SystemClientID {
			return fmt.Errorf(
				"server write built at %d of %s, overtaken at %d: %w",
				builtAt, docKey, info.ServerSeq, ErrServerWriteConflict,
			)
		}
	}
	return nil
}

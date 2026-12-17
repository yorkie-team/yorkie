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
	"github.com/yorkie-team/yorkie/pkg/document/operations"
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

// checkServerWriteHead returns ErrServerWriteConflict when a server write
// built at builtAt cannot be stored on head as it is:
//
//   - A change of the system actor was stored in between. It shares the
//     write's actor and possibly its lamport, so their tickets may collide.
//   - A client change in between may have removed a node the write names.
//     The write has no version vector row, so nothing kept the min version
//     vector below that removal while the write was in flight, and clients
//     may already have collected the node; they could not apply the write.
//
// Other client changes do not refuse the write. Every node it names is then
// still live at head, so once stored it is a concurrent edit like any other,
// and the pull order keeps later collection safe (garbage-collection.md).
//
// It runs under DocPushKey, so on one server it sees every change stored
// before this one. Across servers the head it reads can be stale; storing
// then relies on CreateChangeInfos refusing a write whose expected serverSeq
// has moved, instead of overwriting the changes stored there.
func checkServerWriteHead(
	ctx context.Context,
	be *backend.Backend,
	docKey types.DocRefKey,
	builtAt int64,
	head int64,
	changes []*change.Change,
) error {
	if head <= builtAt {
		return nil
	}

	names := namedNodesOf(changes)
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

		removes, err := mayRemoveNamed(info, names)
		if err != nil {
			return fmt.Errorf("check server write head of %s: %w", docKey, err)
		}
		if removes {
			return fmt.Errorf(
				"server write built at %d of %s, may name a node removed at %d: %w",
				builtAt, docKey, info.ServerSeq, ErrServerWriteConflict,
			)
		}
	}
	return nil
}

// namedNodes is what a server write names among the nodes that existed
// before it.
type namedNodes int

const (
	// namesNothing names only the root as the parent of a Set, and the root
	// is never removed.
	namesNothing namedNodes = iota

	// namesRootMembers also names members of the root, by Remove. Only an
	// operation on the root can remove one.
	namesRootMembers

	// namesAny names other nodes, whose ancestors are not known here. Any
	// client edit may have removed one of them or an ancestor.
	namesAny
)

// namedNodesOf classifies the nodes the given changes of a server write name.
// Admin updates set root members, which names only the root; restores also
// remove root members. Other writes are treated as naming any node.
func namedNodesOf(changes []*change.Change) namedNodes {
	named := namesNothing
	for _, cn := range changes {
		for _, op := range cn.Operations() {
			parent := op.ParentCreatedAt()
			// A parent created by this change is new to everyone.
			if parent.ActorID() == time.InitialActorID && parent.Lamport() == cn.ID().Lamport() {
				continue
			}
			isRoot := parent.Compare(time.InitialTicket) == 0
			switch op.(type) {
			case *operations.Set:
				if !isRoot {
					return namesAny
				}
			case *operations.Remove:
				if !isRoot {
					return namesAny
				}
				named = namesRootMembers
			default:
				return namesAny
			}
		}
	}
	return named
}

// mayRemoveNamed reports whether the given stored change may have removed a
// node of the kind names describes, or an ancestor of one.
func mayRemoveNamed(info *database.ChangeInfo, names namedNodes) (bool, error) {
	if names == namesNothing || !info.HasOperations() {
		return false, nil
	}
	if names == namesAny {
		return true, nil
	}

	cn, err := info.ToChange()
	if err != nil {
		return false, err
	}
	for _, op := range cn.Operations() {
		if op.ParentCreatedAt().Compare(time.InitialTicket) == 0 {
			return true, nil
		}
	}
	return false, nil
}

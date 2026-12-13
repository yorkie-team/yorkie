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

// Package documents provides the document related business logic.
package documents

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/document/yson"
	"github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/backend/sync"
	"github.com/yorkie-team/yorkie/server/packs"

	yschema "github.com/yorkie-team/yorkie/pkg/schema"
)

// RootMaxLen is the maximum length of the document root in the
// document summary.
const RootMaxLen = 50

// pageSizeLimit is the limit of the pagination size of documents.
const pageSizeLimit = 101

// UpdateMode constants define the modes for updating a document
const (
	// UpdateModeBoth updates both the document root and schema
	UpdateModeBoth = "both"

	// UpdateModeRootOnly updates only the document root
	UpdateModeRootOnly = "root_only"

	// UpdateModeSchemaOnly updates only the document schema
	UpdateModeSchemaOnly = "schema_only"

	// UpdateModeDetachSchema detaches the schema from the document
	UpdateModeDetachSchema = "detach_schema"
)

// DocAttachmentKey generates a key for the document attachment.
func DocAttachmentKey(docKey types.DocRefKey) sync.Key {
	return sync.NewKey(fmt.Sprintf("doc-attachment-%s-%s", docKey.ProjectID, docKey.DocID))
}

// DocWatchStreamKey generates a key for watching document.
func DocWatchStreamKey(clientID time.ActorID, docKey key.Key) sync.Key {
	return sync.NewKey(fmt.Sprintf("doc-watchstream-%s-%s", clientID, docKey))
}

var (
	// ErrDocumentAlreadyExists is returned when the document already exists.
	ErrDocumentAlreadyExists = errors.AlreadyExists("document already exists").WithCode("ErrDocumentAlreadyExists")
)

// CreateDocument creates a new document with the given key and server sequence.
func CreateDocument(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	userID types.ID,
	docKey key.Key,
	initialRoot yson.Object,
) (*types.DocumentSummary, error) {
	// SetYSON panics rather than returns on a root it cannot build, such as
	// a tree with an empty text node, and the YSON text decoder does not
	// reject every such root. Validate it before the document is created.
	if err := initialRoot.Validate(); err != nil {
		return nil, fmt.Errorf("create document: %w", err)
	}

	docInfo, err := be.DB.FindOrCreateDocInfo(
		ctx,
		types.ClientRefKey{
			ProjectID: project.ID,
			ClientID:  userID,
		},
		docKey,
		false,
	)
	if err != nil {
		return nil, err
	}

	if docInfo.Owner != userID || docInfo.ServerSeq != 0 {
		return nil, fmt.Errorf("create document: %w", ErrDocumentAlreadyExists)
	}

	newDoc := document.New(docInfo.Key)
	if err = newDoc.Update(func(r *json.Object, p *presence.Presence) error {
		r.SetYSON(initialRoot)
		return nil
	}); err != nil {
		return nil, err
	}

	// This path writes the initial root straight through CompactChangeInfos, so
	// it never meets the push gate in pushPack. Measure the root the caller
	// supplied against the project quota here instead.
	if err = packs.CheckLiveSize(
		docInfo.Key,
		newDoc.DocSize(),
		project.MaxSizePerDocument,
	); err != nil {
		return nil, err
	}

	if err = be.DB.CompactChangeInfos(
		ctx,
		docInfo,
		docInfo.ServerSeq,
		newDoc.CreateChangePack().Changes,
	); err != nil {
		return nil, err
	}

	return &types.DocumentSummary{
		ID:              docInfo.ID,
		Key:             docInfo.Key,
		AttachedClients: 0,
		CreatedAt:       docInfo.CreatedAt,
		AccessedAt:      docInfo.AccessedAt,
		UpdatedAt:       docInfo.UpdatedAt,
		Root:            newDoc.Marshal(),
		DocSize:         newDoc.DocSize(),
		SchemaKey:       docInfo.Schema,
	}, nil
}

// ListDocumentSummaries returns a list of document summaries.
func ListDocumentSummaries(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	paging types.Paging[types.ID],
	includeRoot bool,
) ([]*types.DocumentSummary, error) {
	paging.PageSize = min(paging.PageSize, pageSizeLimit)

	infos, err := be.DB.FindDocInfosByPaging(ctx, project.ID, paging)
	if err != nil {
		return nil, err
	}

	var summaries []*types.DocumentSummary
	docIDs := make([]types.ID, 0, len(infos))
	for _, info := range infos {
		docIDs = append(docIDs, info.ID)
	}
	if len(docIDs) == 0 {
		return summaries, nil
	}

	attachedClientCounts, err := be.DB.FindAttachedClientCountsByDocIDs(ctx, project.ID, docIDs)
	if err != nil {
		return nil, err
	}

	for _, info := range infos {
		summary := &types.DocumentSummary{
			ID:              info.ID,
			Key:             info.Key,
			AttachedClients: attachedClientCounts[info.ID],
			CreatedAt:       info.CreatedAt,
			AccessedAt:      info.AccessedAt,
			UpdatedAt:       info.UpdatedAt,
			SchemaKey:       info.Schema,
		}

		if includeRoot {
			doc, err := packs.BuildInternalDocForServerSeq(ctx, be, info, info.ServerSeq)
			if err != nil {
				return nil, err
			}

			root := doc.Marshal()
			if len(root) > RootMaxLen {
				root = root[:RootMaxLen] + "..."
			}

			summary.Root = root
			summary.DocSize = doc.DocSize()
		}

		summaries = append(summaries, summary)
	}

	return summaries, nil
}

// GetDocumentSummary returns a document summary.
func GetDocumentSummary(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	k key.Key,
) (*types.DocumentSummary, error) {
	info, err := be.DB.FindDocInfoByKey(ctx, project.ID, k)
	if err != nil {
		return nil, err
	}

	infos, err := be.DB.FindAttachedClientInfosByRefKey(ctx, info.RefKey())
	if err != nil {
		return nil, err
	}

	clusterClient, err := be.ClusterClient()
	if err != nil {
		return nil, err
	}

	summary, err := clusterClient.GetDocument(
		ctx,
		project,
		info.Key.String(),
		true,
		true,
	)
	if err != nil {
		return nil, err
	}

	summary.AttachedClients = len(infos)

	return summary, nil
}

// GetDocumentSummaries returns a list of document summaries.
func GetDocumentSummaries(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	keys []key.Key,
	includeRoot bool,
	includePresences bool,
) ([]*types.DocumentSummary, error) {
	docInfos, err := be.DB.FindDocInfosByKeys(ctx, project.ID, keys)
	if err != nil {
		return nil, err
	}

	// Initialize all document summaries with basic info first
	summaries := make([]*types.DocumentSummary, len(docInfos))
	for i, docInfo := range docInfos {
		summaries[i] = &types.DocumentSummary{
			ID:         docInfo.ID,
			Key:        docInfo.Key,
			CreatedAt:  docInfo.CreatedAt,
			AccessedAt: docInfo.AccessedAt,
			UpdatedAt:  docInfo.UpdatedAt,
			SchemaKey:  docInfo.Schema,
			Root:       "",
			Presences:  nil,
		}
	}

	// If root or presences are needed, use cluster API to fill additional fields
	if includeRoot || includePresences {
		clusterClient, err := be.ClusterClient()
		if err != nil {
			return nil, err
		}

		// NOTE: One cluster RPC per document can build the whole document, so
		// a request with many keys is bounded to a few RPCs at a time, and the
		// first error cancels the rest since the call fails with it anyway.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g, ctx := errgroup.WithContext(ctx)
		if limit := be.Config.MaxConcurrentGetDocumentsRPCs; limit > 0 {
			g.SetLimit(limit)
		}
		for i, docInfo := range docInfos {
			g.Go(func() error {
				// Keys queued behind the limit stop once an RPC has failed.
				if err := ctx.Err(); err != nil {
					return err
				}

				// Call cluster API to get only snapshot/presence data
				summary, err := clusterClient.GetDocument(
					ctx,
					project,
					docInfo.Key.String(),
					includeRoot,
					includePresences,
				)
				if err != nil {
					return err
				}

				if includeRoot {
					summaries[i].Root = summary.Root
					summaries[i].DocSize = summary.DocSize
				}
				if includePresences {
					summaries[i].Presences = summary.Presences
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, fmt.Errorf("get document summaries: %w", err)
		}
	}

	return summaries, nil
}

// GetDocumentByServerSeq returns a document for the given server sequence.
func GetDocumentByServerSeq(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	k key.Key,
	serverSeq int64,
) (*document.InternalDocument, error) {
	docInfo, err := be.DB.FindOrCreateDocInfo(
		ctx,
		types.ClientRefKey{
			ProjectID: project.ID,
			ClientID:  types.IDFromActorID(time.InitialActorID),
		},
		k,
		false,
	)
	if err != nil {
		return nil, err
	}

	doc, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, serverSeq)
	if err != nil {
		return nil, err
	}

	return doc, nil
}

// SearchDocumentSummaries returns document summaries that match the query parameters.
func SearchDocumentSummaries(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	query string,
	pageSize int,
) (*types.SearchResult[*types.DocumentSummary], error) {
	res, err := be.DB.FindDocInfosByQuery(ctx, project.ID, query, pageSize)
	if err != nil {
		return nil, err
	}

	var summaries []*types.DocumentSummary
	for _, docInfo := range res.Elements {
		summaries = append(summaries, &types.DocumentSummary{
			ID:         docInfo.ID,
			Key:        docInfo.Key,
			CreatedAt:  docInfo.CreatedAt,
			AccessedAt: docInfo.AccessedAt,
			UpdatedAt:  docInfo.UpdatedAt,
			SchemaKey:  docInfo.Schema,
		})
	}

	return &types.SearchResult[*types.DocumentSummary]{
		TotalCount: res.TotalCount,
		Elements:   summaries,
	}, nil
}

// FindDocInfoByKey returns a document for the given document key.
func FindDocInfoByKey(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	docKey key.Key,
) (*database.DocInfo, error) {
	return be.DB.FindDocInfoByKey(
		ctx,
		project.ID,
		docKey,
	)
}

// FindDocInfoByRefKey returns a document for the given document refKey.
func FindDocInfoByRefKey(
	ctx context.Context,
	be *backend.Backend,
	refkey types.DocRefKey,
) (*database.DocInfo, error) {
	return be.DB.FindDocInfoByRefKey(ctx, refkey)
}

// FindOrCreateDocInfo returns a document for the given document key. The
// disablePresence argument is honored only on the create path; when the
// document already exists, its persisted value is returned unchanged so
// callers must read it back from the returned DocInfo.
func FindOrCreateDocInfo(
	ctx context.Context,
	be *backend.Backend,
	clientInfo *database.ClientInfo,
	docKey key.Key,
	disablePresence bool,
) (*database.DocInfo, error) {
	return be.DB.FindOrCreateDocInfo(
		ctx,
		clientInfo.RefKey(),
		docKey,
		disablePresence,
	)
}

// UpdateDocInfoSchema updates the schema key stored in DocInfo.
func UpdateDocInfoSchema(
	ctx context.Context,
	be *backend.Backend,
	refKey types.DocRefKey,
	schemaKey string,
) error {
	return be.DB.UpdateDocInfoSchema(ctx, refKey, schemaKey)
}

// UpdateDocument updates the given document with the given root.
// change pack.
func UpdateDocument(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	docInfo *database.DocInfo,
	root yson.Object,
	schema *types.Schema,
	updateMode string,
) (*types.DocumentSummary, error) {
	// As in CreateDocument, reject a root SetYSON would panic on before
	// building the document.
	if updateMode == UpdateModeRootOnly || updateMode == UpdateModeBoth {
		if err := root.Validate(); err != nil {
			return nil, fmt.Errorf("update document: %w", err)
		}
	}

	doc, err := packs.BuildDocForCheckpoint(ctx, be, docInfo, change.Checkpoint{
		ServerSeq: docInfo.ServerSeq,
		ClientSeq: 0,
	}, time.InitialActorID)
	if err != nil {
		return nil, err
	}

	// 1. Update document root
	if updateMode == UpdateModeRootOnly || updateMode == UpdateModeBoth {
		if err = doc.Update(func(r *json.Object, p *presence.Presence) error {
			r.SetYSON(root)
			return nil
		}); err != nil {
			return nil, err
		}
	}

	// 2. Validate document root against schema rules
	if updateMode != UpdateModeDetachSchema && schema != nil {
		result := yschema.ValidateYorkieRuleset(doc.RootObject(), schema.Rules)
		if !result.Valid {
			var errorMessages []string
			for _, err := range result.Errors {
				errorMessages = append(errorMessages, err.Message)
			}
			return nil, fmt.Errorf("%w: %s", document.ErrSchemaValidationFailed, strings.Join(errorMessages, ", "))
		}
	}

	// 3. Push changes to the server. The push gate only knows the document is
	// over quota and would refuse this write, including one that shrinks the
	// document back under the limit, so measure the rebuilt root instead.
	if updateMode == UpdateModeRootOnly || updateMode == UpdateModeBoth {
		if err = packs.CheckLiveSize(
			docInfo.Key,
			doc.DocSize(),
			project.MaxSizePerDocument,
		); err != nil {
			return nil, err
		}

		if _, err = packs.PushPull(
			ctx,
			be,
			project,
			database.SystemClientInfo(project.ID, docInfo),
			docInfo.RefKey(),
			doc.CreateChangePack(),
			packs.PushPullOptions{
				Mode:            types.SyncModePushOnly,
				Status:          document.StatusAttached,
				DisablePresence: docInfo.DisablePresence,
				SizeChecked:     true,
			}); err != nil {
			return nil, err
		}
	}

	// 4. Update document schema
	if updateMode != UpdateModeRootOnly {
		docInfo.Schema = ""
		if updateMode != UpdateModeDetachSchema {
			docInfo.Schema = schema.Name + "@" + strconv.Itoa(schema.Version)
		}
		if err := UpdateDocInfoSchema(ctx, be, docInfo.RefKey(), docInfo.Schema); err != nil {
			return nil, err
		}
	}

	return &types.DocumentSummary{
		ID:              docInfo.ID,
		Key:             docInfo.Key,
		AttachedClients: 0,
		CreatedAt:       docInfo.CreatedAt,
		AccessedAt:      docInfo.AccessedAt,
		UpdatedAt:       docInfo.UpdatedAt,
		Root:            doc.Marshal(),
		DocSize:         doc.DocSize(),
		SchemaKey:       docInfo.Schema,
	}, nil
}

// RemoveDocument removes the given document. If force is false, it only removes
// the document if it is not attached to any client.
func RemoveDocument(
	ctx context.Context,
	be *backend.Backend,
	refKey types.DocRefKey,
	force bool,
) error {
	if force {
		return be.DB.UpdateDocInfoStatusToRemoved(ctx, refKey)
	}

	isAttached, err := be.DB.IsDocumentAttachedOrAttaching(ctx, refKey, "")
	if err != nil {
		return err
	}
	if isAttached {
		return fmt.Errorf("remove document %s: %w", refKey, packs.ErrDocumentAttached)
	}

	return be.DB.UpdateDocInfoStatusToRemoved(ctx, refKey)
}

// IsDocumentAttachedOrAttaching returns true if the given document is attached or attaching to any client.
func IsDocumentAttachedOrAttaching(
	ctx context.Context,
	be *backend.Backend,
	docRefKey types.DocRefKey,
	excludeClientID types.ID,
) (bool, error) {
	return be.DB.IsDocumentAttachedOrAttaching(ctx, docRefKey, excludeClientID)
}

// FindAttachedClientCount returns the number of attached clients for the given document.
func FindAttachedClientCount(
	ctx context.Context,
	be *backend.Backend,
	docRefKey types.DocRefKey,
) (int, error) {
	infos, err := be.DB.FindAttachedClientInfosByRefKey(ctx, docRefKey)
	if err != nil {
		return 0, err
	}

	return len(infos), nil
}

// CompactDocument compacts the given document.
func CompactDocument(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	document *database.DocInfo,
	force bool,
) (bool, error) {
	clusterClient, err := be.ClusterClient()
	if err != nil {
		return false, err
	}
	return clusterClient.CompactDocument(ctx, project, document, force)
}

// PurgeDocument purges the given document.
func PurgeDocument(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	document *database.DocInfo,
) error {
	clusterClient, err := be.ClusterClient()
	if err != nil {
		return err
	}
	return clusterClient.PurgeDocument(ctx, project, document)
}

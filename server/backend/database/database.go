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

// Package database provides the database interface for the Yorkie backend.
package database

import (
	"context"
	gotime "time"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/pkg/key"
)

var (
	// ErrProjectAlreadyExists is returned when the project already exists.
	ErrProjectAlreadyExists = errors.AlreadyExists("project already exists").WithCode("ErrProjectAlreadyExists")

	// ErrUserNotFound is returned when the user is not found.
	ErrUserNotFound = errors.NotFound("user not found").WithCode("ErrUserNotFound")

	// ErrProjectNotFound is returned when the project is not found.
	ErrProjectNotFound = errors.NotFound("project not found").WithCode("ErrProjectNotFound")

	// ErrUserAlreadyExists is returned when the user already exists.
	ErrUserAlreadyExists = errors.AlreadyExists("user already exists").WithCode("ErrUserAlreadyExists")

	// ErrUserAuthProviderMismatch is returned when a provider login would
	// create a user whose username another user already holds.
	ErrUserAuthProviderMismatch = errors.AlreadyExists(
		"username taken by another auth provider",
	).WithCode("ErrUserAuthProviderMismatch")

	// ErrEmptyAuthProvider is returned when a provider login names no auth
	// provider. Local users have an empty auth provider, so such a login
	// must never match them.
	ErrEmptyAuthProvider = errors.InvalidArgument("empty auth provider").WithCode("ErrEmptyAuthProvider")

	// ErrClientNotFound is returned when the client could not be found.
	ErrClientNotFound = errors.NotFound("client not found").WithCode("ErrClientNotFound")

	// ErrDocumentNotFound is returned when the document could not be found.
	ErrDocumentNotFound = errors.NotFound("document not found").WithCode("ErrDocumentNotFound")

	// ErrChangeNotFound is returned when the change could not be found.
	ErrChangeNotFound = errors.NotFound("change not found").WithCode("ErrChangeNotFound")

	// ErrSnapshotNotFound is returned when the snapshot could not be found.
	ErrSnapshotNotFound = errors.NotFound("snapshot not found").WithCode("ErrSnapshotNotFound")

	// ErrConflictOnUpdate is returned when a conflict occurs during update.
	ErrConflictOnUpdate = errors.FailedPrecond("conflict on update").WithCode("ErrConflictOnUpdate")

	// ErrChangeTooLarge is returned when a change does not fit in a single
	// database record, such as the change compaction would collapse a large
	// document into.
	ErrChangeTooLarge = errors.ResourceExhausted("change too large").WithCode("ErrChangeTooLarge")

	// ErrVersionVectorNotFound is returned when the version vector could not be found.
	ErrVersionVectorNotFound = errors.NotFound("version vector not found").WithCode("ErrVersionVectorNotFound")

	// ErrSchemaNotFound is returned when the schema could not be found.
	ErrSchemaNotFound = errors.NotFound("schema not found").WithCode("ErrSchemaNotFound")

	// ErrSchemaAlreadyExists is returned when the schema already exists.
	ErrSchemaAlreadyExists = errors.AlreadyExists("schema already exists").WithCode("ErrSchemaAlreadyExists")

	// ErrInvalidLeaseToken is returned when the provided token is invalid.
	ErrInvalidLeaseToken = errors.InvalidArgument("invalid lease token").WithCode("ErrInvalidLeaseToken")

	// ErrRevisionNotFound is returned when the revision could not be found.
	ErrRevisionNotFound = errors.NotFound("revision not found").WithCode("ErrRevisionNotFound")

	// ErrRevisionAlreadyExists is returned when a revision with the same label already exists.
	ErrRevisionAlreadyExists = errors.AlreadyExists("revision already exists").WithCode("ErrRevisionAlreadyExists")

	// ErrMemberNotFound is returned when the project member could not be found.
	ErrMemberNotFound = errors.NotFound("project member not found").WithCode("ErrMemberNotFound")

	// ErrMemberAlreadyExists is returned when the project member already exists.
	ErrMemberAlreadyExists = errors.AlreadyExists("project member already exists").WithCode("ErrMemberAlreadyExists")

	// ErrInvalidMemberRole is returned when the project member role is invalid.
	ErrInvalidMemberRole = errors.InvalidArgument("invalid project member role").WithCode("ErrInvalidMemberRole")

	// ErrInviteNotFound is returned when the invite could not be found.
	ErrInviteNotFound = errors.NotFound("invite not found").WithCode("ErrInviteNotFound")

	// ErrInviteAlreadyExists is returned when an invite with the same token already exists.
	ErrInviteAlreadyExists = errors.AlreadyExists("invite already exists").WithCode("ErrInviteAlreadyExists")

	// ErrInvalidInviteToken is returned when the invite token is invalid.
	ErrInvalidInviteToken = errors.InvalidArgument("invalid invite token").WithCode("ErrInvalidInviteToken")
)

// Database represents database which reads or saves Yorkie data.
type Database interface {
	// Close all resources of this database.
	Close() error

	// TryLeadership attempts to acquire or renew leadership with the given lease duration.
	// If leaseToken is empty, it attempts to acquire new leadership.
	// If leaseToken is provided, it attempts to renew the existing lease.
	TryLeadership(
		ctx context.Context,
		rpcAddr string,
		leaseToken string,
		leaseDuration gotime.Duration,
	) (*ClusterNodeInfo, error)

	// RemoveClusterNode removes the cluster node identified by rpcAddr.
	RemoveClusterNode(ctx context.Context, rpcAddr string) error

	// RemoveClusterNodes removes the current cluster node information for testing purposes.
	RemoveClusterNodes(ctx context.Context) error

	// FindClusterNodes returns nodes considered active within the given time window.
	FindClusterNodes(ctx context.Context, window gotime.Duration) ([]*ClusterNodeInfo, error)

	// FindProjectInfoByPublicKey returns a project by public key.
	FindProjectInfoByPublicKey(ctx context.Context, publicKey string) (*ProjectInfo, error)

	// FindProjectInfoBySecretKey returns a project by secret key.
	FindProjectInfoBySecretKey(ctx context.Context, secretKey string) (*ProjectInfo, error)

	// FindProjectInfoByName returns a project by the given name.
	FindProjectInfoByName(ctx context.Context, name string) (*ProjectInfo, error)

	// FindProjectInfoByID returns a project by the given id. It should not be
	// used directly by clients because it is not checked if the project is
	// permitted to be accessed by the admin client.
	FindProjectInfoByID(ctx context.Context, id types.ID) (*ProjectInfo, error)

	// EnsureDefaultUserAndProject ensures that the default user and project
	// exists.
	EnsureDefaultUserAndProject(ctx context.Context, username, password string) (*UserInfo, *ProjectInfo, error)

	// CreateProjectInfo creates a new project.
	CreateProjectInfo(ctx context.Context, name string, owner types.ID) (*ProjectInfo, error)

	// ListProjectInfos returns all project infos owned by owner.
	ListProjectInfos(ctx context.Context, owner types.ID) ([]*ProjectInfo, error)

	// UpdateProjectInfo updates the project.
	UpdateProjectInfo(
		ctx context.Context,
		id types.ID,
		fields *types.UpdatableProjectFields,
	) (*ProjectInfo, error)

	// RotateProjectKeys rotates the API keys of the project. When the project
	// has no webhook signing key yet, the secret key it replaces becomes the
	// signing key in the same write, so the webhooks keep their signature. A
	// signing key already set is left as it is.
	RotateProjectKeys(
		ctx context.Context,
		id types.ID,
		publicKey string,
		secretKey string,
	) (*ProjectInfo, *ProjectInfo, error)

	// RotateWebhookSigningKey replaces the webhook signing key of the project
	// and returns the project after and before the change.
	RotateWebhookSigningKey(
		ctx context.Context,
		id types.ID,
		signingKey string,
	) (*ProjectInfo, *ProjectInfo, error)

	// CreateUserInfo creates a new user.
	CreateUserInfo(ctx context.Context, username string, hashedPassword string) (*UserInfo, error)

	// GetOrCreateUserInfoByProvider returns the user of the given subject
	// under the given auth provider. When it is missing, it creates the user
	// with the given username, or returns ErrUserAuthProviderMismatch when
	// another user holds that username. It returns ErrEmptyAuthProvider when
	// the provider is empty, which would match local users.
	GetOrCreateUserInfoByProvider(ctx context.Context, provider, subject, username string) (*UserInfo, error)

	// DeleteUserInfoByName deletes a user by name.
	DeleteUserInfoByName(ctx context.Context, username string) error

	// ChangeUserPassword changes to new password for user.
	ChangeUserPassword(ctx context.Context, username, hashedNewPassword string) error

	// FindUserInfoByID returns a user by the given ID.
	FindUserInfoByID(ctx context.Context, id types.ID) (*UserInfo, error)

	// FindUserInfoByName returns a user by the given username.
	FindUserInfoByName(ctx context.Context, username string) (*UserInfo, error)

	// ListUserInfos returns all users.
	ListUserInfos(ctx context.Context) ([]*UserInfo, error)

	// UpsertMemberInfo creates a new member or returns the existing member if already exists.
	UpsertMemberInfo(
		ctx context.Context,
		projectID types.ID,
		userID types.ID,
		invitedBy types.ID,
		role MemberRole,
	) (*MemberInfo, error)

	// ListMemberInfos returns all members of the project.
	ListMemberInfos(ctx context.Context, projectID types.ID) ([]*MemberInfo, error)

	// FindMemberInfo finds a member of the project.
	FindMemberInfo(ctx context.Context, projectID types.ID, userID types.ID) (*MemberInfo, error)

	// UpdateMemberRole updates the role of a project member.
	UpdateMemberRole(
		ctx context.Context,
		projectID types.ID,
		userID types.ID,
		role MemberRole,
	) (*MemberInfo, error)

	// DeleteMemberInfo deletes a member from the project.
	DeleteMemberInfo(ctx context.Context, projectID types.ID, userID types.ID) error

	// DeleteMemberInfosByUser deletes every membership of the given user. It
	// succeeds when the user has none.
	DeleteMemberInfosByUser(ctx context.Context, userID types.ID) error

	// CreateInviteInfo creates a new reusable invite link for the project.
	CreateInviteInfo(
		ctx context.Context,
		projectID types.ID,
		token string,
		role MemberRole,
		createdBy types.ID,
		expiresAt *gotime.Time,
	) (*InviteInfo, error)

	// FindInviteInfoByToken finds an invite by token.
	FindInviteInfoByToken(ctx context.Context, token string) (*InviteInfo, error)

	// DeleteExpiredInviteInfos deletes expired invites and returns the number of deleted items.
	DeleteExpiredInviteInfos(ctx context.Context, now gotime.Time) (int64, error)

	// DeleteInviteInfosByCreator deletes every invite created by the given
	// user. It succeeds when the user created none.
	DeleteInviteInfosByCreator(ctx context.Context, userID types.ID) error

	// ListProjectInfosByMember returns all projects that the user is a member of.
	ListProjectInfosByMember(ctx context.Context, userID types.ID) ([]*ProjectInfo, error)

	// ActivateClient activates the client of the given key.
	ActivateClient(ctx context.Context, projectID types.ID, key string, metadata map[string]string) (*ClientInfo, error)

	// DeactivateClient deactivates the client of the given refKey.
	DeactivateClient(ctx context.Context, refKey types.ClientRefKey) (*ClientInfo, error)

	// TryAttaching updates the status of the document to Attaching to prevent
	// deactivating the client while the document is being attached.
	TryAttaching(ctx context.Context, refKey types.ClientRefKey, docID types.ID) (*ClientInfo, error)

	// FindClientInfoByRefKey finds the client of the given refKey.
	FindClientInfoByRefKey(ctx context.Context, refKey types.ClientRefKey, skipCache ...bool) (*ClientInfo, error)

	// UpdateClientInfoAfterPushPull updates the client from the given clientInfo
	// after handling PushPull.
	UpdateClientInfoAfterPushPull(ctx context.Context, clientInfo *ClientInfo, docInfo *DocInfo) error

	// FindAttachedClientInfosByRefKey returns the attached client infos of the given document.
	FindAttachedClientInfosByRefKey(ctx context.Context, refKey types.DocRefKey) ([]*ClientInfo, error)

	// FindAttachedClientCountsByDocIDs returns the number of attached clients of the given documents as a map.
	FindAttachedClientCountsByDocIDs(ctx context.Context, projectID types.ID, docIDs []types.ID) (map[types.ID]int, error)

	// FindActiveClients finds active clients for deactivation checking.
	FindActiveClients(ctx context.Context, candidatesLimit int, lastClientID types.ID) ([]*ClientInfo, types.ID, error)

	// FindCompactionCandidates finds documents that need compaction.
	FindCompactionCandidates(
		ctx context.Context,
		candidatesLimit int,
		compactionMinChanges int,
		lastServerSeq int64,
		lastDocID types.ID,
	) ([]*DocInfo, int64, types.ID, error)

	// FindDocInfoByKey finds the document of the given key.
	FindDocInfoByKey(ctx context.Context, projectID types.ID, docKey key.Key) (*DocInfo, error)

	// FindDocInfosByKeys finds the documents of the given keys.
	FindDocInfosByKeys(ctx context.Context, projectID types.ID, docKeys []key.Key) ([]*DocInfo, error)

	// FindDocInfosByIDs finds the documents of the given IDs.
	FindDocInfosByIDs(ctx context.Context, projectID types.ID, docIDs []types.ID) ([]*DocInfo, error)

	// FindOrCreateDocInfo finds the document or creates it if it does not
	// exist. The disablePresence flag is fixated only on the create path;
	// for an existing document, the persisted value wins.
	FindOrCreateDocInfo(
		ctx context.Context,
		clientRefKey types.ClientRefKey,
		docKey key.Key,
		disablePresence bool,
	) (*DocInfo, error)

	// FindDocInfoByRefKey finds the document of the given refKey.
	FindDocInfoByRefKey(ctx context.Context, refKey types.DocRefKey) (*DocInfo, error)

	// UpdateDocInfoStatusToRemoved updates the document status to removed.
	UpdateDocInfoStatusToRemoved(ctx context.Context, refKey types.DocRefKey) error

	// UpdateDocInfoSchema updates the document schema.
	UpdateDocInfoSchema(ctx context.Context, refKey types.DocRefKey, schemaKey string) error

	// GetProjectStatsCounts returns the cached project counts (clients, documents)
	// stored on the project document. Bypasses ProjectCache.
	//
	// When the project is missing or has never been refreshed, returns a
	// zero-valued ProjectStatsCounts (not nil, no error). Callers detect the
	// cold-start state with counts.UpdatedAt.IsZero().
	GetProjectStatsCounts(ctx context.Context, projectID types.ID) (*ProjectStatsCounts, error)

	// UpdateProjectStats writes the cached stats fields on the project document.
	//
	// Returns ErrProjectNotFound when the project doesn't exist. Note: this is
	// asymmetric with GetProjectStatsCounts (which returns zeros for cold start) —
	// reads tolerate a missing record, writes refuse to create one.
	UpdateProjectStats(
		ctx context.Context,
		projectID types.ID,
		clientsCount int64,
		documentsCount int64,
		updatedAt gotime.Time,
	) error

	// CountActivatedClients counts clients with status = activated for the given
	// project. Slow on large collections; used by the project-stats refresh task only.
	// MongoDB implementations MUST use SecondaryPreferred read preference to keep
	// load off the primary.
	CountActivatedClients(ctx context.Context, projectID types.ID) (int64, error)

	// CountAliveDocuments counts non-removed documents for the given project.
	// Slow on large collections; used by the project-stats refresh task only.
	// MongoDB implementations MUST use SecondaryPreferred read preference to keep
	// load off the primary.
	CountAliveDocuments(ctx context.Context, projectID types.ID) (int64, error)

	// FindProjectInfosForRefresh returns up to `limit` project infos ordered by
	// `_id` ascending, used by housekeeping tasks that iterate across all projects.
	//
	// When `lastID == ZeroID` the boundary is inclusive — the cursor starts before
	// the first possible ID, so a project with `_id == ZeroID` (the auto-created
	// `default` project) is included on the first cycle of each term. When
	// `lastID != ZeroID` the boundary is exclusive (`_id > lastID`) so the project
	// at the previous cursor position is not re-processed.
	//
	// When the iteration is exhausted (no projects beyond lastID), returns
	// (nil, ZeroID, nil). Callers restart by passing ZeroID as lastID on the next call.
	FindProjectInfosForRefresh(
		ctx context.Context,
		limit int,
		lastID types.ID,
	) ([]*ProjectInfo, types.ID, error)

	// CreateChangeInfos stores the given changes at the server seqs after the
	// document's, then moves the document's server seq past them. It never
	// replaces or deletes a committed change. A call that writes, one with
	// changes or isRemoved, returns ErrConflictOnUpdate when the stored
	// document has moved past the server seq it started from, and caches
	// none of the given changes; the caller may retry, and the retry reads
	// the stored document. A call with neither returns the stored document
	// without that check. Deleting the changes it inserted is best effort:
	// if that fails, they stay, past the stored server seq until a later
	// push reclaims them, or for good at a presence-only seq at or below it.
	CreateChangeInfos(
		ctx context.Context,
		docRefKey types.DocRefKey,
		cpBeforePush change.Checkpoint,
		changes []*ChangeInfo,
		isRemoved bool,
	) (*DocInfo, change.Checkpoint, error)

	// CompactChangeInfos stores the given compacted changes then updates the docInfo.
	CompactChangeInfos(
		ctx context.Context,
		docInfo *DocInfo,
		lastServerSeq int64,
		changes []*change.Change,
	) error

	// FindLatestChangeInfoByActor returns the latest change created by given actorID.
	FindLatestChangeInfoByActor(
		ctx context.Context,
		docRefKey types.DocRefKey,
		actorID types.ID,
		serverSeq int64,
	) (*ChangeInfo, error)

	// FindChangeInfosByQuery returns the stored changes of the document that
	// match the query, sorted by server_seq ascending.
	FindChangeInfosByQuery(
		ctx context.Context,
		docRefKey types.DocRefKey,
		query ChangeInfoQuery,
	) ([]*ChangeInfo, error)

	// FindActorIDsByDocRefKey returns the distinct actor IDs of the stored
	// changes of the document, excluding presence-only changes, in no
	// particular order.
	FindActorIDsByDocRefKey(
		ctx context.Context,
		docRefKey types.DocRefKey,
	) ([]types.ID, error)

	// FindChangesBetweenServerSeqs returns the changes between two server sequences.
	FindChangesBetweenServerSeqs(
		ctx context.Context,
		docRefKey types.DocRefKey,
		from int64,
		to int64,
	) ([]*change.Change, error)

	// FindChangeInfosBetweenServerSeqs returns the changeInfos between two server sequences.
	FindChangeInfosBetweenServerSeqs(
		ctx context.Context,
		docRefKey types.DocRefKey,
		from int64,
		to int64,
	) ([]*ChangeInfo, error)

	// CreateSnapshotInfo stores the snapshot of the given document.
	CreateSnapshotInfo(
		ctx context.Context,
		docRefKey types.DocRefKey,
		doc *document.InternalDocument,
	) error

	// FindSnapshotInfo return the snapshot by the given DocRefKey and serverSeq.
	FindSnapshotInfo(
		ctx context.Context,
		refKey types.DocRefKey,
		serverSeq int64,
	) (*SnapshotInfo, error)

	// FindClosestSnapshotInfo finds the closest snapshot info in a given serverSeq.
	FindClosestSnapshotInfo(
		ctx context.Context,
		docRefKey types.DocRefKey,
		serverSeq int64,
		includeSnapshot bool,
	) (*SnapshotInfo, error)

	// UpdateMinVersionVector updates the version vector of the given client
	// and returns the minimum version vector of all clients.
	UpdateMinVersionVector(
		ctx context.Context,
		clientInfo *ClientInfo,
		docRefKey types.DocRefKey,
		vector time.VersionVector,
	) (time.VersionVector, error)

	// GetMinVersionVector returns the minimum version vector of all clients.
	GetMinVersionVector(
		ctx context.Context,
		docRefKey types.DocRefKey,
		vector time.VersionVector,
	) (time.VersionVector, error)

	// FindDocInfosByPaging returns the documentInfos of the given paging.
	FindDocInfosByPaging(
		ctx context.Context,
		projectID types.ID,
		paging types.Paging[types.ID],
	) ([]*DocInfo, error)

	// FindDocInfosByQuery returns the documentInfos which match the given query.
	FindDocInfosByQuery(
		ctx context.Context,
		projectID types.ID,
		query string,
		pageSize int,
	) (*types.SearchResult[*DocInfo], error)

	// IsDocumentAttachedOrAttaching returns true if the document is attached or attaching to clients.
	IsDocumentAttachedOrAttaching(
		ctx context.Context,
		docRefKey types.DocRefKey,
		excludeClientID types.ID,
	) (bool, error)

	// CreateSchemaInfo creates a new schema.
	CreateSchemaInfo(
		ctx context.Context,
		projectID types.ID,
		name string,
		version int,
		body string,
		rules []types.Rule,
	) (*SchemaInfo, error)

	// GetSchemaInfo retrieves a schema by its ID.
	GetSchemaInfo(
		ctx context.Context,
		projectID types.ID,
		name string,
		version int,
	) (*SchemaInfo, error)

	// GetSchemaInfos retrieves all versions of a schema by its name.
	GetSchemaInfos(
		ctx context.Context,
		projectID types.ID,
		name string,
	) ([]*SchemaInfo, error)

	// ListSchemaInfos lists all schemas in the project.
	ListSchemaInfos(
		ctx context.Context,
		projectID types.ID,
	) ([]*SchemaInfo, error)

	// RemoveSchemaInfo removes a schema by its ID.
	RemoveSchemaInfo(
		ctx context.Context,
		projectID types.ID,
		name string,
		version int,
	) error

	// PurgeDocument purges the given document.
	PurgeDocument(
		ctx context.Context,
		docRefKey types.DocRefKey,
	) (map[string]int64, error)

	// IsSchemaAttached returns true if the schema is being used by any documents.
	IsSchemaAttached(
		ctx context.Context,
		projectID types.ID,
		schema string,
	) (bool, error)

	// CreateRevisionInfo creates a new revision for the given document,
	// taken at serverSeq in the given epoch.
	CreateRevisionInfo(
		ctx context.Context,
		docRefKey types.DocRefKey,
		label string,
		description string,
		snapshot []byte,
		serverSeq int64,
		epoch int64,
	) (*RevisionInfo, error)

	// FindRevisionInfosByPaging returns all revisions for the given document.
	// If includeSnapshot is false, Snapshot field will be nil for efficiency.
	FindRevisionInfosByPaging(
		ctx context.Context,
		docRefKey types.DocRefKey,
		paging types.Paging[int],
		includeSnapshot bool,
	) ([]*RevisionInfo, error)

	// FindRevisionInfoByID returns a revision by its ID.
	FindRevisionInfoByID(
		ctx context.Context,
		revisionID types.ID,
	) (*RevisionInfo, error)

	// DeleteRevisionInfo deletes a revision by its ID.
	DeleteRevisionInfo(
		ctx context.Context,
		revisionID types.ID,
	) error
}

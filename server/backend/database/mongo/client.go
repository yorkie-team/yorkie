/*
 * Copyright 2020 The Yorkie Authors. All rights reserved.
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

// Package mongo implements database interfaces using MongoDB.
package mongo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	gotime "time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/cache"
	"github.com/yorkie-team/yorkie/pkg/cmap"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/pkg/locker"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/logging"
)

const (
	// StatusKey is the key of the status field.
	StatusKey = "status"

	// maxDocumentSize is the largest BSON document MongoDB stores
	// (maxBsonObjectSize, 16 MiB on every server version). An insert over it
	// is rejected by the server, not the driver.
	maxDocumentSize = 16 * 1024 * 1024

	// objectIDElementSize is the size of the `_id` element MongoDB adds to a
	// record written without one: type byte, "_id\x00" and a 12-byte ObjectID.
	objectIDElementSize = 1 + 4 + 12

	// compactionUndoTimeout bounds the reads and writes that settle a failed
	// compaction. They run on a context detached from the one the failed write
	// used, since a cancelled or expired context is the likeliest reason for
	// that failure and would make the work that repairs it a no-op.
	compactionUndoTimeout = 5 * gotime.Second

	// changeDiscardTimeout bounds the reads and deletes that clear the changes
	// a refused CreateChangeInfos inserted. Like compactionUndoTimeout, they
	// run detached from the context of the failed write.
	changeDiscardTimeout = 5 * gotime.Second
)

// Client is a client that connects to Mongo DB and reads or saves Yorkie data.
type Client struct {
	config   *Config
	client   *mongo.Client
	registry *bson.Registry

	cacheManager  *cache.Manager
	projectCache  *ProjectCache
	clientCache   *cache.LRU[types.ClientRefKey, *database.ClientInfo]
	docCache      *cache.LRU[types.DocRefKey, *database.DocInfo]
	changeCache   *cache.LRU[types.DocRefKey, *ChangeStore]
	presenceCache *cache.LRU[types.DocRefKey, *ChangeStore]
	vectorCache   *cache.LRU[types.DocRefKey, *cmap.Map[types.ID, time.VersionVector]]

	// clientLocks serializes, per client, a read or write of the client row
	// with the clientCache update that follows it. Without it, requests of one
	// client racing each other (a PushPull on one document and an attach of
	// another) can land an older copy of the row in the cache after a newer
	// one, and every later request of the client reads the stale copy: an
	// attach that the database holds then fails with "document not attached".
	clientLocks *locker.Locker

	// docLocks serializes, per document, a read of the document row with the
	// docCache update that follows it, and with the removals that invalidate
	// that entry. Without it a read that fetched the row before a purge
	// deleted it can Add that pre-purge copy right after the purge's Remove,
	// and since docCache has no TTL, the purged document reads back as
	// present for good.
	docLocks *locker.Locker

	// afterDocRead, when set, runs in FindDocInfoByRefKey between the
	// MongoDB read of a cache miss and the cache fill that follows it, while
	// the document's cache lock is held. It is a test seam that lets a test
	// pause a read there and interleave a write; production code never sets
	// it.
	afterDocRead func(refKey types.DocRefKey)

	// afterVersionVectorRead, when set, runs in loadVersionVectors between the
	// read of the rows and the cache fill. Tests use it to let another request
	// load the map or write a row in that window.
	afterVersionVectorRead func(refKey types.DocRefKey)

	// beforeActivatedClientsRead, when set, runs in
	// removeVersionVectorsOfDeactivatedClients before each read of the
	// clients, and an error it returns counts as a failed read. Tests use it
	// to make the read fail; production code never sets it.
	beforeActivatedClientsRead func(refKey types.DocRefKey) error

	// afterChangesInserted and afterAbandonedDeleted are test seams like
	// afterDocRead. afterChangesInserted runs in CreateChangeInfos between the
	// insert of the changes and the update of the server seq;
	// afterAbandonedDeleted runs once reclaimChangeInfos deleted leftover
	// changes, before the push goes on.
	afterChangesInserted  func(refKey types.DocRefKey)
	afterAbandonedDeleted func(refKey types.DocRefKey)
}

// Dial creates an instance of Client and dials the given MongoDB.
func Dial(conf *Config) (*Client, error) {
	ctx, cancel := context.WithTimeout(context.Background(), conf.ParseConnectionTimeout())
	defer cancel()

	registry := NewRegistryBuilder()
	clientOptions := options.Client().
		ApplyURI(conf.ConnectionURI).
		SetRegistry(registry)

	// The change store reads refusals from write results: a duplicate key on
	// insert, or a compare-and-set that matched nothing. An unacknowledged
	// write reports neither, and its zero match count would read as a
	// refusal, after which the store deletes changes it committed.
	if wc := clientOptions.WriteConcern; wc != nil && !wc.Acknowledged() {
		return nil, fmt.Errorf("connect to MongoDB: unacknowledged write concern (w=0) is not supported")
	}

	if conf.MonitoringEnabled {
		threshold, err := gotime.ParseDuration(conf.MonitoringSlowQueryThreshold)
		if err != nil {
			return nil, fmt.Errorf("parse slow query threshold duration: %w", err)
		}

		monitor := NewQueryMonitor(&MonitorConfig{
			Enabled:            conf.MonitoringEnabled,
			SlowQueryThreshold: threshold,
		})

		clientOptions.SetMonitor(monitor.CreateCommandMonitor())
	}

	client, err := mongo.Connect(
		clientOptions,
	)
	if err != nil {
		return nil, fmt.Errorf("connect to MongoDB: %w", err)
	}

	pingTimeout := conf.ParsePingTimeout()
	ctxPing, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()

	if err := client.Ping(ctxPing, readpref.Primary()); err != nil {
		return nil, fmt.Errorf("ping MongoDB: %w", err)
	}

	if err := backfillUserSubjects(ctx, client.Database(conf.YorkieDatabase)); err != nil {
		return nil, err
	}

	if err := ensureIndexes(ctx, client.Database(conf.YorkieDatabase)); err != nil {
		return nil, err
	}

	cacheManager := cache.NewManager(conf.ParseCacheStatsInterval())

	projectCacheTTL, err := conf.ParseProjectCacheTTL()
	if err != nil {
		return nil, fmt.Errorf("initialize project cache: %w", err)
	}

	projectCache, err := NewProjectCache(conf.ParseProjectCacheSize(), projectCacheTTL)
	if err != nil {
		return nil, fmt.Errorf("initialize project cache: %w", err)
	}
	cacheManager.RegisterCache(projectCache)

	clientCache, err := cache.NewLRU[types.ClientRefKey, *database.ClientInfo](conf.ClientCacheSize, "clients")
	if err != nil {
		return nil, fmt.Errorf("initialize client cache: %w", err)
	}
	cacheManager.RegisterCache(clientCache)

	docCache, err := cache.NewLRU[types.DocRefKey, *database.DocInfo](conf.DocCacheSize, "docs")
	if err != nil {
		return nil, fmt.Errorf("initialize document cache: %w", err)
	}
	cacheManager.RegisterCache(docCache)

	changeCache, err := cache.NewLRU[types.DocRefKey, *ChangeStore](conf.ChangeCacheSize, "changes")
	if err != nil {
		return nil, fmt.Errorf("initialize change cache: %w", err)
	}
	cacheManager.RegisterCache(changeCache)

	presenceCache, err := cache.NewLRU[types.DocRefKey, *ChangeStore](conf.ChangeCacheSize, "presences")
	if err != nil {
		return nil, fmt.Errorf("initialize presence cache: %w", err)
	}
	cacheManager.RegisterCache(presenceCache)

	vectorCache, err := cache.NewLRU[types.DocRefKey, *cmap.Map[types.ID, time.VersionVector]](
		conf.VectorCacheSize, "vectors",
	)
	if err != nil {
		return nil, fmt.Errorf("initialize version vector cache: %w", err)
	}
	cacheManager.RegisterCache(vectorCache)

	logging.DefaultLogger().Infof(
		"MongoDB connected, URI: %s, DB: %s",
		conf.RedactedConnectionURI(),
		conf.YorkieDatabase,
	)

	yorkieClient := &Client{
		config:   conf,
		client:   client,
		registry: registry,

		cacheManager:  cacheManager,
		projectCache:  projectCache,
		clientCache:   clientCache,
		clientLocks:   locker.New(),
		docCache:      docCache,
		docLocks:      locker.New(),
		changeCache:   changeCache,
		presenceCache: presenceCache,
		vectorCache:   vectorCache,
	}

	if conf.CacheStatsEnabled {
		go cacheManager.StartPeriodicLogging(context.Background())
	}

	return yorkieClient, nil
}

// Close all resources of this client.
func (c *Client) Close() error {
	if err := c.client.Disconnect(context.Background()); err != nil {
		return fmt.Errorf("close MongoDB client: %w", err)
	}

	c.cacheManager.Stop()

	c.projectCache.Purge()
	c.clientCache.Purge()
	c.docCache.Purge()
	c.changeCache.Purge()
	c.presenceCache.Purge()
	c.vectorCache.Purge()

	return nil
}

// InvalidateCache invalidates the cache of the given type and key.
func (c *Client) InvalidateCache(cacheType types.CacheType, key string) {
	switch cacheType {
	case types.CacheTypeProject:
		if id := types.ID(key); id.Validate() == nil {
			c.projectCache.Remove(id)
		}
	case types.CacheTypeClient:
		// A client row is cached per node and only ever replaced by a write
		// this node performed, so a deactivation or a detach another node
		// wrote is invisible to the copy this node's gates read
		// (EnsureActivated, EnsureDocumentAttached). Dropping the entry here
		// is what makes those writes reach this node: the next read of the
		// row misses and re-reads MongoDB.
		//
		// The drop takes the client's cache lock, which a read holds across
		// its MongoDB FindOne and the Add that follows (see
		// FindClientInfoByRefKey). Without it a read that fetched the row
		// before the remote write landed could Add that pre-write copy right
		// after this Remove, and since clientCache has no TTL, the dropped
		// row would be back for good.
		if refKey, err := types.ParseClientRefKey(key); err == nil {
			unlock := c.lockClientCache(refKey)
			c.clientCache.Remove(refKey)
			unlock()
		} else {
			logging.DefaultLogger().Warnf("invalidate client cache %s: %v", key, err)
		}
	case types.CacheTypeDocument:
		// A document row is cached per node and a purge performed on another
		// node leaves this node's copy in place, so FindDocInfoByRefKey keeps
		// answering "present" for a row that no longer exists. Dropping the
		// entry is what makes the purge visible here: the next read misses
		// and re-reads MongoDB, which reports the document as gone.
		//
		// The drop takes the document's cache lock, which a read holds across
		// its MongoDB FindOne and the Add that follows (see
		// FindDocInfoByRefKey). Without it a read that fetched the row before
		// the purge landed could Add that pre-purge copy right after this
		// Remove, and since docCache has no TTL, the dropped row would be
		// back for good.
		if refKey, err := types.ParseDocRefKey(key); err == nil {
			unlock := c.lockDocCache(refKey)
			c.docCache.Remove(refKey)
			unlock()
		} else {
			logging.DefaultLogger().Warnf("invalidate document cache %s: %v", key, err)
		}
	}
}

// TryLeadership attempts to acquire or renew leadership with the given lease duration.
// If leaseToken is empty, it attempts to acquire new leadership.
// If leaseToken is provided, it attempts to renew the existing lease.
func (c *Client) TryLeadership(
	ctx context.Context,
	rpcAddr,
	leaseToken string,
	leaseDuration gotime.Duration,
) (*database.ClusterNodeInfo, error) {
	leaseMS := leaseDuration.Milliseconds()

	if leaseToken == "" {
		ret, err := c.tryAcquireLeadership(ctx, rpcAddr, leaseMS)
		if err != nil {
			return nil, err
		}

		// If lease is nil, it means leadership acquisition failed.
		if ret == nil {
			if err = c.updateClusterFollower(ctx, rpcAddr); err != nil {
				return nil, err
			}
		}

		return ret, nil
	}

	return c.tryRenewLeadership(ctx, rpcAddr, leaseToken, leaseMS)
}

// tryAcquireLeadership attempts to acquire new leadership.
func (c *Client) tryAcquireLeadership(
	ctx context.Context,
	rpcAddr string,
	leaseMS int64,
) (*database.ClusterNodeInfo, error) {
	// Check if there is already an active leader with a valid lease.
	// This avoids unnecessary write attempts that would cause duplicate key
	// errors on the is_leader_true_unique index.
	count, err := c.collection(ColClusterNodes).CountDocuments(
		ctx,
		bson.M{
			"is_leader": true,
			"$expr":     bson.M{"$gte": bson.A{"$expires_at", "$$NOW"}},
		},
	)
	if err != nil {
		return nil, fmt.Errorf("check active leader: %w", err)
	}
	if count > 0 {
		return nil, nil
	}

	// No active leader found. Try to acquire leadership using atomic upsert.
	token, err := database.GenerateLeaseToken()
	if err != nil {
		return nil, fmt.Errorf("generate lease token: %w", err)
	}

	result := c.collection(ColClusterNodes).FindOneAndUpdate(
		ctx,
		bson.M{"rpc_addr": rpcAddr},
		mongo.Pipeline{
			{{Key: "$set", Value: bson.D{
				{Key: "expires_at", Value: bson.D{{Key: "$add", Value: bson.A{"$$NOW", leaseMS}}}},
				{Key: "lease_token", Value: token},
				{Key: "rpc_addr", Value: rpcAddr},
				{Key: "updated_at", Value: "$$NOW"},
				{Key: "is_leader", Value: true},
			}}},
		},
		options.FindOneAndUpdate().
			SetUpsert(true).
			SetReturnDocument(options.After),
	)

	info := &database.ClusterNodeInfo{}
	if err := result.Decode(info); err != nil {
		// If the error is due to a duplicate key, it means another node
		// acquired leadership between the read check and this write.
		if mongo.IsDuplicateKeyError(err) {
			return nil, nil
		}

		return nil, fmt.Errorf("decode new cluster node: %w", err)
	}

	// Successfully acquired leadership
	return info, nil
}

// tryRenewLeadership attempts to renew existing leadership
func (c *Client) tryRenewLeadership(
	ctx context.Context,
	rpcAddr string,
	leaseToken string,
	leaseMS int64,
) (*database.ClusterNodeInfo, error) {
	// Generate a new lease token for renewal
	newLeaseToken, err := database.GenerateLeaseToken()
	if err != nil {
		return nil, fmt.Errorf("renew leadership of %s: %w", rpcAddr, err)
	}

	// Try to update the existing leadership with the correct token and rpcAddr.
	result := c.collection(ColClusterNodes).FindOneAndUpdate(
		ctx,
		bson.M{
			"rpc_addr":    rpcAddr,
			"is_leader":   true,
			"lease_token": leaseToken,
			"$expr":       bson.M{"$gte": bson.A{"$expires_at", "$$NOW"}},
		},
		mongo.Pipeline{
			{{Key: "$set", Value: bson.D{
				{Key: "lease_token", Value: newLeaseToken},
				{Key: "expires_at", Value: bson.D{{Key: "$add", Value: bson.A{"$$NOW", leaseMS}}}},
				{Key: "updated_at", Value: "$$NOW"},
			}}},
		},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	)

	if result.Err() == mongo.ErrNoDocuments {
		return nil, fmt.Errorf("renew leadership of %s: %w", rpcAddr, database.ErrInvalidLeaseToken)
	}
	if result.Err() != nil {
		return nil, fmt.Errorf("renew leadership of %s: %w", rpcAddr, result.Err())
	}

	info := &database.ClusterNodeInfo{}
	if err := result.Decode(info); err != nil {
		return nil, fmt.Errorf("renew leadership of %s: %w", rpcAddr, err)
	}

	return info, nil
}

// updateClusterFollower updates the given node as follower.
func (c *Client) updateClusterFollower(ctx context.Context, rpcAddr string) error {
	_, err := c.collection(ColClusterNodes).UpdateOne(
		ctx,
		bson.M{"rpc_addr": rpcAddr},
		bson.M{
			"$currentDate": bson.M{"updated_at": true},
			"$setOnInsert": bson.M{
				"rpc_addr":  rpcAddr,
				"is_leader": false,
			},
		},
		options.UpdateOne().SetUpsert(true),
	)
	if err != nil && !mongo.IsDuplicateKeyError(err) {
		return fmt.Errorf("update cluster follower of %s: %w", rpcAddr, err)
	}

	return nil
}

// FindClusterNodes returns all cluster nodes that have been updated within the given time window.
// Results are sorted with the leader first, then by updated_at descending.
func (c *Client) FindClusterNodes(
	ctx context.Context,
	window gotime.Duration,
) ([]*database.ClusterNodeInfo, error) {
	cursor, err := c.collection(ColClusterNodes).Find(
		ctx,
		bson.M{"$expr": bson.M{"$gte": bson.A{
			"$updated_at", bson.D{{Key: "$add", Value: bson.A{"$$NOW", -window.Milliseconds()}}},
		}}},
		options.Find().SetSort(bson.D{
			{Key: "is_leader", Value: -1},
			{Key: "updated_at", Value: -1},
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("find cluster nodes: %w", err)
	}

	var nodes []*database.ClusterNodeInfo
	if err = cursor.All(ctx, &nodes); err != nil {
		return nil, fmt.Errorf("find cluster nodes: %w", err)
	}

	return nodes, nil
}

// RemoveClusterNode removes the cluster node with the given rpcAddr.
func (c *Client) RemoveClusterNode(ctx context.Context, rpcAddr string) error {
	_, err := c.collection(ColClusterNodes).DeleteOne(ctx, bson.M{"rpc_addr": rpcAddr})
	if err != nil {
		return fmt.Errorf("remove cluster node with %s: %w", rpcAddr, err)
	}
	return nil
}

// RemoveClusterNodes removes all cluster nodes.
func (c *Client) RemoveClusterNodes(ctx context.Context) error {
	_, err := c.collection(ColClusterNodes).DeleteMany(ctx, bson.M{})
	if err != nil {
		return fmt.Errorf("remove cluster nodes: %w", err)
	}
	return nil
}

// EnsureDefaultUserAndProject creates the default user and project if they do not exist.
func (c *Client) EnsureDefaultUserAndProject(
	ctx context.Context,
	username,
	password string,
) (*database.UserInfo, *database.ProjectInfo, error) {
	userInfo, err := c.ensureDefaultUserInfo(ctx, username, password)
	if err != nil {
		return nil, nil, err
	}

	projectInfo, err := c.ensureDefaultProjectInfo(ctx, userInfo.ID)
	if err != nil {
		return nil, nil, err
	}

	return userInfo, projectInfo, nil
}

// ensureDefaultUserInfo creates the default user info if it does not exist.
func (c *Client) ensureDefaultUserInfo(
	ctx context.Context,
	username,
	password string,
) (*database.UserInfo, error) {
	hashedPassword, err := database.HashedPassword(password)
	if err != nil {
		return nil, err
	}

	candidate := database.NewUserInfo(
		username,
		hashedPassword,
	)

	_, err = c.collection(ColUsers).UpdateOne(ctx, bson.M{
		"username": candidate.Username,
	}, bson.M{
		"$setOnInsert": bson.M{
			"subject":         candidate.Subject,
			"username":        candidate.Username,
			"hashed_password": candidate.HashedPassword,
			"created_at":      candidate.CreatedAt,
		},
	}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		return nil, fmt.Errorf("upsert default user: %w", err)
	}

	result := c.collection(ColUsers).FindOne(ctx, bson.M{
		"username": candidate.Username,
	})

	info := &database.UserInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("default: %w", database.ErrUserNotFound)
		}

		return nil, fmt.Errorf("decode user %s: %w", username, err)
	}

	return info, nil
}

// newProjectInfoDoc returns the document that stores the given project info.
// Every field the info carries must appear here: a missing field decodes as
// the zero value on every later read, so the project would answer differently
// from the info returned by the insert.
// `_id` is left out so that MongoDB generates it for new projects and
// ensureDefaultProjectInfo can pin it through the upsert filter instead.
func newProjectInfoDoc(info *database.ProjectInfo) bson.M {
	return bson.M{
		"name":                            info.Name,
		"owner":                           info.Owner,
		"auth_webhook_max_retries":        info.AuthWebhookMaxRetries,
		"auth_webhook_min_wait_interval":  info.AuthWebhookMinWaitInterval,
		"auth_webhook_max_wait_interval":  info.AuthWebhookMaxWaitInterval,
		"auth_webhook_request_timeout":    info.AuthWebhookRequestTimeout,
		"event_webhook_max_retries":       info.EventWebhookMaxRetries,
		"event_webhook_min_wait_interval": info.EventWebhookMinWaitInterval,
		"event_webhook_max_wait_interval": info.EventWebhookMaxWaitInterval,
		"event_webhook_request_timeout":   info.EventWebhookRequestTimeout,
		"client_deactivate_threshold":     info.ClientDeactivateThreshold,
		"channel_session_ttl":             info.ChannelSessionTTL,
		"channel_batch_window":            info.ChannelBatchWindow,
		"snapshot_threshold":              info.SnapshotThreshold,
		"snapshot_interval":               info.SnapshotInterval,
		"max_subscribers_per_document":    info.MaxSubscribersPerDocument,
		"max_attachments_per_document":    info.MaxAttachmentsPerDocument,
		"max_size_per_document":           info.MaxSizePerDocument,
		"remove_on_detach":                info.RemoveOnDetach,
		"auto_revision_enabled":           info.AutoRevisionEnabled,
		"public_key":                      info.PublicKey,
		"secret_key":                      info.SecretKey,
		"webhook_signing_key":             info.WebhookSigningKey,
		"created_at":                      info.CreatedAt,
		"updated_at":                      info.UpdatedAt,
	}
}

// ensureDefaultProjectInfo creates the default project info if it does not exist.
func (c *Client) ensureDefaultProjectInfo(
	ctx context.Context,
	defaultUserID types.ID,
) (*database.ProjectInfo, error) {
	candidate := database.NewProjectInfo(database.DefaultProjectName, defaultUserID)
	candidate.ID = database.DefaultProjectID

	_, err := c.collection(ColProjects).UpdateOne(ctx, bson.M{
		"_id": candidate.ID,
	}, bson.M{
		"$setOnInsert": newProjectInfoDoc(candidate),
	}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		return nil, fmt.Errorf("create default project: %w", err)
	}

	result := c.collection(ColProjects).FindOne(ctx, bson.M{
		"_id": candidate.ID,
	})

	info := &database.ProjectInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("default: %w", database.ErrProjectNotFound)
		}

		return nil, fmt.Errorf("decode project: %w", err)
	}

	return info, nil
}

// CreateProjectInfo creates a new project.
func (c *Client) CreateProjectInfo(
	ctx context.Context,
	name string,
	owner types.ID,
) (*database.ProjectInfo, error) {
	info := database.NewProjectInfo(name, owner)
	result, err := c.collection(ColProjects).InsertOne(ctx, newProjectInfoDoc(info))
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return nil, database.ErrProjectAlreadyExists
		}

		return nil, fmt.Errorf("create project %s: %w", name, err)
	}

	info.ID = types.ID(result.InsertedID.(bson.ObjectID).Hex())
	return info, nil
}

// ListProjectInfos returns all project infos owned by owner.
func (c *Client) ListProjectInfos(
	ctx context.Context,
	owner types.ID,
) ([]*database.ProjectInfo, error) {
	cursor, err := c.collection(ColProjects).Find(ctx, bson.M{
		"owner": owner,
	})
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}

	var infos []*database.ProjectInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}

	return infos, nil
}

// FindProjectInfoByPublicKey returns a project by public key.
func (c *Client) FindProjectInfoByPublicKey(ctx context.Context, publicKey string) (*database.ProjectInfo, error) {
	if cached, ok := c.projectCache.GetByAPIKey(publicKey); ok {
		return cached.DeepCopy(), nil
	}

	result := c.collection(ColProjects).FindOne(ctx, bson.M{
		"public_key": publicKey,
	})

	info := &database.ProjectInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("%s: %w", publicKey, database.ErrProjectNotFound)
		}

		return nil, fmt.Errorf("find project by public key %s: %w", publicKey, err)
	}

	c.projectCache.Add(info)

	return info, nil
}

// FindProjectInfoBySecretKey returns a project by secret key.
func (c *Client) FindProjectInfoBySecretKey(ctx context.Context, secretKey string) (*database.ProjectInfo, error) {
	if cached, ok := c.projectCache.GetBySecretKey(secretKey); ok {
		return cached.DeepCopy(), nil
	}

	result := c.collection(ColProjects).FindOne(ctx, bson.M{
		"secret_key": secretKey,
	})

	info := &database.ProjectInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("%s: %w", secretKey, database.ErrProjectNotFound)
		}

		return nil, fmt.Errorf("find project by secret key: %w", err)
	}

	c.projectCache.Add(info)

	return info, nil
}

// FindProjectInfoByName returns a project by name.
func (c *Client) FindProjectInfoByName(
	ctx context.Context,
	name string,
) (*database.ProjectInfo, error) {
	result := c.collection(ColProjects).FindOne(ctx, bson.M{
		"name": name,
	})

	info := &database.ProjectInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("%s: %w", name, database.ErrProjectNotFound)
		}

		return nil, fmt.Errorf("find project by name %s: %w", name, err)
	}

	return info, nil
}

// FindProjectInfoByID returns a project by the given id.
func (c *Client) FindProjectInfoByID(ctx context.Context, id types.ID) (*database.ProjectInfo, error) {
	if cached, ok := c.projectCache.GetByID(id); ok {
		return cached.DeepCopy(), nil
	}

	result := c.collection(ColProjects).FindOne(ctx, bson.M{
		"_id": id,
	})

	info := &database.ProjectInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("%s: %w", id, database.ErrProjectNotFound)
		}
		return nil, fmt.Errorf("find project by id %s: %w", id, err)
	}

	c.projectCache.Add(info)

	return info, nil
}

// UpdateProjectInfo updates the project info.
func (c *Client) UpdateProjectInfo(
	ctx context.Context,
	id types.ID,
	fields *types.UpdatableProjectFields,
) (*database.ProjectInfo, error) {
	// Convert UpdatableProjectFields to bson.M
	updatableFields := bson.M{}
	data, err := bson.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("marshal fields: %w", err)
	}
	if err = bson.Unmarshal(data, &updatableFields); err != nil {
		return nil, fmt.Errorf("unmarshal updatable fields: %w", err)
	}
	updatableFields["updated_at"] = gotime.Now()

	res := c.collection(ColProjects).FindOneAndUpdate(ctx, bson.M{
		"_id": id,
	}, bson.M{
		"$set": updatableFields,
	}, options.FindOneAndUpdate().SetReturnDocument(options.After))

	info := &database.ProjectInfo{}
	if err := res.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("%s: %w", id, database.ErrProjectNotFound)
		}
		if mongo.IsDuplicateKeyError(err) {
			return nil, fmt.Errorf("%s: %w", *fields.Name, database.ErrProjectAlreadyExists)
		}
		return nil, fmt.Errorf("decode project: %w", err)
	}

	c.projectCache.Remove(info.ID)

	return info, nil
}

// RotateProjectKeys rotates the API keys of the project.
func (c *Client) RotateProjectKeys(
	ctx context.Context,
	id types.ID,
	publicKey string,
	secretKey string,
) (*database.ProjectInfo, *database.ProjectInfo, error) {

	prevInfo := &database.ProjectInfo{}
	res := c.collection(ColProjects).FindOne(ctx, bson.M{"_id": id})
	if err := res.Decode(prevInfo); err == nil {
		c.projectCache.Remove(prevInfo.ID)
	}

	// An update pipeline, so that a project still signing its webhooks with
	// the secret key gets that key pinned as its signing key in the same
	// atomic write. Every expression in one $set stage reads the document as
	// it was before the stage, so "$secret_key" is the key being replaced.
	res = c.collection(ColProjects).FindOneAndUpdate(ctx, bson.M{
		"_id": id,
	}, bson.A{
		bson.M{"$set": bson.M{
			"webhook_signing_key": bson.M{"$cond": bson.A{
				bson.M{"$gt": bson.A{
					bson.M{"$ifNull": bson.A{"$webhook_signing_key", ""}},
					"",
				}},
				"$webhook_signing_key",
				"$secret_key",
			}},
			"public_key": bson.M{"$literal": publicKey},
			"secret_key": bson.M{"$literal": secretKey},
			"updated_at": gotime.Now(),
		}},
	}, options.FindOneAndUpdate().SetReturnDocument(options.After))

	// Handle errors and decode result
	info := &database.ProjectInfo{}
	if err := res.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, nil, fmt.Errorf("%s: %w", id, database.ErrProjectNotFound)
		}
		return nil, nil, fmt.Errorf("rotate project keys of %s: %w", id, err)
	}

	return info, prevInfo, nil
}

// RotateWebhookSigningKey replaces the webhook signing key of the project.
func (c *Client) RotateWebhookSigningKey(
	ctx context.Context,
	id types.ID,
	signingKey string,
) (*database.ProjectInfo, *database.ProjectInfo, error) {
	now := gotime.Now()
	res := c.collection(ColProjects).FindOneAndUpdate(ctx, bson.M{
		"_id": id,
	}, bson.M{
		"$set": bson.M{
			"webhook_signing_key": signingKey,
			"updated_at":          now,
		},
	}, options.FindOneAndUpdate().SetReturnDocument(options.Before))

	prev := &database.ProjectInfo{}
	if err := res.Decode(prev); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, nil, fmt.Errorf("%s: %w", id, database.ErrProjectNotFound)
		}
		return nil, nil, fmt.Errorf("rotate webhook signing key of %s: %w", id, err)
	}

	c.projectCache.Remove(prev.ID)

	info := prev.DeepCopy()
	info.WebhookSigningKey = signingKey
	info.UpdatedAt = now

	return info, prev, nil
}

// CreateUserInfo creates a new user.
func (c *Client) CreateUserInfo(
	ctx context.Context,
	username string,
	hashedPassword string,
) (*database.UserInfo, error) {
	info := database.NewUserInfo(username, hashedPassword)
	result, err := c.collection(ColUsers).InsertOne(ctx, bson.M{
		"subject":         info.Subject,
		"username":        info.Username,
		"hashed_password": info.HashedPassword,
		"created_at":      info.CreatedAt,
	})
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return nil, database.ErrUserAlreadyExists
		}

		return nil, fmt.Errorf("create user %s: %w", username, err)
	}

	info.ID = types.ID(result.InsertedID.(bson.ObjectID).Hex())
	return info, nil
}

// GetOrCreateUserInfoByProvider returns the user of the given subject under
// the given auth provider. It only matches users created by that provider: a
// username held by another user is never returned.
func (c *Client) GetOrCreateUserInfoByProvider(
	ctx context.Context,
	provider string,
	subject string,
	username string,
) (*database.UserInfo, error) {
	if provider == "" {
		return nil, fmt.Errorf("%s: %w", username, database.ErrEmptyAuthProvider)
	}

	info, err := c.touchProviderUser(ctx, provider, subject, username, true)
	if !mongo.IsDuplicateKeyError(err) {
		return info, err
	}

	// The insert lost on a unique index. Look again: a concurrent login
	// created the user, or another user holds the username.
	info, err = c.touchProviderUser(ctx, provider, subject, username, false)
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return info, err
	}

	// An older server may have written this provider's user without a
	// subject after this server backfilled at start, during a rolling
	// update. Backfill that one user and look once more. The filter keeps
	// the provider, so a user of another provider is never taken over.
	if err := c.backfillProviderUserSubject(ctx, provider, username); err != nil {
		return nil, err
	}
	info, err = c.touchProviderUser(ctx, provider, subject, username, false)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, fmt.Errorf("%s: %w", username, database.ErrUserAuthProviderMismatch)
	}
	return info, err
}

// backfillProviderUserSubject sets the subject of the given provider's user
// of the given username to the username, when it has none.
func (c *Client) backfillProviderUserSubject(ctx context.Context, provider, username string) error {
	_, err := c.collection(ColUsers).UpdateOne(
		ctx,
		bson.M{
			"auth_provider": provider,
			"username":      username,
			"subject":       bson.M{"$exists": false},
		},
		mongo.Pipeline{{{Key: "$set", Value: bson.M{"subject": "$username"}}}},
	)
	if err != nil {
		return fmt.Errorf("backfill subject of %s user %s: %w", provider, username, err)
	}
	return nil
}

// touchProviderUser updates the access time of the user of the given subject
// under the given provider and returns it. With upsert, it creates the user
// with the given username when missing.
func (c *Client) touchProviderUser(
	ctx context.Context,
	provider string,
	subject string,
	username string,
	upsert bool,
) (*database.UserInfo, error) {
	now := gotime.Now()
	result := c.collection(ColUsers).FindOneAndUpdate(
		ctx,
		bson.M{
			"auth_provider": provider,
			"subject":       subject,
		},
		bson.M{
			"$set": bson.M{
				"accessed_at": now,
			},
			"$setOnInsert": bson.M{
				"username":   username,
				"created_at": now,
			},
		},
		options.FindOneAndUpdate().
			SetUpsert(upsert).
			SetReturnDocument(options.After),
	)

	info := &database.UserInfo{}
	if err := result.Decode(info); err != nil {
		return nil, fmt.Errorf("touch %s user %s: %w", provider, subject, err)
	}

	return info, nil
}

// DeleteUserInfoByName deletes a user by name.
func (c *Client) DeleteUserInfoByName(ctx context.Context, username string) error {
	deleteResult, err := c.collection(ColUsers).DeleteOne(ctx, bson.M{
		"username": username,
	})
	if err != nil {
		return err
	}
	if deleteResult.DeletedCount == 0 {
		return fmt.Errorf("delete user %s: %w", username, database.ErrUserNotFound)
	}
	return nil
}

// ChangeUserPassword changes to new password for user.
func (c *Client) ChangeUserPassword(ctx context.Context, username, hashedNewPassword string) error {
	updateResult, err := c.collection(ColUsers).UpdateOne(ctx,
		bson.M{"username": username},
		bson.M{"$set": bson.M{"hashed_password": hashedNewPassword}},
	)
	if err != nil {
		return err
	}
	if updateResult.ModifiedCount == 0 {
		return fmt.Errorf("change password of %s: %w", username, database.ErrUserNotFound)
	}
	return nil
}

// FindUserInfoByID returns a user by ID.
func (c *Client) FindUserInfoByID(ctx context.Context, userID types.ID) (*database.UserInfo, error) {
	result := c.collection(ColUsers).FindOne(ctx, bson.M{
		"_id": userID,
	})

	info := &database.UserInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("find user %s: %w", userID, database.ErrUserNotFound)
		}

		return nil, fmt.Errorf("find user %s: %w", userID, err)
	}

	return info, nil
}

// FindUserInfoByName returns a user by username.
func (c *Client) FindUserInfoByName(ctx context.Context, username string) (*database.UserInfo, error) {
	result := c.collection(ColUsers).FindOne(ctx, bson.M{
		"username": username,
	})

	userInfo := &database.UserInfo{}
	if err := result.Decode(userInfo); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("find user %s: %w", username, database.ErrUserNotFound)
		}
		return nil, fmt.Errorf("find user %s: %w", username, err)
	}

	return userInfo, nil
}

// ListUserInfos returns all user infos.
func (c *Client) ListUserInfos(
	ctx context.Context,
) ([]*database.UserInfo, error) {
	cursor, err := c.collection(ColUsers).Find(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("list all users: %w", err)
	}

	var infos []*database.UserInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("list all users: %w", err)
	}

	return infos, nil
}

// UpsertMemberInfo creates a new member or returns the existing member if already exists.
func (c *Client) UpsertMemberInfo(
	ctx context.Context,
	projectID types.ID,
	userID types.ID,
	invitedBy types.ID,
	role database.MemberRole,
) (*database.MemberInfo, error) {
	// A member row names its user by ID alone, so one naming a user that no
	// longer exists can never be listed or removed again. No transaction spans
	// the two collections, so the user is resolved on both sides of the
	// upsert: the check before rejects the ordinary case, and the check after
	// removes a row that raced an account deletion. Account deletion sweeps
	// memberships once more after the user document is gone, so a row written
	// here is always caught by one side or the other.
	if _, err := c.FindUserInfoByID(ctx, userID); err != nil {
		return nil, err
	}

	opts := options.FindOneAndUpdate().
		SetUpsert(true).
		SetReturnDocument(options.After)

	now := gotime.Now()

	result := c.collection(ColMembers).FindOneAndUpdate(
		ctx,
		bson.M{
			"project_id": projectID,
			"user_id":    userID,
		},
		bson.M{
			"$setOnInsert": bson.M{
				"project_id": projectID,
				"user_id":    userID,
				"role":       role.String(),
				"invited_by": invitedBy,
				"invited_at": now,
			},
		},
		opts,
	)

	info := &database.MemberInfo{}
	if err := result.Decode(info); err != nil {
		return nil, fmt.Errorf("upsert member: %w", err)
	}

	// Revert only when the user is confirmed gone. Any other error says nothing
	// about the user, and the row may predate this call, since the upsert
	// leaves an existing membership untouched.
	if _, err := c.FindUserInfoByID(ctx, userID); err != nil {
		if !errors.Is(err, database.ErrUserNotFound) {
			return nil, err
		}

		if _, dErr := c.collection(ColMembers).DeleteOne(ctx, bson.M{
			"project_id": projectID,
			"user_id":    userID,
		}); dErr != nil {
			return nil, fmt.Errorf("revert member %s: %w", userID, dErr)
		}

		return nil, err
	}

	return info, nil
}

// ListMemberInfos returns all members of the project.
func (c *Client) ListMemberInfos(
	ctx context.Context,
	projectID types.ID,
) ([]*database.MemberInfo, error) {
	cursor, err := c.collection(ColMembers).Find(ctx, bson.M{
		"project_id": projectID,
	})
	if err != nil {
		return nil, fmt.Errorf("list project members: %w", err)
	}

	var infos []*database.MemberInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("list project members: %w", err)
	}

	return infos, nil
}

// FindMemberInfo finds a member of the project.
func (c *Client) FindMemberInfo(
	ctx context.Context,
	projectID types.ID,
	userID types.ID,
) (*database.MemberInfo, error) {
	result := c.collection(ColMembers).FindOne(ctx, bson.M{
		"project_id": projectID,
		"user_id":    userID,
	})

	info := &database.MemberInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("find project member: %w", database.ErrMemberNotFound)
		}
		return nil, fmt.Errorf("find project member: %w", err)
	}

	return info, nil
}

// UpdateMemberRole updates the role of a project member.
func (c *Client) UpdateMemberRole(
	ctx context.Context,
	projectID types.ID,
	userID types.ID,
	role database.MemberRole,
) (*database.MemberInfo, error) {
	if err := role.Validate(); err != nil {
		return nil, err
	}

	result, err := c.collection(ColMembers).UpdateOne(ctx, bson.M{
		"project_id": projectID,
		"user_id":    userID,
	}, bson.M{
		"$set": bson.M{"role": role.String()},
	})
	if err != nil {
		return nil, fmt.Errorf("update project member role: %w", err)
	}
	if result.MatchedCount == 0 {
		return nil, fmt.Errorf("update project member role: %w", database.ErrMemberNotFound)
	}

	return c.FindMemberInfo(ctx, projectID, userID)
}

// DeleteMemberInfo deletes a member from the project.
func (c *Client) DeleteMemberInfo(
	ctx context.Context,
	projectID types.ID,
	userID types.ID,
) error {
	result, err := c.collection(ColMembers).DeleteOne(ctx, bson.M{
		"project_id": projectID,
		"user_id":    userID,
	})
	if err != nil {
		return fmt.Errorf("delete project member: %w", err)
	}
	if result.DeletedCount == 0 {
		return fmt.Errorf("delete project member: %w", database.ErrMemberNotFound)
	}

	return nil
}

// DeleteMemberInfosByUser deletes every membership of the given user. It
// succeeds when the user has none, because its caller deletes an account
// whether or not it joined a project.
func (c *Client) DeleteMemberInfosByUser(
	ctx context.Context,
	userID types.ID,
) error {
	if _, err := c.collection(ColMembers).DeleteMany(ctx, bson.M{
		"user_id": userID,
	}); err != nil {
		return fmt.Errorf("delete memberships of %s: %w", userID, err)
	}

	return nil
}

// ListProjectInfosByMember returns all projects that the user is a member of.
func (c *Client) ListProjectInfosByMember(
	ctx context.Context,
	userID types.ID,
) ([]*database.ProjectInfo, error) {
	// Find all project memberships for the user
	cursor, err := c.collection(ColMembers).Find(ctx, bson.M{
		"user_id": userID,
	})
	if err != nil {
		return nil, fmt.Errorf("list projects by member: %w", err)
	}

	var memberInfos []*database.MemberInfo
	if err := cursor.All(ctx, &memberInfos); err != nil {
		return nil, fmt.Errorf("list projects by member: %w", err)
	}

	// Extract project IDs
	projectIDs := make([]types.ID, 0, len(memberInfos))
	for _, memberInfo := range memberInfos {
		projectIDs = append(projectIDs, memberInfo.ProjectID)
	}

	if len(projectIDs) == 0 {
		return []*database.ProjectInfo{}, nil
	}

	// Find all projects
	projectCursor, err := c.collection(ColProjects).Find(ctx, bson.M{
		"_id": bson.M{"$in": projectIDs},
	})
	if err != nil {
		return nil, fmt.Errorf("find projects: %w", err)
	}

	var infos []*database.ProjectInfo
	if err := projectCursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("find projects: %w", err)
	}

	return infos, nil
}

// ActivateClient activates the client of the given key.
func (c *Client) ActivateClient(
	ctx context.Context,
	projectID types.ID,
	key string,
	metadata map[string]string,
) (*database.ClientInfo, error) {
	now := gotime.Now()

	info := &database.ClientInfo{
		ID:            types.NewID(),
		StableActorID: types.DeriveActorID(projectID, key),
		ProjectID:     projectID,
		Key:           key,
		Status:        database.ClientActivated,
		Documents:     make(database.ClientDocInfoMap),
		Metadata:      metadata,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	if _, err := c.collection(ColClients).InsertOne(ctx, info); err != nil {
		return nil, fmt.Errorf("insert client: %w", err)
	}

	refKey := types.ClientRefKey{ProjectID: projectID, ClientID: info.ID}
	c.clientCache.Add(refKey, info.DeepCopy())

	return info, nil
}

// TryAttaching updates the status of the document to Attaching to prevent
// deactivating the client while the document is being attached.
func (c *Client) TryAttaching(
	ctx context.Context,
	refKey types.ClientRefKey,
	docID types.ID,
) (*database.ClientInfo, error) {
	unlock := c.lockClientCache(refKey)
	defer unlock()

	// client must be activated and document must not be attached
	result := c.collection(ColClients).FindOneAndUpdate(
		ctx,
		bson.M{
			"project_id":                       refKey.ProjectID,
			"_id":                              refKey.ClientID,
			"status":                           database.ClientActivated,
			clientDocInfoKey(docID, StatusKey): bson.M{"$ne": database.DocumentAttached},
		},
		// NOTE(hackerwins): Reset server_seq/client_seq to 0 on the attaching
		// transition. AttachDocument owns the seeded checkpoint: a Case B resume
		// overwrites this entry from the client-presented checkpoint, and a fresh
		// attach seeds 0/0, so zeroing here matches AttachDocument's fresh
		// baseline. $set (not $setOnInsert) so an existing non-zero-seq entry is
		// also zeroed, keeping this in step with the memory backend. See
		// docs/design/offline-resumable-attach.md.
		bson.M{
			"$set": bson.M{
				clientDocInfoKey(docID, StatusKey):    database.DocumentAttaching,
				clientDocInfoKey(docID, "server_seq"): int64(0),
				clientDocInfoKey(docID, "client_seq"): uint32(0),
				"updated_at":                          gotime.Now(),
			},
			"$addToSet": bson.M{
				"attaching_docs": docID,
			},
		},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	)

	info := &database.ClientInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			missErr := c.tryAttachingMissError(ctx, refKey, docID)
			return nil, fmt.Errorf("try attaching %s to %s: %w", docID, refKey.ClientID, missErr)
		}

		return nil, fmt.Errorf("try attaching %s to %s : %w", docID, refKey.ClientID, err)
	}

	c.clientCache.Add(refKey, info.DeepCopy())

	return info, nil
}

// tryAttachingMissError tells why TryAttaching matched no client: the
// document is already attached to an activated client, or the client is
// missing or deactivated. It runs only after a miss, so the success path
// keeps its single round trip. The read is not atomic with the update, so a
// concurrent change can make it name the wrong reason; only the error differs.
func (c *Client) tryAttachingMissError(
	ctx context.Context,
	refKey types.ClientRefKey,
	docID types.ID,
) error {
	err := c.collection(ColClients).FindOne(ctx, bson.M{
		"project_id":                       refKey.ProjectID,
		"_id":                              refKey.ClientID,
		"status":                           database.ClientActivated,
		clientDocInfoKey(docID, StatusKey): database.DocumentAttached,
	}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if err == nil {
		return database.ErrDocumentAlreadyAttached
	}
	if err != mongo.ErrNoDocuments {
		return fmt.Errorf("find attached document: %w", err)
	}

	return database.ErrClientNotFound
}

// DeactivateClient deactivates the client of the given refKey.
func (c *Client) DeactivateClient(
	ctx context.Context,
	refKey types.ClientRefKey,
) (*database.ClientInfo, error) {
	now := gotime.Now()

	unlock := c.lockClientCache(refKey)
	defer unlock()

	result := c.collection(ColClients).FindOneAndUpdate(
		ctx,
		bson.M{
			"project_id": refKey.ProjectID,
			"_id":        refKey.ClientID,
			"status":     database.ClientActivated,
			// Ensure that no documents are currently attaching or attached
			"$expr": bson.M{"$not": bson.M{"$anyElementTrue": bson.M{"$map": bson.M{
				"input": bson.M{"$ifNull": bson.A{bson.M{"$objectToArray": "$documents"}, bson.A{}}},
				"as":    "doc",
				"in": bson.M{"$in": bson.A{
					"$$doc.v.status", bson.A{database.DocumentAttaching, database.DocumentAttached}},
				},
			}}}},
		},
		bson.M{
			"$set": bson.M{
				"status":     database.ClientDeactivated,
				"updated_at": now,
			},
		},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	)

	info := &database.ClientInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("deactivate client of %s: %w", refKey.ClientID, database.ErrClientNotFound)
		}
		return nil, fmt.Errorf("deactivate client of %s: %w", refKey.ClientID, err)
	}

	c.clientCache.Add(refKey, info.DeepCopy())

	return info, nil
}

// lockClientCache locks the given client's entry of clientLocks and returns
// its unlock function.
func (c *Client) lockClientCache(refKey types.ClientRefKey) func() {
	name := refKey.ClientID.String()
	c.clientLocks.Lock(name)
	return func() {
		// Unlock fails only for a name that is not locked, which cannot
		// happen here: this function locked it.
		_ = c.clientLocks.Unlock(name)
	}
}

// FindClientInfoByRefKey finds the client of the given refKey.
func (c *Client) FindClientInfoByRefKey(
	ctx context.Context,
	refKey types.ClientRefKey,
	skipCache ...bool,
) (*database.ClientInfo, error) {
	skip := len(skipCache) > 0 && skipCache[0]

	if !skip {
		if cached, ok := c.clientCache.Get(refKey); ok {
			return cached.DeepCopy(), nil
		}

		// A miss reads the row and fills the cache under the client's lock,
		// so the copy read here cannot overwrite one a write cached after it.
		unlock := c.lockClientCache(refKey)
		defer unlock()
		if cached, ok := c.clientCache.Get(refKey); ok {
			return cached.DeepCopy(), nil
		}
	}

	result := c.collection(ColClients).FindOne(ctx, bson.M{
		"project_id": refKey.ProjectID,
		"_id":        refKey.ClientID,
	})

	info := &database.ClientInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("find client of %s: %w", refKey, database.ErrClientNotFound)
		}

		return nil, fmt.Errorf("find client of %s: %w", refKey, err)
	}

	if !skip {
		c.clientCache.Add(refKey, info.DeepCopy())
	}

	return info, nil
}

// UpdateClientInfoAfterPushPull updates the client from the given clientInfo
// after handling PushPull.
func (c *Client) UpdateClientInfoAfterPushPull(
	ctx context.Context,
	info *database.ClientInfo,
	docInfo *database.DocInfo,
) error {
	clientKey := types.ClientRefKey{ProjectID: info.ProjectID, ClientID: info.ID}
	clientDocInfo, ok := info.Documents[docInfo.ID]
	if !ok {
		return fmt.Errorf(
			"update client of %s after PP %s: %w",
			info.ID, docInfo.ID, database.ErrDocumentNeverAttached,
		)
	}

	unlock := c.lockClientCache(clientKey)
	defer unlock()

	if existing, ok := c.clientCache.Get(clientKey); ok {
		if existingDocInfo, ok := existing.Documents[docInfo.ID]; ok {
			if existingDocInfo.ServerSeq >= clientDocInfo.ServerSeq &&
				existingDocInfo.ClientSeq >= clientDocInfo.ClientSeq &&
				existingDocInfo.Status == clientDocInfo.Status &&
				existingDocInfo.Epoch == clientDocInfo.Epoch {
				return nil
			}
		}
	}

	c.clientCache.Remove(clientKey)

	attached, err := info.IsAttached(docInfo.ID)
	if err != nil {
		return err
	}

	// NOTE(hackerwins): Clear presence changes of the given client on the
	// document if the client is no longer attached to the document.
	//
	// Only the per-session ID is pruned, never the StableActorID: that actor is
	// derived from (project, client key) and shared by every session of one key
	// (docs/design/offline-resumable-attach.md), so pruning it would drop the
	// cached presence changes of a sibling session that is still attached, and
	// a range the store already counts as fetched is never refetched. Pruning
	// is an optimization, not the fix for a departed client's presence: the
	// Clear change the server writes on detach is kept here and replays to the
	// same cleared state either way.
	docKey := types.DocRefKey{ProjectID: info.ProjectID, DocID: docInfo.ID}
	if prStore, ok := c.presenceCache.Get(docKey); ok && !attached {
		prStore.RemoveChangesByActor(info.ID)
	}

	var updater bson.M
	if attached {
		updater = bson.M{
			"$max": bson.M{
				clientDocInfoKey(docInfo.ID, "server_seq"): clientDocInfo.ServerSeq,
				clientDocInfoKey(docInfo.ID, "client_seq"): clientDocInfo.ClientSeq,
			},
			"$set": bson.M{
				clientDocInfoKey(docInfo.ID, StatusKey): clientDocInfo.Status,
				clientDocInfoKey(docInfo.ID, "epoch"):   clientDocInfo.Epoch,
				"updated_at":                            info.UpdatedAt,
			},
			"$addToSet": bson.M{
				"attached_docs": docInfo.ID,
			},
			"$pull": bson.M{
				"attaching_docs": docInfo.ID,
			},
		}
	} else {
		updater = bson.M{
			"$set": bson.M{
				clientDocInfoKey(docInfo.ID, "server_seq"): 0,
				clientDocInfoKey(docInfo.ID, "client_seq"): 0,
				clientDocInfoKey(docInfo.ID, StatusKey):    clientDocInfo.Status,
				"updated_at":                               info.UpdatedAt,
			},
			"$pull": bson.M{
				"attached_docs":  docInfo.ID,
				"attaching_docs": docInfo.ID,
			},
		}
	}

	result := c.collection(ColClients).FindOneAndUpdate(ctx, bson.M{
		"project_id": info.ProjectID,
		"_id":        info.ID,
	}, updater, options.FindOneAndUpdate().SetReturnDocument(options.After))

	updated := &database.ClientInfo{}
	if err := result.Decode(updated); err != nil {
		if err == mongo.ErrNoDocuments {
			return fmt.Errorf("decode client of %s after PP %s: %w", info.ID, docInfo.ID, database.ErrClientNotFound)
		}

		return fmt.Errorf("decode client info %s after PP %s: %w", info.ID, docInfo.ID, err)
	}

	c.clientCache.Add(clientKey, updated.DeepCopy())

	return nil
}

// FindAttachedClientInfosByRefKey returns the attached client infos of the given document.
func (c *Client) FindAttachedClientInfosByRefKey(
	ctx context.Context,
	docRefKey types.DocRefKey,
) ([]*database.ClientInfo, error) {
	filter := bson.M{
		"project_id":    docRefKey.ProjectID,
		"status":        database.ClientActivated,
		"attached_docs": docRefKey.DocID,
	}

	cursor, err := c.collection(ColClients).Find(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("find attached clients of %s: %w", docRefKey, err)
	}

	// NOTE: The rows read here do not fill clientCache. The query runs outside
	// the clients' cache locks, so a row read here may already be older than
	// one a concurrent write cached. It used to be the only thing refreshing
	// another node's attach on this one; that job now belongs to the
	// invalidation the attach broadcasts (see yorkieServer.AttachDocument),
	// which drops the stale entry instead of overwriting it with a row of
	// unknown age.
	var infos []*database.ClientInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("find attached clients of %s: %w", docRefKey, err)
	}

	return infos, nil
}

// FindActiveClients finds active clients for deactivation checking.
func (c *Client) FindActiveClients(
	ctx context.Context,
	candidatesLimit int,
	lastClientID types.ID,
) ([]*database.ClientInfo, types.ID, error) {
	cursor, err := c.collection(ColClients).Find(ctx, bson.M{
		"_id":    bson.M{"$gt": lastClientID},
		"status": database.ClientActivated,
	}, options.Find().
		SetSort(bson.M{"_id": 1}).
		SetLimit(int64(candidatesLimit)).
		SetBatchSize(int32(candidatesLimit)))
	if err != nil {
		return nil, database.ZeroID, fmt.Errorf("find active clients: %w", err)
	}

	var infos []*database.ClientInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, database.ZeroID, fmt.Errorf("fetch active clients: %w", err)
	}

	var lastID = database.ZeroID
	if len(infos) > 0 {
		lastID = infos[len(infos)-1].ID
	}

	return infos, lastID, nil
}

// FindCompactionCandidates finds documents that need compaction.
func (c *Client) FindCompactionCandidates(
	ctx context.Context,
	candidatesLimit int,
	compactionMinChanges int,
	lastServerSeq int64,
	lastDocID types.ID,
) ([]*database.DocInfo, int64, types.ID, error) {
	// Use (server_seq, _id) for cursor-based pagination to leverage the compound index.
	// Query: (server_seq > lastServerSeq) OR (server_seq = lastServerSeq AND _id > lastDocID)
	filter := bson.M{
		"server_seq": bson.M{"$gte": compactionMinChanges},
		"$or": []bson.M{
			{"server_seq": bson.M{"$gt": lastServerSeq}},
			{
				"server_seq": lastServerSeq,
				"_id":        bson.M{"$gt": lastDocID},
			},
		},
	}

	cursor, err := c.collection(ColDocuments).Find(ctx, filter,
		options.Find().
			SetSort(bson.D{{Key: "server_seq", Value: 1}, {Key: "_id", Value: 1}}).
			SetLimit(int64(candidatesLimit)))
	if err != nil {
		return nil, 0, database.ZeroID, fmt.Errorf("find compaction candidates direct: %w", err)
	}

	var infos []*database.DocInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, 0, database.ZeroID, fmt.Errorf("fetch compaction candidates direct: %w", err)
	}

	var resultLastServerSeq int64 = 0
	var resultLastID = database.ZeroID
	if len(infos) > 0 {
		last := infos[len(infos)-1]
		resultLastServerSeq = last.ServerSeq
		resultLastID = last.ID
	}

	return infos, resultLastServerSeq, resultLastID, nil
}

// FindAttachedClientCountsByDocIDs returns the number of attached clients of the given documents as a map.
func (c *Client) FindAttachedClientCountsByDocIDs(
	ctx context.Context,
	projectID types.ID,
	docIDs []types.ID,
) (map[types.ID]int, error) {
	if len(docIDs) == 0 {
		return map[types.ID]int{}, nil
	}
	cursor, err := c.collection(ColClients).Aggregate(ctx, mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{
			"project_id": projectID,
			"status":     database.ClientActivated,
			"attached_docs": bson.M{
				"$in": docIDs,
			},
		}}},
		bson.D{{Key: "$unwind", Value: "$attached_docs"}},
		bson.D{{Key: "$match", Value: bson.M{"attached_docs": bson.M{"$in": docIDs}}}},
		bson.D{{Key: "$group", Value: bson.M{
			"_id":   "$attached_docs",
			"count": bson.M{"$sum": 1},
		}}},
	})
	if err != nil {
		return nil, fmt.Errorf("find attached client counts of %s: %w", docIDs, err)
	}

	defer func() {
		_ = cursor.Close(ctx)
	}()

	var attachedClientMap = make(map[types.ID]int)
	for _, docID := range docIDs {
		attachedClientMap[docID] = 0
	}

	for cursor.Next(ctx) {
		var attachedInfo struct {
			ID    types.ID `bson:"_id"`
			Count int      `bson:"count"`
		}
		if err := cursor.Decode(&attachedInfo); err != nil {
			return nil, fmt.Errorf("find attached client counts of %s: %w", docIDs, err)
		}
		attachedClientMap[attachedInfo.ID] = attachedInfo.Count
	}

	return attachedClientMap, nil
}

// FindOrCreateDocInfo finds the document or creates it if it does not exist.
// The disablePresence flag is fixated via $setOnInsert at first attach and
// observed by later callers — the persisted value wins regardless of what
// they pass.
func (c *Client) FindOrCreateDocInfo(
	ctx context.Context,
	clientRefKey types.ClientRefKey,
	docKey key.Key,
	disablePresence bool,
) (*database.DocInfo, error) {
	filter := bson.M{
		"project_id": clientRefKey.ProjectID,
		"key":        docKey,
		"removed_at": bson.M{
			"$exists": false,
		},
	}

	now := gotime.Now()
	result := c.collection(ColDocuments).FindOneAndUpdate(
		ctx,
		filter,
		bson.M{
			"$set": bson.M{
				"accessed_at": now,
			},
			"$setOnInsert": bson.M{
				"owner":            clientRefKey.ClientID,
				"server_seq":       0,
				"created_at":       now,
				"updated_at":       now,
				"disable_presence": disablePresence,
			},
		},
		options.FindOneAndUpdate().
			SetUpsert(true).
			SetReturnDocument(options.After),
	)

	if result.Err() != nil && mongo.IsDuplicateKeyError(result.Err()) {
		// NOTE(hackerwins): If duplicate key error occurred, retry with a
		// simple find operation since another concurrent request successfully
		// created the document.
		result = c.collection(ColDocuments).FindOne(ctx, filter)
	}

	info := &database.DocInfo{}
	if err := result.Decode(info); err != nil {
		return nil, fmt.Errorf("find or create document of %s: %w", docKey, err)
	}

	return info, nil
}

// FindDocInfoByKey finds the document of the given key.
func (c *Client) FindDocInfoByKey(
	ctx context.Context,
	projectID types.ID,
	docKey key.Key,
) (*database.DocInfo, error) {
	result := c.collection(ColDocuments).FindOne(ctx, bson.M{
		"project_id": projectID,
		"key":        docKey,
		"removed_at": bson.M{
			"$exists": false,
		},
	})
	if result.Err() == mongo.ErrNoDocuments {
		return nil, fmt.Errorf("%s %s: %w", projectID, docKey, database.ErrDocumentNotFound)
	}
	if result.Err() != nil {
		return nil, fmt.Errorf("find document of %s: %w", docKey, result.Err())
	}

	info := &database.DocInfo{}
	if err := result.Decode(info); err != nil {
		return nil, fmt.Errorf("find document of %s: %w", docKey, err)
	}

	return info, nil
}

// FindDocInfosByKeys finds the documents of the given keys.
func (c *Client) FindDocInfosByKeys(
	ctx context.Context,
	projectID types.ID,
	docKeys []key.Key,
) ([]*database.DocInfo, error) {
	if len(docKeys) == 0 {
		return nil, nil
	}
	filter := bson.M{
		"project_id": projectID,
		"key": bson.M{
			"$in": docKeys,
		},
		"removed_at": bson.M{
			"$exists": false,
		},
	}

	cursor, err := c.collection(ColDocuments).Find(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("find documents of %v: %w", docKeys, err)
	}

	var infos []*database.DocInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("find documents of %v: %w", docKeys, err)
	}

	return infos, nil
}

// FindDocInfosByIDs finds the documents of the given ids.
func (c *Client) FindDocInfosByIDs(
	ctx context.Context,
	projectID types.ID,
	docIDs []types.ID,
) ([]*database.DocInfo, error) {
	if len(docIDs) == 0 {
		return nil, nil
	}

	cursor, err := c.collection(ColDocuments).Find(ctx, bson.M{
		"project_id": projectID,
		"_id":        bson.M{"$in": docIDs},
	})
	if err != nil {
		return nil, fmt.Errorf("find documents of %v: %w", docIDs, err)
	}

	var infos []*database.DocInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("find documents of %v: %w", docIDs, err)
	}

	return infos, nil
}

// lockDocCache locks the given document's entry of docLocks and returns its
// unlock function.
func (c *Client) lockDocCache(refKey types.DocRefKey) func() {
	name := refKey.CacheKey()
	c.docLocks.Lock(name)
	return func() {
		// Unlock fails only for a name that is not locked, which cannot
		// happen here: this function locked it.
		_ = c.docLocks.Unlock(name)
	}
}

// FindDocInfoByRefKey finds a docInfo of the given refKey.
func (c *Client) FindDocInfoByRefKey(
	ctx context.Context,
	refKey types.DocRefKey,
) (*database.DocInfo, error) {
	if info, ok := c.docCache.Get(refKey); ok {
		return info.DeepCopy(), nil
	}

	// A miss reads the row and fills the cache under the document's lock, so
	// the copy read here cannot land after a purge dropped the entry.
	unlock := c.lockDocCache(refKey)
	defer unlock()
	if info, ok := c.docCache.Get(refKey); ok {
		return info.DeepCopy(), nil
	}

	result := c.collection(ColDocuments).FindOne(ctx, bson.M{
		"project_id": refKey.ProjectID,
		"_id":        refKey.DocID,
	})

	info := &database.DocInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("%s: %w", refKey, database.ErrDocumentNotFound)
		}

		return nil, fmt.Errorf("find document of %s: %w", refKey, err)
	}

	if c.afterDocRead != nil {
		c.afterDocRead(refKey)
	}
	c.docCache.Add(refKey, info.DeepCopy())

	return info, nil
}

// UpdateDocInfoStatusToRemoved updates the document status to removed.
func (c *Client) UpdateDocInfoStatusToRemoved(
	ctx context.Context,
	refKey types.DocRefKey,
) error {
	result := c.collection(ColDocuments).FindOneAndUpdate(ctx, bson.M{
		"project_id": refKey.ProjectID,
		"_id":        refKey.DocID,
	}, bson.M{
		"$set": bson.M{
			"removed_at": gotime.Now(),
		},
	}, options.FindOneAndUpdate().SetReturnDocument(options.After))

	// The cached copy predates removed_at, so it has to go, and the purge
	// path depends on that: it reads the row through FindDocInfoByRefKey and
	// refuses to purge a document whose copy is not marked removed.
	//
	// The drop runs after the update and under the document's cache lock,
	// the same rule PurgeDocument follows. A read holds that lock across its
	// FindOne and the Add that follows, so a read that fetched the row before
	// the update has filled the cache by the time this Remove gets the lock,
	// and the Remove drops that copy; a read that gets the lock after the
	// Remove fetches the removed row. Dropping first and without the lock let
	// a read Add the not-removed copy right after the Remove, and since
	// docCache has no TTL, it stayed for good.
	//
	// The drop also runs when the update failed: an error does not prove the
	// update did not land, and an extra miss only costs a read.
	unlock := c.lockDocCache(refKey)
	c.docCache.Remove(refKey)
	unlock()

	if result.Err() == mongo.ErrNoDocuments {
		return fmt.Errorf("update %s to removed: %w", refKey, database.ErrDocumentNotFound)
	}
	if result.Err() != nil {
		return fmt.Errorf("update %s to removed: %w", refKey, result.Err())
	}

	return nil
}

// UpdateDocInfoSchema updates the document schema.
func (c *Client) UpdateDocInfoSchema(
	ctx context.Context,
	refKey types.DocRefKey,
	schemaKey string,
) error {
	result := c.collection(ColDocuments).FindOneAndUpdate(ctx, bson.M{
		"project_id": refKey.ProjectID,
		"_id":        refKey.DocID,
	}, bson.M{
		"$set": bson.M{
			"schema": schemaKey,
		},
	}, options.FindOneAndUpdate().SetReturnDocument(options.After))

	if result.Err() == mongo.ErrNoDocuments {
		return fmt.Errorf("update schema %s of %s: %w", schemaKey, refKey, database.ErrDocumentNotFound)
	}
	if result.Err() != nil {
		return fmt.Errorf("update schema %s of %s: %w", schemaKey, refKey, result.Err())
	}

	return nil
}

// GetProjectStatsCounts returns the cached project counts via a projection-only
// FindOne. ProjectCache is intentionally bypassed to avoid compounding staleness.
func (c *Client) GetProjectStatsCounts(
	ctx context.Context,
	projectID types.ID,
) (*database.ProjectStatsCounts, error) {
	var doc struct {
		StatsClientsCount   int64       `bson:"stats_clients_count"`
		StatsDocumentsCount int64       `bson:"stats_documents_count"`
		StatsUpdatedAt      gotime.Time `bson:"stats_updated_at"`
	}
	err := c.collection(ColProjects).FindOne(
		ctx,
		bson.M{"_id": projectID},
		options.FindOne().SetProjection(bson.M{
			"stats_clients_count":   1,
			"stats_documents_count": 1,
			"stats_updated_at":      1,
		}),
	).Decode(&doc)
	if err == mongo.ErrNoDocuments {
		return &database.ProjectStatsCounts{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get project stats counts %s: %w", projectID, err)
	}
	return &database.ProjectStatsCounts{
		ClientsCount:   doc.StatsClientsCount,
		DocumentsCount: doc.StatsDocumentsCount,
		UpdatedAt:      doc.StatsUpdatedAt,
	}, nil
}

// UpdateProjectStats writes the cached stats fields on the project document.
func (c *Client) UpdateProjectStats(
	ctx context.Context,
	projectID types.ID,
	clientsCount int64,
	documentsCount int64,
	updatedAt gotime.Time,
) error {
	res, err := c.collection(ColProjects).UpdateOne(
		ctx,
		bson.M{"_id": projectID},
		bson.M{"$set": bson.M{
			"stats_clients_count":   clientsCount,
			"stats_documents_count": documentsCount,
			"stats_updated_at":      updatedAt,
		}},
	)
	if err != nil {
		return fmt.Errorf("update project stats %s: %w", projectID, err)
	}
	if res.MatchedCount == 0 {
		return database.ErrProjectNotFound
	}
	return nil
}

// CountActivatedClients counts clients with status = activated for the given
// project. Uses secondary read preference to keep load off the primary.
func (c *Client) CountActivatedClients(
	ctx context.Context,
	projectID types.ID,
) (int64, error) {
	count, err := c.collection(
		ColClients,
		options.Collection().SetReadPreference(readpref.SecondaryPreferred()),
	).CountDocuments(
		ctx,
		bson.M{
			"project_id": projectID,
			StatusKey:    database.ClientActivated,
		},
	)
	if err != nil {
		return 0, fmt.Errorf("count activated clients of %s: %w", projectID, err)
	}
	return count, nil
}

// CountAliveDocuments counts non-removed documents for the given project.
// Uses secondary read preference to keep load off the primary.
func (c *Client) CountAliveDocuments(
	ctx context.Context,
	projectID types.ID,
) (int64, error) {
	count, err := c.collection(
		ColDocuments,
		options.Collection().SetReadPreference(readpref.SecondaryPreferred()),
	).CountDocuments(
		ctx,
		bson.M{
			"project_id": projectID,
			"removed_at": bson.M{"$exists": false},
		},
	)
	if err != nil {
		return 0, fmt.Errorf("count alive documents of %s: %w", projectID, err)
	}
	return count, nil
}

// FindProjectInfosForRefresh returns up to `limit` project infos ordered by
// `_id` ascending. On the first cycle (lastID == ZeroID) the boundary is
// inclusive so the auto-created `default` project (whose `_id` equals ZeroID)
// is not skipped forever; on subsequent cycles `_id > lastID` is used to avoid
// re-processing the previous cursor position. Returns (nil, ZeroID, nil) when
// iteration is exhausted.
func (c *Client) FindProjectInfosForRefresh(
	ctx context.Context,
	limit int,
	lastID types.ID,
) ([]*database.ProjectInfo, types.ID, error) {
	filter := bson.M{}
	if lastID != database.ZeroID {
		filter["_id"] = bson.M{"$gt": lastID}
	}
	cursor, err := c.collection(ColProjects).Find(
		ctx,
		filter,
		options.Find().
			SetSort(bson.M{"_id": 1}).
			SetLimit(int64(limit)).
			SetBatchSize(int32(limit)),
	)
	if err != nil {
		return nil, database.ZeroID, fmt.Errorf("find projects for refresh: %w", err)
	}

	var infos []*database.ProjectInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, database.ZeroID, fmt.Errorf("decode projects for refresh: %w", err)
	}

	tail := database.ZeroID
	if len(infos) > 0 {
		tail = infos[len(infos)-1].ID
	}
	return infos, tail, nil
}

// CreateChangeInfos stores the given changes and doc info. The docInfo it
// starts from comes from the document cache and can be behind the stored one,
// as another node may have stored changes since; see insertChangeInfos for how
// such a write is refused without touching what the other node stored.
func (c *Client) CreateChangeInfos(
	ctx context.Context,
	refKey types.DocRefKey,
	checkpoint change.Checkpoint,
	changes []*database.ChangeInfo,
	isRemoved bool,
) (*database.DocInfo, change.Checkpoint, error) {
	// 01. Fetch the document info.
	docInfo, err := c.FindDocInfoByRefKey(ctx, refKey)
	if err != nil {
		return nil, change.InitialCheckpoint, err
	}
	if len(changes) == 0 && !isRemoved {
		return docInfo, checkpoint, nil
	}

	initialServerSeq := docInfo.ServerSeq
	now := gotime.Now()

	// 02. Separate presence-only changes and operation changes.
	hasOperations := false
	var prChanges []*database.ChangeInfo
	var opChanges []*database.ChangeInfo
	for _, cn := range changes {
		serverSeq := docInfo.IncreaseServerSeq()
		checkpoint = checkpoint.NextServerSeq(serverSeq)
		cn.ServerSeq = serverSeq
		checkpoint = checkpoint.SyncClientSeq(cn.ClientSeq)

		if cn.PresenceOnly() {
			prChanges = append(prChanges, cn)
			continue
		}

		if cn.HasOperations() {
			opChanges = append(opChanges, cn)
			hasOperations = true
		}
	}

	// 03. Store operation changes. They are inserted, never upserted: a seq
	// the docInfo above believes is free may already hold a change another
	// node stored, when that docInfo is behind the stored document. The
	// unique index on server_seq refuses such an insert where an upsert would
	// replace the stored change.
	if len(opChanges) > 0 {
		if landed, err := c.insertChangeInfos(ctx, refKey, docInfo, initialServerSeq, opChanges); err != nil {
			// A reclaim may have moved the write fence of the stored row.
			c.docCache.Remove(refKey)
			if errors.Is(err, database.ErrConflictOnUpdate) {
				c.warnRefusedBelowHead(ctx, refKey, landed)
			}
			return nil, change.InitialCheckpoint, fmt.Errorf("create changes of %s: %w", refKey, err)
		}
		if c.afterChangesInserted != nil {
			c.afterChangesInserted(refKey)
		}
	}

	// 04. Clear changes other writes left at the seqs this call takes without
	// inserting a change there: a presence-only change, or one with neither
	// operations nor presence. The unique index cannot catch those, and the
	// update below would commit such a leftover as part of the history. Only
	// calls with such a seq pay for the check, a range read on the index.
	if len(opChanges) < len(changes) {
		if _, err := c.reclaimChangeInfos(
			ctx, refKey, docInfo, initialServerSeq, docInfo.ServerSeq, opChanges,
		); err != nil {
			c.docCache.Remove(refKey)
			c.refuseChangeInfos(ctx, refKey, opChanges)
			return nil, change.InitialCheckpoint, fmt.Errorf("create changes of %s: %w", refKey, err)
		}
	}

	// 05. Update the document info with the given changes. Moving server_seq
	// past the inserted changes is what makes them visible to readers, which
	// never read past it. The write fence must also be the one read before
	// the insert: a reclaim that ran since may have deleted the changes.
	updateFields := bson.M{
		"server_seq": docInfo.ServerSeq,
	}

	if hasOperations {
		updateFields["updated_at"] = now
	}

	if isRemoved {
		updateFields["removed_at"] = now
	}

	res, err := c.collection(ColDocuments).UpdateOne(ctx, bson.M{
		"project_id":  refKey.ProjectID,
		"_id":         refKey.DocID,
		"server_seq":  initialServerSeq,
		"write_fence": writeFenceFilter(docInfo.WriteFence),
	}, bson.M{
		"$set": updateFields,
	})
	if err != nil {
		// The update may have applied despite the error, which would make the
		// inserted changes part of the history, so they stay.
		c.docCache.Remove(refKey)
		return nil, change.InitialCheckpoint, fmt.Errorf("create changes of %s: %w", refKey, err)
	}
	if res.MatchedCount == 0 {
		// The stored document moved past the docInfo. The changes inserted
		// above sit at seqs another write took, either beyond its server_seq
		// or at a presence-only seq that has no change of its own.
		c.docCache.Remove(refKey)
		c.refuseChangeInfos(ctx, refKey, opChanges)
		return nil, change.InitialCheckpoint, fmt.Errorf("create changes of %s: %w", refKey, database.ErrConflictOnUpdate)
	}

	// 06. Cache the changes, now that they are part of the history.
	if len(prChanges) > 0 {
		var prStore *ChangeStore
		if cached, ok := c.presenceCache.Get(refKey); ok {
			prStore = cached
		} else {
			prStore = NewChangeStore()
			c.presenceCache.Add(refKey, prStore)
		}
		prStore.ReplaceOrInsert(prChanges)
	}

	var opStore *ChangeStore
	if cached, ok := c.changeCache.Get(refKey); ok {
		opStore = cached
	} else {
		opStore = NewChangeStore()
		c.changeCache.Add(refKey, opStore)
	}
	opStore.ReplaceOrInsert(opChanges)
	opStore.ExpandRange(ChangeRange{From: initialServerSeq + 1, To: docInfo.ServerSeq})

	if isRemoved {
		docInfo.RemovedAt = now
	}

	c.docCache.Add(refKey, docInfo)

	return docInfo, checkpoint, nil
}

// insertChangeInfos inserts the given changes, which take the seqs right after
// headSeq. It returns ErrConflictOnUpdate, with none of the changes left
// stored, when a seq is taken: by a change another write stored, when the
// stored document is past headSeq, or by a change of a write still on its way.
//
// A seq past the stored server_seq can also hold a change that a write
// inserted and never committed, as it failed in a way that left the change
// behind. Such a change would refuse every insert at its seq for good, so it
// is reclaimed behind the write fence (reclaimChangeInfos), which docInfo
// then carries, and the insert retried once.
//
// On a refusal it also returns the seqs at which one of its inserts did get
// in before it was discarded.
func (c *Client) insertChangeInfos(
	ctx context.Context,
	refKey types.DocRefKey,
	docInfo *database.DocInfo,
	headSeq int64,
	changes []*database.ChangeInfo,
) ([]int64, error) {
	var landed []int64
	for attempt := 0; ; attempt++ {
		models := make([]mongo.WriteModel, 0, len(changes))
		for _, cn := range changes {
			// The ID is set here so that the changes can be deleted again by
			// it, without touching a change of another write at the same seq.
			cn.ID = types.ID(bson.NewObjectID().Hex())
			models = append(models, mongo.NewInsertOneModel().SetDocument(bson.M{
				"_id":             cn.ID,
				"project_id":      refKey.ProjectID,
				"doc_id":          refKey.DocID,
				"server_seq":      cn.ServerSeq,
				"actor_id":        cn.ActorID,
				"client_seq":      cn.ClientSeq,
				"lamport":         cn.Lamport,
				"version_vector":  cn.VersionVector,
				"message":         cn.Message,
				"operations":      cn.Operations,
				"presence_change": cn.PresenceChange,
			}))
		}

		_, err := c.collection(ColChanges).BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
		if err == nil {
			return nil, nil
		}

		// server_seq has not moved onto the changes, so none of the ones that
		// did get in is part of the history yet.
		c.discardChangeInfos(ctx, refKey, changes)
		if !mongo.IsDuplicateKeyError(err) {
			return nil, err
		}
		landed = append(landed, landedSeqs(err, changes)...)
		if attempt > 0 {
			return landed, database.ErrConflictOnUpdate
		}

		toSeq := changes[len(changes)-1].ServerSeq
		if _, err := c.reclaimChangeInfos(ctx, refKey, docInfo, headSeq, toSeq, nil); err != nil {
			if errors.Is(err, database.ErrConflictOnUpdate) {
				return landed, err
			}
			return nil, err
		}
	}
}

// landedSeqs returns the seqs of the changes an unordered bulk insert stored
// despite the given error: every change but the ones it reports a write error
// for.
func landedSeqs(err error, changes []*database.ChangeInfo) []int64 {
	var bwe mongo.BulkWriteException
	if !errors.As(err, &bwe) {
		return nil
	}

	failed := make(map[int]bool, len(bwe.WriteErrors))
	for _, we := range bwe.WriteErrors {
		failed[we.Index] = true
	}
	var seqs []int64
	for i, cn := range changes {
		if !failed[i] {
			seqs = append(seqs, cn.ServerSeq)
		}
	}
	return seqs
}

// refuseChangeInfos discards the given changes, which insertChangeInfos stored
// in full, after the call was refused before or at its compare-and-set, and
// logs if one of them may have been readable while it was stored.
func (c *Client) refuseChangeInfos(ctx context.Context, refKey types.DocRefKey, changes []*database.ChangeInfo) {
	c.discardChangeInfos(ctx, refKey, changes)
	seqs := make([]int64, 0, len(changes))
	for _, cn := range changes {
		seqs = append(seqs, cn.ServerSeq)
	}
	c.warnRefusedBelowHead(ctx, refKey, seqs)
}

// discardChangeInfos deletes the given changes by the IDs insertChangeInfos
// gave them. It runs on a context of its own, as the failure it cleans up
// after may be the cancellation of the caller's. A delete that fails leaves
// the changes in place: past the stored server_seq, a later push reclaims
// them; at a presence-only seq at or below it, they stay and read as part of
// the history.
//
// The filter also names the actor, client seq and server seq of each change.
// A node from before insert-only writes upserts by server seq and keeps the
// _id of the row it finds, so it can rewrite this call's row with its own
// change and commit it; matching on content too spares that change, unless
// it is the very same change of the same client.
func (c *Client) discardChangeInfos(ctx context.Context, refKey types.DocRefKey, changes []*database.ChangeInfo) {
	if len(changes) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeDiscardTimeout)
	defer cancel()

	rows := make(bson.A, 0, len(changes))
	for _, cn := range changes {
		rows = append(rows, bson.M{
			"_id":        cn.ID,
			"server_seq": cn.ServerSeq,
			"actor_id":   cn.ActorID,
			"client_seq": cn.ClientSeq,
		})
	}
	if _, err := c.collection(ColChanges).DeleteMany(ctx, bson.M{
		"project_id": refKey.ProjectID,
		"doc_id":     refKey.DocID,
		"$or":        rows,
	}); err != nil {
		logging.From(ctx).Warnf("discard refused changes of %s: %v", refKey, err)
	}
}

// reclaimChangeInfos deletes the changes in (headSeq, toSeq] other than the
// given ones, which this call inserted, and reports whether it deleted any.
// Such a change belongs to a write that has not moved server_seq onto it:
// one that failed and left it behind, or one still on its way.
//
// A write still on its way would move server_seq onto its change right after
// the delete and so commit a seq with no change. Hence the order:
//
//  1. Collect the changes to delete. Each write that inserted one read the
//     write fence before its insert, so before this step.
//  2. Increment the write fence, only if server_seq is still headSeq and the
//     fence is still the one docInfo holds. Every write from step 1 now fails
//     its update of server_seq, which filters on the fence it read; a write
//     that already committed moved server_seq, and the increment matches
//     nothing, which returns ErrConflictOnUpdate.
//  3. Delete the collected changes by _id, never a change inserted after
//     step 1.
//
// Nothing here reads a clock, so a live write it fences off is refused and
// retries; it never loses a change. Two writes racing at the same head end
// with one of them committed.
func (c *Client) reclaimChangeInfos(
	ctx context.Context,
	refKey types.DocRefKey,
	docInfo *database.DocInfo,
	headSeq, toSeq int64,
	keep []*database.ChangeInfo,
) (bool, error) {
	// 01. Collect the changes other writes left in the range.
	filter := bson.M{
		"project_id": refKey.ProjectID,
		"doc_id":     refKey.DocID,
		"server_seq": bson.M{"$gt": headSeq, "$lte": toSeq},
	}
	if len(keep) > 0 {
		ids := make([]types.ID, 0, len(keep))
		for _, cn := range keep {
			ids = append(ids, cn.ID)
		}
		filter["_id"] = bson.M{"$nin": ids}
	}
	cursor, err := c.collection(ColChanges).Find(ctx, filter, options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		return false, fmt.Errorf("find leftover changes of %s: %w", refKey, err)
	}
	var leftovers []struct {
		ID types.ID `bson:"_id"`
	}
	if err := cursor.All(ctx, &leftovers); err != nil {
		return false, fmt.Errorf("find leftover changes of %s: %w", refKey, err)
	}
	if len(leftovers) == 0 {
		return false, nil
	}

	// 02. Fence off the writes that inserted them.
	res, err := c.collection(ColDocuments).UpdateOne(ctx, bson.M{
		"project_id":  refKey.ProjectID,
		"_id":         refKey.DocID,
		"server_seq":  headSeq,
		"write_fence": writeFenceFilter(docInfo.WriteFence),
	}, bson.M{
		"$inc": bson.M{"write_fence": int64(1)},
	})
	if err != nil {
		return false, fmt.Errorf("fence writes of %s: %w", refKey, err)
	}
	if res.MatchedCount == 0 {
		return false, database.ErrConflictOnUpdate
	}
	docInfo.WriteFence++

	// 03. Delete them.
	ids := make([]types.ID, 0, len(leftovers))
	for _, row := range leftovers {
		ids = append(ids, row.ID)
	}
	deleted, err := c.collection(ColChanges).DeleteMany(ctx, bson.M{
		"project_id": refKey.ProjectID,
		"doc_id":     refKey.DocID,
		"server_seq": bson.M{"$gt": headSeq},
		"_id":        bson.M{"$in": ids},
	})
	if err != nil {
		return false, fmt.Errorf("reclaim leftover changes of %s: %w", refKey, err)
	}
	logging.From(ctx).Warnf(
		"reclaimed %d leftover changes of %s past server seq %d", deleted.DeletedCount, refKey, headSeq,
	)
	if c.afterAbandonedDeleted != nil {
		c.afterAbandonedDeleted(refKey)
	}

	return true, nil
}

// writeFenceFilter matches the write fence a push read. A document written
// before the fence existed has no write_fence field, which reads as zero.
func writeFenceFilter(fence int64) any {
	if fence == 0 {
		return bson.M{"$in": bson.A{nil, int64(0)}}
	}
	return fence
}

// warnRefusedBelowHead logs a possible exposure of refused changes inserted
// at the given seqs: it reads the stored server_seq once, after their
// discard, and counts the seqs at or below it. Such a seq is one a
// presence-only change took, which has no row to refuse the insert, and a
// node that read the range while the refused change was stored serves it
// from its change cache. The head it reads may have moved only after the
// discard, so a count is possible exposure, not proof. Only a log: a reader
// cannot tell such a change from a committed one.
func (c *Client) warnRefusedBelowHead(ctx context.Context, refKey types.DocRefKey, seqs []int64) {
	if len(seqs) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeDiscardTimeout)
	defer cancel()

	var stored struct {
		ServerSeq int64 `bson:"server_seq"`
	}
	if err := c.collection(ColDocuments).FindOne(ctx, bson.M{
		"project_id": refKey.ProjectID,
		"_id":        refKey.DocID,
	}, options.FindOne().SetProjection(bson.M{"server_seq": 1})).Decode(&stored); err != nil {
		return
	}

	below := 0
	for _, seq := range seqs {
		if seq <= stored.ServerSeq {
			below++
		}
	}
	if below > 0 {
		logging.From(ctx).Warnf(
			"possible exposure: %d refused changes of %s had seqs at or below server seq %d, read after their discard",
			below, refKey, stored.ServerSeq,
		)
	}
}

func (c *Client) CompactChangeInfos(
	ctx context.Context,
	docInfo *database.DocInfo,
	lastServerSeq int64,
	changes []*change.Change,
) error {
	newServerSeq := int64(1)
	if len(changes) == 0 {
		newServerSeq = 0
	} else if len(changes) != 1 {
		return fmt.Errorf("compact document of %s: invalid change size %d", docInfo.RefKey(), len(changes))
	}

	// 1. Encode the compacted change before touching anything. Compaction
	// folds the whole document into one change record, so a large document
	// can produce a record MongoDB refuses to store, and that has to be found
	// while the document is still intact.
	var compacted bson.Raw
	if len(changes) == 1 {
		cn := changes[0]
		encodedOperations, err := database.EncodeOperations(cn.Operations())
		if err != nil {
			return err
		}

		// No _id: the record replaces the one at newServerSeq in place, which
		// keeps that record's _id, or is upserted with a fresh one.
		compacted, err = c.marshal(bson.D{
			{Key: "project_id", Value: docInfo.ProjectID},
			{Key: "doc_id", Value: docInfo.ID},
			{Key: "server_seq", Value: newServerSeq},
			{Key: "client_seq", Value: cn.ClientSeq()},
			{Key: "lamport", Value: cn.ID().Lamport()},
			{Key: "actor_id", Value: types.ID(cn.ID().ActorID().String())},
			{Key: "version_vector", Value: cn.ID().VersionVector()},
			{Key: "message", Value: cn.Message()},
			{Key: "operations", Value: encodedOperations},
			{Key: "presence_change", Value: cn.PresenceChange()},
		})
		if err != nil {
			return fmt.Errorf("compact document of %s: %w", docInfo.RefKey(), err)
		}
		if size := len(compacted) + objectIDElementSize; size > maxDocumentSize {
			return fmt.Errorf(
				"compact document of %s: %d bytes: %w",
				docInfo.RefKey(), size, database.ErrChangeTooLarge,
			)
		}
	}

	// 2. Claim the document before writing to its changes. MongoDB is not
	// guaranteed to run as a replica set here, so the steps below cannot share
	// a transaction; this update is the commit point instead. It succeeds only
	// if no push has landed since lastServerSeq, and once it has, a push that
	// read the old server_seq fails its own conditional update and a client
	// on the old epoch has its changes discarded (pushPack). A refused claim
	// has touched nothing.
	refKey := docInfo.RefKey()
	c.docCache.Remove(refKey)
	res, err := c.collection(ColDocuments).UpdateOne(ctx, bson.M{
		"project_id": docInfo.ProjectID,
		"_id":        docInfo.ID,
		"server_seq": lastServerSeq,
	}, bson.M{
		"$set": bson.M{
			"server_seq":   newServerSeq,
			"compacted_at": gotime.Now(),
		},
		"$inc": bson.M{
			"epoch": int64(1),
		},
	})
	if err != nil {
		return fmt.Errorf("compact document of %s: %w", refKey, err)
	}
	if res.MatchedCount == 0 {
		return c.compactionClaimError(ctx, refKey)
	}

	// 3. Store the compacted change over the record at newServerSeq in one
	// write, so the document reads as the compacted change the moment this
	// returns rather than after a delete and an insert.
	//
	// Failing here would otherwise leave the claim standing over the
	// pre-compaction record at newServerSeq: the document would silently read
	// as its own first historical change, and with server_seq already at
	// newServerSeq no later compaction could reach it. The steps cannot share
	// a transaction, so settle the claim instead before reporting the error.
	c.changeCache.Remove(refKey)
	if compacted != nil {
		if _, err := c.collection(ColChanges).ReplaceOne(ctx, bson.M{
			"project_id": docInfo.ProjectID,
			"doc_id":     docInfo.ID,
			"server_seq": newServerSeq,
		}, compacted, options.Replace().SetUpsert(true)); err != nil {
			landed, settled := c.settleCompactionClaim(
				ctx, docInfo, lastServerSeq, newServerSeq, compacted,
				fmt.Errorf("compact document of %s: %w", refKey, err),
			)
			if !landed {
				return settled
			}

			// The compacted change is stored despite the error, so the claim
			// stands and the purge below is still due. Run it off a context
			// the failure may already have cancelled.
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), compactionUndoTimeout)
			defer cancel()
		}
	}

	// 4. Drop what the compacted change replaces: the changes past it, the
	// snapshots and the version vectors.
	if _, err := c.purgeDocumentInternals(ctx, docInfo.ProjectID, docInfo.ID, newServerSeq); err != nil {
		return err
	}

	return nil
}

// settleCompactionClaim decides what to do with the claim CompactChangeInfos
// took in step 2 once the write of the compacted change reported an error, and
// reports whether that change is in fact stored at claimedServerSeq.
//
// A MongoDB write error is not proof the write did not apply: a write-concern
// timeout, a retried command or an error surfaced after the primary accepted
// the operation all error on a write that is there. Rolling server_seq back
// over an applied compacted record would leave the whole-root change at
// claimedServerSeq with the changes it replaces still in place, so every reader
// that rebuilds the root from the change history would replay the document on
// top of itself. The ambiguity is therefore settled by reading the record back
// before anything is undone, and the claim is only rolled back when the stored
// record is demonstrably not the compacted one.
//
// When the write did land, (true, nil) is returned and the caller carries on
// with the purge the compacted change makes due. When the read itself fails
// nothing is undone — an unverified rollback is the one outcome that corrupts
// the history — and the cause is returned with the failure to verify joined to
// it, since the document is then left mid-compaction and needs an operator.
func (c *Client) settleCompactionClaim(
	ctx context.Context,
	docInfo *database.DocInfo,
	lastServerSeq, claimedServerSeq int64,
	compacted bson.Raw,
	cause error,
) (bool, error) {
	refKey := docInfo.RefKey()

	// The failed write most likely failed because its context was cancelled or
	// expired, which would make every repair below a no-op on that same
	// context. Detach from it and bound the repair on its own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), compactionUndoTimeout)
	defer cancel()

	stored, err := c.collection(ColChanges).FindOne(ctx, bson.M{
		"project_id": docInfo.ProjectID,
		"doc_id":     docInfo.ID,
		"server_seq": claimedServerSeq,
	}).Raw()
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return false, errors.Join(cause, fmt.Errorf(
			"verify compacted change of %s: %w", refKey, err,
		))
	}
	if err == nil && rawEqualIgnoringID(stored, compacted) {
		return true, nil
	}

	return false, c.undoCompactionClaim(ctx, docInfo, lastServerSeq, claimedServerSeq, cause)
}

// undoCompactionClaim restores the document row CompactChangeInfos claimed in
// step 2 after the write that follows it failed without landing, and returns
// the cause.
//
// The restore is conditional on the claim still standing untouched, so it
// cannot clobber a document something else has moved on; in that case, and if
// the restore itself fails, the cause is returned with the failure to undo
// joined to it, since the document is then left mid-compaction and needs an
// operator. The epoch is left incremented either way: clients that already saw
// it must re-attach, which is harmless, while lowering it back could hand two
// different document states the same epoch.
func (c *Client) undoCompactionClaim(
	ctx context.Context,
	docInfo *database.DocInfo,
	lastServerSeq, claimedServerSeq int64,
	cause error,
) error {
	refKey := docInfo.RefKey()
	c.docCache.Remove(refKey)

	res, err := c.collection(ColDocuments).UpdateOne(ctx, bson.M{
		"project_id": docInfo.ProjectID,
		"_id":        docInfo.ID,
		"server_seq": claimedServerSeq,
	}, bson.M{
		"$set": bson.M{
			"server_seq":   lastServerSeq,
			"compacted_at": docInfo.CompactedAt,
		},
	})
	if err != nil {
		return errors.Join(cause, fmt.Errorf("undo compaction claim of %s: %w", refKey, err))
	}
	if res.MatchedCount == 0 {
		return errors.Join(cause, fmt.Errorf(
			"undo compaction claim of %s: %w", refKey, database.ErrConflictOnUpdate,
		))
	}

	return cause
}

// rawEqualIgnoringID reports whether stored holds exactly the elements of want,
// in order, apart from the `_id` MongoDB keeps across a replace. Both sides
// come from the same marshalling of the same fields in the same order, so an
// applied replace is byte-identical and anything else — the pre-compaction
// record, a partial write — is not.
func rawEqualIgnoringID(stored, want bson.Raw) bool {
	storedElements, err := stored.Elements()
	if err != nil {
		return false
	}
	wantElements, err := want.Elements()
	if err != nil {
		return false
	}

	idx := 0
	for _, element := range storedElements {
		if element.Key() == "_id" {
			continue
		}
		if idx >= len(wantElements) {
			return false
		}

		got, expected := element.Value(), wantElements[idx].Value()
		if element.Key() != wantElements[idx].Key() ||
			got.Type != expected.Type ||
			!bytes.Equal(got.Value, expected.Value) {
			return false
		}
		idx++
	}

	return idx == len(wantElements)
}

// compactionClaimError tells a document that is gone from one that moved past
// the server seq compaction read.
func (c *Client) compactionClaimError(ctx context.Context, refKey types.DocRefKey) error {
	err := c.collection(ColDocuments).FindOne(ctx, bson.M{
		"project_id": refKey.ProjectID,
		"_id":        refKey.DocID,
	}).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return fmt.Errorf("compact document of %s: %w", refKey, database.ErrDocumentNotFound)
	}
	if err != nil {
		return fmt.Errorf("compact document of %s: %w", refKey, err)
	}
	return fmt.Errorf("compact document of %s: %w", refKey, database.ErrConflictOnUpdate)
}

// FindLatestChangeInfoByActor returns the latest change created by given actorID.
func (c *Client) FindLatestChangeInfoByActor(
	ctx context.Context,
	docRefKey types.DocRefKey,
	actorID types.ID,
	serverSeq int64,
) (*database.ChangeInfo, error) {
	option := options.FindOne().SetSort(bson.M{
		"server_seq": -1,
	})

	result := c.collection(ColChanges).FindOne(ctx, bson.M{
		"project_id": docRefKey.ProjectID,
		"doc_id":     docRefKey.DocID,
		"actor_id":   actorID,
		"server_seq": bson.M{
			"$lte": serverSeq,
		},
	}, option)

	info := &database.ChangeInfo{}
	if err := result.Decode(info); err != nil {
		if result.Err() == mongo.ErrNoDocuments {
			return info, nil
		}

		return nil, fmt.Errorf("find the latest change of %s: %w", docRefKey, err)
	}

	return info, nil
}

// FindChangesBetweenServerSeqs returns the changes between two server sequences.
func (c *Client) FindChangesBetweenServerSeqs(
	ctx context.Context,
	docRefKey types.DocRefKey,
	from int64,
	to int64,
) ([]*change.Change, error) {
	infos, err := c.FindChangeInfosBetweenServerSeqs(ctx, docRefKey, from, to)
	if err != nil {
		return nil, err
	}

	var changes []*change.Change
	for _, info := range infos {
		c, err := info.ToChange()
		if err != nil {
			return nil, err
		}

		changes = append(changes, c)
	}

	return changes, nil
}

// FindChangeInfosBetweenServerSeqs returns the changeInfos between two server sequences.
func (c *Client) FindChangeInfosBetweenServerSeqs(
	ctx context.Context,
	docRefKey types.DocRefKey,
	from int64,
	to int64,
) ([]*database.ChangeInfo, error) {
	if from > to {
		return nil, nil
	}

	// 01. Create a temporary change store to hold the changes.
	store := NewChangeStore()

	// 02. Fill the store with presence only changes.
	if prStore, ok := c.presenceCache.Get(docRefKey); ok {
		store.ReplaceOrInsert(prStore.ChangesInRange(from, to))
	}

	// 03. Fill the store with operation changes. If not cached, load from DB.
	var opStore *ChangeStore
	if cached, ok := c.changeCache.Get(docRefKey); ok {
		opStore = cached
	} else {
		opStore = NewChangeStore()
		c.changeCache.Add(docRefKey, opStore)
	}

	if err := opStore.EnsureChanges(from, to, func(from, to int64) ([]*database.ChangeInfo, error) {
		const chunkSize int64 = 1000
		var infos []*database.ChangeInfo
		current := from
		for current <= to {
			filter := bson.M{
				"project_id": docRefKey.ProjectID,
				"doc_id":     docRefKey.DocID,
				"server_seq": bson.M{"$gte": current, "$lte": to},
			}
			opts := options.Find().
				SetSort(bson.D{{Key: "server_seq", Value: 1}}).
				SetLimit(chunkSize).
				SetBatchSize(int32(chunkSize))
			cursor, err := c.collection(ColChanges).Find(ctx, filter, opts)
			if err != nil {
				return nil, fmt.Errorf("find changes of %s: %w", docRefKey, err)
			}
			var chunk []*database.ChangeInfo
			if err := cursor.All(ctx, &chunk); err != nil {
				return nil, fmt.Errorf("fetch changes of %s: %w", docRefKey, err)
			}
			if len(chunk) == 0 {
				break
			}
			infos = append(infos, chunk...)
			last := chunk[len(chunk)-1].ServerSeq
			if last >= to || int64(len(chunk)) < chunkSize {
				break
			}
			current = last + 1
		}
		return infos, nil
	}); err != nil {
		return nil, err
	}
	store.ReplaceOrInsert(opStore.ChangesInRange(from, to))

	// 04. Return the changes in the given range.
	return store.ChangesInRange(from, to), nil
}

// CreateSnapshotInfo stores the snapshot of the given document.
func (c *Client) CreateSnapshotInfo(
	ctx context.Context,
	docRefKey types.DocRefKey,
	doc *document.InternalDocument,
) error {
	snapshot, err := converter.SnapshotToBytes(doc.RootObject(), doc.AllPresences())
	if err != nil {
		return err
	}

	compressed, err := database.CompressSnapshot(snapshot)
	if err != nil {
		return fmt.Errorf("compress snapshot of %s: %w", docRefKey, err)
	}

	// If no client has a versionvectors row for this doc (every client
	// opted out, or nobody is attached), persist an empty VV so that
	// high-fan-out documents do not accumulate per-actor entries in
	// snapshot rows. Loading the snapshot raises the vector to the tickets
	// it holds, which is what deletions need. See
	// docs/design/disable-gc-on-attach.md.
	vv := doc.VersionVector()
	hasOptIn, err := c.hasVersionVectorRow(ctx, docRefKey)
	if err != nil {
		return err
	}
	if !hasOptIn {
		vv = time.NewVersionVector()
	}

	serverSeq := doc.Checkpoint().ServerSeq
	hasExternalBody := len(compressed) > database.SnapshotBodyThreshold
	liveSize := doc.DocSize().Live

	docFields := bson.M{
		"project_id":        docRefKey.ProjectID,
		"doc_id":            docRefKey.DocID,
		"server_seq":        serverSeq,
		"lamport":           doc.Lamport(),
		"version_vector":    vv,
		"has_external_body": hasExternalBody,
		"live_size":         int64(liveSize.Total()),
		"created_at":        gotime.Now(),
	}

	if hasExternalBody {
		if err := c.createSnapshotBodyInfo(ctx, docRefKey, serverSeq, compressed); err != nil {
			return err
		}
	} else {
		docFields["snapshot"] = compressed
	}

	if _, err := c.collection(ColSnapshots).InsertOne(ctx, docFields); err != nil {
		// Clean up orphaned body if metadata insert fails
		if hasExternalBody {
			_, _ = c.collection(ColSnapshotBodies).DeleteOne(ctx, bson.M{
				"project_id": docRefKey.ProjectID,
				"doc_id":     docRefKey.DocID,
				"server_seq": serverSeq,
			})
		}
		return fmt.Errorf("create snapshot of %s: %w", docRefKey, err)
	}

	return nil
}

// hasVersionVectorRow reports whether any client has stored a version
// vector row for the given document. It tells the snapshot path whether
// any opt-in client is tracking this doc; if not, the snapshot VV can
// be persisted as empty since no GC consumer needs it.
func (c *Client) hasVersionVectorRow(ctx context.Context, docRefKey types.DocRefKey) (bool, error) {
	err := c.collection(ColVersionVectors).FindOne(ctx, bson.M{
		"project_id": docRefKey.ProjectID,
		"doc_id":     docRefKey.DocID,
	}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if err == mongo.ErrNoDocuments {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check version vector row: %w", err)
	}
	return true, nil
}

// FindSnapshotInfo returns the snapshot info of the given DocRefKey and serverSeq.
func (c *Client) FindSnapshotInfo(
	ctx context.Context,
	docKey types.DocRefKey,
	serverSeq int64,
) (*database.SnapshotInfo, error) {
	result := c.collection(ColSnapshots).FindOne(ctx, bson.M{
		"project_id": docKey.ProjectID,
		"doc_id":     docKey.DocID,
		"server_seq": serverSeq,
	})

	info := &database.SnapshotInfo{}
	if err := result.Decode(info); err != nil {
		if result.Err() == mongo.ErrNoDocuments {
			return info, nil
		}
		return nil, fmt.Errorf("find snapshot before %d of %s: %w", serverSeq, docKey, err)
	}

	if info.HasExternalBody {
		body, err := c.findSnapshotBodyInfo(ctx, docKey, serverSeq)
		if err != nil {
			return nil, err
		}
		info.Snapshot = body
	}

	// Decompress (handles both compressed and legacy uncompressed)
	if len(info.Snapshot) > 0 {
		decompressed, err := database.DecompressSnapshot(info.Snapshot)
		if err != nil {
			return nil, fmt.Errorf("decompress snapshot of %s at %d: %w", docKey, serverSeq, err)
		}
		info.Snapshot = decompressed
	}

	return info, nil
}

// FindClosestSnapshotInfo finds the last snapshot of the given document.
func (c *Client) FindClosestSnapshotInfo(
	ctx context.Context,
	docRefKey types.DocRefKey,
	serverSeq int64,
	includeSnapshot bool,
) (*database.SnapshotInfo, error) {
	option := options.FindOne().SetSort(bson.M{
		"server_seq": -1,
	})

	if !includeSnapshot {
		option.SetProjection(bson.M{"snapshot": 0})
	}

	result := c.collection(ColSnapshots).FindOne(ctx, bson.M{
		"project_id": docRefKey.ProjectID,
		"doc_id":     docRefKey.DocID,
		"server_seq": bson.M{
			"$lte": serverSeq,
		},
	}, option)

	info := &database.SnapshotInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			info.VersionVector = time.NewVersionVector()
			return info, nil
		}

		return nil, fmt.Errorf("find snapshot before %d of %s: %w", serverSeq, docRefKey, err)
	}

	if includeSnapshot {
		if info.HasExternalBody {
			body, err := c.findSnapshotBodyInfo(ctx, info.DocRefKey(), info.ServerSeq)
			if err != nil {
				return nil, err
			}
			info.Snapshot = body
		}
		if len(info.Snapshot) > 0 {
			decompressed, err := database.DecompressSnapshot(info.Snapshot)
			if err != nil {
				return nil, fmt.Errorf("decompress snapshot of %s: %w", docRefKey, err)
			}
			info.Snapshot = decompressed
		}
	}

	return info, nil
}

// createSnapshotBodyInfo stores a large snapshot body in the snapshot_bodies collection.
func (c *Client) createSnapshotBodyInfo(
	ctx context.Context,
	docRefKey types.DocRefKey,
	serverSeq int64,
	snapshot []byte,
) error {
	if _, err := c.collection(ColSnapshotBodies).InsertOne(ctx, bson.M{
		"project_id": docRefKey.ProjectID,
		"doc_id":     docRefKey.DocID,
		"server_seq": serverSeq,
		"snapshot":   snapshot,
		"created_at": gotime.Now(),
	}); err != nil {
		return fmt.Errorf("create snapshot body of %s at seq %d: %w", docRefKey, serverSeq, err)
	}
	return nil
}

// findSnapshotBodyInfo returns the snapshot body for the given ref key and server seq.
func (c *Client) findSnapshotBodyInfo(
	ctx context.Context,
	docRefKey types.DocRefKey,
	serverSeq int64,
) ([]byte, error) {
	result := c.collection(ColSnapshotBodies).FindOne(ctx, bson.M{
		"project_id": docRefKey.ProjectID,
		"doc_id":     docRefKey.DocID,
		"server_seq": serverSeq,
	})

	info := &database.SnapshotBodyInfo{}
	if err := result.Decode(info); err != nil {
		return nil, fmt.Errorf("find snapshot body of %s at seq %d: %w", docRefKey, serverSeq, err)
	}
	return info.Snapshot, nil
}

// UpdateMinVersionVector updates the version vector of the given client
// and returns the minimum version vector of all clients.
func (c *Client) UpdateMinVersionVector(
	ctx context.Context,
	clientInfo *database.ClientInfo,
	docRefKey types.DocRefKey,
	vector time.VersionVector,
) (time.VersionVector, error) {
	attached, err := clientInfo.IsAttached(docRefKey.DocID)
	if err != nil {
		return nil, err
	}

	// 01. Update synced version vector of the given client and document.
	// NOTE(hackerwins): Considering removing the detached client's lamport
	// from the other clients' version vectors. For now, we just ignore it.
	//
	// The write is skipped only for an attached client whose cached vector
	// already matches. A detach must always delete the row: it usually comes
	// with the vector the client synced last, since the presence clear it
	// pushes carries no clock, and a row left behind would hold the minimum
	// version vector back once the cache is loaded again.
	needsUpdate := true
	if vvMap, ok := c.vectorCache.Get(docRefKey); ok && attached {
		if existing, ok := vvMap.Get(clientInfo.ID); ok && vector.Equal(existing) {
			needsUpdate = false
		}
	}
	if needsUpdate {
		if err := c.updateVersionVector(ctx, clientInfo, docRefKey, vector); err != nil {
			return nil, err
		}
	}

	// 02. Update current client's version vector. If the client is detached, remove it.
	// This is only for the current client and does not affect the version vector of other clients.
	//
	// The entry is set on the map loadVersionVectors returns, which loads it
	// when the cache has none. A map another request loaded before the write
	// above may still be added after it and miss the write; setting the entry
	// here, after the load, keeps the client's own entry right either way. The
	// system client is left out, as loadVersionVectors leaves its stored row
	// out.
	vvMap, err := c.loadVersionVectors(ctx, docRefKey)
	if err != nil {
		return nil, err
	}
	switch {
	case clientInfo.ID == database.SystemClientID:
	case attached:
		vvMap.Upsert(clientInfo.ID, func(value time.VersionVector, exists bool) time.VersionVector {
			return vector
		})
	default:
		vvMap.Delete(clientInfo.ID)
	}

	// 03. Calculate the minimum version vector of the given document.
	return minVersionVector(vvMap, vector), nil
}

// GetMinVersionVector returns the minimum version vector of the given document.
func (c *Client) GetMinVersionVector(
	ctx context.Context,
	docRefKey types.DocRefKey,
	vector time.VersionVector,
) (time.VersionVector, error) {
	vvMap, err := c.loadVersionVectors(ctx, docRefKey)
	if err != nil {
		return nil, err
	}
	return minVersionVector(vvMap, vector), nil
}

// loadVersionVectors returns the cached version vectors of the clients of the
// given document, and loads them from the database when the cache has none.
func (c *Client) loadVersionVectors(
	ctx context.Context,
	docRefKey types.DocRefKey,
) (*cmap.Map[types.ID, time.VersionVector], error) {
	// NOTE(hackerwins): Keep the loaded map instead of reading it back from the
	// cache. vectorCache is a sharded LRU, so a concurrent Add on the same shard
	// can evict this key between the Add and the read-back, and the read-back
	// then reports a missing version vector for a document that has one.
	if vvMap, ok := c.vectorCache.Get(docRefKey); ok {
		return vvMap, nil
	}

	// Servers before the fix stored a row for the system client, which never
	// detaches. Leave it out so it cannot pin GC. See
	// docs/design/server-writes.md.
	var infos []database.VersionVectorInfo
	cursor, err := c.collection(ColVersionVectors).Find(ctx, bson.M{
		"project_id": docRefKey.ProjectID,
		"doc_id":     docRefKey.DocID,
		"client_id":  bson.M{"$ne": database.SystemClientID},
	})
	if err != nil {
		return nil, fmt.Errorf("find min version vector: %w", err)
	}
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("find min version vector: %w", err)
	}

	infos, classified := c.removeVersionVectorsOfDeactivatedClients(ctx, docRefKey, infos)
	if c.afterVersionVectorRead != nil {
		c.afterVersionVectorRead(docRefKey)
	}

	infoMap := cmap.New[types.ID, time.VersionVector]()
	for i := range infos {
		infoMap.Set(infos[i].ClientID, infos[i].VersionVector)
	}

	// When the clients could not be read, the map may still hold rows of
	// deactivated clients. Return it for this call, which keeps the minimum
	// conservative, but leave it out of the cache so that a later call reads
	// the clients again instead of holding collection back until eviction.
	if !classified {
		return infoMap, nil
	}

	// Another request may have loaded the map while this one read the rows.
	// Keep the one that is there: entries set on it since its load are newer
	// than these rows.
	if loaded, ok := c.vectorCache.PeekOrAdd(docRefKey, infoMap); ok {
		return loaded, nil
	}
	return infoMap, nil
}

// minVersionVector returns the minimum of the given vectors and the vector.
func minVersionVector(
	vvMap *cmap.Map[types.ID, time.VersionVector],
	vector time.VersionVector,
) time.VersionVector {
	vals := vvMap.Values()
	vectors := make([]time.VersionVector, len(vals)+1)
	copy(vectors, vals)
	vectors[len(vals)] = vector
	return time.MinVersionVector(vectors...)
}

// removeVersionVectorsOfDeactivatedClients deletes those of the given rows of
// a document whose client is no longer activated, and returns the rest. It
// also reports whether the clients of the rows could be read; when they could
// not, every row is returned.
//
// Earlier servers skipped the delete of a detach that came with the vector the
// client had synced last, and left its row behind. Once the client is
// deactivated it never syncs again, since ActivateClient makes a new client
// row every time, so its row only holds the minimum version vector back.
//
// The row of a client that is activated but detached from the document stays.
// An attach writes its row before the client row records the attach, so the
// client of a row an attach in progress has just written still reads as
// detached, and deleting that row would let collection pass changes the
// client has not seen. Such a row goes on a load after the client is
// deactivated.
func (c *Client) removeVersionVectorsOfDeactivatedClients(
	ctx context.Context,
	docRefKey types.DocRefKey,
	infos []database.VersionVectorInfo,
) ([]database.VersionVectorInfo, bool) {
	if len(infos) == 0 {
		return infos, true
	}

	// The cleanup is best effort: when the clients cannot be read, every row
	// counts, as on earlier servers, and a later load tries again.
	//
	// The clients are read from the primary whatever read preference the URI
	// sets. A lagging secondary may not have the activation of a new client
	// yet, and the row of that live client would then be deleted.
	clients := c.collection(
		ColClients,
		options.Collection().SetReadPreference(readpref.Primary()),
	)
	isActivated := make(map[types.ID]bool, len(infos))
	for start := 0; start < len(infos); start += versionVectorCleanupBatchSize {
		end := min(start+versionVectorCleanupBatchSize, len(infos))
		clientIDs := make([]types.ID, 0, end-start)
		for i := start; i < end; i++ {
			clientIDs = append(clientIDs, infos[i].ClientID)
		}
		if c.beforeActivatedClientsRead != nil {
			if err := c.beforeActivatedClientsRead(docRefKey); err != nil {
				logging.From(ctx).Warnf("find activated clients of %s: %v", docRefKey, err)
				return infos, false
			}
		}
		cursor, err := clients.Find(ctx, bson.M{
			"project_id": docRefKey.ProjectID,
			"_id":        bson.M{"$in": clientIDs},
			"status":     database.ClientActivated,
		}, options.Find().SetProjection(bson.M{"_id": 1}))
		if err != nil {
			logging.From(ctx).Warnf("find activated clients of %s: %v", docRefKey, err)
			return infos, false
		}
		var activated []struct {
			ID types.ID `bson:"_id"`
		}
		if err := cursor.All(ctx, &activated); err != nil {
			logging.From(ctx).Warnf("find activated clients of %s: %v", docRefKey, err)
			return infos, false
		}
		for _, client := range activated {
			isActivated[client.ID] = true
		}
	}
	if len(isActivated) == len(infos) {
		return infos, true
	}

	var kept []database.VersionVectorInfo
	var removed []types.ID
	for _, info := range infos {
		if isActivated[info.ClientID] {
			kept = append(kept, info)
		} else {
			removed = append(removed, info.ClientID)
		}
	}

	// The rows are left out of the minimum whether or not the delete lands:
	// their clients are gone either way, and a load after this entry leaves
	// the cache tries again.
	for start := 0; start < len(removed); start += versionVectorCleanupBatchSize {
		end := min(start+versionVectorCleanupBatchSize, len(removed))
		if _, err := c.collection(ColVersionVectors).DeleteMany(ctx, bson.M{
			"project_id": docRefKey.ProjectID,
			"doc_id":     docRefKey.DocID,
			"client_id":  bson.M{"$in": removed[start:end]},
		}); err != nil {
			logging.From(ctx).Warnf("remove version vectors of deactivated clients of %s: %v", docRefKey, err)
			break
		}
	}

	return kept, true
}

// versionVectorCleanupBatchSize is the most client IDs one query of
// removeVersionVectorsOfDeactivatedClients names, so that a document with many
// rows left behind stays under the size limit of a command.
const versionVectorCleanupBatchSize = 1000

// updateVersionVector updates the given version vector of the given client
func (c *Client) updateVersionVector(
	ctx context.Context,
	clientInfo *database.ClientInfo,
	docRefKey types.DocRefKey,
	vector time.VersionVector,
) error {
	isAttached, err := clientInfo.IsAttached(docRefKey.DocID)
	if err != nil {
		return err
	}

	if !isAttached {
		if _, err = c.collection(ColVersionVectors).DeleteOne(ctx, bson.M{
			"project_id": docRefKey.ProjectID,
			"doc_id":     docRefKey.DocID,
			"client_id":  clientInfo.ID,
		}, options.DeleteOne()); err != nil {
			return fmt.Errorf("update version vector of %s: %w", docRefKey, err)
		}
		return nil
	}

	_, err = c.collection(ColVersionVectors).UpdateOne(ctx, bson.M{
		"project_id": docRefKey.ProjectID,
		"doc_id":     docRefKey.DocID,
		"client_id":  clientInfo.ID,
	}, bson.M{
		"$set": bson.M{
			"version_vector": vector,
		},
	}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		return fmt.Errorf("update version vector of %s: %w", docRefKey, err)
	}

	return nil
}

// FindDocInfosByPaging returns the docInfos of the given paging.
func (c *Client) FindDocInfosByPaging(
	ctx context.Context,
	projectID types.ID,
	paging types.Paging[types.ID],
) ([]*database.DocInfo, error) {
	filter := bson.M{
		"project_id": bson.M{
			"$eq": projectID,
		},
		"removed_at": bson.M{
			"$exists": false,
		},
	}
	if paging.Offset != "" {
		k := "$lt"
		if paging.IsForward {
			k = "$gt"
		}
		filter["_id"] = bson.M{
			k: paging.Offset,
		}
	}

	opts := options.Find().SetLimit(int64(paging.PageSize))
	if paging.IsForward {
		opts = opts.SetSort(map[string]int{"_id": 1})
	} else {
		opts = opts.SetSort(map[string]int{"_id": -1})
	}

	cursor, err := c.collection(ColDocuments).Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("find documents of %s: %w", projectID, err)
	}

	var infos []*database.DocInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("find documents of %s: %w", projectID, err)
	}

	return infos, nil
}

// FindDocInfosByQuery returns the docInfos which match the given query.
func (c *Client) FindDocInfosByQuery(
	ctx context.Context,
	projectID types.ID,
	query string,
	pageSize int,
) (*types.SearchResult[*database.DocInfo], error) {
	cursor, err := c.collection(ColDocuments).Find(ctx, bson.M{
		"project_id": projectID,
		"key": bson.M{"$regex": bson.Regex{
			Pattern: "^" + escapeRegex(query),
		}},
		"removed_at": bson.M{
			"$exists": false,
		},
	}, options.Find().SetSort(bson.D{{Key: "key", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("find documents by query %s: %w", query, err)
	}

	var infos []*database.DocInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("find documents by query %s: %w", query, err)
	}

	limit := pageSize
	limit = min(limit, len(infos))

	return &types.SearchResult[*database.DocInfo]{
		TotalCount: len(infos),
		Elements:   infos[:limit],
	}, nil
}

// IsDocumentAttachedOrAttaching returns whether the given document is attached or attaching to clients.
func (c *Client) IsDocumentAttachedOrAttaching(
	ctx context.Context,
	docRefKey types.DocRefKey,
	excludeClientID types.ID,
) (bool, error) {
	filter := bson.M{
		"project_id": docRefKey.ProjectID,
		"$or": bson.A{
			bson.M{"attached_docs": docRefKey.DocID},
			bson.M{"attaching_docs": docRefKey.DocID},
		},
	}

	if excludeClientID != "" {
		filter["_id"] = bson.M{"$ne": excludeClientID}
	}

	result := c.collection(ColClients).FindOne(ctx, filter)

	info := &database.ClientInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return false, nil
		}

		return false, fmt.Errorf("is document %s attached: %w", docRefKey, err)
	}

	return true, nil
}

// CreateSchemaInfo stores the schema of the given document.
func (c *Client) CreateSchemaInfo(
	ctx context.Context,
	projectID types.ID,
	name string,
	version int,
	body string,
	rules []types.Rule,
) (*database.SchemaInfo, error) {
	now := gotime.Now()
	result, err := c.collection(ColSchemas).InsertOne(ctx, bson.M{
		"project_id": projectID,
		"name":       name,
		"version":    version,
		"body":       body,
		"rules":      rules,
		"created_at": now,
	})
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return nil, fmt.Errorf("create schema of %s: %w", name, database.ErrSchemaAlreadyExists)
		}

		return nil, fmt.Errorf("create schema of %s: %w", name, err)
	}

	return &database.SchemaInfo{
		ID:        types.ID(result.InsertedID.(bson.ObjectID).Hex()),
		ProjectID: projectID,
		Name:      name,
		Version:   version,
		Body:      body,
		Rules:     rules,
		CreatedAt: now,
	}, nil
}

// GetSchemaInfo returns the schema of the given document.
func (c *Client) GetSchemaInfo(
	ctx context.Context,
	projectID types.ID,
	name string,
	version int,
) (*database.SchemaInfo, error) {
	result := c.collection(ColSchemas).FindOne(ctx, bson.M{
		"project_id": projectID,
		"name":       name,
		"version":    version,
	})

	info := &database.SchemaInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("find schema of %s@%d: %w", name, version, database.ErrSchemaNotFound)
		}

		return nil, fmt.Errorf("decode schema of %s@%d: %w", name, version, err)
	}

	return info, nil
}

// GetSchemaInfos returns all versions of the schema.
func (c *Client) GetSchemaInfos(
	ctx context.Context,
	projectID types.ID,
	name string,
) ([]*database.SchemaInfo, error) {
	cursor, err := c.collection(ColSchemas).Find(ctx, bson.M{
		"project_id": projectID,
		"name":       name,
	}, options.Find().SetSort(bson.D{{Key: "version", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("list schemas of %s: %w", name, err)
	}

	var infos []*database.SchemaInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("list schemas of %s: %w", name, err)
	}

	if len(infos) == 0 {
		return nil, fmt.Errorf("list schemas of %s: %w", name, database.ErrSchemaNotFound)
	}
	return infos, nil
}

func (c *Client) ListSchemaInfos(
	ctx context.Context,
	projectID types.ID,
) ([]*database.SchemaInfo, error) {
	result, err := c.collection(ColSchemas).Aggregate(ctx, mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{"project_id": projectID}}},
		bson.D{{Key: "$sort", Value: bson.D{
			{Key: "name", Value: 1},
			{Key: "version", Value: -1},
		}}},
		bson.D{{Key: "$group", Value: bson.M{
			"_id":          "$name",
			"latestSchema": bson.M{"$first": "$$ROOT"},
		}}}})
	if err != nil {
		return nil, fmt.Errorf("list schemas of %s: %w", projectID, err)
	}

	var results []struct {
		LatestSchema *database.SchemaInfo `bson:"latestSchema"`
	}
	if err := result.All(ctx, &results); err != nil {
		return nil, fmt.Errorf("list schemas of %s: %w", projectID, err)
	}

	var infos []*database.SchemaInfo
	for _, result := range results {
		infos = append(infos, result.LatestSchema)
	}

	return infos, nil
}

func (c *Client) RemoveSchemaInfo(
	ctx context.Context,
	projectID types.ID,
	name string,
	version int,
) error {
	rst, err := c.collection(ColSchemas).DeleteOne(ctx, bson.M{
		"project_id": projectID,
		"name":       name,
		"version":    version,
	})
	if err != nil {
		return fmt.Errorf("remove schema %s@%d: %w", name, version, err)
	}

	if rst.DeletedCount == 0 {
		return fmt.Errorf("remove schema %s@%d: %w", name, version, database.ErrSchemaNotFound)
	}

	return nil
}

// PurgeDocument purges the given document and its metadata from the database.
func (c *Client) PurgeDocument(
	ctx context.Context,
	docRefKey types.DocRefKey,
) (map[string]int64, error) {
	res, err := c.purgeDocumentInternals(ctx, docRefKey.ProjectID, docRefKey.DocID, 0)
	if err != nil {
		return nil, err
	}

	if _, err = c.collection(ColDocuments).DeleteOne(ctx, bson.M{
		"project_id": docRefKey.ProjectID,
		"_id":        docRefKey.DocID,
	}); err != nil {
		return nil, fmt.Errorf("delete document of %s: %w", docRefKey, err)
	}

	// The row is gone, so the cached copy of it has to go as well:
	// FindDocInfoByRefKey answers from docCache first and would keep reporting
	// the purged document as present. This node is the one certain to hold an
	// entry, since the purge handler reads the row to compare its key just
	// before calling this.
	//
	// The drop runs after the delete and under the document's cache lock,
	// which a read holds across its FindOne and the Add that follows: a read
	// that fetched the row before the delete either filled the cache before
	// this Remove, which then drops it, or fills it after and misses. Either
	// way no pre-purge copy survives, which matters because docCache has no
	// TTL and would otherwise hold it for good.
	unlock := c.lockDocCache(docRefKey)
	c.docCache.Remove(docRefKey)
	unlock()

	return res, nil
}

// purgeDocumentInternals deletes the document's snapshots, version vectors and
// the changes past keepServerSeq; 0 deletes every change.
func (c *Client) purgeDocumentInternals(
	ctx context.Context,
	projectID types.ID,
	docID types.ID,
	keepServerSeq int64,
) (map[string]int64, error) {
	counts := make(map[string]int64)

	c.changeCache.Remove(types.DocRefKey{ProjectID: projectID, DocID: docID})
	c.presenceCache.Remove(types.DocRefKey{ProjectID: projectID, DocID: docID})
	c.vectorCache.Remove(types.DocRefKey{ProjectID: projectID, DocID: docID})

	changesFilter := bson.M{
		"project_id": projectID,
		"doc_id":     docID,
	}
	if keepServerSeq > 0 {
		changesFilter["server_seq"] = bson.M{"$gt": keepServerSeq}
	}
	res, err := c.collection(ColChanges).DeleteMany(ctx, changesFilter)
	if err != nil {
		return nil, fmt.Errorf("purge changes of %s: %w", docID, err)
	}
	counts[ColChanges] = res.DeletedCount

	res, err = c.collection(ColSnapshots).DeleteMany(ctx, bson.M{
		"project_id": projectID,
		"doc_id":     docID,
	})
	if err != nil {
		return nil, fmt.Errorf("purge snapshots of %s: %w", docID, err)
	}
	counts[ColSnapshots] = res.DeletedCount

	res, err = c.collection(ColSnapshotBodies).DeleteMany(ctx, bson.M{
		"project_id": projectID,
		"doc_id":     docID,
	})
	if err != nil {
		return nil, fmt.Errorf("purge snapshot bodies of %s: %w", docID, err)
	}
	counts[ColSnapshotBodies] = res.DeletedCount

	res, err = c.collection(ColVersionVectors).DeleteMany(ctx, bson.M{
		"project_id": projectID,
		"doc_id":     docID,
	})
	if err != nil {
		return nil, fmt.Errorf("purge version vectors of %s: %w", docID, err)
	}
	counts[ColVersionVectors] = res.DeletedCount

	return counts, nil
}

func (c *Client) collection(
	name string,
	opts ...options.Lister[options.CollectionOptions],
) *mongo.Collection {
	return c.client.
		Database(c.config.YorkieDatabase).
		Collection(name, opts...)
}

// marshal encodes v with the registry the client writes with, so the bytes
// match what an insert of v would send.
func (c *Client) marshal(v any) (bson.Raw, error) {
	buf := new(bytes.Buffer)
	enc := bson.NewEncoder(bson.NewDocumentWriter(buf))
	enc.SetRegistry(c.registry)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("encode bson: %w", err)
	}
	return buf.Bytes(), nil
}

// CreateInviteInfo creates a new reusable invite link for the project.
func (c *Client) CreateInviteInfo(
	ctx context.Context,
	projectID types.ID,
	token string,
	role database.MemberRole,
	createdBy types.ID,
	expiresAt *gotime.Time,
) (*database.InviteInfo, error) {
	info, err := database.NewInviteInfo(projectID, token, role, createdBy, expiresAt)
	if err != nil {
		return nil, err
	}

	doc := bson.M{
		"project_id": info.ProjectID,
		"token":      info.Token,
		"role":       info.Role.String(),
		"created_by": info.CreatedBy,
		"created_at": info.CreatedAt,
	}
	if info.ExpiresAt != nil {
		doc["expires_at"] = *info.ExpiresAt
	}

	result, err := c.collection(ColInvites).InsertOne(ctx, doc)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return nil, database.ErrInviteAlreadyExists
		}
		return nil, fmt.Errorf("create invite: %w", err)
	}

	info.ID = types.ID(result.InsertedID.(bson.ObjectID).Hex())
	return info, nil
}

// FindInviteInfoByToken finds an invite by token.
func (c *Client) FindInviteInfoByToken(ctx context.Context, token string) (*database.InviteInfo, error) {
	result := c.collection(ColInvites).FindOne(ctx, bson.M{"token": token})

	info := &database.InviteInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("find invite: %w", database.ErrInviteNotFound)
		}
		return nil, fmt.Errorf("find invite: %w", err)
	}

	return info, nil
}

// DeleteExpiredInviteInfos deletes expired invites and returns the number of deleted items.
func (c *Client) DeleteExpiredInviteInfos(ctx context.Context, now gotime.Time) (int64, error) {
	res, err := c.collection(ColInvites).DeleteMany(ctx, bson.M{
		"expires_at": bson.M{"$lte": now},
	})
	if err != nil {
		return 0, fmt.Errorf("delete expired invites: %w", err)
	}
	return res.DeletedCount, nil
}

// DeleteInviteInfosByCreator deletes every invite created by the given user. It
// succeeds when the user created none, because its caller deletes an account
// whether or not it invited anyone.
func (c *Client) DeleteInviteInfosByCreator(ctx context.Context, userID types.ID) error {
	if _, err := c.collection(ColInvites).DeleteMany(ctx, bson.M{
		"created_by": userID,
	}); err != nil {
		return fmt.Errorf("delete invites of %s: %w", userID, err)
	}

	return nil
}

// escapeRegex escapes special characters by putting a backslash in front of it.
// NOTE(chacha912): (https://github.com/cxr29/scrud/blob/1039f8edaf5eef522275a5a848a0fca0f53224eb/query/util.go#L31-L47)
func escapeRegex(str string) string {
	regex := `\.+*?()|[]{}^$`
	if !strings.ContainsAny(str, regex) {
		return str
	}

	var buf bytes.Buffer
	for _, r := range str {
		if strings.ContainsRune(regex, r) {
			buf.WriteByte('\\')
		}
		buf.WriteByte(byte(r))
	}
	return buf.String()
}

// clientDocInfoKey returns the key for the client document info.
func clientDocInfoKey(docID types.ID, prefix string) string {
	return fmt.Sprintf("documents.%s.%s", docID, prefix)
}

// IsSchemaAttached returns true if the schema is being used by any documents.
func (c *Client) IsSchemaAttached(
	ctx context.Context,
	projectID types.ID,
	schema string,
) (bool, error) {
	filter := bson.M{
		"project_id": projectID,
		"schema":     schema,
	}

	result := c.collection(ColDocuments).FindOne(ctx, filter)

	info := &database.DocInfo{}
	if err := result.Decode(info); err != nil {
		if err == mongo.ErrNoDocuments {
			return false, nil
		}

		return false, fmt.Errorf("is schema %s attached: %w", schema, err)
	}

	return true, nil
}

// CreateRevisionInfo creates a new revision for the given document.
func (c *Client) CreateRevisionInfo(
	ctx context.Context,
	docRefKey types.DocRefKey,
	label string,
	description string,
	snapshot []byte,
	serverSeq int64,
	epoch int64,
) (*database.RevisionInfo, error) {
	now := gotime.Now()
	info := &database.RevisionInfo{
		ID:          types.NewID(),
		ProjectID:   docRefKey.ProjectID,
		DocID:       docRefKey.DocID,
		Label:       label,
		Description: description,
		Snapshot:    snapshot,
		CreatedAt:   now,
		ServerSeq:   serverSeq,
		Epoch:       epoch,
	}

	result, err := c.collection(ColRevisions).InsertOne(ctx, bson.M{
		"_id":         info.ID,
		"project_id":  info.ProjectID,
		"doc_id":      info.DocID,
		"label":       info.Label,
		"description": info.Description,
		"snapshot":    info.Snapshot,
		"created_at":  info.CreatedAt,
		"server_seq":  info.ServerSeq,
		"epoch":       info.Epoch,
	})
	if err != nil {
		return nil, fmt.Errorf("insert revision: %w", err)
	}

	info.ID = types.ID(result.InsertedID.(bson.ObjectID).Hex())
	return info, nil
}

// FindRevisionInfosByPaging returns the revision summaries of the given paging.
func (c *Client) FindRevisionInfosByPaging(
	ctx context.Context,
	docRefKey types.DocRefKey,
	paging types.Paging[int],
	includeSnapshot bool,
) ([]*database.RevisionInfo, error) {
	findOptions := options.Find()
	if paging.PageSize > 0 {
		findOptions.SetLimit(int64(paging.PageSize))
	}
	if paging.Offset > 0 {
		findOptions.SetSkip(int64(paging.Offset))
	}

	// Exclude snapshot field if not needed for efficiency
	if !includeSnapshot {
		findOptions.SetProjection(bson.M{"snapshot": 0})
	}

	// Sort by _id descending (newest first, since ObjectId contains timestamp)
	sortOrder := -1
	if paging.IsForward {
		sortOrder = 1
	}
	findOptions.SetSort(bson.D{{Key: "_id", Value: sortOrder}})

	cursor, err := c.collection(ColRevisions).Find(ctx, bson.M{
		"project_id": docRefKey.ProjectID,
		"doc_id":     docRefKey.DocID,
	}, findOptions)
	if err != nil {
		return nil, fmt.Errorf("find revisions: %w", err)
	}

	var revisions []*database.RevisionInfo
	if err := cursor.All(ctx, &revisions); err != nil {
		return nil, fmt.Errorf("decode revisions: %w", err)
	}

	return revisions, nil
}

// FindRevisionInfoByID returns a revision by its ID.
func (c *Client) FindRevisionInfoByID(
	ctx context.Context,
	revisionID types.ID,
) (*database.RevisionInfo, error) {
	filter := bson.M{"_id": revisionID}

	result := c.collection(ColRevisions).FindOne(ctx, filter)

	revisionInfo := &database.RevisionInfo{}
	if err := result.Decode(revisionInfo); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, database.ErrRevisionNotFound
		}
		return nil, fmt.Errorf("find revision by id %s: %w", revisionID, err)
	}

	return revisionInfo, nil
}

// DeleteRevisionInfo deletes a revision by its ID.
func (c *Client) DeleteRevisionInfo(
	ctx context.Context,
	revisionID types.ID,
) error {
	filter := bson.M{"_id": revisionID}

	result, err := c.collection(ColRevisions).DeleteOne(ctx, filter)
	if err != nil {
		return fmt.Errorf("delete revision %s: %w", revisionID, err)
	}

	if result.DeletedCount == 0 {
		return database.ErrRevisionNotFound
	}

	return nil
}

// FindChangeInfosByQuery returns the stored changes of the document that
// match the query, sorted by server_seq ascending.
func (c *Client) FindChangeInfosByQuery(
	ctx context.Context,
	docRefKey types.DocRefKey,
	query database.ChangeInfoQuery,
) ([]*database.ChangeInfo, error) {
	if query.Limit <= 0 {
		return nil, fmt.Errorf("find changes of %s: limit must be positive: %d", docRefKey, query.Limit)
	}

	// NOTE: The equality on doc_id and project_id, the optional $in on
	// actor_id and the range on server_seq are served by the unique indexes
	// (doc_id, project_id, server_seq) and (doc_id, project_id, actor_id,
	// server_seq).
	filter := bson.M{
		"project_id": docRefKey.ProjectID,
		"doc_id":     docRefKey.DocID,
	}
	if len(query.ActorIDs) > 0 {
		filter["actor_id"] = bson.M{"$in": query.ActorIDs}
	}

	sortOrder := 1
	serverSeq := bson.M{}
	if query.IsForward {
		serverSeq["$gt"] = query.PreviousSeq
	} else {
		sortOrder = -1
		if query.PreviousSeq > 0 {
			serverSeq["$lt"] = query.PreviousSeq
		}
	}
	if query.MaxServerSeq > 0 {
		serverSeq["$lte"] = query.MaxServerSeq
	}
	if len(serverSeq) > 0 {
		filter["server_seq"] = serverSeq
	}

	// NOTE: Presence-only changes are never stored in MongoDB. The filter
	// keeps the semantics identical to the memory backend anyway.
	if query.SkipPresenceOnly {
		filter["$or"] = notPresenceOnlyFilter()
	}

	opts := options.Find().
		SetSort(bson.D{{Key: "server_seq", Value: sortOrder}}).
		SetLimit(int64(query.Limit))
	cursor, err := c.collection(ColChanges).Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("find changes of %s: %w", docRefKey, err)
	}

	var infos []*database.ChangeInfo
	if err := cursor.All(ctx, &infos); err != nil {
		return nil, fmt.Errorf("fetch changes of %s: %w", docRefKey, err)
	}

	if !query.IsForward {
		slices.Reverse(infos)
	}

	return infos, nil
}

// notPresenceOnlyFilter returns the `$or` clause that excludes changes that
// carry a presence change and no operations.
func notPresenceOnlyFilter() bson.A {
	return bson.A{
		bson.M{"operations.0": bson.M{"$exists": true}},
		bson.M{"presence_change": nil},
	}
}

// FindActorIDsByDocRefKey returns the distinct actor IDs of the stored
// changes of the document, excluding presence-only changes.
func (c *Client) FindActorIDsByDocRefKey(
	ctx context.Context,
	docRefKey types.DocRefKey,
) ([]types.ID, error) {
	// NOTE: Presence-only changes are never stored in MongoDB. The filter
	// keeps the semantics identical to the memory backend anyway.
	result := c.collection(ColChanges).Distinct(ctx, "actor_id", bson.M{
		"project_id": docRefKey.ProjectID,
		"doc_id":     docRefKey.DocID,
		"$or":        notPresenceOnlyFilter(),
	})

	var actorIDs []types.ID
	if err := result.Decode(&actorIDs); err != nil {
		return nil, fmt.Errorf("find actors of %s: %w", docRefKey, err)
	}

	return actorIDs, nil
}

/*
 * Copyright 2024 The Yorkie Authors. All rights reserved.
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

// Package cluster is a package for the cluster service for communication between
// nodes in the Yorkie cluster.
package cluster

import (
	"context"
	"crypto/tls"
	goerrors "errors"
	"net"
	"net/http"
	"strings"
	gotime "time"

	"connectrpc.com/connect"
	"golang.org/x/net/http2"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/api/yorkie/v1/v1connect"
	"github.com/yorkie-team/yorkie/pkg/channel"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend/database"
)

// Option configures Options.
type Option func(*Options)

// WithSecure configures secure option of the client.
func WithSecure(isSecure bool) Option {
	return func(o *Options) { o.IsSecure = isSecure }
}

// WithRPCTimeout configures the timeout for individual cluster RPC calls.
func WithRPCTimeout(timeout gotime.Duration) Option {
	return func(o *Options) { o.RPCTimeout = timeout }
}

// WithClientTimeout configures the HTTP client timeout for the entire
// request lifecycle (DNS + connect + TLS + request + response).
func WithClientTimeout(timeout gotime.Duration) Option {
	return func(o *Options) { o.ClientTimeout = timeout }
}

// WithPoolSize configures the number of connections per host in the pool.
func WithPoolSize(size int) Option {
	return func(o *Options) { o.PoolSize = size }
}

// WithClusterSecret configures the shared secret for cluster authentication.
func WithClusterSecret(secret string) Option {
	return func(o *Options) { o.ClusterSecret = secret }
}

// Options configures how we set up the client.
type Options struct {
	// IsSecure is whether to enable the TLS connection of the client.
	IsSecure bool

	// RPCTimeout is the timeout for individual cluster RPC calls.
	// If zero, defaults to defaultRPCTimeout.
	RPCTimeout gotime.Duration

	// ClientTimeout is the hard limit for the entire HTTP request lifecycle.
	// If zero, defaults to defaultClientTimeout.
	ClientTimeout gotime.Duration

	// PoolSize is the number of connections per host in the pool.
	// If zero, defaults to 1.
	PoolSize int

	// ClusterSecret is the shared secret for authenticating cluster RPCs.
	ClusterSecret string
}

const clusterSecretHeader = "x-cluster-secret"

// Client is a client for admin service.
type Client struct {
	conn          *http.Client
	client        v1connect.ClusterServiceClient
	connectOpts   []connect.ClientOption
	isSecure      bool
	rpcTimeout    gotime.Duration
	clientTimeout gotime.Duration
}

// revalidateRPCTimeout is the timeout of a RevalidateAccess call, which is
// given more time than other cluster RPCs: the node it reaches asks the auth
// webhook once per distinct access it serves, so its work grows with the
// streams it holds rather than being the single lookup the generic timeout is
// sized for. The HTTP client's own hard limit still caps it.
const revalidateRPCTimeout = 30 * gotime.Second

// New creates an instance of Client.
func New(opts ...Option) (*Client, error) {
	var options Options
	for _, opt := range opts {
		opt(&options)
	}

	conn := &http.Client{
		// Timeout is a hard limit for the entire request lifecycle, acting as
		// a safety net in case per-RPC context timeouts are not set properly.
		Timeout: options.ClientTimeout,
	}
	if options.IsSecure {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
		conn.Transport = &http2.Transport{
			TLSClientConfig: tlsConfig,
		}
	} else {
		// NOTE(hackerwins): Use h2c (HTTP/2 without TLS) for cluster communication
		// This enables multiplexing and header compression for better performance
		conn.Transport = &http2.Transport{
			AllowHTTP: true,
			DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, addr)
			},
			ReadIdleTimeout: 30 * gotime.Second,
			PingTimeout:     15 * gotime.Second,
		}
	}

	var connectOpts []connect.ClientOption
	if options.ClusterSecret != "" {
		secret := options.ClusterSecret
		connectOpts = append(connectOpts, connect.WithInterceptors(
			clusterAuthInterceptor{secret: secret},
		))
	}

	return &Client{
		conn:          conn,
		connectOpts:   connectOpts,
		isSecure:      options.IsSecure,
		rpcTimeout:    options.RPCTimeout,
		clientTimeout: options.ClientTimeout,
	}, nil
}

// Dial creates an instance of Client and dials to the admin service.
func Dial(rpcAddr string, opts ...Option) (*Client, error) {
	cli, err := New(opts...)
	if err != nil {
		return nil, err
	}

	if err := cli.Dial(rpcAddr); err != nil {
		return nil, err
	}

	return cli, nil
}

// Dial dials to the admin service.
func (c *Client) Dial(rpcAddr string) error {
	if !strings.Contains(rpcAddr, "://") {
		if c.isSecure {
			rpcAddr = "https://" + rpcAddr
		} else {
			rpcAddr = "http://" + rpcAddr
		}
	}

	c.client = v1connect.NewClusterServiceClient(c.conn, rpcAddr, c.connectOpts...)

	return nil
}

// Close closes the connection to the admin service.
func (c *Client) Close() {
	c.conn.CloseIdleConnections()
}

// toWireProject converts the project for a ClusterService request without its
// SecretKey or WebhookSigningKey. The receiving handlers read only the project
// ID and load the rest from the database, while the secret key authenticates
// project-scoped admin RPCs, the signing key lets its holder forge webhook
// requests, and inter-node traffic defaults to cleartext h2c. The other fields
// stay so that a node still on a version that builds the project from the
// message keeps working during a rolling upgrade; none of those versions read
// either key.
func toWireProject(project *types.Project) *api.Project {
	pbProject := converter.ToProject(project)
	pbProject.SecretKey = ""
	pbProject.WebhookSigningKey = ""
	return pbProject
}

// DetachDocument detaches the given document from the client.
func (c *Client) DetachDocument(
	ctx context.Context,
	project *types.Project,
	clientID time.ActorID,
	docID types.ID,
	docKey key.Key,
) error {
	ctx, cancel := context.WithTimeout(ctx, c.rpcTimeout)
	defer cancel()

	_, err := c.client.DetachDocument(
		ctx,
		withShardKey(connect.NewRequest(&api.ClusterServiceDetachDocumentRequest{
			Project:     toWireProject(project),
			ClientId:    clientID.String(),
			DocumentId:  docID.String(),
			DocumentKey: docKey.String(),
		}), project.PublicKey, docKey.String()),
	)
	if err != nil {
		return fromConnectError(err)
	}

	return nil
}

// CompactDocument compacts the given document.
func (c *Client) CompactDocument(
	ctx context.Context,
	project *types.Project,
	docInfo *database.DocInfo,
	force bool,
) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, c.rpcTimeout)
	defer cancel()

	res, err := c.client.CompactDocument(
		ctx,
		withShardKey(connect.NewRequest(&api.ClusterServiceCompactDocumentRequest{
			ProjectId:   docInfo.ProjectID.String(),
			DocumentId:  docInfo.ID.String(),
			DocumentKey: docInfo.Key.String(),
			Force:       force,
		}), project.PublicKey, docInfo.Key.String()))
	if err != nil {
		return false, fromConnectError(err)
	}

	return res.Msg.Compacted, nil
}

// PurgeDocument purges the given document.
func (c *Client) PurgeDocument(
	ctx context.Context,
	project *types.Project,
	docInfo *database.DocInfo,
) error {
	ctx, cancel := context.WithTimeout(ctx, c.rpcTimeout)
	defer cancel()

	_, err := c.client.PurgeDocument(
		ctx,
		withShardKey(connect.NewRequest(&api.ClusterServicePurgeDocumentRequest{
			ProjectId:   docInfo.ProjectID.String(),
			DocumentId:  docInfo.ID.String(),
			DocumentKey: docInfo.Key.String(),
		}), project.PublicKey, docInfo.Key.String()))
	if err != nil {
		return fromConnectError(err)
	}

	return nil
}

// GetDocument gets the document for a single document.
func (c *Client) GetDocument(
	ctx context.Context,
	project *types.Project,
	documentKey string,
	includeRoot bool,
	includePresences bool,
) (*types.DocumentSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, c.rpcTimeout)
	defer cancel()

	response, err := c.client.GetDocument(
		ctx,
		withShardKey(connect.NewRequest(&api.ClusterServiceGetDocumentRequest{
			Project:          toWireProject(project),
			DocumentKey:      documentKey,
			IncludeRoot:      includeRoot,
			IncludePresences: includePresences,
		}), project.PublicKey, documentKey),
	)
	if err != nil {
		return nil, fromConnectError(err)
	}

	return converter.FromDocumentSummary(response.Msg.Document), nil
}

// ListChannels lists channels for the given project.
// If query is not empty, it filters channels by the query prefix.
func (c *Client) ListChannels(
	ctx context.Context,
	projectID types.ID,
	query string,
	limit int32,
) ([]*types.ChannelSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, c.rpcTimeout)
	defer cancel()

	response, err := c.client.ListChannels(
		ctx,
		connect.NewRequest(&api.ClusterServiceListChannelsRequest{
			ProjectId: projectID.String(),
			Query:     query,
			Limit:     limit,
		}),
	)
	if err != nil {
		return nil, fromConnectError(err)
	}

	var channels []*types.ChannelSummary
	for _, ch := range response.Msg.Channels {
		channels = append(channels, converter.FromChannelSummary(ch))
	}

	return channels, nil
}

// GetChannels gets multiple channels in a single RPC call.
// All channels should have the same first key path for istio consistent hash sharding.
func (c *Client) GetChannels(
	ctx context.Context,
	project *types.Project,
	channelKeys []key.Key,
	firstPath string,
	includeSubPath bool,
) ([]*types.ChannelSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, c.rpcTimeout)
	defer cancel()

	keyStrings := make([]string, len(channelKeys))
	for i, k := range channelKeys {
		keyStrings[i] = k.String()
	}

	response, err := c.client.GetChannels(
		ctx,
		withShardKey(connect.NewRequest(&api.ClusterServiceGetChannelsRequest{
			ProjectId:      project.ID.String(),
			ChannelKeys:    keyStrings,
			IncludeSubPath: includeSubPath,
		}), project.PublicKey, firstPath),
	)
	if err != nil {
		return nil, fromConnectError(err)
	}

	var channels []*types.ChannelSummary
	for _, ch := range response.Msg.Channels {
		channels = append(channels, converter.FromChannelSummary(ch))
	}

	return channels, nil
}

// Broadcast broadcasts an event to clients watching the given channel.
func (c *Client) Broadcast(
	ctx context.Context,
	project *types.Project,
	channelKey key.Key,
	topic string,
	payload []byte,
) error {
	ctx, cancel := context.WithTimeout(ctx, c.rpcTimeout)
	defer cancel()

	firstPath, err := channel.FirstKeyPath(channelKey)
	if err != nil {
		return err
	}

	_, err = c.client.Broadcast(
		ctx,
		withShardKey(connect.NewRequest(&api.ClusterServiceBroadcastRequest{
			ProjectId:  project.ID.String(),
			ChannelKey: channelKey.String(),
			Topic:      topic,
			Payload:    payload,
		}), project.PublicKey, firstPath),
	)
	if err != nil {
		return fromConnectError(err)
	}

	return nil
}

// GetChannelCount gets the channel count for the given project.
func (c *Client) GetChannelCount(
	ctx context.Context,
	projectID types.ID,
) (int32, error) {
	ctx, cancel := context.WithTimeout(ctx, c.rpcTimeout)
	defer cancel()

	response, err := c.client.GetChannelCount(
		ctx,
		connect.NewRequest(&api.ClusterServiceGetChannelCountRequest{
			ProjectId: projectID.String(),
		}),
	)
	if err != nil {
		return 0, fromConnectError(err)
	}

	return response.Msg.ChannelCount, nil
}

// InvalidateCache invalidates the cache of the given type and key.
func (c *Client) InvalidateCache(
	ctx context.Context,
	cacheType types.CacheType,
	key string,
) error {
	ctx, cancel := context.WithTimeout(ctx, c.rpcTimeout)
	defer cancel()

	_, err := c.client.InvalidateCache(
		ctx,
		connect.NewRequest(&api.InvalidateCacheRequest{
			CacheType: converter.ToCacheType(cacheType),
			Key:       key,
		}),
	)
	if err != nil {
		return fromConnectError(err)
	}

	return nil
}

// RevalidateAccess asks the node to verify again the project's Watch streams
// for the given keys and returns how many streams it closed.
func (c *Client) RevalidateAccess(
	ctx context.Context,
	projectID types.ID,
	keys []string,
) (int, error) {
	timeout := max(c.rpcTimeout, revalidateRPCTimeout)
	if c.clientTimeout > 0 {
		// The HTTP client ends the request at its hard limit whatever the
		// context says; asking for more would only hide where the cut came
		// from and lose the node's answer with the connection.
		timeout = min(timeout, c.clientTimeout)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := c.client.RevalidateAccess(
		ctx,
		connect.NewRequest(&api.ClusterServiceRevalidateAccessRequest{
			ProjectId: projectID.String(),
			Keys:      keys,
		}),
	)
	if err != nil {
		return 0, fromConnectError(err)
	}

	return int(res.Msg.ClosedStreams), nil
}

// clusterAuthInterceptor is a connect client interceptor that attaches
// the cluster secret header to every outgoing request.
type clusterAuthInterceptor struct {
	secret string
}

func (a clusterAuthInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set(clusterSecretHeader, a.secret)
		return next(ctx, req)
	}
}

func (a clusterAuthInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		conn.RequestHeader().Set(clusterSecretHeader, a.secret)
		return conn
	}
}

func (a clusterAuthInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

/**
* withShardKey returns a context with the given shard key in metadata.
 */
func withShardKey[T any](conn *connect.Request[T], keys ...string) *connect.Request[T] {
	conn.Header().Add(types.ShardKey, strings.Join(keys, "/"))

	return conn
}

// fromConnectError converts connect.Error into our StatusError where possible.
// If conversion is not possible, returns the original error.
func fromConnectError(err error) error {
	cErr, ok := goerrors.AsType[*connect.Error](err)
	if !ok {
		return err
	}

	// Map connect.Code to our pkg/errors constructors where appropriate.
	switch cErr.Code() {
	case connect.CodeInvalidArgument:
		return errors.InvalidArgument(cErr.Error())
	case connect.CodeNotFound:
		return errors.NotFound(cErr.Error())
	case connect.CodeAlreadyExists:
		return errors.AlreadyExists(cErr.Error())
	case connect.CodePermissionDenied:
		return errors.PermissionDenied(cErr.Error())
	case connect.CodeResourceExhausted:
		return errors.ResourceExhausted(cErr.Error())
	case connect.CodeFailedPrecondition:
		return errors.FailedPrecond(cErr.Error())
	case connect.CodeUnauthenticated:
		return errors.Unauthenticated(cErr.Error())
	case connect.CodeInternal:
		return errors.Internal(cErr.Error())
	case connect.CodeUnavailable:
		return errors.Unavailable(cErr.Error())
	default:
		// For codes without direct mapping, return the original connect error
		return err
	}
}

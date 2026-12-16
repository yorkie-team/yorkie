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

package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/yorkie-team/yorkie/server"
	"github.com/yorkie-team/yorkie/server/backend/database/mongo"
	"github.com/yorkie-team/yorkie/server/backend/messaging"
	"github.com/yorkie-team/yorkie/server/backend/warehouse"
	"github.com/yorkie-team/yorkie/server/logging"
	"github.com/yorkie-team/yorkie/server/rpc/auth"
)

var (
	gracefulTimeout = 10 * time.Second
)

// Environment variables for the credentials that would otherwise be given as
// flags. A flag value is visible to anyone who can read /proc/<pid>/cmdline
// or list the process table, so a deployment should pass these through the
// environment instead. See also server.SecretKeyEnv.
const (
	// MongoConnectionURIEnv is read when --mongo-connection-uri is unset. The
	// URI carries the database user's password.
	MongoConnectionURIEnv = "YORKIE_MONGO_CONNECTION_URI"

	// ClusterSecretEnv is read when --cluster-secret is unset.
	ClusterSecretEnv = "YORKIE_CLUSTER_SECRET" // #nosec G101

	// GitHubClientSecretEnv is read when --auth-github-client-secret is unset.
	// The secret lets its holder complete the OAuth exchange as this server.
	GitHubClientSecretEnv = "YORKIE_AUTH_GITHUB_CLIENT_SECRET" // #nosec G101
)

var (
	flagConfPath string
	flagLogLevel string

	rpcReadHeaderTimeout time.Duration
	rpcIdleTimeout       time.Duration

	adminTokenDuration            time.Duration
	authGitHubClientID            string
	authGitHubClientSecret        string
	authGitHubRedirectURL         string
	authGitHubCallbackRedirectURL string
	authGitHubUserURL             string
	authGitHubAuthURL             string
	authGitHubTokenURL            string
	authGitHubDeviceAuthURL       string
	authExternalProvidersFile     string

	channelSessionTTL             time.Duration
	channelBatchWindow            time.Duration
	channelSessionCleanupInterval time.Duration
	channelSessionCountCacheTTL   time.Duration
	channelSessionCountCacheSize  int

	watchHeartbeatInterval    time.Duration
	watchHeartbeatIntervalMin time.Duration
	watchHeartbeatIntervalMax time.Duration

	clusterRPCTimeout             time.Duration
	clusterClientTimeout          time.Duration
	clusterClientPoolSize         int
	maxConcurrentClusterRPCs      int
	maxConcurrentGetDocumentsRPCs int
	maxGetDocumentsKeys           int

	housekeepingInterval                    time.Duration
	housekeepingProjectStatsRefreshInterval time.Duration

	mongoConnectionURI                string
	mongoConnectionTimeout            time.Duration
	mongoYorkieDatabase               string
	mongoPingTimeout                  time.Duration
	mongoMonitoringEnabled            bool
	mongoMonitoringSlowQueryThreshold string
	mongoCacheStatsEnabled            bool
	mongoCacheStatsInterval           time.Duration
	mongoProjectCacheSize             int
	mongoProjectCacheTTL              time.Duration
	mongoClientCacheSize              int
	mongoDocCacheSize                 int
	mongoChangeCacheSize              int
	mongoVectorCacheSize              int

	pprofEnabled bool

	authWebhookCacheTTL time.Duration

	kafkaAddresses           string
	kafkaUserEventsTopic     string
	kafkaDocumentEventsTopic string
	kafkaClientEventsTopic   string
	kafkaChannelEventsTopic  string
	kafkaSessionEventsTopic  string
	kafkaWriteTimeout        time.Duration

	starRocksDSN            string
	starRocksSummaryEnabled bool

	conf = server.NewConfig()
)

func newServerCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "server [options]",
		Short: "Start Yorkie server",
		RunE: func(cmd *cobra.Command, args []string) error {
			// The config only holds a string, so server.New cannot tell a
			// blank flag from an absent one; check it here. A config-file
			// `SecretKey: ""` still means unset: config.sample.yml ships it.
			if cmd.Flags().Changed("backend-secret-key") &&
				strings.TrimSpace(conf.Backend.SecretKey) == "" {
				return errors.New("--backend-secret-key is given but blank: " +
					"set a shared random key, or omit the flag to use " +
					server.SecretKeyEnv + " or a generated key")
			}

			// Credentials left unset by the flags are read from the
			// environment, so a deployment can keep them out of the command
			// line. A config file carries its own values and replaces all of
			// this below, as the flags do not apply there either.
			if mongoConnectionURI == "" {
				mongoConnectionURI = strings.TrimSpace(os.Getenv(MongoConnectionURIEnv))
			}
			if conf.Backend.ClusterSecret == "" {
				conf.Backend.ClusterSecret = strings.TrimSpace(os.Getenv(ClusterSecretEnv))
			}
			if authGitHubClientSecret == "" {
				authGitHubClientSecret = strings.TrimSpace(os.Getenv(GitHubClientSecretEnv))
			}

			conf.RPC.ReadHeaderTimeout = rpcReadHeaderTimeout.String()
			conf.RPC.IdleTimeout = rpcIdleTimeout.String()

			conf.Backend.AdminTokenDuration = adminTokenDuration.String()
			conf.RPC.Auth.GitHubClientID = authGitHubClientID
			conf.RPC.Auth.GitHubClientSecret = authGitHubClientSecret
			conf.RPC.Auth.GitHubRedirectURL = authGitHubRedirectURL
			conf.RPC.Auth.GitHubCallbackRedirectURL = authGitHubCallbackRedirectURL
			conf.RPC.Auth.GitHubUserURL = authGitHubUserURL
			conf.RPC.Auth.GitHubAuthURL = authGitHubAuthURL
			conf.RPC.Auth.GitHubTokenURL = authGitHubTokenURL
			conf.RPC.Auth.GitHubDeviceAuthURL = authGitHubDeviceAuthURL
			if authExternalProvidersFile != "" {
				providers, err := auth.LoadExternalProviders(authExternalProvidersFile)
				if err != nil {
					return err
				}
				conf.RPC.Auth.ExternalProviders = providers
			}

			conf.Profiling.PprofEnabled = pprofEnabled

			conf.Housekeeping.Interval = housekeepingInterval.String()
			conf.Housekeeping.ProjectStatsRefreshInterval = housekeepingProjectStatsRefreshInterval.String()

			conf.Backend.AuthWebhookCacheTTL = authWebhookCacheTTL.String()
			conf.Backend.ChannelSessionTTL = channelSessionTTL.String()
			conf.Backend.ChannelSessionCleanupInterval = channelSessionCleanupInterval.String()
			conf.Backend.ChannelBatchWindow = channelBatchWindow.String()
			conf.Backend.ChannelSessionCountCacheTTL = channelSessionCountCacheTTL.String()
			conf.Backend.ChannelSessionCountCacheSize = channelSessionCountCacheSize

			conf.Backend.WatchHeartbeatIntervalMin = watchHeartbeatIntervalMin.String()
			conf.Backend.WatchHeartbeatIntervalMax = watchHeartbeatIntervalMax.String()
			// The deprecated flag is ignored; it is carried into the config
			// only when passed, so that Start warns the operator who used it
			// and stays quiet for everyone else.
			if cmd.Flags().Changed("backend-watch-heartbeat-interval") {
				conf.Backend.WatchHeartbeatInterval = watchHeartbeatInterval.String()
			}

			conf.Backend.ClusterRPCTimeout = clusterRPCTimeout.String()
			conf.Backend.ClusterClientTimeout = clusterClientTimeout.String()
			conf.Backend.MaxConcurrentClusterRPCs = maxConcurrentClusterRPCs
			conf.Backend.MaxConcurrentGetDocumentsRPCs = maxConcurrentGetDocumentsRPCs
			conf.Backend.MaxGetDocumentsKeys = maxGetDocumentsKeys
			conf.Backend.ClusterClientPoolSize = clusterClientPoolSize

			if mongoConnectionURI != "" {
				conf.Mongo = &mongo.Config{
					ConnectionURI:                mongoConnectionURI,
					ConnectionTimeout:            mongoConnectionTimeout.String(),
					YorkieDatabase:               mongoYorkieDatabase,
					PingTimeout:                  mongoPingTimeout.String(),
					MonitoringEnabled:            mongoMonitoringEnabled,
					MonitoringSlowQueryThreshold: mongoMonitoringSlowQueryThreshold,
					CacheStatsEnabled:            mongoCacheStatsEnabled,
					CacheStatsInterval:           mongoCacheStatsInterval.String(),
					ProjectCacheSize:             mongoProjectCacheSize,
					ProjectCacheTTL:              mongoProjectCacheTTL.String(),
					ClientCacheSize:              mongoClientCacheSize,
					DocCacheSize:                 mongoDocCacheSize,
					ChangeCacheSize:              mongoChangeCacheSize,
					VectorCacheSize:              mongoVectorCacheSize,
				}
			}

			if kafkaAddresses != "" {
				conf.Kafka = &messaging.Config{
					Addresses:           kafkaAddresses,
					UserEventsTopic:     kafkaUserEventsTopic,
					DocumentEventsTopic: kafkaDocumentEventsTopic,
					ClientEventsTopic:   kafkaClientEventsTopic,
					ChannelEventsTopic:  kafkaChannelEventsTopic,
					SessionEventsTopic:  kafkaSessionEventsTopic,
					WriteTimeout:        kafkaWriteTimeout.String(),
				}
			}

			if starRocksDSN != "" {
				conf.StarRocks = &warehouse.Config{
					DSN:            starRocksDSN,
					SummaryEnabled: starRocksSummaryEnabled,
				}
			}

			// If config file is given, command-line arguments will be overwritten.
			if flagConfPath != "" {
				parsed, err := server.NewConfigFromFile(flagConfPath)
				if err != nil {
					return err
				}
				conf = parsed
			}

			if err := logging.SetLogLevel(flagLogLevel); err != nil {
				return err
			}

			y, err := server.New(conf)
			if err != nil {
				return err
			}

			if err := y.Start(); err != nil {
				return err
			}

			if code := handleSignal(y); code != 0 {
				return fmt.Errorf("exit code: %d", code)
			}

			return nil
		},
	}
}

func handleSignal(r *server.Yorkie) int {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	var sig os.Signal
	select {
	case s := <-sigCh:
		sig = s
	case <-r.ShutdownCh():
		// yorkie is already shutdown
		return 0
	}

	graceful := sig == syscall.SIGINT || sig == syscall.SIGTERM

	gracefulCh := make(chan struct{})
	go func() {
		if err := r.Shutdown(graceful); err != nil {
			return
		}
		close(gracefulCh)
	}()

	select {
	case <-sigCh:
		return 1
	case <-time.After(gracefulTimeout):
		return 1
	case <-gracefulCh:
		return 0
	}
}

func init() {
	cmd := newServerCmd()
	cmd.Flags().StringVarP(
		&flagConfPath,
		"config",
		"c",
		"",
		"Config path",
	)
	cmd.Flags().StringVarP(
		&flagLogLevel,
		"log-level",
		"l",
		"info",
		"Log level: debug, info, warn, error, panic, fatal",
	)
	cmd.Flags().IntVar(
		&conf.RPC.Port,
		"rpc-port",
		server.DefaultRPCPort,
		"RPC port",
	)
	cmd.Flags().StringVar(
		&conf.RPC.CertFile,
		"rpc-cert-file",
		"",
		"RPC certification file's path",
	)
	cmd.Flags().StringVar(
		&conf.RPC.KeyFile,
		"rpc-key-file",
		"",
		"RPC key file's path",
	)
	cmd.Flags().DurationVar(
		&rpcReadHeaderTimeout,
		"rpc-read-header-timeout",
		server.DefaultRPCReadHeaderTimeout,
		"Maximum duration for reading request headers (Slowloris protection)",
	)
	cmd.Flags().DurationVar(
		&rpcIdleTimeout,
		"rpc-idle-timeout",
		server.DefaultRPCIdleTimeout,
		"Maximum duration to wait for the next request on idle keep-alive connections. "+
			"Should exceed the idle timeout of any fronting load balancer.",
	)
	cmd.Flags().IntVar(
		&conf.Profiling.Port,
		"profiling-port",
		server.DefaultProfilingPort,
		"Profiling port",
	)
	cmd.Flags().BoolVar(
		&pprofEnabled,
		"pprof-enabled",
		false,
		"Enable runtime profiling data via HTTP server.",
	)

	cmd.Flags().DurationVar(
		&adminTokenDuration,
		"backend-admin-token-duration",
		server.DefaultAdminTokenDuration,
		"The duration of the admin authentication token.",
	)
	cmd.Flags().StringVar(
		&authGitHubClientID,
		"auth-github-client-id",
		"",
		"GitHub OAuth Client ID",
	)
	cmd.Flags().StringVar(
		&authGitHubClientSecret,
		"auth-github-client-secret",
		"",
		"GitHub OAuth Client Secret. If empty, it is read from "+
			GitHubClientSecretEnv+", which keeps it off the command line.",
	)
	cmd.Flags().StringVar(
		&authGitHubRedirectURL,
		"auth-github-redirect-url",
		"http://localhost:8080/auth/github/callback",
		"GitHub OAuth callback URL",
	)
	cmd.Flags().StringVar(
		&authGitHubCallbackRedirectURL,
		"auth-github-callback-redirect-url",
		"http://localhost:5173/dashboard",
		"GitHub OAuth callback redirect URL",
	)
	cmd.Flags().StringVar(
		&authGitHubUserURL,
		"auth-github-user-url",
		server.DefaultGitHubUserURL,
		"GitHub User API URL",
	)
	cmd.Flags().StringVar(
		&authGitHubAuthURL,
		"auth-github-auth-url",
		server.DefaultGitHubAuthURL,
		"GitHub OAuth2 authorization URL",
	)
	cmd.Flags().StringVar(
		&authGitHubTokenURL,
		"auth-github-token-url",
		server.DefaultGitHubTokenURL,
		"GitHub OAuth2 token URL",
	)
	cmd.Flags().StringVar(
		&authGitHubDeviceAuthURL,
		"auth-github-device-auth-url",
		server.DefaultGitHubDeviceAuthURL,
		"GitHub OAuth2 device authorization URL",
	)
	cmd.Flags().StringVar(
		&authExternalProvidersFile,
		"auth-external-providers-file",
		"",
		"YAML file listing the external login providers of the dashboard. "+
			"See Auth.ExternalProviders in server/config.sample.yml",
	)

	cmd.Flags().DurationVar(
		&housekeepingInterval,
		"housekeeping-interval",
		server.DefaultHousekeepingInterval,
		"housekeeping interval between housekeeping runs",
	)
	cmd.Flags().IntVar(
		&conf.Housekeeping.CandidatesLimit,
		"housekeeping-candidates-limit",
		server.DefaultHousekeepingCandidatesLimit,
		"candidates limit for a single housekeeping run",
	)
	cmd.Flags().IntVar(
		&conf.Housekeeping.DeactivateConcurrency,
		"housekeeping-deactivate-concurrency",
		server.DefaultHousekeepingDeactivateConcurrency,
		"max concurrent client deactivations within a single housekeeping cycle (0 or 1 = sequential)",
	)
	cmd.Flags().IntVar(
		&conf.Housekeeping.CompactionMinChanges,
		"housekeeping-compaction-min-changes",
		server.DefaultHousekeepingCompactionMinChanges,
		"minimum number of changes to compact a document for housekeeping run",
	)
	cmd.Flags().DurationVar(
		&housekeepingProjectStatsRefreshInterval,
		"housekeeping-project-stats-refresh-interval",
		server.DefaultProjectStatsRefreshInterval,
		`Project-stats refresh interval. Set to "0s" to disable the project-stats refresh task.`,
	)
	cmd.Flags().StringVar(
		&mongoConnectionURI,
		"mongo-connection-uri",
		"",
		"MongoDB's connection URI. If empty, it is read from "+
			MongoConnectionURIEnv+", which keeps the database password off "+
			"the command line.",
	)
	cmd.Flags().DurationVar(
		&mongoConnectionTimeout,
		"mongo-connection-timeout",
		server.DefaultMongoConnectionTimeout,
		"Mongo DB's connection timeout",
	)
	cmd.Flags().StringVar(
		&mongoYorkieDatabase,
		"mongo-yorkie-database",
		server.DefaultMongoYorkieDatabase,
		"Yorkie's database name in MongoDB",
	)
	cmd.Flags().DurationVar(
		&mongoPingTimeout,
		"mongo-ping-timeout",
		server.DefaultMongoPingTimeout,
		"Mongo DB's ping timeout",
	)
	cmd.Flags().BoolVar(
		&mongoMonitoringEnabled,
		"mongo-monitoring-enabled",
		false,
		"Enable MongoDB query monitoring",
	)
	cmd.Flags().StringVar(
		&mongoMonitoringSlowQueryThreshold,
		"mongo-monitoring-slow-query-threshold",
		"100ms",
		"Threshold for logging slow MongoDB queries (e.g. '100ms', '1s')",
	)
	cmd.Flags().BoolVar(
		&mongoCacheStatsEnabled,
		"mongo-cache-stats-enabled",
		false,
		"Enable MongoDB cache statistics logging",
	)
	cmd.Flags().IntVar(
		&mongoProjectCacheSize,
		"mongo-project-cache-size",
		server.DefaultProjectCacheSize,
		"MongoDB project cache size",
	)
	cmd.Flags().DurationVar(
		&mongoProjectCacheTTL,
		"mongo-project-cache-ttl",
		server.DefaultProjectCacheTTL,
		"TTL for MongoDB project cache (e.g. '5m', '60s'). Must be at least 100ms.",
	)
	cmd.Flags().IntVar(
		&mongoClientCacheSize,
		"mongo-client-cache-size",
		server.DefaultMongoClientCacheSize,
		"MongoDB client cache size",
	)
	cmd.Flags().IntVar(
		&mongoDocCacheSize,
		"mongo-doc-cache-size",
		server.DefaultMongoDocCacheSize,
		"MongoDB document cache size",
	)
	cmd.Flags().IntVar(
		&mongoChangeCacheSize,
		"mongo-change-cache-size",
		server.DefaultMongoChangeCacheSize,
		"MongoDB change cache size",
	)
	cmd.Flags().IntVar(
		&mongoVectorCacheSize,
		"mongo-vector-cache-size",
		server.DefaultMongoVectorCacheSize,
		"MongoDB version vector cache size",
	)
	cmd.Flags().DurationVar(
		&mongoCacheStatsInterval,
		"mongo-cache-stats-interval",
		30*time.Second,
		"Interval for logging MongoDB cache statistics (e.g. '30s', '1m')",
	)
	cmd.Flags().StringVar(
		&conf.Backend.AdminUser,
		"backend-admin-user",
		server.DefaultAdminUser,
		"The name of the default admin user, who has full permissions.",
	)
	cmd.Flags().StringVar(
		&conf.Backend.AdminPassword,
		"backend-admin-password",
		server.DefaultAdminPassword,
		"The password of the default admin.",
	)
	cmd.Flags().StringVar(
		&conf.Backend.SecretKey,
		"backend-secret-key",
		"",
		"The secret key for signing authentication tokens for admin users. "+
			"If empty, it is read from "+server.SecretKeyEnv+", which keeps it "+
			"off the command line; if that is unset too, a random key is "+
			"generated at startup, so tokens do not survive a restart. Set the "+
			"same key on every node of a cluster, at least 32 characters. "+
			"Given but blank, it is an error; a blank SecretKey in a config "+
			"file means unset.",
	)

	cmd.Flags().BoolVar(
		&conf.Backend.UseDefaultProject,
		"backend-use-default-project",
		server.DefaultUseDefaultProject,
		"Whether to use the default project. Even if public key is not provided from the client, "+
			"the default project will be used for the request.",
	)
	cmd.Flags().BoolVar(
		&conf.Backend.SnapshotDisableGC,
		"backend-snapshot-disable-gc",
		server.DefaultSnapshotDisableGC,
		"Whether to disable garbage collection of cached documents and of the snapshots sent to clients.",
	)
	cmd.Flags().IntVar(
		&conf.Backend.SnapshotCacheSize,
		"snapshot-cache-size",
		server.DefaultSnapshotCacheSize,
		"The cache size of the snapshots.",
	)
	cmd.Flags().IntVar(
		&conf.Backend.PresenceBaseCacheSize,
		"presence-base-cache-size",
		server.DefaultPresenceBaseCacheSize,
		"The number of (document, client) presences kept to fold presence patches.",
	)
	cmd.Flags().BoolVar(
		&conf.Backend.EnableWebhookValidation,
		"backend-enable-webhook-validation",
		false,
		"Whether to enable webhook URL validation to prevent SSRF attacks.",
	)
	cmd.Flags().IntVar(
		&conf.Backend.AuthWebhookCacheSize,
		"auth-webhook-cache-size",
		server.DefaultAuthWebhookCacheSize,
		"The cache size of the authorization webhook.",
	)
	cmd.Flags().BoolVar(
		&conf.Backend.AuthWebhookCacheDisabled,
		"auth-webhook-cache-disabled",
		false,
		"Disable the authorization webhook response cache server-wide. "+
			"Every protected RPC then calls the webhook.",
	)
	cmd.Flags().DurationVar(
		&authWebhookCacheTTL,
		"auth-webhook-cache-auth-ttl",
		server.DefaultAuthWebhookCacheTTL,
		"TTL value to set when caching authorization webhook response. Must be at least 100ms.",
	)
	cmd.Flags().StringVar(
		&conf.Backend.Hostname,
		"hostname",
		server.DefaultHostname,
		"Yorkie Server Hostname",
	)
	cmd.Flags().StringVar(
		&conf.Backend.GatewayAddr,
		"backend-gateway-addr",
		server.DefaultGatewayAddr,
		"Gateway address",
	)
	cmd.Flags().StringVar(
		&conf.Backend.RPCAddr,
		"backend-rpc-addr",
		server.DefaultBackendRPCAddr,
		"Backend RPC address",
	)
	cmd.Flags().StringVar(
		&kafkaAddresses,
		"kafka-addresses",
		"",
		"Comma-separated list of Kafka addresses (e.g., localhost:9092,localhost:9093)",
	)
	cmd.Flags().StringVar(
		&kafkaUserEventsTopic,
		"kafka-user-events-topic",
		server.DefaultKafkaUserEventsTopic,
		"Kafka topic name to publish user events",
	)
	cmd.Flags().StringVar(
		&kafkaDocumentEventsTopic,
		"kafka-document-events-topic",
		server.DefaultKafkaDocumentEventsTopic,
		"Kafka topic name to publish document events",
	)
	cmd.Flags().StringVar(
		&kafkaClientEventsTopic,
		"kafka-client-events-topic",
		server.DefaultKafkaClientEventsTopic,
		"Kafka topic name to publish client events",
	)
	cmd.Flags().StringVar(
		&kafkaChannelEventsTopic,
		"kafka-channel-events-topic",
		server.DefaultKafkaChannelEventsTopic,
		"Kafka topic name to publish channel events",
	)
	cmd.Flags().StringVar(
		&kafkaSessionEventsTopic,
		"kafka-session-events-topic",
		server.DefaultKafkaSessionEventsTopic,
		"Kafka topic name to publish session events",
	)
	cmd.Flags().DurationVar(
		&kafkaWriteTimeout,
		"kafka-write-timeout",
		server.DefaultKafkaWriteTimeout,
		"Timeout for writing messages to Kafka",
	)
	cmd.Flags().StringVar(
		&starRocksDSN,
		"starrocks-dsn",
		"",
		"StarRocks DSN for the analytics",
	)
	cmd.Flags().BoolVar(
		&starRocksSummaryEnabled,
		"starrocks-summary-enabled",
		false,
		"Serve project-stats history from the decoupled daily HLL summary tables "+
			"(dual read). Enable only after the summary tables are backfilled and validated.",
	)
	cmd.Flags().DurationVar(
		&channelSessionTTL,
		"channel-session-ttl",
		server.DefaultChannelSessionTTL,
		"The TTL value for channel sessions.",
	)
	cmd.Flags().DurationVar(
		&channelSessionCleanupInterval,
		"channel-session-cleanup-interval",
		server.DefaultChannelSessionCleanupInterval,
		"The interval for running cleanup of expired channel sessions.",
	)
	cmd.Flags().DurationVar(
		&channelBatchWindow,
		"channel-batch-window",
		server.DefaultChannelBatchWindow,
		"The default batch window for channel events, within [0s, 1s]: an event on "+
			"an idle channel goes out at once, a busy channel at most once per window. "+
			"A project may set its own.",
	)
	cmd.Flags().DurationVar(
		&watchHeartbeatIntervalMin,
		"backend-watch-heartbeat-interval-min",
		server.DefaultWatchHeartbeatIntervalMin,
		"The shortest heartbeat interval the server will serve on an idle Watch "+
			"stream. A client asking for less is clamped up to this.",
	)
	cmd.Flags().DurationVar(
		&watchHeartbeatIntervalMax,
		"backend-watch-heartbeat-interval-max",
		server.DefaultWatchHeartbeatIntervalMax,
		"The longest heartbeat interval the server will serve on an idle Watch "+
			"stream. 0 turns the heartbeat off server-wide, whatever clients ask for.",
	)
	cmd.Flags().DurationVar(
		&watchHeartbeatInterval,
		"backend-watch-heartbeat-interval",
		server.DefaultWatchHeartbeatInterval,
		"Deprecated and ignored: each client now asks for its own heartbeat "+
			"interval within --backend-watch-heartbeat-interval-min/-max.",
	)
	if err := cmd.Flags().MarkDeprecated(
		"backend-watch-heartbeat-interval",
		"it is ignored; use --backend-watch-heartbeat-interval-min/-max "+
			"(a 0 maximum turns heartbeats off)",
	); err != nil {
		panic(err)
	}
	cmd.Flags().DurationVar(
		&channelSessionCountCacheTTL,
		"channel-session-count-cache-ttl",
		server.DefaultChannelSessionCountCacheTTL,
		"The TTL value for channel session count cache. Must be at least 100ms.",
	)
	cmd.Flags().IntVar(
		&channelSessionCountCacheSize,
		"channel-session-count-cache-size",
		server.DefaultChannelSessionCountCacheSize,
		"The cache size of the channel session count.",
	)
	cmd.Flags().DurationVar(
		&clusterRPCTimeout,
		"cluster-rpc-timeout",
		server.DefaultClusterRPCTimeout,
		"The timeout for individual cluster RPC calls.",
	)
	cmd.Flags().DurationVar(
		&clusterClientTimeout,
		"cluster-client-timeout",
		server.DefaultClusterClientTimeout,
		"The hard limit for the entire HTTP request lifecycle of cluster communication.",
	)
	cmd.Flags().IntVar(
		&clusterClientPoolSize,
		"cluster-client-pool-size",
		server.DefaultClusterClientPoolSize,
		"The number of connections per host in the cluster client pool.",
	)
	cmd.Flags().IntVar(
		&maxConcurrentClusterRPCs,
		"max-concurrent-cluster-rpcs",
		server.DefaultMaxConcurrentClusterRPCs,
		"The maximum number of concurrent cluster RPC calls across the server.",
	)
	cmd.Flags().IntVar(
		&maxConcurrentGetDocumentsRPCs,
		"max-concurrent-get-documents-rpcs",
		server.DefaultMaxConcurrentGetDocumentsRPCs,
		"The maximum number of concurrent cluster RPC calls of one GetDocuments request.",
	)
	cmd.Flags().IntVar(
		&maxGetDocumentsKeys,
		"max-get-documents-keys",
		server.DefaultMaxGetDocumentsKeys,
		"The maximum number of document keys of one GetDocuments request with the root or presences.",
	)
	cmd.Flags().StringVar(
		&conf.Backend.ClusterSecret,
		"cluster-secret",
		"",
		"The shared secret for authenticating cluster RPC calls. If empty, it "+
			"is read from "+ClusterSecretEnv+", which keeps it off the command "+
			"line; if that is unset too, all requests are allowed, so set one "+
			"in production.",
	)
	rootCmd.AddCommand(cmd)
}

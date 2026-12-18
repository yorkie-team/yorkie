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

// Package prometheus provides a Prometheus metrics exporter.
package prometheus

import (
	"fmt"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/api/types/events"
	"github.com/yorkie-team/yorkie/internal/version"
	"github.com/yorkie-team/yorkie/pkg/cache"
)

const (
	namespace         = "yorkie"
	sdkTypeLabel      = "sdk_type"
	sdkVersionLabel   = "sdk_version"
	methodLabel       = "grpc_method"
	projectIDLabel    = "project_id"
	projectNameLabel  = "project_name"
	hostnameLabel     = "hostname"
	taskTypeLabel     = "task_type"
	docEventTypeLabel = "doc_event_type"
	channelKeyLabel   = "channel_key"
	cacheLabel        = "cache"
)

var (
	// emptyProject is used when the project is not specified.
	emptyProject = &types.Project{
		Name: "",
		ID:   types.ID(""),
	}
)

// Metrics manages the metric information that Yorkie is trying to measure.
type Metrics struct {
	registry *prometheus.Registry

	serverVersion                *prometheus.GaugeVec
	serverHandledCounter         *prometheus.CounterVec
	serverHandledResponseSeconds *prometheus.HistogramVec

	pushPullResponseSeconds         prometheus.Histogram
	pushPullReceivedChangesTotal    *prometheus.CounterVec
	pushPullSentChangesTotal        *prometheus.CounterVec
	pushPullReceivedOperationsTotal *prometheus.CounterVec
	pushPullSentOperationsTotal     *prometheus.CounterVec
	pushPullErrorsTotal             *prometheus.CounterVec
	pushPullSnapshotDurationSeconds prometheus.Histogram
	pushPullSnapshotBytesTotal      *prometheus.CounterVec
	snapshotRebuildsTotal           *prometheus.CounterVec

	backgroundGoroutinesTotal *prometheus.GaugeVec

	watchDocumentConnectionsTotal       *prometheus.GaugeVec
	watchDocumentEventsTotal            *prometheus.CounterVec
	watchDocumentEventPayloadBytesTotal *prometheus.CounterVec

	channelTotal         *prometheus.GaugeVec
	channelSessionsTotal *prometheus.GaugeVec
	channelSessionsTopN  *prometheus.GaugeVec

	userAgentTotal *prometheus.CounterVec
}

// NewMetrics creates a new instance of Metrics.
func NewMetrics() (*Metrics, error) {
	reg := prometheus.NewRegistry()

	if err := reg.Register(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{})); err != nil {
		return nil, fmt.Errorf("register process collector: %w", err)
	}
	if err := reg.Register(collectors.NewGoCollector()); err != nil {
		return nil, fmt.Errorf("register go collector: %w", err)
	}

	metrics := &Metrics{
		registry: reg,
		serverVersion: promauto.With(reg).NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: "server",
			Name:      "version",
			Help:      "Which version is running. 1 for 'server_version' label with current version.",
		}, []string{"server_version"}),
		serverHandledCounter: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: "rpc",
			Name:      "server_handled_total",
			Help:      "Total number of RPCs completed on the server, regardless of success or failure.",
		}, []string{"rpc_type", "rpc_service", "rpc_method", "rpc_code", hostnameLabel}),
		serverHandledResponseSeconds: promauto.With(reg).NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Subsystem: "rpc",
			Name:      "server_handled_response_seconds",
			Help:      "The response time of RPCs completed on the server.",
		}, []string{"rpc_type", "rpc_service", "rpc_method", "rpc_code", hostnameLabel}),
		pushPullResponseSeconds: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Subsystem: "pushpull",
			Name:      "response_seconds",
			Help:      "The response time of PushPull.",
		}),
		pushPullReceivedChangesTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: "pushpull",
			Name:      "received_changes_total",
			Help:      "The total count of changes included in request packs in PushPull.",
		}, []string{
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
		}),
		pushPullSentChangesTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: "pushpull",
			Name:      "sent_changes_total",
			Help:      "The total count of changes included in response packs in PushPull.",
		}, []string{
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
		}),
		pushPullReceivedOperationsTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: "pushpull",
			Name:      "received_operations_total",
			Help:      "The total count of operations included in request packs in PushPull.",
		}, []string{
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
		}),
		pushPullSentOperationsTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: "pushpull",
			Name:      "sent_operations_total",
			Help:      "The total count of operations included in response packs in PushPull.",
		}, []string{
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
		}),
		pushPullErrorsTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: "pushpull",
			Name:      "errors_total",
			Help:      "The total count of errors in PushPull.",
		}, []string{
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
		}),
		pushPullSnapshotDurationSeconds: promauto.With(reg).NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Subsystem: "pushpull",
			Name:      "snapshot_duration_seconds",
			Help:      "The creation time of snapshot for response packs in PushPull.",
		}),
		pushPullSnapshotBytesTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: "pushpull",
			Name:      "snapshot_bytes_total",
			Help:      "The total bytes of snapshots for response packs in PushPull.",
		}, []string{
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
		}),
		snapshotRebuildsTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: "snapshot",
			Name:      "rebuilds_total",
			Help: "The total count of documents whose cached or stored base was dropped, " +
				"by reason: cache, collected, stored or mismatch.",
		}, []string{"reason"}),
		backgroundGoroutinesTotal: promauto.With(reg).NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: "background",
			Name:      "goroutines_total",
			Help:      "The total number of goroutines attached by a particular background task.",
		}, []string{taskTypeLabel}),
		watchDocumentConnectionsTotal: promauto.With(reg).NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: "stream",
			Name:      "watch_document_stream_connections_total",
			Help:      "The total number of document watch stream connections.",
		}, []string{
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
		}),
		userAgentTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: "user_agent",
			Name:      "total",
			Help:      "description",
		}, []string{
			sdkTypeLabel,
			sdkVersionLabel,
			methodLabel,
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
		}),
		watchDocumentEventsTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: "stream",
			Name:      "watch_document_events_total",
			Help:      "The total number of events in document watch stream connections.",
		}, []string{
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
			docEventTypeLabel,
		}),
		watchDocumentEventPayloadBytesTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Subsystem: "stream",
			Name:      "watch_document_event_payload_bytes_total",
			Help:      "The total bytes of event payloads in document watch stream connections.",
		}, []string{
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
			docEventTypeLabel,
		}),
		channelTotal: promauto.With(reg).NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: "channel",
			Name:      "total",
			Help:      "The total number of channels.",
		}, []string{
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
		}),
		channelSessionsTotal: promauto.With(reg).NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: "channel",
			Name:      "sessions_total",
			Help:      "The total number of sessions in channel.",
		}, []string{
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
		}),
		channelSessionsTopN: promauto.With(reg).NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace,
			Subsystem: "channel",
			Name:      "sessions_top_n",
			Help:      "The top N channels by session count.",
		}, []string{
			channelKeyLabel,
			projectIDLabel,
			projectNameLabel,
			hostnameLabel,
		}),
	}

	metrics.serverVersion.With(prometheus.Labels{
		"server_version": version.Version,
	}).Set(1)

	return metrics, nil
}

// ObservePushPullResponseSeconds adds an observation for response time of
// PushPull.
func (m *Metrics) ObservePushPullResponseSeconds(seconds float64) {
	m.pushPullResponseSeconds.Observe(seconds)
}

// AddPushPullReceivedChanges sets the number of changes
// included in the request pack of PushPull.
func (m *Metrics) AddPushPullReceivedChanges(hostname string, project *types.Project, count int) {
	m.pushPullReceivedChangesTotal.With(prometheus.Labels{
		projectIDLabel:   project.ID.String(),
		projectNameLabel: project.Name,
		hostnameLabel:    hostname,
	}).Add(float64(count))
}

// AddPushPullSentChanges adds the number of changes
// included in the response pack of PushPull.
func (m *Metrics) AddPushPullSentChanges(hostname string, project *types.Project, count int) {
	m.pushPullSentChangesTotal.With(prometheus.Labels{
		projectIDLabel:   project.ID.String(),
		projectNameLabel: project.Name,
		hostnameLabel:    hostname,
	}).Add(float64(count))
}

// AddPushPullReceivedOperations sets the number of operations
// included in the request pack of PushPull.
func (m *Metrics) AddPushPullReceivedOperations(hostname string, project *types.Project, count int) {
	m.pushPullReceivedOperationsTotal.With(prometheus.Labels{
		projectIDLabel:   project.ID.String(),
		projectNameLabel: project.Name,
		hostnameLabel:    hostname,
	}).Add(float64(count))
}

// AddPushPullSentOperations adds the number of operations
// included in the response pack of PushPull.
func (m *Metrics) AddPushPullSentOperations(hostname string, project *types.Project, count int) {
	m.pushPullSentOperationsTotal.With(prometheus.Labels{
		projectIDLabel:   project.ID.String(),
		projectNameLabel: project.Name,
		hostnameLabel:    hostname,
	}).Add(float64(count))
}

// AddPushPullErrors adds the number of errors in PushPull.
func (m *Metrics) AddPushPullErrors(hostname string, project *types.Project, count int) {
	m.pushPullErrorsTotal.With(prometheus.Labels{
		projectIDLabel:   project.ID.String(),
		projectNameLabel: project.Name,
		hostnameLabel:    hostname,
	}).Add(float64(count))
}

// ObservePushPullSnapshotDurationSeconds adds an observation
// for creating snapshot for the response pack.
func (m *Metrics) ObservePushPullSnapshotDurationSeconds(seconds float64) {
	m.pushPullSnapshotDurationSeconds.Observe(seconds)
}

// The reasons AddSnapshotRebuild counts.
const (
	// SnapshotRebuildCache is a cached document that could not be copied, or on
	// which a stored change failed.
	SnapshotRebuildCache = "cache"
	// SnapshotRebuildCollected is a stored change that named what the cached
	// document collected: an undo that restores collected content, or an array
	// edit of an SDK before v0.7.34 that names a collected slot. It is
	// expected, not a fault.
	SnapshotRebuildCollected = "collected"
	// SnapshotRebuildStored is a stored change that failed on a stored snapshot.
	SnapshotRebuildStored = "stored"
	// SnapshotRebuildMismatch is a cached document that differed from the stored changes.
	SnapshotRebuildMismatch = "mismatch"
)

// AddSnapshotRebuild counts a document whose base was dropped for the reason.
func (m *Metrics) AddSnapshotRebuild(reason string) {
	m.snapshotRebuildsTotal.With(prometheus.Labels{"reason": reason}).Inc()
}

// AddPushPullSnapshotBytes adds the snapshot byte size of response pack.
func (m *Metrics) AddPushPullSnapshotBytes(hostname string, project *types.Project, bytes int) {
	m.pushPullSnapshotBytesTotal.With(prometheus.Labels{
		projectIDLabel:   project.ID.String(),
		projectNameLabel: project.Name,
		hostnameLabel:    hostname,
	}).Add(float64(bytes))
}

// AddUserAgent adds the number of user agent.
func (m *Metrics) AddUserAgent(
	hostname string,
	project *types.Project,
	sdkType, sdkVersion string,
	methodName string,
) {
	m.userAgentTotal.With(prometheus.Labels{
		sdkTypeLabel:     sdkType,
		sdkVersionLabel:  sdkVersion,
		methodLabel:      methodName,
		projectIDLabel:   project.ID.String(),
		projectNameLabel: project.Name,
		hostnameLabel:    hostname,
	}).Inc()
}

// AddUserAgentWithEmptyProject adds the number of user agent with empty project.
func (m *Metrics) AddUserAgentWithEmptyProject(hostname string, sdkType, sdkVersion, methodName string) {
	m.AddUserAgent(hostname, emptyProject, sdkType, sdkVersion, methodName)
}

// AddServerHandledCounter adds the number of RPCs completed on the server.
func (m *Metrics) AddServerHandledCounter(
	rpcType,
	rpcService,
	rpcMethod,
	rpcCode string,
	hostname string,
) {
	m.serverHandledCounter.With(prometheus.Labels{
		"rpc_type":    rpcType,
		"rpc_service": rpcService,
		"rpc_method":  rpcMethod,
		"rpc_code":    rpcCode,
		hostnameLabel: hostname,
	}).Inc()
}

// ObserveServerHandledResponseSeconds adds an observation for response time of RPCs completed on the server.
func (m *Metrics) ObserveServerHandledResponseSeconds(
	rpcType,
	rpcService,
	rpcMethod,
	rpcCode,
	hostname string,
	seconds float64,
) {
	m.serverHandledResponseSeconds.With(prometheus.Labels{
		"rpc_type":    rpcType,
		"rpc_service": rpcService,
		"rpc_method":  rpcMethod,
		"rpc_code":    rpcCode,
		hostnameLabel: hostname,
	}).Observe(seconds)
}

// AddBackgroundGoroutines adds the number of goroutines attached by a particular background task.
func (m *Metrics) AddBackgroundGoroutines(taskType string) {
	m.backgroundGoroutinesTotal.With(prometheus.Labels{
		taskTypeLabel: taskType,
	}).Inc()
}

// RemoveBackgroundGoroutines removes the number of goroutines attached by a particular background task.
func (m *Metrics) RemoveBackgroundGoroutines(taskType string) {
	m.backgroundGoroutinesTotal.With(prometheus.Labels{
		taskTypeLabel: taskType,
	}).Dec()
}

// AddWatchDocumentConnections adds the number of document watch stream connection.
func (m *Metrics) AddWatchDocumentConnections(hostname string, project *types.Project) {
	m.watchDocumentConnectionsTotal.With(prometheus.Labels{
		projectIDLabel:   project.ID.String(),
		projectNameLabel: project.Name,
		hostnameLabel:    hostname,
	}).Inc()
}

// RemoveWatchDocumentConnections removes the number of document watch stream connection.
func (m *Metrics) RemoveWatchDocumentConnections(hostname string, project *types.Project) {
	m.watchDocumentConnectionsTotal.With(prometheus.Labels{
		projectIDLabel:   project.ID.String(),
		projectNameLabel: project.Name,
		hostnameLabel:    hostname,
	}).Dec()
}

// AddWatchDocumentEvents adds the number of events in document watch stream connections.
func (m *Metrics) AddWatchDocumentEvents(hostname string, project *types.Project, docEventType events.DocEventType) {
	m.watchDocumentEventsTotal.With(prometheus.Labels{
		projectIDLabel:    project.ID.String(),
		projectNameLabel:  project.Name,
		hostnameLabel:     hostname,
		docEventTypeLabel: string(docEventType),
	}).Inc()
}

// AddWatchDocumentEventPayloadBytes adds the bytes of event payload in document watch stream connections.
func (m *Metrics) AddWatchDocumentEventPayloadBytes(hostname string, project *types.Project,
	docEventType events.DocEventType, bytes int) {
	m.watchDocumentEventsTotal.With(prometheus.Labels{
		projectIDLabel:    project.ID.String(),
		projectNameLabel:  project.Name,
		hostnameLabel:     hostname,
		docEventTypeLabel: string(docEventType),
	}).Inc()

	m.watchDocumentEventPayloadBytesTotal.With(prometheus.Labels{
		projectIDLabel:    project.ID.String(),
		projectNameLabel:  project.Name,
		hostnameLabel:     hostname,
		docEventTypeLabel: string(docEventType),
	}).Add(float64(bytes))
}

// SetChannelTotal adds the number of channels.
func (m *Metrics) SetChannelTotal(hostname string, projectID types.ID, projectName string, count int) {
	m.channelTotal.With(prometheus.Labels{
		projectIDLabel:   projectID.String(),
		projectNameLabel: projectName,
		hostnameLabel:    hostname,
	}).Set(float64(count))
}

// ResetChannelTotal resets the number of channels.
func (m *Metrics) ResetChannelTotal() {
	m.channelTotal.Reset()
}

// SetChannelSessionsTotal adds the number of sessions in channel.
func (m *Metrics) SetChannelSessionsTotal(hostname string, projectID types.ID, projectName string, count int) {
	m.channelSessionsTotal.With(prometheus.Labels{
		projectIDLabel:   projectID.String(),
		projectNameLabel: projectName,
		hostnameLabel:    hostname,
	}).Set(float64(count))
}

// ResetChannelSessionsTotal resets the number of sessions in channel.
func (m *Metrics) ResetChannelSessionsTotal() {
	m.channelSessionsTotal.Reset()
}

// SetChannelSessionsTopN adds the top N channels by session count.
func (m *Metrics) SetChannelSessionsTopN(
	hostname string,
	projectID types.ID,
	projectName string,
	channelKey string,
	count int,
) {
	m.channelSessionsTopN.With(prometheus.Labels{
		channelKeyLabel:  channelKey,
		projectIDLabel:   projectID.String(),
		projectNameLabel: projectName,
		hostnameLabel:    hostname,
	}).Set(float64(count))
}

// ResetChannelSessionsTopN resets the top N channels by session count.
func (m *Metrics) ResetChannelSessionsTopN() {
	m.channelSessionsTopN.Reset()
}

// RegisterCaches registers the given caches so that their hit/miss statistics
// are reported on scrape.
//
// Every cache goes in one call: a second call builds a collector describing the
// same metrics and is rejected, so a caller that registers caches built later
// in startup must gather them into the same call rather than adding a second.
//
// It also returns an error if two caches share a name. The name is the metric's
// only distinguishing label, so a collision would make every scrape of /metrics
// fail, not just the cache metrics.
func (m *Metrics) RegisterCaches(hostname string, caches ...cache.StatsProvider) error {
	names := make(map[string]struct{}, len(caches))
	for _, c := range caches {
		name := c.Name()
		if _, ok := names[name]; ok {
			return fmt.Errorf("register cache collector: duplicate cache name %q", name)
		}
		names[name] = struct{}{}
	}

	if err := m.registry.Register(newCacheCollector(hostname, caches)); err != nil {
		return fmt.Errorf("register cache collector: %w", err)
	}

	return nil
}

// Registry returns the registry of this metrics.
func (m *Metrics) Registry() *prometheus.Registry {
	return m.registry
}

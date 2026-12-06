/*
 * Copyright 2025 The Yorkie Authors. All rights reserved.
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

package interceptors

import (
	"context"
	"time"

	"go.uber.org/zap"

	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/server/logging"
	"github.com/yorkie-team/yorkie/server/projects"
	"github.com/yorkie-team/yorkie/server/rpc/connecthelper"
)

// maxLoggedDocKeys is the most document keys of one request that are logged.
const maxLoggedDocKeys = 5

// requestLogger returns the named logger for one request, carrying the
// project and the client and document the request names, so that a line
// logged while serving it can be traced back to its data. msg is nil for a
// streaming handler, whose message the interceptor does not see.
//
// The fields are attached lazily, so a request that logs nothing does not
// pay for encoding them.
func requestLogger(ctx context.Context, name string, msg any) logging.Logger {
	logger := logging.NewNamed(name)
	fields := requestFields(ctx, msg)
	if len(fields) == 0 {
		return logger
	}
	return logger.Desugar().WithLazy(fields...).Sugar()
}

// requestFields reads the project, client and document of the request
// through the generated getters, so a message without a field contributes
// nothing for it.
func requestFields(ctx context.Context, msg any) []zap.Field {
	var fields []zap.Field

	if projects.HasProject(ctx) {
		if project := projects.From(ctx); project != nil {
			fields = append(fields, zap.String("project", project.Name))
		}
	} else if m, ok := msg.(interface{ GetProject() *api.Project }); ok && m.GetProject() != nil {
		fields = append(fields, zap.String("project", m.GetProject().GetName()))
	}

	if m, ok := msg.(interface{ GetClientId() string }); ok && m.GetClientId() != "" {
		fields = append(fields, zap.String("client", m.GetClientId()))
	}
	if m, ok := msg.(interface{ GetDocumentId() string }); ok && m.GetDocumentId() != "" {
		fields = append(fields, zap.String("doc_id", m.GetDocumentId()))
	}

	// AttachDocument names its document only in the change pack.
	docKey := ""
	if m, ok := msg.(interface{ GetDocumentKey() string }); ok {
		docKey = m.GetDocumentKey()
	}
	if m, ok := msg.(interface{ GetChangePack() *api.ChangePack }); ok && docKey == "" {
		docKey = m.GetChangePack().GetDocumentKey()
	}
	if docKey != "" {
		fields = append(fields, zap.String("doc_key", docKey))
	}
	// A request may name any number of keys, and the field repeats on every
	// line logged under it, so past a few only the count is kept.
	if m, ok := msg.(interface{ GetDocumentKeys() []string }); ok && len(m.GetDocumentKeys()) > 0 {
		if keys := m.GetDocumentKeys(); len(keys) <= maxLoggedDocKeys {
			fields = append(fields, zap.Strings("doc_keys", keys))
		} else {
			fields = append(fields, zap.Int("doc_key_count", len(keys)))
		}
	}

	return fields
}

// logRPC logs RPC calls with appropriate level based on error.
// If err is nil, logs success at debug level. Otherwise logs error with level based on error type.
func logRPC(logger *zap.SugaredLogger, procedure string, duration time.Duration, err error, isStream bool) {
	prefix := "RPC"
	if isStream {
		prefix = "RPC : stream"
	}

	if err == nil {
		logger.Debugf("%s : %q %s", prefix, procedure, duration)
		return
	}

	template := "%s : %q %s => %q"
	args := []any{prefix, procedure, duration, err}

	// An auth webhook's denial carries its reason only as error metadata,
	// which reaches the client but not the log.
	if reason := errors.Metadata(err)["reason"]; reason != "" {
		template += " (reason: %q)"
		args = append(args, reason)
	}

	switch connecthelper.LogLevelOf(err) {
	case logging.Debug:
		logger.Debugf(template, args...)
	case logging.Info:
		logger.Infof(template, args...)
	case logging.Warn:
		logger.Warnf(template, args...)
	case logging.Error:
		logger.Errorf(template, args...)
	default:
		logger.Warnf(template, args...)
	}
}

// logRPCError logs RPC errors (wrapper for logRPC)
func logRPCError(logger *zap.SugaredLogger, procedure string, duration time.Duration, err error) {
	logRPC(logger, procedure, duration, err, false)
}

// logRPCStreamError logs RPC stream errors (wrapper for logRPC)
func logRPCStreamError(logger *zap.SugaredLogger, procedure string, duration time.Duration, err error) {
	logRPC(logger, procedure, duration, err, true)
}

// logRPCStreamSuccess logs successful streaming RPC calls (wrapper for logRPC)
func logRPCStreamSuccess(logger *zap.SugaredLogger, procedure string, duration time.Duration) {
	logRPC(logger, procedure, duration, nil, true)
}

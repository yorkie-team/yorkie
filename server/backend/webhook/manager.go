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

// Package webhook provides publishing events to project endpoint.
package webhook

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/limit"
	"github.com/yorkie-team/yorkie/pkg/webhook"
	"github.com/yorkie-team/yorkie/server/logging"
)

const (
	// TODO(window9u): Consider making this parameter configurable via CLI.
	expireInterval  = 100 * time.Millisecond
	throttleWindow  = 1 * time.Second
	debouncingTime  = 1 * time.Second
	expireBatchSize = 100
)

// Manager manages sending webhook events with rate limiting.
type Manager struct {
	limiter       *limit.Limiter[types.EventRefKey]
	webhookClient *webhook.Client[types.EventWebhookRequest, int]
}

// NewManager creates a new instance of Manager with the provided webhook client.
func NewManager(
	cli *webhook.Client[types.EventWebhookRequest, int],
) *Manager {
	return &Manager{
		limiter:       limit.NewLimiter[types.EventRefKey](expireBatchSize, expireInterval, throttleWindow, debouncingTime),
		webhookClient: cli,
	}
}

// Send dispatches a webhook event for the specified document and event reference key.
// It uses rate limiting to debounce multiple events within a short period.
func (m *Manager) Send(ctx context.Context, info types.EventWebhookInfo) error {
	callback := func() {
		if err := SendWebhook(
			ctx,
			m.webhookClient,
			info.EventRefKey.EventWebhookType,
			info.Attribute,
			info.Options,
		); err != nil {
			logging.From(ctx).Error(err)
		}
	}

	// If allowed immediately, invoke the callback.
	if allowed := m.limiter.Allow(info.EventRefKey, callback); allowed {
		return SendWebhook(ctx, m.webhookClient, info.EventRefKey.EventWebhookType, info.Attribute, info.Options)
	}
	return nil
}

// SendNow sends the given body right away, outside the per-(document, type)
// throttle and debounce of Send, so every call is delivered on its own. It
// signs and retries the same way Send does. A DocumentChangeEvent uses it:
// each event carries its own payload, which a debounce would drop.
func (m *Manager) SendNow(
	ctx context.Context,
	attr types.WebhookAttribute,
	body []byte,
	options webhook.Options,
) error {
	return sendBody(ctx, m.webhookClient, attr, body, options)
}

// Close closes the event webhook manager. This will wait for flushing remain debouncing events
func (m *Manager) Close() {
	m.limiter.Close()

	// NOTE(hackerwins): It is not good to close the webhook client here
	// because it is created from outside.
	m.webhookClient.Close()
}

// SendWebhook sends the webhook event using the provided client.
// It builds the request body and checks for a successful HTTP response.
func SendWebhook(
	ctx context.Context,
	cli *webhook.Client[types.EventWebhookRequest, int],
	event types.EventWebhookType,
	attr types.WebhookAttribute,
	options webhook.Options,
) error {
	body, err := types.NewRequestBody(attr.DocKey, event)
	if err != nil {
		return fmt.Errorf("create webhook request body: %w", err)
	}

	return sendBody(ctx, cli, attr, body, options)
}

// sendBody sends the given body, signed with the attribute's signing key, and
// checks for a successful HTTP response.
func sendBody(
	ctx context.Context,
	cli *webhook.Client[types.EventWebhookRequest, int],
	attr types.WebhookAttribute,
	body []byte,
	options webhook.Options,
) error {
	_, status, err := cli.Send(ctx, attr.URL, attr.SigningKey, body, options)
	if err != nil {
		return fmt.Errorf("send webhook event: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("webhook returned status %d: %w", status, webhook.ErrUnexpectedStatusCode)
	}
	return nil
}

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

package types

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/yorkie-team/yorkie/pkg/webhook"
)

// DateFormat defines the standard format used for timestamps.
const DateFormat = "2006-01-02T15:04:05.000Z"

// EventWebhookType represents event webhook type
type EventWebhookType string

const (
	// DocRootChanged is an event that indicates the document's content was modified.
	DocRootChanged EventWebhookType = "DocumentRootChanged"

	// DocChangeEvent is an app-defined event a client attached to a change,
	// delivered once for each event after the change is stored.
	DocChangeEvent EventWebhookType = "DocumentChangeEvent"
)

// IsValidEventType checks whether the given event type is valid.
func IsValidEventType(eventType string) bool {
	return eventType == string(DocRootChanged) || eventType == string(DocChangeEvent)
}

// EventWebhookAttribute represents metadata associated with a webhook event.
type EventWebhookAttribute struct {
	Key      string `json:"key"`
	IssuedAt string `json:"issuedAt"`
}

// EventWebhookRequest represents a webhook event request payload.
type EventWebhookRequest struct {
	Type       EventWebhookType      `json:"type"`
	Attributes EventWebhookAttribute `json:"attributes"`
}

// NewRequestBody builds the JSON request body for a webhook event.
func NewRequestBody(docKey string, event EventWebhookType) ([]byte, error) {
	req := EventWebhookRequest{
		Type: event,
		Attributes: EventWebhookAttribute{
			Key:      docKey,
			IssuedAt: time.Now().UTC().Format(DateFormat),
		},
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal event webhook request: %w", err)
	}
	return body, nil
}

// ChangeEventWebhookAttribute is the attributes of a DocumentChangeEvent
// webhook. It extends EventWebhookAttribute, so a receiver that reads only
// key and issuedAt keeps working.
type ChangeEventWebhookAttribute struct {
	Key       string `json:"key"`
	IssuedAt  string `json:"issuedAt"`
	ID        string `json:"id"`
	ServerSeq int64  `json:"serverSeq"`
	ClientSeq uint32 `json:"clientSeq"`
	Actor     string `json:"actor"`
	Subject   string `json:"subject,omitempty"`

	Event ChangeEventWebhookEvent `json:"event"`
}

// ChangeEventWebhookEvent is the app-defined event a DocumentChangeEvent
// webhook carries. Payload is embedded as JSON, not as a string.
type ChangeEventWebhookEvent struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// ChangeEventWebhookRequest is the body of a DocumentChangeEvent webhook.
type ChangeEventWebhookRequest struct {
	Type       EventWebhookType            `json:"type"`
	Attributes ChangeEventWebhookAttribute `json:"attributes"`
}

// ChangeEventID returns the id of the event at the given index of the change
// with the given actor and clientSeq: unique per event and stable across
// retries of the push, so a receiver can dedupe on it.
func ChangeEventID(docKey, actor string, clientSeq uint32, index int) string {
	return fmt.Sprintf("%s:%s:%d:%d", docKey, actor, clientSeq, index)
}

// NewChangeEventRequestBody builds the JSON body of a DocumentChangeEvent
// webhook. The payload must be valid JSON; the push path validates it before
// the change is stored.
func NewChangeEventRequestBody(
	docKey string,
	serverSeq int64,
	clientSeq uint32,
	actor, subject string,
	index int,
	eventType, payload string,
) ([]byte, error) {
	req := ChangeEventWebhookRequest{
		Type: DocChangeEvent,
		Attributes: ChangeEventWebhookAttribute{
			Key:       docKey,
			IssuedAt:  time.Now().UTC().Format(DateFormat),
			ID:        ChangeEventID(docKey, actor, clientSeq, index),
			ServerSeq: serverSeq,
			ClientSeq: clientSeq,
			Actor:     actor,
			Subject:   subject,
			Event: ChangeEventWebhookEvent{
				Type:    eventType,
				Payload: json.RawMessage(payload),
			},
		},
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal change event webhook request: %w", err)
	}
	return body, nil
}

// EventWebhookInfo holds the webhook EventRefKey and its associated Attribute.
type EventWebhookInfo struct {
	EventRefKey EventRefKey
	Attribute   WebhookAttribute
	Options     webhook.Options
}

// NewEventWebhookInfo initializes an EventWebhookInfo with the given parameters.
func NewEventWebhookInfo(
	docRefKey DocRefKey,
	event EventWebhookType,
	signingKey, url, docKey string,
	options webhook.Options,
) EventWebhookInfo {
	return EventWebhookInfo{
		EventRefKey: EventRefKey{
			DocRefKey:        docRefKey,
			EventWebhookType: event,
		},
		Attribute: WebhookAttribute{
			SigningKey: signingKey,
			URL:        url,
			DocKey:     docKey,
		},
		Options: options,
	}
}

// WebhookAttribute defines attributes necessary for webhook handling.
type WebhookAttribute struct {
	SigningKey string
	URL        string
	DocKey     string
}

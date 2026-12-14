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

package types

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/pkg/key"
)

// VerbType represents an action taken on the document.
type VerbType string

const (

	// Read represents the case of only reading the given document.
	Read VerbType = "r"

	// ReadWrite represents the case of reading and writing the given document.
	// A change pack is a ReadWrite when it carries any change, presence
	// included, or removes the document.
	ReadWrite VerbType = "rw"
)

var (
	// ErrInvalidWebhookRequest is returned when the given webhook request is not valid.
	ErrInvalidWebhookRequest = errors.InvalidArgument("invalid authorization webhook request")

	// ErrInvalidWebhookResponse is returned when the given webhook response is not valid.
	ErrInvalidWebhookResponse = errors.InvalidArgument("invalid authorization webhook response")
)

// Method represents a method name of RPC.
type Method string

// Belows are the names of RPCs.
const (
	ActivateClient   Method = "ActivateClient"
	DeactivateClient Method = "DeactivateClient"

	AttachDocument Method = "AttachDocument"
	DetachDocument Method = "DetachDocument"
	RemoveDocument Method = "RemoveDocument"
	PushPull       Method = "PushPull"
	Watch          Method = "Watch"
	WatchDocument  Method = "WatchDocument" // Deprecated: use Watch
	WatchChannel   Method = "WatchChannel"  // Deprecated: use Watch

	CreateRevision  Method = "CreateRevision"
	GetRevision     Method = "GetRevision"
	ListRevisions   Method = "ListRevisions"
	RestoreRevision Method = "RestoreRevision"

	AttachChannel  Method = "AttachChannel"
	DetachChannel  Method = "DetachChannel"
	RefreshChannel Method = "RefreshChannel"
	PeekChannel    Method = "PeekChannel"
	Broadcast      Method = "Broadcast"
)

// IsAuthMethod returns whether the given method can be used for authorization.
func IsAuthMethod(method string) bool {
	for _, m := range AuthMethods() {
		if method == string(m) {
			return true
		}
	}
	return false
}

// IsDeprecated returns whether the method is a deprecated alias kept only for
// backward compatibility. Enabling its replacement already covers it (see
// Project.RequireAuth).
func (m Method) IsDeprecated() bool {
	return m == WatchDocument || m == WatchChannel
}

// AuthMethods returns a slice of methods that can be used for authorization.
func AuthMethods() []Method {
	return []Method{
		ActivateClient,
		DeactivateClient,

		AttachDocument,
		DetachDocument,
		RemoveDocument,
		PushPull,
		Watch,
		WatchDocument,
		WatchChannel,

		CreateRevision,
		GetRevision,
		ListRevisions,
		RestoreRevision,

		AttachChannel,
		DetachChannel,
		RefreshChannel,
		PeekChannel,
		Broadcast,
	}
}

// AccessAttribute represents an access attribute.
type AccessAttribute struct {
	Key  string   `json:"key"`
	Verb VerbType `json:"verb"`

	// PresenceOnly reports whether the change pack of this request writes
	// presence and nothing else: it carries changes, none of them has an
	// operation, and the pack does not ask to remove the document. It is set
	// only for the methods that send a change pack (AttachDocument,
	// DetachDocument, RemoveDocument and PushPull) and is omitted otherwise,
	// so a webhook can tell a presence write, which Verb reports as
	// ReadWrite, from a document edit.
	//
	// It describes the pack the client sent, not every effect the request
	// has. A project with RemoveOnDetach removes a document once its last
	// client detaches, so allowing a presence-only DetachDocument can still
	// end in the document being removed: that removal is the project's
	// policy, applied after this decision, and is not asked about here.
	PresenceOnly *bool `json:"presenceOnly,omitempty"`
}

// NewAccessAttributes creates a new instance of AccessAttributes.
func NewAccessAttributes(docKeys []key.Key, verb VerbType) []AccessAttribute {
	attrs := make([]AccessAttribute, len(docKeys))
	for i, docKey := range docKeys {
		attrs[i] = AccessAttribute{
			Key:  docKey.String(),
			Verb: verb,
		}
	}
	return attrs
}

// AccessInfo represents an access information.
type AccessInfo struct {
	Method     Method
	Attributes []AccessAttribute
}

// AuthWebhookRequest represents the request of authentication webhook.
type AuthWebhookRequest struct {
	Token      string            `json:"token"`
	Method     Method            `json:"method"`
	Attributes []AccessAttribute `json:"attributes"`
}

// NewAuthWebhookRequest creates a new instance of AuthWebhookRequest.
func NewAuthWebhookRequest(reader io.Reader) (*AuthWebhookRequest, error) {
	req := &AuthWebhookRequest{}

	if err := json.NewDecoder(reader).Decode(req); err != nil {
		return nil, fmt.Errorf("%s: %w", err.Error(), ErrInvalidWebhookRequest)
	}

	return req, nil
}

// MaxAuthWebhookSubjectLen is the longest subject, in bytes, an auth webhook
// response may carry.
const MaxAuthWebhookSubjectLen = 256

// AuthWebhookResponse represents the response of authentication webhook.
type AuthWebhookResponse struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason"`

	// Subject names the end user the webhook verified, in the app's own terms
	// (e.g. "user:42"). It is honoured only on a 200 that allows the access,
	// and only to stamp the DocumentChangeEvent webhooks of the changes that
	// access pushes; it is never stored or sent to a client.
	Subject string `json:"subject,omitempty"`
}

// Validate checks the parts of an allowing response the server reads beyond
// its decision: a subject longer than MaxAuthWebhookSubjectLen makes it
// invalid. The server calls it only on a 200 that allows the access, the one
// answer whose subject it honours.
func (r *AuthWebhookResponse) Validate() error {
	if len(r.Subject) > MaxAuthWebhookSubjectLen {
		return fmt.Errorf(
			"subject is %d bytes, at most %d: %w",
			len(r.Subject), MaxAuthWebhookSubjectLen, ErrInvalidWebhookResponse,
		)
	}
	return nil
}

// NewAuthWebhookResponse creates a new instance of AuthWebhookResponse.
func NewAuthWebhookResponse(reader io.Reader) (*AuthWebhookResponse, error) {
	resp := &AuthWebhookResponse{}

	if err := json.NewDecoder(reader).Decode(resp); err != nil {
		return nil, fmt.Errorf("%s: %w", err.Error(), ErrInvalidWebhookResponse)
	}

	return resp, nil
}

// Write writes this response to the given writer.
func (r *AuthWebhookResponse) Write(writer io.Writer) (int, error) {
	resBody, err := json.Marshal(r)
	if err != nil {
		return 0, fmt.Errorf("marshal response: %w", err)
	}

	count, err := writer.Write(resBody)
	if err != nil {
		return 0, fmt.Errorf("write response: %w", err)
	}

	return count, nil
}

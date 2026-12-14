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

package types_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/internal/validation"
)

func TestChannelSessionTTLValidation(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"valid 1s min", "1s", false},
		{"valid 15s", "15s", false},
		{"valid 1m", "1m", false},
		{"valid 5m max", "5m", false},
		{"too short", "500ms", true},
		{"below 1s", "0s", true},
		{"above 5m", "10m", true},
		{"unparseable", "soon", true},
		{"empty", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := tc.value
			f := &types.UpdatableProjectFields{ChannelSessionTTL: &v}
			err := f.Validate()
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestChannelBatchWindowValidation(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"valid 0s min", "0s", false},
		{"valid 10ms", "10ms", false},
		{"valid 1s max", "1s", false},
		{"negative", "-1ms", true},
		{"above 1s", "1001ms", true},
		{"unparseable", "soon", true},
		{"empty clears to the server default", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := tc.value
			f := &types.UpdatableProjectFields{ChannelBatchWindow: &v}
			err := f.Validate()
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestUpdatableProjectFields(t *testing.T) {
	var formErr *validation.FormError
	t.Run("validation test", func(t *testing.T) {
		newName := "changed-name"
		newAuthWebhookURL := "http://localhost:3000"
		newAuthWebhookMethods := []string{
			string(types.AttachDocument),
			string(types.Watch),
		}
		newAuthWebhookMaxRetries := uint64(10)
		newAuthWebhookMinWaitInterval := "10ms"
		newAuthWebhookMaxWaitInterval := "1s"
		newAuthWebhookRequestTimeout := "500ms"
		newEventWebhookURL := "http://localhost:4000"
		newEventWebhookEvents := []string{
			string(types.DocRootChanged),
			string(types.DocChangeEvent),
		}
		newEventWebhookMaxRetries := uint64(20)
		newEventWebhookMinWaitInterval := "8ms"
		newEventWebhookMaxWaitInterval := "3s"
		newEventWebhookRequestTimeout := "1s"
		newClientDeactivateThreshold := "1h"
		newSnapshotThreshold := int64(20)
		newSnapshotInterval := int64(50)
		newMaxSubscribersPerDocument := 10
		newMaxAttachmentsPerDocument := 10
		newRemoveOnDetach := true
		fields := &types.UpdatableProjectFields{
			Name:                        &newName,
			AuthWebhookURL:              &newAuthWebhookURL,
			AuthWebhookMethods:          &newAuthWebhookMethods,
			AuthWebhookMaxRetries:       &newAuthWebhookMaxRetries,
			AuthWebhookMinWaitInterval:  &newAuthWebhookMinWaitInterval,
			AuthWebhookMaxWaitInterval:  &newAuthWebhookMaxWaitInterval,
			AuthWebhookRequestTimeout:   &newAuthWebhookRequestTimeout,
			EventWebhookURL:             &newEventWebhookURL,
			EventWebhookEvents:          &newEventWebhookEvents,
			EventWebhookMaxRetries:      &newEventWebhookMaxRetries,
			EventWebhookMinWaitInterval: &newEventWebhookMinWaitInterval,
			EventWebhookMaxWaitInterval: &newEventWebhookMaxWaitInterval,
			EventWebhookRequestTimeout:  &newEventWebhookRequestTimeout,
			ClientDeactivateThreshold:   &newClientDeactivateThreshold,
			SnapshotThreshold:           &newSnapshotThreshold,
			SnapshotInterval:            &newSnapshotInterval,
			MaxSubscribersPerDocument:   &newMaxSubscribersPerDocument,
			MaxAttachmentsPerDocument:   &newMaxAttachmentsPerDocument,
			RemoveOnDetach:              &newRemoveOnDetach,
		}
		assert.NoError(t, fields.Validate())

		fields = &types.UpdatableProjectFields{}
		assert.ErrorIs(t, fields.Validate(), types.ErrEmptyProjectFields)

		fields = &types.UpdatableProjectFields{
			Name: &newName,
		}
		assert.NoError(t, fields.Validate())

		fields = &types.UpdatableProjectFields{
			Name:                      &newName,
			AuthWebhookURL:            &newAuthWebhookURL,
			EventWebhookURL:           &newEventWebhookURL,
			ClientDeactivateThreshold: &newClientDeactivateThreshold,
		}
		assert.NoError(t, fields.Validate())

		// invalid AuthWebhookMethods
		newAuthWebhookMethods = []string{
			"InvalidMethods",
		}
		// invalid EventWebhookEvents
		newEventWebhookEvents = []string{
			"DocChanged",
		}
		fields = &types.UpdatableProjectFields{
			Name:                      &newName,
			AuthWebhookURL:            &newAuthWebhookURL,
			AuthWebhookMethods:        &newAuthWebhookMethods,
			EventWebhookEvents:        &newEventWebhookEvents,
			ClientDeactivateThreshold: &newClientDeactivateThreshold,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)

		// invalid MaxSubscribersPerDocument
		newMaxSubscribersPerDocument = -1
		fields = &types.UpdatableProjectFields{
			Name:                      &newName,
			MaxSubscribersPerDocument: &newMaxSubscribersPerDocument,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)

		// invalid MaxAttachmentsPerDocument
		newMaxAttachmentsPerDocument = -1
		fields = &types.UpdatableProjectFields{
			Name:                      &newName,
			MaxAttachmentsPerDocument: &newMaxAttachmentsPerDocument,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)

		// invalid ClientDeactivateThreshold
		newClientDeactivateThreshold = "1 second"
		fields = &types.UpdatableProjectFields{
			Name:                      &newName,
			ClientDeactivateThreshold: &newClientDeactivateThreshold,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)
	})

	t.Run("project name format test", func(t *testing.T) {
		validName := "valid-name"
		fields := &types.UpdatableProjectFields{
			Name: &validName,
		}
		assert.NoError(t, fields.Validate())

		invalidName := "has blank"
		fields = &types.UpdatableProjectFields{
			Name: &invalidName,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)

		reservedName := "new"
		fields = &types.UpdatableProjectFields{
			Name: &reservedName,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)

		reservedName = "default"
		fields = &types.UpdatableProjectFields{
			Name: &reservedName,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)

		invalidName = "1"
		fields = &types.UpdatableProjectFields{
			Name: &invalidName,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)

		invalidName = "over_30_chracaters_is_invalid_name"
		fields = &types.UpdatableProjectFields{
			Name: &invalidName,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)

		invalidName = "invalid/name"
		fields = &types.UpdatableProjectFields{
			Name: &invalidName,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)
	})

	t.Run("max subscribers per document test", func(t *testing.T) {
		validMaxSubscribersPerDocument := 10
		fields := &types.UpdatableProjectFields{
			MaxSubscribersPerDocument: &validMaxSubscribersPerDocument,
		}
		assert.NoError(t, fields.Validate())

		validMaxSubscribersPerDocument = 0
		fields = &types.UpdatableProjectFields{
			MaxSubscribersPerDocument: &validMaxSubscribersPerDocument,
		}
		assert.NoError(t, fields.Validate())

		invalidMaxSubscribersPerDocument := -1
		fields = &types.UpdatableProjectFields{
			MaxSubscribersPerDocument: &invalidMaxSubscribersPerDocument,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)
	})

	t.Run("max attachments per document test", func(t *testing.T) {
		validMaxAttachmentsPerDocument := 10
		fields := &types.UpdatableProjectFields{
			MaxAttachmentsPerDocument: &validMaxAttachmentsPerDocument,
		}
		assert.NoError(t, fields.Validate())

		validMaxAttachmentsPerDocument = 0
		fields = &types.UpdatableProjectFields{
			MaxAttachmentsPerDocument: &validMaxAttachmentsPerDocument,
		}
		assert.NoError(t, fields.Validate())

		invalidMaxAttachmentsPerDocument := -1
		fields = &types.UpdatableProjectFields{
			MaxAttachmentsPerDocument: &invalidMaxAttachmentsPerDocument,
		}
		assert.ErrorAs(t, fields.Validate(), &formErr)
	})

	t.Run("remove on detach test", func(t *testing.T) {
		validRemoveOnDetach := true
		fields := &types.UpdatableProjectFields{
			RemoveOnDetach: &validRemoveOnDetach,
		}
		assert.NoError(t, fields.Validate())

		invalidRemoveOnDetach := false
		fields = &types.UpdatableProjectFields{
			RemoveOnDetach: &invalidRemoveOnDetach,
		}
		assert.NoError(t, fields.Validate())
	})

	t.Run("allowed origins test", func(t *testing.T) {
		valid := [][]string{
			{"*"},
			{"https://example.com"},
			{"https://*.example.com"},
			{"https://*-m.stock.example.com"},
			{"https://api-*.example.com:8080"},
			{"https://example.com", "https://*.example.com"},
		}
		for _, origins := range valid {
			fields := &types.UpdatableProjectFields{AllowedOrigins: &origins}
			assert.NoError(t, fields.Validate(), "expected valid: %v", origins)
		}

		invalid := [][]string{
			{""},
			{"not-a-url"},
			{"*://example.com"},
			{"https://example.com/*"},
			{"https://example.com?q=*"},
			{"https://example.com#*"},
			{"https://example.com:*"},
			{"https://*..example.com"},
			{"https://.example.com"},
		}
		for _, origins := range invalid {
			fields := &types.UpdatableProjectFields{AllowedOrigins: &origins}
			assert.ErrorAs(t, fields.Validate(), &formErr, "expected invalid: %v", origins)
		}
	})
}

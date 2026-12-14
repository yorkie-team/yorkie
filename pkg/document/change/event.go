/*
 * Copyright 2026 The Yorkie Authors. All rights reserved.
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

package change

import (
	"encoding/json"
	"fmt"
	"regexp"
	"unicode/utf8"

	"github.com/yorkie-team/yorkie/pkg/errors"
)

const (
	// MaxEventsPerChange is the most events a single change may carry.
	MaxEventsPerChange = 10

	// MaxEventTypeLen is the longest event type, in bytes.
	MaxEventTypeLen = 64

	// MaxEventPayloadSize is the largest event payload, in bytes of UTF-8.
	MaxEventPayloadSize = 4096
)

var (
	// ErrInvalidChangeEvent is returned when a change carries events that break
	// the limits of ValidateEvents.
	ErrInvalidChangeEvent = errors.InvalidArgument("invalid change event").WithCode("ErrInvalidChangeEvent")

	eventTypePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
)

// Event is an app-defined notice attached to a change. The server delivers it
// through the project's event webhook once the change is stored; it is never
// stored or returned to other clients.
type Event struct {
	// Type names the event, e.g. "comment.mention".
	Type string

	// Payload is a JSON document, as text.
	Payload string
}

// ValidateEvents checks the given events against the per-change limits: at
// most MaxEventsPerChange events, each with a type matching
// `^[a-z0-9][a-z0-9._-]*$` of at most MaxEventTypeLen bytes, and a payload of
// valid UTF-8 and valid JSON of at most MaxEventPayloadSize bytes.
func ValidateEvents(events []Event) error {
	if len(events) > MaxEventsPerChange {
		return fmt.Errorf("%d events, at most %d: %w", len(events), MaxEventsPerChange, ErrInvalidChangeEvent)
	}

	for i, event := range events {
		if len(event.Type) == 0 || len(event.Type) > MaxEventTypeLen {
			return fmt.Errorf(
				"event %d: type length %d, want 1-%d: %w",
				i, len(event.Type), MaxEventTypeLen, ErrInvalidChangeEvent,
			)
		}
		if !utf8.ValidString(event.Type) || !eventTypePattern.MatchString(event.Type) {
			return fmt.Errorf("event %d: type %q: %w", i, event.Type, ErrInvalidChangeEvent)
		}
		if len(event.Payload) > MaxEventPayloadSize {
			return fmt.Errorf(
				"event %d: payload %d bytes, at most %d: %w",
				i, len(event.Payload), MaxEventPayloadSize, ErrInvalidChangeEvent,
			)
		}
		// json.Valid accepts invalid UTF-8 inside a string, which protobuf
		// then refuses to serialize, so a change carrying it could never be
		// pushed.
		if !utf8.ValidString(event.Payload) {
			return fmt.Errorf("event %d: payload is not valid UTF-8: %w", i, ErrInvalidChangeEvent)
		}
		if !json.Valid([]byte(event.Payload)) {
			return fmt.Errorf("event %d: payload is not valid JSON: %w", i, ErrInvalidChangeEvent)
		}
	}

	return nil
}

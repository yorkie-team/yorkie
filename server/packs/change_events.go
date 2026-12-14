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

package packs

import (
	"context"
	"fmt"
	"time"

	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/logging"
)

// validateChangeEvents refuses a push whose changes carry events beyond the
// limits of change.ValidateEvents, before anything is stored. Only changes the
// server would store (clientSeq above the checkpoint) are checked, like the
// other push validations: an already-stored change is dropped by pushPack, and
// its events with it.
func validateChangeEvents(cpBeforePush change.Checkpoint, reqPack *change.Pack) error {
	for _, cn := range reqPack.Changes {
		if cn.ID().ClientSeq() <= cpBeforePush.ClientSeq {
			continue
		}
		if err := change.ValidateEvents(cn.Events()); err != nil {
			return fmt.Errorf("change clientSeq %d: %w", cn.ID().ClientSeq(), err)
		}
	}
	return nil
}

// MaxChangeEventsPerPush is the most events one push delivers. Events are
// capped per change, but a pack may carry many changes, so without this one
// push could fan out into a webhook per event across megabytes of changes.
// The excess is dropped rather than refused: refusing would leave a client
// that queued many updates offline unable to push ever again.
const MaxChangeEventsPerPush = 100

// changeEvent is one event of a stored change, waiting to be delivered.
type changeEvent struct {
	serverSeq int64
	clientSeq uint32
	actor     string
	index     int
	event     change.Event
}

// storedChangeEvents returns the events of the changes this push stored, in
// serverSeq order and, within a change, in the order the client attached
// them, up to MaxChangeEventsPerPush; it also returns how many it dropped
// beyond that. pushed are the changes pushPack actually stored, so a change
// dropped as already pushed, for a stale epoch or by the size gate delivers
// nothing; their events are read from the request, which pushPack does not
// keep.
func storedChangeEvents(reqPack *change.Pack, pushed []*database.ChangeInfo) ([]changeEvent, int) {
	var bySeq map[uint32][]change.Event
	for _, cn := range reqPack.Changes {
		if len(cn.Events()) == 0 {
			continue
		}
		if bySeq == nil {
			bySeq = make(map[uint32][]change.Event)
		}
		bySeq[cn.ID().ClientSeq()] = cn.Events()
	}
	if len(bySeq) == 0 {
		return nil, 0
	}

	var result []changeEvent
	dropped := 0
	for _, info := range pushed {
		for i, event := range bySeq[info.ClientSeq] {
			if len(result) == MaxChangeEventsPerPush {
				dropped++
				continue
			}
			result = append(result, changeEvent{
				serverSeq: info.ServerSeq,
				clientSeq: info.ClientSeq,
				actor:     info.ActorID.String(),
				index:     i,
				event:     event,
			})
		}
	}
	return result, dropped
}

// ChangeEventDeliveryTimeout bounds the delivery of one push's events. The
// webhook client stops its request and backoff when the deadline passes, and
// no further event is started, so a receiver that is down cannot hold the
// goroutine, and the backend's shutdown that waits for it, through every
// event's retries.
const ChangeEventDeliveryTimeout = time.Minute

// sendChangeEvents delivers each event as its own DocumentChangeEvent webhook,
// outside the event webhook limiter, with the project's retry options, within
// ChangeEventDeliveryTimeout. It is best effort: a failed delivery is logged
// and the next event is still sent until the deadline passes.
//
// Each push that stored events runs this in a goroutine of its own, with no
// bound on how many run at once, like the DocumentRootChanged path but
// without its throttle. It does not watch for shutdown, but the backend waits
// for it on close for at most ChangeEventDeliveryTimeout.
func sendChangeEvents(
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	docKey string,
	subject string,
	pending []changeEvent,
) {
	options, err := project.GetEventWebhookOptions()
	if err != nil {
		logging.From(ctx).Error(err)
		return
	}
	attr := types.WebhookAttribute{
		SigningKey: project.SigningKey(),
		URL:        project.EventWebhookURL,
		DocKey:     docKey,
	}

	ctx, cancel := context.WithTimeout(ctx, ChangeEventDeliveryTimeout)
	defer cancel()

	undelivered := deliverChangeEvents(ctx, docKey, pending, func(ctx context.Context, p changeEvent) error {
		body, err := types.NewChangeEventRequestBody(
			docKey,
			p.serverSeq,
			p.clientSeq,
			p.actor,
			subject,
			p.index,
			p.event.Type,
			p.event.Payload,
		)
		if err != nil {
			return err
		}
		return be.EventWebhookManager.SendNow(ctx, attr, body, options)
	})
	if ctx.Err() != nil && undelivered > 0 {
		logging.From(ctx).Warnf(
			"change event delivery of doc(%s) stopped after %s: %d of %d events undelivered",
			docKey, ChangeEventDeliveryTimeout, undelivered, len(pending),
		)
	}
}

// deliverChangeEvents sends the events one after another with send, logging
// each failure, and stops before starting another once ctx is done. It
// returns how many events were not delivered: those that failed and those
// never started.
func deliverChangeEvents(
	ctx context.Context,
	docKey string,
	pending []changeEvent,
	send func(context.Context, changeEvent) error,
) int {
	undelivered := 0
	for i, p := range pending {
		if ctx.Err() != nil {
			return undelivered + len(pending) - i
		}
		if err := send(ctx, p); err != nil {
			undelivered++
			logging.From(ctx).Errorf(
				"send change event %s: %v",
				types.ChangeEventID(docKey, p.actor, p.clientSeq, p.index), err,
			)
		}
	}
	return undelivered
}

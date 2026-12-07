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

package document_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/test/helper"
)

// forgeRestoreSpans applies forge to every FlatTree restore span the
// changes carry and returns how many it saw.
func forgeRestoreSpans(changes []*change.Change, forge func(*crdt.FlatRestoreSpan)) int {
	forged := 0
	for _, c := range changes {
		for _, op := range c.Operations() {
			edit, ok := op.(*operations.FlatTreeEdit)
			if !ok {
				continue
			}
			for _, span := range edit.RestoreSpans() {
				forge(span)
				forged++
			}
		}
	}
	return forged
}

// restoreForgeries are restore spans no honest undo sends, each refused on
// every replica whatever its GC has done.
var restoreForgeries = map[string]func(*crdt.FlatRestoreSpan){
	// the run is a ghost on one replica and a tombstone on the other
	"a marker where a character was": func(span *crdt.FlatRestoreSpan) {
		span.Value.Tokens[1] = crdt.FlatToken{Marker: crdt.NewFlatMarker("p", crdt.IntLevel(0))}
	},
	// what no piece covers would be made up from the span
	"a range past the end of the run": func(span *crdt.FlatRestoreSpan) {
		span.End += 4
		span.Value.Tokens = append(span.Value.Tokens,
			crdt.FlatToken{Char: 'w'}, crdt.FlatToken{Char: 'x'},
			crdt.FlatToken{Char: 'y'}, crdt.FlatToken{Char: 'z'})
	},
	"an insertion that has no piece": func(span *crdt.FlatRestoreSpan) {
		span.CreatedAt = time.NewTicket(span.CreatedAt.Lamport(), span.CreatedAt.Delimiter()+100,
			span.CreatedAt.ActorID())
	},
}

// TestFlatTreeForgedRestore pins that a restore span no honest undo sends
// is refused alike on a replica whose run is a ghost, which would have to
// refill from it, and on one that still holds the tombstone, which never
// reads it: the edit is a no-op on both, never an error that would stop the
// replay of a stored change, and never makes up tokens no piece holds.
func TestFlatTreeForgedRestore(t *testing.T) {
	for name, forge := range restoreForgeries {
		t.Run(name, func(t *testing.T) {
			testForgedRestore(t, forge)
		})
	}
}

func testForgedRestore(t *testing.T, forge func(*crdt.FlatRestoreSpan)) {
	actorA, _ := time.ActorIDFromHex("000000000000000000000001")
	actorB, _ := time.ActorIDFromHex("000000000000000000000002")
	actorC, _ := time.ActorIDFromHex("000000000000000000000003")
	key := helper.TestKey(t)
	d1, d2, d3 := document.New(key), document.New(key), document.New(key)
	d1.SetActor(actorA)
	d2.SetActor(actorB)
	d3.SetActor(actorC)
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetNewFlatTree("f", flatParas("abcd"))
		return nil
	}))
	broadcast(t, d1, d2, d3)
	require.NoError(t, d1.ClearHistory())
	require.NoError(t, d1.Update(func(r *json.Object, _ *presence.Presence) error {
		r.GetFlatTree("f").Edit(2, 4, nil, 0)
		return nil
	}, "remove bc"))
	broadcast(t, d1, d2, d3)

	// d2 strips the removed run to a ghost; d3 keeps the tombstone
	everything := helper.MaxVersionVector(actorA, actorB, actorC)
	assert.Equal(t, 1, d2.GarbageCollect(everything))

	// the undo, forged on its way out
	require.NoError(t, d1.Undo())
	pack := d1.CreateChangePack()
	require.Equal(t, 1, forgeRestoreSpans(pack.Changes, forge))
	pbPack, err := converter.ToChangePack(pack)
	require.NoError(t, err)
	for _, d := range []*document.Document{d2, d3} {
		decoded, err := converter.FromChangePack(pbPack)
		require.NoError(t, err, "the converter checks only the length")
		require.NoError(t, d.ApplyChangePack(change.NewPack(
			key, change.NewCheckpoint(0, 0), decoded.Changes, time.InitialVersionVector, nil,
		)))
	}
	assert.Equal(t, "<root><p>ad</p></root>", flatXML(d2, "f"))
	assert.Equal(t, "<root><p>ad</p></root>", flatXML(d3, "f"))

	// once both have collected everything, nothing tells them apart
	d2.GarbageCollect(everything)
	d3.GarbageCollect(everything)
	assert.Equal(t, d2.DocSize(), d3.DocSize())
	assert.Equal(t, flatSnapshot(t, d2), flatSnapshot(t, d3))
}

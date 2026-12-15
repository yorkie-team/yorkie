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

// The push/pull model shared by gc_rga_fuzz_test.go and
// text_undo_fuzz_test.go. It carries no build tag so that the Text undo
// harness can run in every test pass.

package document_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// advServer models server/packs/pushpull.go: one ordered change log, one stored
// VersionVector row per client (the VV carried in that client's push request),
// and minVV = element-wise min over the stored rows (memory DB
// GetMinVersionVector). A client only ever sees minVV as the VersionVector of a
// pull response, and Document.ApplyChangePack is what runs GC with it -- so GC
// here can never be called at a moment the protocol would not produce.
//
// A PushPull is split into the server's steps (push, updateMinVV, read) and the
// client's reply so that a test can put another client's request, or a local
// edit, between them. sync runs them back to back.
type advServer struct {
	log    []*change.Change
	actors []string
	rows   map[string]time.VersionVector
}

type advClient struct {
	doc    *document.Document
	id     time.ActorID
	cursor int

	// noRow models an attachment with DisableGC: the server keeps no
	// versionvectors row for it, so minVV does not wait for it, and its
	// replies carry no vector.
	noRow bool
}

// advRequest is one PushPull on its way through the server.
type advRequest struct {
	c       *advClient
	reqVV   time.VersionVector
	lastSeq uint32
	chs     []*change.Change
	minVV   time.VersionVector
}

func newAdvServer() *advServer {
	return &advServer{rows: map[string]time.VersionVector{}}
}

func (s *advServer) minVV() time.VersionVector {
	var vectors []time.VersionVector
	for _, vv := range s.rows {
		vectors = append(vectors, vv)
	}
	return time.MinVersionVector(vectors...)
}

// push is pushPack: it appends the request's changes to the log, as decoded
// from the wire. Handing peers the producer's own operations would let a field
// the wire does not carry decide where they apply, and hide the divergence.
func (s *advServer) push(c *advClient) *advRequest {
	p := c.doc.CreateChangePack()
	r := &advRequest{c: c, reqVV: p.VersionVector.DeepCopy()}
	for _, ch := range advWireTrip(p.Changes) {
		s.log = append(s.log, ch)
		s.actors = append(s.actors, ch.ID().ActorID().String())
		r.lastSeq = ch.ClientSeq()
	}
	return r
}

// updateMinVV is UpdateMinVersionVector: it stores the request's vector as the
// client's row and computes minVV over every stored row.
func (s *advServer) updateMinVV(r *advRequest) {
	if r.c.noRow {
		return
	}
	s.rows[r.c.id.String()] = r.reqVV
	r.minVV = s.minVV()
}

// read is preparePack: it takes every change on the log the client has not
// pulled yet, except the client's own.
func (s *advServer) read(r *advRequest) {
	for i := r.c.cursor; i < len(s.log); i++ {
		if s.actors[i] == r.c.id.String() {
			continue
		}
		r.chs = append(r.chs, s.log[i])
	}
	r.c.cursor = len(s.log)
}

// request runs the server half of a PushPull. It computes minVV before it
// reads the changes, which is the order invariant I3 needs: any row that minVV
// counts was stored after that client's earlier pushes reached the log, so
// those changes are in the read. A local edit made between request and reply
// models an edit made while the request is in flight.
func (s *advServer) request(c *advClient) *advRequest {
	r := s.push(c)
	s.updateMinVV(r)
	s.read(r)
	return r
}

// reply hands the response to the client: ApplyChangePack applies the changes,
// then collects with the vector.
func (s *advServer) reply(r *advRequest, gcOn bool) error {
	vv := r.minVV
	if !gcOn || vv == nil {
		vv = time.InitialVersionVector
	}
	return r.c.doc.ApplyChangePack(change.NewPack(
		r.c.doc.Key(), change.NewCheckpoint(0, r.lastSeq), r.chs, vv, nil,
	))
}

// sync is one PushPull round trip: push local changes, store the request's VV,
// pull everything the server holds, and hand the response (changes + minVV) to
// ApplyChangePack, which applies then collects.
func (s *advServer) sync(c *advClient, gcOn bool) error {
	return s.reply(s.request(c), gcOn)
}

// syncAll runs n rounds in which every client syncs once, in order.
func (s *advServer) syncAll(n int, gcOn bool, cs ...*advClient) error {
	for range n {
		for _, c := range cs {
			if err := s.sync(c, gcOn); err != nil {
				return fmt.Errorf("sync %s: %w", c.id.String()[22:], err)
			}
		}
	}
	return nil
}

func newAdvClients(t *testing.T, n int) []*advClient {
	t.Helper()
	cs := make([]*advClient, 0, n)
	for i := range n {
		id, err := time.ActorIDFromHex(fmt.Sprintf("%024d", i+1))
		require.NoError(t, err)
		d := document.New("adv-doc")
		d.SetActor(id)
		cs = append(cs, &advClient{doc: d, id: id})
	}
	return cs
}

// advWireTrip encodes the changes to protobuf and back. It panics on an error:
// a change this package produced always encodes.
func advWireTrip(changes []*change.Change) []*change.Change {
	pbChanges, err := converter.ToChanges(changes)
	if err != nil {
		panic(fmt.Errorf("encode changes: %w", err))
	}
	decoded, err := converter.FromChanges(pbChanges)
	if err != nil {
		panic(fmt.Errorf("decode changes: %w", err))
	}
	return decoded
}

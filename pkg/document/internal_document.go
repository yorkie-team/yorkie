/*
 * Copyright 2020 The Yorkie Authors. All rights reserved.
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

package document

import (
	"fmt"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/attachable"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/resource"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/pkg/key"
)

type StatusType = attachable.StatusType

const (
	StatusDetached = attachable.StatusDetached
	StatusAttached = attachable.StatusAttached
	StatusRemoved  = attachable.StatusRemoved
)

var (
	// ErrDocumentRemoved occurs when the document is removed.
	ErrDocumentRemoved = errors.FailedPrecond("document is removed")
)

// InternalDocument is a document that is used internally. It is not directly
// exposed to the user.
type InternalDocument struct {
	// key is the key of the document. It is used as the key of the document in
	// user's perspective.
	key key.Key

	// status is the status of the document. It is used to check whether the
	// document is attached to the client or detached or removed.
	status StatusType

	// checkpoint is the checkpoint of the document. It is used to determine
	// what changes should be sent and what changes should be received.
	checkpoint change.Checkpoint

	// changeID is the ID of the last change. It is used to create a new change.
	// It contains logical clock information like the lamport timestamp, actorID
	// and checkpoint information.
	changeID change.ID

	// root is the root of the document. It is used to store JSON-like data in
	// CRDT manner.
	root *crdt.Root

	// presences is the map of the presence. It is used to store the presence
	// of the actors who are attaching this document.
	presences *presence.Map

	// onlineClients is the set of the client who is editing this document in
	// online.
	onlineClients map[string]bool

	// localChanges is the list of the changes that are not yet sent to the
	// server.
	localChanges []*change.Change

	// absorbedRemote records that this document has taken state in from the
	// outside -- a snapshot or a batch of applied changes -- at least once.
	// neverSynced reads it: a snapshot applied to a still-detached document
	// with an initial checkpoint leaves the checkpoint and the version vector
	// looking untouched while the root holds elements this replica never
	// minted.
	absorbedRemote bool

	// disableGC, when true, declares that this document does not produce or
	// consume tombstones (see docs/design/disable-gc-on-attach.md). It is set
	// by the client on Attach and consumed by ApplyChanges to skip merging
	// remote actors' version vectors into changeID, keeping each subsequent
	// local Change's VV at O(1) for high-fan-out Counter workloads.
	disableGC bool
}

// NewInternalDocument creates a new instance of InternalDocument.
func NewInternalDocument(k key.Key) *InternalDocument {
	root := crdt.NewObject(crdt.NewElementRHT(), time.InitialTicket)

	// TODO(hackerwins): We need to initialize the presence of the actor who edited the document.
	return &InternalDocument{
		key:           k,
		status:        StatusDetached,
		root:          crdt.NewRoot(root),
		checkpoint:    change.InitialCheckpoint,
		changeID:      change.InitialID(),
		presences:     presence.NewMap(),
		onlineClients: make(map[string]bool),
	}
}

// NewInternalDocumentFromSnapshot creates a new instance of InternalDocument with the snapshot.
//
// The document's vector is the given one raised to every ticket the snapshot
// holds. A stored vector can miss actors whose nodes the snapshot has: the
// server stores an empty vector when no client has a versionvectors row for
// the document, and snapshots built on such a row keep the gap. A deletion
// made with that vector would not remove those nodes on any other replica,
// since it would not seem to know them. See
// docs/design/disable-gc-on-attach.md.
func NewInternalDocumentFromSnapshot(
	k key.Key,
	serverSeq int64,
	lamport int64,
	vector time.VersionVector,
	snapshot []byte,
) (*InternalDocument, error) {
	obj, presences, content, err := converter.BytesToSnapshotWithVector(snapshot)
	if err != nil {
		return nil, err
	}
	if vector != nil {
		content.Max(&vector)
	}

	return &InternalDocument{
		key:           k,
		status:        StatusDetached,
		root:          crdt.NewRoot(obj),
		presences:     presences,
		onlineClients: make(map[string]bool),
		checkpoint:    change.InitialCheckpoint.NextServerSeq(serverSeq),
		changeID:      change.InitialID().SetClocks(lamport, content),

		// The root came from a snapshot: never re-issue its tickets.
		absorbedRemote: true,
	}, nil
}

// Key returns the key of this document.
func (d *InternalDocument) Key() key.Key {
	return d.key
}

// Checkpoint returns the checkpoint of this document.
func (d *InternalDocument) Checkpoint() change.Checkpoint {
	return d.checkpoint
}

// SyncCheckpoint syncs the checkpoint and the changeID with the given serverSeq
// and clientSeq.
func (d *InternalDocument) SyncCheckpoint(serverSeq int64, clientSeq uint32) {
	d.changeID = change.NewID(
		clientSeq,
		serverSeq,
		d.changeID.Lamport(),
		d.changeID.ActorID(),
		d.VersionVector(),
	)
	d.checkpoint = d.checkpoint.SyncClientSeq(clientSeq)
}

// HasLocalChanges returns whether this document has local changes or not.
func (d *InternalDocument) HasLocalChanges() bool {
	return len(d.localChanges) > 0
}

// removePushedLocalChanges removes the local changes the server has applied,
// those whose client seq is at most the given one.
func (d *InternalDocument) removePushedLocalChanges(clientSeq uint32) {
	for d.HasLocalChanges() {
		if d.localChanges[0].ClientSeq() > clientSeq {
			break
		}
		d.localChanges = d.localChanges[1:]
	}
}

// SetDisableGC records whether this document participates in GC. The client
// calls this on Attach so subsequent ApplyChanges runs use the lamport-only
// sync path described in docs/design/disable-gc-on-attach.md.
func (d *InternalDocument) SetDisableGC(disableGC bool) {
	d.disableGC = disableGC
}

// ResetPresences clears the presence map and the online-clients set. The
// server calls this when serializing or persisting a snapshot for a
// presenceless document so that no earlier-cached presence entry leaks
// onto the wire or into the snapshots collection.
//
// It takes no lock, so a caller holding a *Document must go through
// Document.ResetPresences. There is no longer a production door from a
// *Document to here: Document.InternalDocumentForTest carries the suffix
// precisely so that reaching the unlocked value is confined to tests.
func (d *InternalDocument) ResetPresences() {
	d.presences = presence.NewMap()
	d.onlineClients = make(map[string]bool)
}

// ApplyChangePack applies the given change pack into this document.
func (d *InternalDocument) ApplyChangePack(pack *change.Pack, disableGC bool) error {
	hasSnapshot := len(pack.Snapshot) > 0

	// 01. Apply remote changes to both the cloneRoot and the document.
	if hasSnapshot {
		if err := d.applySnapshot(pack.Snapshot, pack.VersionVector); err != nil {
			return err
		}
	} else {
		// OpSourceReplay, not OpSourceRemote: this is the server's rebuild
		// path (BuildInternalDocForServerSeq and everything above it), which
		// discards the executed operations returned here. A client applying a
		// remote pack goes through Document.ApplyChangePack instead, which
		// keeps them.
		if _, _, err := d.applyChanges(operations.OpSourceReplay, pack.Changes...); err != nil {
			return err
		}
	}

	// 02. Remove local changes applied to server.
	d.removePushedLocalChanges(pack.Checkpoint.ClientSeq)

	// 03. Update the checkpoint.
	d.checkpoint = d.checkpoint.Forward(pack.Checkpoint)

	if !disableGC && pack.VersionVector != nil && !hasSnapshot {
		if _, err := d.GarbageCollect(pack.VersionVector); err != nil {
			return err
		}
	}

	return nil
}

// GarbageCollect purge elements that were removed before the given time.
func (d *InternalDocument) GarbageCollect(vector time.VersionVector) (int, error) {
	return d.root.GarbageCollect(vector)
}

// GarbageLen returns the count of removed elements.
func (d *InternalDocument) GarbageLen() int {
	return d.root.GarbageLen()
}

// Marshal returns the JSON encoding of this document.
func (d *InternalDocument) Marshal() string {
	return d.root.Object().Marshal()
}

// CreateChangePack creates pack of the local changes to send to the server.
//
// The pack owns its copies of the change slice, of every change and of the
// pack-level version vector. Document.CreateChangePack builds it under d.mu
// and hands it to the sync goroutine, which serializes it with the lock
// released, while this document keeps appending local changes and merging
// remote clocks into d.changeID's version vector in place.
//
// Each change is copied shallowly, which is enough for what runs while the
// pack is in flight: a buffered change's version vector is a map of its own,
// because Context.NextID hands d.changeID a copy of it, so the remote apply
// that merges clocks into d.changeID in place never writes a vector the
// converter is ranging over.
//
// It also keeps the pack's change IDs from moving under it when SetActor
// rewrites the buffered ones. It does not cover the operations, whose slice is
// shared and whose tickets SetActor can rewrite in place. Nothing has to:
// SetActor runs at attach, with no pack of this document in flight.
func (d *InternalDocument) CreateChangePack() *change.Pack {
	changes := make([]*change.Change, len(d.localChanges))
	for i, c := range d.localChanges {
		changes[i] = change.New(c.ID(), c.Message(), c.Operations(), c.PresenceChange())
		changes[i].SetEvents(c.Events())
	}

	cp := d.checkpoint.IncreaseClientSeq(uint32(len(changes)))
	return change.NewPack(d.key, cp, changes, d.VersionVector().DeepCopy(), nil)
}

// SetActor sets actor into this document. This is also applied in the local
// changes the document has.
//
// It rewrites the change IDs, and the executedAt of every queued operation
// minted under the initial actor. The latter cannot stay: two clients setting
// one key would push equal tickets, and the winner would depend on the order
// they arrive in. The executedAt of an operation on an array is also recorded
// as the identity of a move's slot and as the removedAt and movedAt of
// elements, so the queue and the root follow (see collectRestamps). Every
// ticket of a real actor stays as it is, and so does the createdAt of every
// element. See "Plain SetActor" in
// docs/design/pre-attach-ticket-reissue.md.
func (d *InternalDocument) SetActor(actor time.ActorID) {
	d.setActor(actor)
}

// setActor is SetActor. It returns the tickets it rewrote, or nil, for a
// Document whose history names them too.
func (d *InternalDocument) setActor(actor time.ActorID) *crdt.Restamps {
	restamps := d.collectRestamps(actor)
	for _, c := range d.localChanges {
		c.SetActor(actor)
	}
	d.changeID = d.changeID.SetActor(actor)
	if restamps != nil {
		d.restamp(restamps)
	}
	return restamps
}

// canReissue reports whether setActorWithReissue applies: the document has
// local changes, has never synced and changes its actor.
func (d *InternalDocument) canReissue(actor time.ActorID) bool {
	return d.changeID.ActorID() != actor && d.neverSynced() && d.HasLocalChanges()
}

// setActorWithReissue sets actor into this document and re-issues every ticket
// the document minted under its previous actor -- usually time.InitialActorID
// -- to the given actor: in the local changes, in the root and in the
// presences. Only for a document canReissue accepts.
//
// Without it, two clients that fill the same key before attaching push values
// with identical createdAt, and the server cannot tell the two elements apart.
// See docs/design/pre-attach-ticket-reissue.md.
//
// The root is rebuilt by replaying the re-issued local changes on a fresh
// root, which is what the server builds from them. The document is left
// untouched when any step fails. It writes nothing in place: the local changes,
// root, presences and online-client set are all replaced, never mutated, so a
// DeepCopy sharing the previous ones is unaffected. (SetActor rewrites the
// shared changes in place; no caller deep copies a document that holds local
// changes.)
func (d *InternalDocument) setActorWithReissue(actor time.ActorID) error {
	prev := d.changeID.ActorID()

	changes := make([]*change.Change, 0, len(d.localChanges))
	for _, c := range d.localChanges {
		ops, err := converter.ReissueOperations(c.Operations(), prev, actor)
		if err != nil {
			return err
		}
		id := c.ID().SetActor(actor)
		id = id.SetVersionVector(reissueVersionVector(id.VersionVector(), prev, actor))
		reissued := change.New(id, c.Message(), ops, c.PresenceChange())
		reissued.SetEvents(c.Events())
		changes = append(changes, reissued)
	}

	root := crdt.NewRoot(crdt.NewObject(crdt.NewElementRHT(), time.InitialTicket))
	presences := presence.NewMap()
	for _, c := range changes {
		if _, err := c.Execute(root, presences, operations.OpSourceReplay); err != nil {
			return err
		}
	}

	d.localChanges = changes
	d.root = root
	d.presences = presences
	d.onlineClients = reissueOnlineClients(d.onlineClients, prev, actor)
	changeID := d.changeID.SetActor(actor)
	d.changeID = changeID.SetVersionVector(
		reissueVersionVector(changeID.VersionVector(), prev, actor),
	)
	return nil
}

// neverSynced reports whether this document has neither sent nor received
// anything: it has absorbed no snapshot and no applied change, its checkpoint
// is the initial one, and its version vector names no actor but its own.
// Every ticket naming its actor was then issued here and is held only by its
// local changes and the state built from them.
func (d *InternalDocument) neverSynced() bool {
	if d.absorbedRemote || d.status != StatusDetached || d.checkpoint != change.InitialCheckpoint {
		return false
	}
	actor := d.changeID.ActorID()
	for id := range d.changeID.VersionVector() {
		if id != actor {
			return false
		}
	}
	return true
}

// reissueOnlineClients returns a copy of the given online-client set with the
// actor `from` renamed to `to`.
func reissueOnlineClients(clients map[string]bool, from, to time.ActorID) map[string]bool {
	reissued := make(map[string]bool, len(clients))
	for id := range clients {
		if id == from.String() {
			id = to.String()
		}
		reissued[id] = true
	}
	return reissued
}

// reissueVersionVector returns a copy of the given vector with the entry of
// the actor `from` moved to the actor `to`.
func reissueVersionVector(vector time.VersionVector, from, to time.ActorID) time.VersionVector {
	reissued := vector.DeepCopy()
	if from == to {
		return reissued
	}
	if lamport, ok := reissued.Get(from); ok {
		reissued.Unset(from)
		reissued.Set(to, max(lamport, reissued.VersionOf(to)))
	}
	return reissued
}

// Lamport returns the Lamport clock of this document.
func (d *InternalDocument) Lamport() int64 {
	return d.changeID.Lamport()
}

// ActorID returns ID of the actor currently editing the document.
func (d *InternalDocument) ActorID() time.ActorID {
	return d.changeID.ActorID()
}

// VersionVector returns the version vector of this document.
func (d *InternalDocument) VersionVector() time.VersionVector {
	return d.changeID.VersionVector()
}

// SetStatus sets the status of this document.
func (d *InternalDocument) SetStatus(status StatusType) {
	d.status = status
}

// IsAttached returns whether this document is attached or not.
func (d *InternalDocument) IsAttached() bool {
	return d.status == StatusAttached
}

// Root returns the root of this document.
func (d *InternalDocument) Root() *crdt.Root {
	return d.root
}

// DocSize returns the size of the document.
func (d *InternalDocument) DocSize() resource.DocSize {
	return d.root.DocSize()
}

// RootObject returns the root object.
func (d *InternalDocument) RootObject() *crdt.Object {
	return d.root.Object()
}

func (d *InternalDocument) applySnapshot(snapshot []byte, vector time.VersionVector) error {
	rootObj, presences, err := converter.BytesToSnapshot(snapshot)
	if err != nil {
		return err
	}

	d.root = crdt.NewRoot(rootObj)
	d.presences = presences
	d.absorbedRemote = true

	// NOTE(chacha912): Documents created from snapshots were experiencing edit
	// restrictions due to low lamport values.
	// Previously, the code attempted to generate document lamport from ServerSeq.
	// However, after aligning lamport logic with the original research paper,
	// ServerSeq could potentially become smaller than the lamport value.
	// To resolve this, we initialize document's lamport by using the highest
	// lamport value stored in version vector as the starting point.
	d.changeID = d.changeID.SetClocks(vector.MaxLamport(), vector)

	return nil
}

// ApplyChanges applies remote changes to the document. It also returns the
// operations that actually executed, across all changes and in order, so a
// caller with a history layer can reconcile any pending undo/redo entry
// against them.
func (d *InternalDocument) ApplyChanges(changes ...*change.Change) ([]DocEvent, []operations.Operation, error) {
	return d.applyChanges(operations.OpSourceRemote, changes...)
}

// ApplyChangesForReplay applies stored changes to the document exactly like
// ApplyChangePack's non-snapshot branch does: under OpSourceReplay, so the
// reverse-operation and pre-edit-index bookkeeping that only an undo/redo
// history reads is skipped rather than computed and thrown away. Use this,
// not ApplyChanges, for a caller that replays a document's own change log
// into a snapshot-seeded InternalDocument one change at a time outside
// ApplyChangePack itself -- admin.Client.ListChangeSummaries is the one
// production caller today. See OpSourceReplay.
func (d *InternalDocument) ApplyChangesForReplay(
	changes ...*change.Change,
) ([]DocEvent, []operations.Operation, error) {
	return d.applyChanges(operations.OpSourceReplay, changes...)
}

// applyChanges applies the given changes under the given source. Callers that
// keep the executed operations -- Document.applyChanges, whose history layer
// reconciles stacked undo/redo entries against them -- must use
// OpSourceRemote; a caller that replays stored changes and reads neither
// return value -- ApplyChangePack's non-snapshot branch, and
// ApplyChangesForReplay -- uses OpSourceReplay, which skips the
// per-operation bookkeeping only such a history reads. See OpSourceReplay.
func (d *InternalDocument) applyChanges(
	source operations.OpSource,
	changes ...*change.Change,
) ([]DocEvent, []operations.Operation, error) {
	var events []DocEvent
	var executedOps []operations.Operation
	if len(changes) > 0 {
		// Every caller feeds this changes that came through a pack or from
		// another replica, so the document is no longer never-synced.
		d.absorbedRemote = true
	}
	for _, c := range changes {
		var hadPresence, wasOnline bool
		var prevPresence presence.Data
		clientID := c.ID().ActorID().String()

		if c.PresenceChange() != nil {
			hadPresence = d.presences.Has(clientID)
			_, wasOnline = d.onlineClients[clientID]
			prevPresence = d.Presence(clientID)
		}

		result, err := c.Execute(d.root, d.presences, source)
		if err != nil {
			// Name the change, so a stored change log that no longer replays
			// can be cut or repaired at the change that broke it. A change
			// not yet stored has no server seq to name.
			if c.ID().ServerSeq() == change.InitialServerSeq {
				return nil, nil, fmt.Errorf(
					"apply change clientSeq=%d actor=%s: %w",
					c.ID().ClientSeq(), clientID, err,
				)
			}
			return nil, nil, fmt.Errorf(
				"apply change serverSeq=%d clientSeq=%d actor=%s: %w",
				c.ID().ServerSeq(), c.ID().ClientSeq(), clientID, err,
			)
		}
		executedOps = append(executedOps, result.Executed...)

		if c.PresenceChange() != nil {
			if c.PresenceChange().ChangeType == presence.Clear {
				d.RemoveOnlineClient(clientID)
			}
			if event := d.ReconcilePresence(clientID, hadPresence, wasOnline, prevPresence); event != nil {
				events = append(events, *event)
			}
		}

		if d.disableGC {
			d.changeID = d.changeID.SyncLamport(c.ID())
		} else {
			d.changeID = d.changeID.SyncClocks(c.ID())
		}
	}

	return events, executedOps, nil
}

// MyPresence returns the presence of the actor currently editing the document.
func (d *InternalDocument) MyPresence() presence.Data {
	if d.status != StatusAttached {
		return presence.NewData()
	}
	p := d.presences.Load(d.changeID.ActorID().String())
	return p.DeepCopy()
}

// Presence returns the presence of the given client.
// If the client is not online, it returns nil.
func (d *InternalDocument) Presence(clientID string) presence.Data {
	if !d.onlineClients[clientID] {
		return nil
	}

	return d.presences.Load(clientID).DeepCopy()
}

// PresenceForTest returns the presence of the given client
// regardless of whether the client is online or not.
func (d *InternalDocument) PresenceForTest(clientID string) presence.Data {
	return d.presences.Load(clientID).DeepCopy()
}

// Presences returns the presence map of online clients.
func (d *InternalDocument) Presences() map[string]presence.Data {
	presences := make(map[string]presence.Data)
	for clientID := range d.onlineClients {
		p := d.presences.Load(clientID)
		if p == nil {
			continue
		}
		presences[clientID] = p.DeepCopy()
	}
	return presences
}

// AllPresences returns the presence map of all clients
// regardless of whether the client is online or not.
func (d *InternalDocument) AllPresences() map[string]presence.Data {
	return d.presences.ToMap()
}

// SetOnlineClients sets the online clients.
func (d *InternalDocument) SetOnlineClients(ids ...string) {
	d.onlineClients = make(map[string]bool)

	for _, id := range ids {
		d.onlineClients[id] = true
	}
}

// AddOnlineClient adds the given client to the online clients.
func (d *InternalDocument) AddOnlineClient(clientID string) {
	d.onlineClients[clientID] = true
}

// RemoveOnlineClient removes the given client from the online clients.
func (d *InternalDocument) RemoveOnlineClient(clientID string) {
	delete(d.onlineClients, clientID)
}

// ReconcilePresence compares the previous and current state of a client's
// presence/online status and returns the appropriate event to emit.
//
// State transition table:
//
//	(!hadP || !wasOn) → (hasP && isOn)  : WatchedEvent
//	(hadP && wasOn)   → (hasP && isOn)  : PresenceChangedEvent
//	(hadP && wasOn)   → (!hasP || !isOn): UnwatchedEvent
//	otherwise                           : no event (waiting)
func (d *InternalDocument) ReconcilePresence(
	clientID string,
	hadPresence bool,
	wasOnline bool,
	prevPresence presence.Data,
) *DocEvent {
	hasPresence := d.presences.Has(clientID)
	_, isOnline := d.onlineClients[clientID]

	// The presences carried by an event are decoded, as the ones returned by
	// Document's accessors are: an event is read by the application, not put
	// back on the wire. See presence.EncodeValue for the contract.
	if !hasPresence || !isOnline {
		if hadPresence && wasOnline {
			return &DocEvent{
				Type: UnwatchedEvent,
				Presences: map[string]presence.Data{
					clientID: presence.DecodeData(prevPresence),
				},
			}
		}
		return nil
	}

	if !hadPresence || !wasOnline {
		return &DocEvent{
			Type: WatchedEvent,
			Presences: map[string]presence.Data{
				clientID: presence.DecodeData(d.Presence(clientID)),
			},
		}
	}

	return &DocEvent{
		Type: PresenceChangedEvent,
		Presences: map[string]presence.Data{
			clientID: presence.DecodeData(d.Presence(clientID)),
		},
	}
}

// ToDocument converts this document to Document.
func (d *InternalDocument) ToDocument() *Document {
	doc := New(d.key)
	doc.setInternalDoc(d)
	return doc
}

// DeepCopy creates a deep copy of this document.
func (d *InternalDocument) DeepCopy() (*InternalDocument, error) {
	root, err := d.root.DeepCopy()
	if err != nil {
		return nil, err
	}

	onlineClients := make(map[string]bool)
	for id := range d.onlineClients {
		onlineClients[id] = true
	}

	return &InternalDocument{
		key:        d.key,
		status:     d.status,
		checkpoint: d.checkpoint,

		// TODO(hackerwins): Previously ChangeID used as an immutable value,
		// but now it is mutable, so we need to create a new instance of ChangeID.
		// COnsider removing this in the future.
		changeID: d.changeID.DeepCopy(),

		root:          root,
		presences:     d.presences.DeepCopy(),
		onlineClients: onlineClients,
		localChanges:  d.localChanges,

		absorbedRemote: d.absorbedRemote,
	}, nil
}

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

package packs_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	gotime "time"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/api/types"
	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
	"github.com/yorkie-team/yorkie/pkg/document/time"
	"github.com/yorkie-team/yorkie/pkg/key"
	"github.com/yorkie-team/yorkie/server/backend"
	"github.com/yorkie-team/yorkie/server/backend/database"
	"github.com/yorkie-team/yorkie/server/clients"
	"github.com/yorkie-team/yorkie/server/documents"
	"github.com/yorkie-team/yorkie/server/packs"
	"github.com/yorkie-team/yorkie/server/profiling/prometheus"
	"github.com/yorkie-team/yorkie/server/revisions"
	"github.com/yorkie-team/yorkie/test/helper"
)

// cacheWrongDoc puts a document whose content differs from the stored changes
// in the snapshot cache, as a collection that moved a later change would.
func cacheWrongDoc(t *testing.T, be *backend.Backend, docInfo *database.DocInfo, at int64) {
	ctx := context.Background()
	doc, err := packs.BuildUncollectedDoc(ctx, be, docInfo, at)
	require.NoError(t, err)
	wrong := doc.ToDocument()
	require.NoError(t, wrong.Update(func(r *json.Object, _ *presence.Presence) error {
		r.SetString("wrong", "yes")
		return nil
	}))
	snapshot, err := converter.SnapshotToBytes(wrong.RootObject(), nil)
	require.NoError(t, err)
	cached, err := document.NewInternalDocumentFromSnapshot(docInfo.Key, at, doc.Lamport(), doc.VersionVector(), snapshot)
	require.NoError(t, err)
	be.Cache.Snapshot.Add(docInfo.RefKey(), cached)
}

// uncopyable is an element whose copy fails.
type uncopyable struct{ crdt.Element }

func (uncopyable) DeepCopy() (crdt.Element, error) {
	return nil, errors.New("cannot be copied")
}

func TestCachedDocIsCollected(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*backend.Backend, *database.DocInfo, []*change.Change) {
		be := newMemoryBackend(t)
		clientInfo, err := be.DB.ActivateClient(ctx, database.DefaultProjectID, t.Name(), nil)
		require.NoError(t, err)
		docInfo, err := be.DB.FindOrCreateDocInfo(ctx, clientInfo.RefKey(), helper.TestKey(t), false)
		require.NoError(t, err)
		return be, docInfo, tombstoneAnchorChanges(t, docInfo.Key)
	}
	cachedGarbage := func(t *testing.T, be *backend.Backend, docInfo *database.DocInfo) int {
		cached, ok := be.Cache.Snapshot.Get(docInfo.RefKey())
		require.True(t, ok)
		return cached.GarbageLen()
	}

	t.Run("collects the cached copy only test", func(t *testing.T) {
		be, docInfo, changes := setup(t)
		docInfo = storeChanges(t, be, docInfo, changes[:2]...)

		_, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		require.Equal(t, 0, cachedGarbage(t, be, docInfo))

		doc, err := packs.BuildUncollectedDoc(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		require.Equal(t, 1, doc.GarbageLen())
	})

	t.Run("SnapshotDisableGC keeps the cached copy whole test", func(t *testing.T) {
		be, docInfo, changes := setup(t)
		be.Config.SnapshotDisableGC = true
		docInfo = storeChanges(t, be, docInfo, changes[:2]...)

		_, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		require.Equal(t, 1, cachedGarbage(t, be, docInfo))
	})

	t.Run("does not collect behind a stored change test", func(t *testing.T) {
		be, docInfo, changes := setup(t)
		docInfo = storeChanges(t, be, docInfo, changes...)

		// The append at 3 names "y", which the vector already covers.
		_, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, 2)
		require.NoError(t, err)
		require.Equal(t, 1, cachedGarbage(t, be, docInfo))

		_, err = packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		require.Equal(t, 0, rebuilds(t, be, prometheus.SnapshotRebuildCache))
	})

	t.Run("evicts a cached copy that cannot be copied test", func(t *testing.T) {
		be, docInfo, changes := setup(t)
		docInfo = storeChanges(t, be, docInfo, changes...)
		cached, err := packs.BuildUncollectedDoc(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		want := cached.Marshal()
		// An element of its own: setting one the object already holds does nothing.
		element, err := crdt.NewPrimitive("x", time.MaxTicket)
		require.NoError(t, err)
		cached.RootObject().Set("broken", uncopyable{element})
		be.Cache.Snapshot.Add(docInfo.RefKey(), cached)

		for range 2 {
			doc, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
			require.NoError(t, err)
			require.Equal(t, want, doc.Marshal())
			require.Equal(t, 1, rebuilds(t, be, prometheus.SnapshotRebuildCache))
		}
	})

	t.Run("storing a snapshot evicts a cached copy that differs test", func(t *testing.T) {
		for _, at := range []int64{2, 3} {
			be, docInfo, changes := setup(t)
			docInfo = storeChanges(t, be, docInfo, changes...)
			cacheWrongDoc(t, be, docInfo, at)

			require.NoError(t, packs.StoreSnapshot(ctx, be, 1, docInfo))
			require.Equal(t, 1, rebuilds(t, be, prometheus.SnapshotRebuildMismatch))
			_, ok := be.Cache.Snapshot.Get(docInfo.RefKey())
			require.False(t, ok)
		}
	})

	t.Run("storing a snapshot keeps a cached copy that matches test", func(t *testing.T) {
		for _, at := range []int64{2, 3} {
			be, docInfo, changes := setup(t)
			docInfo = storeChanges(t, be, docInfo, changes...)
			_, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, at)
			require.NoError(t, err)

			require.NoError(t, packs.StoreSnapshot(ctx, be, 1, docInfo))
			require.Equal(t, 0, rebuilds(t, be, prometheus.SnapshotRebuildMismatch))
			_, ok := be.Cache.Snapshot.Get(docInfo.RefKey())
			require.True(t, ok)
		}
	})

	t.Run("compaction and revisions ignore the cached copy test", func(t *testing.T) {
		be, docInfo, changes := setup(t)
		docInfo = storeChanges(t, be, docInfo, changes...)

		cacheWrongDoc(t, be, docInfo, docInfo.ServerSeq)
		revision, err := revisions.Create(ctx, be, docInfo.RefKey(), "label", "")
		require.NoError(t, err)
		stored, err := be.DB.FindRevisionInfoByID(ctx, revision.ID)
		require.NoError(t, err)
		require.NotContains(t, string(stored.Snapshot), "wrong")

		require.NoError(t, packs.Compact(ctx, be, docInfo.ProjectID, docInfo, true))
		docInfo, err = be.DB.FindDocInfoByRefKey(ctx, docInfo.RefKey())
		require.NoError(t, err)
		doc, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
		require.NoError(t, err)
		require.Equal(t, `{"list":["x","z"]}`, doc.Marshal())
	})
}

// undoDoc is a document whose clients sync through PushPull, while the test
// decides when the server builds it. No snapshot is stored, so nothing but a
// rebuild evicts the cached document.
type undoDoc struct {
	t       *testing.T
	be      *backend.Backend
	project *types.Project
	ref     types.DocRefKey
	text    func(r *json.Object) *json.Text
}

func newUndoDoc(t *testing.T, text func(r *json.Object) *json.Text) *undoDoc {
	be := newMemoryBackend(t)
	projectInfo, err := be.DB.FindProjectInfoByID(context.Background(), database.DefaultProjectID)
	require.NoError(t, err)
	project := projectInfo.ToProject()
	project.SnapshotThreshold = 1000
	project.SnapshotInterval = 1 << 40
	return &undoDoc{t: t, be: be, project: project, text: text}
}

func (d *undoDoc) attach(name string) *cacheFuzzClient {
	ctx, docKey := context.Background(), key.Key("undo-of-collected-text")
	info, err := clients.Activate(ctx, d.be, d.project, name, nil)
	require.NoError(d.t, err)
	docInfo, err := documents.FindOrCreateDocInfo(ctx, d.be, info, docKey, false)
	require.NoError(d.t, err)
	info, err = clients.AttachDocument(ctx, d.be, info, docInfo, false, 0, change.InitialCheckpoint)
	require.NoError(d.t, err)
	d.ref = docInfo.RefKey()
	actor, err := info.ID.ToActorID()
	require.NoError(d.t, err)
	c := &cacheFuzzClient{doc: document.New(docKey), info: info}
	c.doc.SetActor(actor)
	return c
}

// attachBySnapshot attaches a client that gets the document as a snapshot.
func (d *undoDoc) attachBySnapshot(name string) *cacheFuzzClient {
	threshold := d.project.SnapshotThreshold
	d.project.SnapshotThreshold = 1
	c := d.attach(name)
	d.sync(c)
	d.project.SnapshotThreshold = threshold
	return c
}

func (d *undoDoc) sync(cs ...*cacheFuzzClient) {
	for _, c := range cs {
		require.NoError(d.t, c.sync(d.t, context.Background(), d.be, d.project, d.ref))
	}
}

func (d *undoDoc) edit(c *cacheFuzzClient, f func(*json.Text)) {
	require.NoError(d.t, c.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		f(d.text(r))
		return nil
	}))
}

func (d *undoDoc) build() *document.InternalDocument {
	ctx := context.Background()
	docInfo, err := d.be.DB.FindDocInfoByRefKey(ctx, d.ref)
	require.NoError(d.t, err)
	doc, err := packs.BuildInternalDocForServerSeq(ctx, d.be, docInfo, docInfo.ServerSeq)
	require.NoError(d.t, err)
	return doc
}

func (d *undoDoc) rebuilds() int {
	return rebuilds(d.t, d.be, prometheus.SnapshotRebuildCollected)
}

// TestUndoOfCollectedSplitText: the server collected the first half of a split
// text before the undo that brings it back arrived. On that document the half
// comes back behind the second one, so the document has to be rebuilt: a client
// that attached with it would put later edits elsewhere than the others.
func TestUndoOfCollectedSplitText(t *testing.T) {
	for _, tc := range []struct {
		name   string
		create func(r *json.Object) *json.Text
		text   func(r *json.Object) *json.Text
	}{
		{"in the root",
			func(r *json.Object) *json.Text { return r.SetNewText("t") },
			func(r *json.Object) *json.Text { return r.GetText("t") }},
		{"in an object in an array",
			func(r *json.Object) *json.Text { return r.SetNewArray("a").AddNewObject().SetNewText("t") },
			func(r *json.Object) *json.Text { return r.GetArray("a").GetObject(0).GetText("t") }},
		{"in an array in an object",
			func(r *json.Object) *json.Text { return r.SetNewObject("o").SetNewArray("a").AddNewText() },
			func(r *json.Object) *json.Text { return r.GetObject("o").GetArray("a").GetText(0) }},
	} {
		for _, undoneIn := range []string{"a build", "a snapshot pull"} {
			t.Run(tc.name+", undone in "+undoneIn+" test", func(t *testing.T) {
				d := newUndoDoc(t, tc.text)
				a, b := d.attach("a"), d.attach("b")
				require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
					tc.create(r).Edit(0, 0, "hello")
					return nil
				}))
				require.NoError(t, a.doc.ClearHistory())
				d.sync(a, b)
				d.edit(b, func(text *json.Text) { text.Edit(1, 3, "") })
				d.edit(a, func(text *json.Text) {
					text.Edit(4, 4, "YY")
					text.Edit(4, 5, "")
					text.Edit(2, 4, "")
				})
				d.sync(a)
				require.NoError(t, a.doc.Undo())
				d.sync(b, b)
				d.build() // collects what a deleted
				require.Equal(t, 0, d.rebuilds())

				pullsSnapshot := undoneIn == "a snapshot pull"
				if pullsSnapshot {
					d.project.SnapshotThreshold = 1
				}
				d.sync(a)
				d.project.SnapshotThreshold = 1000
				if !pullsSnapshot {
					d.build()
				}
				require.Equal(t, 1, d.rebuilds(), "the server had collected what the undo brings back")
				d.build()
				require.Equal(t, 1, d.rebuilds(), "the rebuilt document is kept")

				c := d.attachBySnapshot("c")
				if !pullsSnapshot { // a snapshot clears the history
					require.NoError(t, a.doc.Redo())
				}
				d.edit(c, func(text *json.Text) { text.Edit(2, 3, "Z") })
				d.sync(a, b, c, a, b, c)
				// b is left out: it collected the piece itself, so it has the two
				// halves in the wrong order, a known limit of undo on the clients.
				require.Equal(t, a.doc.Marshal(), c.doc.Marshal())
			})
		}
	}
}

// TestUndoOfCollectedText: the pieces come back in order here, but the "a" of
// "aPbcd" came back behind the "P" on the collected document.
func TestUndoOfCollectedText(t *testing.T) {
	setup := func(t *testing.T) (*undoDoc, *cacheFuzzClient, *cacheFuzzClient) {
		d := newUndoDoc(t, func(r *json.Object) *json.Text { return r.GetText("t") })
		a, b := d.attach("a"), d.attach("b")
		require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetNewText("t").Edit(0, 0, "abcd")
			return nil
		}))
		d.sync(a, b, a, b)
		d.edit(b, func(text *json.Text) { text.Edit(1, 1, "P") })
		d.edit(b, func(text *json.Text) { text.Edit(0, 1, "") })
		d.sync(b)
		return d, a, b
	}
	const want = `{"t":[{"val":"a"},{"val":"P"},{"val":"bcd"}]}`

	t.Run("a new client gets the text where it was test", func(t *testing.T) {
		d, a, b := setup(t)
		d.sync(a, a)
		d.build() // collects the "a"
		require.NoError(t, b.doc.Undo())
		d.sync(b)
		require.Equal(t, want, b.doc.Marshal())
		require.Equal(t, want, d.build().Marshal())
		require.Equal(t, want, d.attachBySnapshot("c").doc.Marshal())
		require.Equal(t, 1, d.rebuilds())
	})

	t.Run("each undo costs one rebuild at most test", func(t *testing.T) {
		d, a, b := setup(t)
		for round := range 3 {
			d.sync(a, b, a, b)
			d.build() // collects the "a"
			require.Equal(t, round, d.rebuilds())

			require.NoError(t, b.doc.Undo())
			d.sync(b)
			for range 3 {
				require.Equal(t, want, d.build().Marshal())
				require.Equal(t, round+1, d.rebuilds())
			}

			require.NoError(t, b.doc.Redo())
			d.sync(b)
			d.build()
			require.Equal(t, round+1, d.rebuilds())
		}
	})

	t.Run("an undo of text that is not collected costs none test", func(t *testing.T) {
		d, _, b := setup(t) // the other client has not seen the deletion
		d.build()
		require.NoError(t, b.doc.Undo())
		d.sync(b)
		require.Equal(t, want, d.build().Marshal())
		require.Equal(t, 0, d.rebuilds())
	})

	t.Run("an undo the snapshot check finds first counts as an undo test", func(t *testing.T) {
		ctx := context.Background()
		d, a, b := setup(t)
		d.sync(a, a)
		d.build() // collects the "a"
		require.NoError(t, b.doc.Undo())
		d.sync(b)

		docInfo, err := d.be.DB.FindDocInfoByRefKey(ctx, d.ref)
		require.NoError(t, err)
		require.NoError(t, packs.StoreSnapshot(ctx, d.be, 1, docInfo))
		require.Equal(t, 1, d.rebuilds())
		require.Equal(t, 0, rebuilds(t, d.be, prometheus.SnapshotRebuildMismatch))

		require.Equal(t, want, d.build().Marshal())
		require.Equal(t, 1, d.rebuilds())
	})
}

// TestSnapshotPullCollectsCachedDoc: a snapshot pull keeps the document it
// answers with as the cached one, collected. The build it starts from, at the
// server seq before the request's push, cannot be collected when the request
// pushed something, and every SDK attach pushes its presence.
func TestSnapshotPullCollectsCachedDoc(t *testing.T) {
	ctx := context.Background()
	for _, withPresence := range []bool{true, false} {
		t.Run(fmt.Sprintf("presence pushed %v test", withPresence), func(t *testing.T) {
			d := newUndoDoc(t, func(r *json.Object) *json.Text { return r.GetText("t") })
			a, b := d.attach("a"), d.attach("b")
			require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
				r.SetNewText("t")
				return nil
			}))
			for range 10 {
				d.edit(a, func(text *json.Text) { text.Edit(0, 0, "xx") })
				d.edit(a, func(text *json.Text) { text.Edit(0, 2, "") })
			}
			d.sync(a, b, a, b)

			for i := range 3 {
				c := d.attach(fmt.Sprintf("c%d", i))
				if withPresence {
					require.NoError(t, c.doc.Update(func(_ *json.Object, p *presence.Presence) error {
						p.Set("name", "c")
						return nil
					}))
				}
				d.project.SnapshotThreshold = 1
				d.sync(c)
				d.project.SnapshotThreshold = 1000

				docInfo, err := d.be.DB.FindDocInfoByRefKey(ctx, d.ref)
				require.NoError(t, err)
				want, err := packs.BuildUncollectedDoc(ctx, d.be, docInfo, docInfo.ServerSeq)
				require.NoError(t, err)
				require.Equal(t, 10, want.GarbageLen())

				cached, ok := d.be.Cache.Snapshot.Get(d.ref)
				require.True(t, ok)
				require.Equal(t, 0, cached.GarbageLen())
				require.Equal(t, docInfo.ServerSeq, cached.Checkpoint().ServerSeq)
				require.Equal(t, want.Marshal(), cached.Marshal())
				require.Equal(t, want.Marshal(), c.doc.Marshal())

				d.edit(a, func(text *json.Text) { text.Edit(0, 0, "y") })
				d.sync(a, b, c, a, b, c)
				require.Equal(t, a.doc.Marshal(), d.build().Marshal())
			}
			require.Equal(t, 0, rebuilds(t, d.be, prometheus.SnapshotRebuildCache))
		})
	}
}

// TestSnapshotPullCacheWrite: a snapshot pull keeps its answer as the cached
// document only while the entry is still the one its build started from, and
// not at all when the request is cancelled.
func TestSnapshotPullCacheWrite(t *testing.T) {
	// setup makes a document with tombstones and a cached document, and
	// returns a client that is about to attach by snapshot.
	setup := func(t *testing.T) (*undoDoc, *cacheFuzzClient) {
		d := newUndoDoc(t, func(r *json.Object) *json.Text { return r.GetText("t") })
		a := d.attach("a")
		require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetNewText("t")
			return nil
		}))
		for range 5 {
			d.edit(a, func(text *json.Text) { text.Edit(0, 0, "xx") })
			d.edit(a, func(text *json.Text) { text.Edit(0, 2, "") })
		}
		d.sync(a)
		d.build()
		_, ok := d.be.Cache.Snapshot.Get(d.ref)
		require.True(t, ok)
		d.project.SnapshotThreshold = 1
		return d, d.attach("late")
	}

	t.Run("an entry evicted during the pull stays evicted test", func(t *testing.T) {
		d, late := setup(t)
		t.Cleanup(packs.SetAfterSnapshotPull(func(_ context.Context, ref types.DocRefKey) {
			d.be.Cache.Snapshot.Remove(ref)
		}))
		d.sync(late)
		_, ok := d.be.Cache.Snapshot.Get(d.ref)
		require.False(t, ok)
	})

	t.Run("an entry replaced during the pull stays test", func(t *testing.T) {
		d, late := setup(t)
		newer := document.NewInternalDocument(key.Key("newer"))
		t.Cleanup(packs.SetAfterSnapshotPull(func(_ context.Context, ref types.DocRefKey) {
			d.be.Cache.Snapshot.Add(ref, newer)
		}))
		d.sync(late)
		cached, ok := d.be.Cache.Snapshot.Get(d.ref)
		require.True(t, ok)
		require.Same(t, newer, cached)
	})

	t.Run("an entry evicted right after the build stays evicted test", func(t *testing.T) {
		d, late := setup(t)
		t.Cleanup(packs.SetAfterSnapshotBuild(func(_ context.Context, ref types.DocRefKey) {
			d.be.Cache.Snapshot.Remove(ref)
		}))
		d.sync(late)
		_, ok := d.be.Cache.Snapshot.Get(d.ref)
		require.False(t, ok)
	})

	t.Run("an entry replaced right after the build stays test", func(t *testing.T) {
		d, late := setup(t)
		newer := document.NewInternalDocument(key.Key("newer"))
		t.Cleanup(packs.SetAfterSnapshotBuild(func(_ context.Context, ref types.DocRefKey) {
			d.be.Cache.Snapshot.Add(ref, newer)
		}))
		d.sync(late)
		cached, ok := d.be.Cache.Snapshot.Get(d.ref)
		require.True(t, ok)
		require.Same(t, newer, cached)
	})

	t.Run("a cancelled pull caches nothing test", func(t *testing.T) {
		d, late := setup(t)
		// The build leaves its own document as the entry; the answer must not
		// replace that one.
		var before *document.InternalDocument
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		t.Cleanup(packs.SetAfterSnapshotPull(func(_ context.Context, ref types.DocRefKey) {
			before, _ = d.be.Cache.Snapshot.Get(ref)
			cancel()
		}))
		_, err := packs.PushPull(ctx, d.be, d.project, late.info, d.ref, late.doc.CreateChangePack(),
			packs.PushPullOptions{Mode: types.SyncModePushPull, Status: document.StatusAttached})
		require.ErrorIs(t, err, context.Canceled)
		require.NotNil(t, before)
		cached, ok := d.be.Cache.Snapshot.Get(d.ref)
		require.True(t, ok)
		require.Same(t, before, cached)
	})

	t.Run("an untouched entry is replaced test", func(t *testing.T) {
		d, late := setup(t)
		d.sync(late)
		cached, ok := d.be.Cache.Snapshot.Get(d.ref)
		require.True(t, ok)
		require.Equal(t, 0, cached.GarbageLen())
	})
}

// TestRetriedPushAnsweredWithSnapshot: a client whose push reply was lost sends
// the same changes again. The server stored them the first time and does not
// store them again, and a snapshot reply holds them once: the client drops its
// changes up to the reply's client seq and applies only the rest on top.
func TestRetriedPushAnsweredWithSnapshot(t *testing.T) {
	ctx := context.Background()
	for _, withNewChange := range []bool{false, true} {
		t.Run(fmt.Sprintf("new change in the retry %v test", withNewChange), func(t *testing.T) {
			d := newUndoDoc(t, func(r *json.Object) *json.Text { return r.GetText("t") })
			a, b := d.attach("a"), d.attach("b")
			require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
				r.SetNewCounter("n", int64(0))
				r.SetNewText("t").Edit(0, 0, "abcd")
				return nil
			}))
			d.sync(a, b, a, b)

			require.NoError(t, a.doc.Update(func(r *json.Object, _ *presence.Presence) error {
				r.GetCounter("n").Increase(1)
				r.GetText("t").Edit(1, 1, "Z")
				return nil
			}))
			info, err := clients.FindActiveClientInfo(ctx, d.be, a.info.RefKey())
			require.NoError(t, err)
			_, err = packs.PushPull(ctx, d.be, d.project, info, d.ref, a.doc.CreateChangePack(),
				packs.PushPullOptions{Mode: types.SyncModePushPull, Status: document.StatusAttached})
			require.NoError(t, err) // the reply is lost
			if withNewChange {
				d.edit(a, func(text *json.Text) { text.Edit(0, 0, "Y") })
			}

			d.sync(b, b)
			d.project.SnapshotThreshold = 1
			d.sync(a)
			d.project.SnapshotThreshold = 1000
			d.sync(b)

			require.Equal(t, b.doc.Marshal(), a.doc.Marshal())
			require.Equal(t, d.build().Marshal(), a.doc.Marshal())
			require.Contains(t, a.doc.Marshal(), `"n":1`)
		})
	}
}

// cacheFuzzSeeds is the number of documents TestCachedDocServesEveryBuild edits.
const cacheFuzzSeeds = 200

// cacheFuzzClient is a client that talks to packs.PushPull directly.
type cacheFuzzClient struct {
	doc  *document.Document
	info *database.ClientInfo

	attached bool
}

// sync pushes and pulls. Only applying the reply may fail, and only that error
// is returned: the server has to answer whatever its cached document is.
func (c *cacheFuzzClient) sync(
	t *testing.T,
	ctx context.Context,
	be *backend.Backend,
	project *types.Project,
	ref types.DocRefKey,
) error {
	// The first push stores the attachment that only c.info holds so far.
	info := c.info
	if c.attached {
		var err error
		info, err = clients.FindActiveClientInfo(ctx, be, c.info.RefKey())
		require.NoError(t, err)
	}
	c.attached = true
	res, err := packs.PushPull(ctx, be, project, info, ref, c.doc.CreateChangePack(),
		packs.PushPullOptions{Mode: types.SyncModePushPull, Status: document.StatusAttached})
	require.NoError(t, err)
	pb, err := res.ToPBChangePack()
	require.NoError(t, err)
	pack, err := converter.FromChangePack(pb)
	require.NoError(t, err)
	return c.doc.ApplyChangePack(pack)
}

// edit makes one random edit, or an undo or a redo.
func (c *cacheFuzzClient) edit(rnd *rand.Rand, tag string) error {
	switch k := rnd.Intn(100); {
	case k < 20 && c.doc.CanUndo():
		return c.doc.Undo()
	case k < 30 && c.doc.CanRedo():
		return c.doc.Redo()
	}
	return c.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		list, text := r.GetArray("a"), r.GetText("t")
		n, size := list.Len(), len([]rune(text.String()))
		switch k := rnd.Intn(8); {
		case n == 0 || k == 0:
			list.AddString(tag)
		case k == 1:
			list.InsertStringAfter(rnd.Intn(n), tag)
		case k == 2:
			list.Delete(rnd.Intn(n))
		case k == 3:
			if from, to := rnd.Intn(n), rnd.Intn(n); from != to {
				list.MoveAfterByIndex(from, to)
			}
		case k == 4:
			list.SetString(rnd.Intn(n), tag)
		case k < 7 || size == 0:
			at := rnd.Intn(size + 1)
			text.Edit(at, at, string(rune('A'+rnd.Intn(26))))
		default:
			from := rnd.Intn(size)
			text.Edit(from, min(size, from+1+rnd.Intn(3)), "")
		}
		return nil
	})
}

// TestCachedDocServesEveryBuild lets clients edit one document while the server
// builds it at random moments. Whatever the clients send, a build must never
// fail because the cached document was collected, and storing a snapshot must
// leave no cached document that differs from the stored changes.
func TestCachedDocServesEveryBuild(t *testing.T) {
	ctx := context.Background()
	be := newMemoryBackend(t)
	projectInfo, err := be.DB.FindProjectInfoByID(ctx, database.DefaultProjectID)
	require.NoError(t, err)
	project := projectInfo.ToProject()
	project.SnapshotThreshold = 12
	project.SnapshotInterval = 1 << 40 // stored by hand below

	stopped := 0
	for seed := range cacheFuzzSeeds {
		rnd := rand.New(rand.NewSource(int64(seed))) //nolint:gosec // a reproducible test
		docKey := key.Key(fmt.Sprintf("cache-fuzz-%d", seed))
		var ref types.DocRefKey
		var all []*cacheFuzzClient
		attach := func() *cacheFuzzClient {
			info, err := clients.Activate(ctx, be, project, fmt.Sprintf("%s-%d", docKey, len(all)), nil)
			require.NoError(t, err)
			docInfo, err := documents.FindOrCreateDocInfo(ctx, be, info, docKey, false)
			require.NoError(t, err)
			info, err = clients.AttachDocument(ctx, be, info, docInfo, false, 0, change.InitialCheckpoint)
			require.NoError(t, err)
			ref = docInfo.RefKey()
			actor, err := info.ID.ToActorID()
			require.NoError(t, err)
			c := &cacheFuzzClient{doc: document.New(docKey), info: info}
			c.doc.SetActor(actor)
			all = append(all, c)
			return c
		}

		first := attach()
		require.NoError(t, first.doc.Update(func(r *json.Object, _ *presence.Presence) error {
			r.SetNewArray("a").AddString("0", "1", "2")
			r.SetNewText("t").Edit(0, 0, "abcdef")
			return nil
		}))
		require.NoError(t, first.doc.ClearHistory())
		require.NoError(t, first.sync(t, ctx, be, project, ref))
		require.NoError(t, attach().sync(t, ctx, be, project, ref))

		for step := range 60 {
			if step == 30 {
				if err := attach().sync(t, ctx, be, project, ref); err != nil {
					t.Logf("seed %d step %d attach: %v", seed, step, err)
					stopped++
					break
				}
			}
			c := all[rnd.Intn(len(all))]
			err := error(nil)
			if rnd.Intn(3) > 0 {
				err = c.edit(rnd, fmt.Sprintf("s%d", step))
			} else {
				err = c.sync(t, ctx, be, project, ref)
			}
			if err != nil {
				// The client itself had collected a node an undo or a peer
				// named. This test is about the server.
				t.Logf("seed %d step %d: %v", seed, step, err)
				stopped++
				break
			}

			docInfo, err := be.DB.FindDocInfoByRefKey(ctx, ref)
			require.NoError(t, err)
			switch rnd.Intn(10) {
			case 0, 1:
				_, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
				require.NoError(t, err, "seed %d step %d", seed, step)
			case 2:
				// PushPull starts the same work in the background, and a call that
				// finds it running does nothing.
				require.Eventually(t, func() bool {
					require.NoError(t, packs.StoreSnapshot(ctx, be, 1, docInfo))
					info, err := be.DB.FindClosestSnapshotInfo(ctx, ref, docInfo.ServerSeq, false)
					return err == nil && info.ServerSeq == docInfo.ServerSeq
				}, 10*gotime.Second, gotime.Millisecond)
				got, err := packs.BuildInternalDocForServerSeq(ctx, be, docInfo, docInfo.ServerSeq)
				require.NoError(t, err)
				want, err := packs.BuildUncollectedDoc(ctx, be, docInfo, docInfo.ServerSeq)
				require.NoError(t, err)
				require.Equal(t, want.Marshal(), got.Marshal(), "seed %d step %d", seed, step)
			}
		}
	}

	t.Logf("%d seeds, %d clients stopped, rebuilds: cache %d, undo %d, stored %d, mismatch %d", cacheFuzzSeeds, stopped,
		rebuilds(t, be, prometheus.SnapshotRebuildCache),
		rebuilds(t, be, prometheus.SnapshotRebuildCollected),
		rebuilds(t, be, prometheus.SnapshotRebuildStored),
		rebuilds(t, be, prometheus.SnapshotRebuildMismatch),
	)
	require.Zero(t, rebuilds(t, be, prometheus.SnapshotRebuildStored))
}

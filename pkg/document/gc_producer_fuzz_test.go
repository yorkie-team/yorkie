//go:build rgafuzz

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

// Paired-attribution fuzz for the Array producer rule ("seen implies never
// referenced again", docs/tasks/active/20260912-collection-changes-rga-insertion-todo.md).
// Every seed runs twice on advServer, with collection off and on, and only a
// seed whose control passes and whose collection-on run fails is counted. A
// fix is complete when that count is 0. It fails on main.
//
//	go test -tags rgafuzz ./pkg/document/ -run TestAdvArrayPaired -v
//
// Knobs (environment):
//
//	ADV_SEEDS=200       seeds per mix, starting at ADV_SEED_START=0
//	ADV_CLIENTS=3       clients; ADV_ROUNDS=10 rounds of edit-then-sync
//	ADV_UNDO=10         percent of local steps that are Undo or Redo
//	ADV_MIX=flat,nested which op mixes to run
//	ADV_LATE=1          clients from the third on attach at a random round
//	ADV_INFLIGHT=1      some syncs edit between the request and its reply
//	ADV_DISABLEGC=0     the last N clients attach without a row (decision K3)
//	ADV_NOSET=0         1 drops the set ops, the producers left open by K2
//	ADV_STACK=1         add the stack to a panic in a local op
//
// TestAdvArrayPairedTrace replays one seed (ADV_SEED, with the same knobs) and
// prints the change log, filtered by ADV_KEY.

package document_test

import (
	"fmt"
	"math/rand"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yorkie-team/yorkie/pkg/document/change"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/presence"
)

func advEnv(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

// advMix is one fuzz configuration.
type advMix struct {
	nested    bool
	late      bool
	inflight  bool
	undoPct   int
	noRow     int
	noSet     bool
	clients   int
	rounds    int
	traceHook func(srv *advServer)
}

func (m advMix) String() string {
	name := "flat"
	if m.nested {
		name = "nested"
	}
	return fmt.Sprintf("mix=%s late=%v inflight=%v undo=%d%% disableGC=%d noSet=%v clients=%d rounds=%d",
		name, m.late, m.inflight, m.undoPct, m.noRow, m.noSet, m.clients, m.rounds)
}

func advMixFromEnv(nested bool) advMix {
	return advMix{
		nested:   nested,
		late:     advEnv("ADV_LATE", 1) == 1,
		inflight: advEnv("ADV_INFLIGHT", 1) == 1,
		undoPct:  advEnv("ADV_UNDO", 10),
		noRow:    advEnv("ADV_DISABLEGC", 0),
		noSet:    advEnv("ADV_NOSET", 0) == 1,
		clients:  advEnv("ADV_CLIENTS", 3),
		rounds:   advEnv("ADV_ROUNDS", 10),
	}
}

// advFlatOp covers every Array position API: insert at any index, append at
// any length, delete, move by index, MoveFront, MoveLast, MoveBefore, set.
// With noSet the set draw does nothing, so the other draws stay paired.
func advFlatOp(r *json.Object, rnd *rand.Rand, tag string, noSet bool) {
	arr := r.GetArray("arr")
	n := arr.Len()
	switch rnd.Intn(8) {
	case 0:
		if n == 0 {
			arr.AddString(tag)
			return
		}
		arr.InsertStringAfter(rnd.Intn(n), tag)
	case 1:
		arr.AddString(tag)
	case 2:
		if n > 0 {
			arr.Delete(rnd.Intn(n))
		}
	case 3:
		if n >= 2 {
			arr.MoveAfterByIndex(rnd.Intn(n), rnd.Intn(n))
		}
	case 4:
		if n > 0 {
			arr.MoveFront(arr.Get(rnd.Intn(n)).CreatedAt())
		}
	case 5:
		if n > 0 {
			arr.MoveLast(arr.Get(rnd.Intn(n)).CreatedAt())
		}
	case 6:
		if n >= 2 {
			i, j := rnd.Intn(n), rnd.Intn(n)
			if i != j {
				arr.MoveBefore(arr.Get(i).CreatedAt(), arr.Get(j).CreatedAt())
			}
		}
	case 7:
		if n > 0 && !noSet {
			arr.SetString(rnd.Intn(n), tag)
		}
	}
}

// advNestedOp edits an array of arrays: the outer array gains, loses and
// reorders inner arrays while the inner arrays are edited.
func advNestedOp(r *json.Object, rnd *rand.Rand, tag string, noSet bool) {
	outer := r.GetArray("arr")
	n := outer.Len()
	k := rnd.Intn(8)
	switch k {
	case 0:
		outer.AddNewArray().AddString(tag)
		return
	case 1:
		if n > 0 {
			outer.Delete(rnd.Intn(n))
		}
		return
	case 2:
		if n >= 2 {
			outer.MoveAfterByIndex(rnd.Intn(n), rnd.Intn(n))
		}
		return
	}
	if n == 0 {
		return
	}
	inner := outer.GetArray(rnd.Intn(n))
	m := inner.Len()
	switch k {
	case 3, 4:
		inner.AddString(tag)
	case 5:
		if m > 0 {
			inner.Delete(rnd.Intn(m))
		}
	case 6:
		if m > 0 && !noSet {
			inner.SetString(rnd.Intn(m), tag)
		}
	case 7:
		if m >= 2 {
			inner.MoveAfterByIndex(rnd.Intn(m), rnd.Intn(m))
		}
	}
}

func advMixOp(c *advClient, rnd *rand.Rand, m advMix) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in local op: %v", r)
			if os.Getenv("ADV_STACK") == "1" {
				err = fmt.Errorf("%w\n%s", err, debug.Stack())
			}
		}
	}()
	if m.undoPct > 0 && rnd.Intn(100) < m.undoPct {
		if rnd.Intn(2) == 0 {
			err = c.doc.Undo()
		} else {
			err = c.doc.Redo()
		}
		if err != nil {
			return fmt.Errorf("undo/redo: %w", err)
		}
		return nil
	}
	tag := fmt.Sprintf("%s%d", c.id.String()[22:], rnd.Intn(100))
	return c.doc.Update(func(r *json.Object, _ *presence.Presence) error {
		if m.nested {
			advNestedOp(r, rnd, tag, m.noSet)
		} else {
			advFlatOp(r, rnd, tag, m.noSet)
		}
		return nil
	})
}

// runAdvMixSeed runs one seed and returns nil when every replica converged.
func runAdvMixSeed(t *testing.T, seed int64, gc bool, m advMix) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	rnd := rand.New(rand.NewSource(seed)) //nolint:gosec // seeded so a failing seed reproduces
	srv := newAdvServer()
	if m.traceHook != nil {
		defer m.traceHook(srv)
	}

	cs := newAdvClients(t, m.clients)
	start := make([]int, len(cs))
	attached := make([]bool, len(cs))
	for i, c := range cs {
		if m.late && i >= 2 {
			start[i] = 1 + rnd.Intn(m.rounds)
		}
		c.noRow = i >= len(cs)-m.noRow
	}

	if err := seenUpdate(cs[0], func(r *json.Object) {
		arr := r.SetNewArray("arr")
		if m.nested {
			arr.AddNewArray().AddString("a", "b")
			arr.AddNewArray().AddString("c", "d")
		} else {
			arr.AddString("a", "b", "c")
		}
	}); err != nil {
		return err
	}
	// Undo must not remove the root array itself.
	if err := cs[0].doc.ClearHistory(); err != nil {
		return err
	}
	for i, c := range cs {
		if start[i] > 0 {
			continue
		}
		if err := srv.sync(c, gc); err != nil {
			return fmt.Errorf("bootstrap sync: %w", err)
		}
		attached[i] = true
	}

	for round := range m.rounds {
		for i, c := range cs {
			if attached[i] && rnd.Intn(100) < 70 {
				if err := advMixOp(c, rnd, m); err != nil {
					return err
				}
			}
		}
		for i, c := range cs {
			switch {
			case !attached[i]:
				if round+1 < start[i] {
					continue
				}
				if err := srv.sync(c, gc); err != nil {
					return fmt.Errorf("attach sync: %w", err)
				}
				attached[i] = true
			case rnd.Intn(100) >= 55:
			case m.inflight && rnd.Intn(100) < 40:
				r := srv.request(c)
				if err := advMixOp(c, rnd, m); err != nil {
					return err
				}
				if err := srv.reply(r, gc); err != nil {
					return fmt.Errorf("sync: %w", err)
				}
			default:
				if err := srv.sync(c, gc); err != nil {
					return fmt.Errorf("sync: %w", err)
				}
			}
		}
	}
	if err := srv.syncAll(6, gc, cs...); err != nil {
		return fmt.Errorf("final sync: %w", err)
	}
	want := cs[0].doc.Marshal()
	for i, c := range cs[1:] {
		if got := c.doc.Marshal(); got != want {
			return fmt.Errorf("DIVERGED c0 vs c%d", i+1)
		}
	}
	return nil
}

func advCategory(err error) string {
	m := err.Error()
	switch {
	case strings.Contains(m, "DIVERGED"):
		return "diverged"
	case strings.Contains(m, "undo/redo"):
		return "undo"
	case strings.Contains(m, "panic"):
		return "panic"
	case strings.Contains(m, "not found"):
		return "notFound"
	case strings.Contains(m, "not applicable"):
		return "notApplicable"
	default:
		return "other"
	}
}

// TestAdvArrayPaired is the gate for the Array producer rule: 0 seeds where
// the control passes and collection fails.
func TestAdvArrayPaired(t *testing.T) {
	seeds := advEnv("ADV_SEEDS", 200)
	from := int64(advEnv("ADV_SEED_START", 0))
	for name := range strings.SplitSeq(envOr("ADV_MIX", "flat,nested"), ",") {
		m := advMixFromEnv(name == "nested")
		t.Run(name, func(t *testing.T) {
			onlyGC, onlyCtl, both := 0, 0, 0
			cats, bothCats := map[string]int{}, map[string]int{}
			first := map[string]string{}
			for s := from; s < from+int64(seeds); s++ {
				ctl := runAdvMixSeed(t, s, false, m)
				on := runAdvMixSeed(t, s, true, m)
				switch {
				case ctl == nil && on != nil:
					onlyGC++
					k := advCategory(on)
					cats[k]++
					if _, ok := first[k]; !ok {
						msg := on.Error()
						if len(msg) > 200 {
							msg = msg[:200]
						}
						first[k] = fmt.Sprintf("seed=%d %s", s, msg)
					}
				case ctl != nil && on == nil:
					onlyCtl++
				case ctl != nil && on != nil:
					both++
					k := "both " + advCategory(ctl)
					bothCats[advCategory(ctl)]++
					if _, ok := first[k]; !ok {
						first[k] = fmt.Sprintf("seed=%d control: %v", s, ctl)
					}
				}
			}
			t.Logf("SUMMARY %s seeds=%d..%d | onlyGCFails=%d onlyControlFails=%d bothFail=%d cats=%v bothCats=%v",
				m, from, from+int64(seeds)-1, onlyGC, onlyCtl, both, cats, bothCats)
			for k, v := range first {
				t.Logf("  first %s: %s", k, v)
			}
			if onlyGC > 0 {
				t.Errorf("%d seeds fail only with collection on", onlyGC)
			}
		})
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func advDescribe(ch *change.Change) string {
	var out strings.Builder
	fmt.Fprintf(&out, "%s[", ch.ID().ActorID().String()[22:])
	for _, op := range ch.Operations() {
		switch o := op.(type) {
		case *operations.Add:
			fmt.Fprintf(&out, " Add(par=%s prev=%s el=%s)",
				o.ParentCreatedAt().Key(), o.PrevCreatedAt().Key(), o.Value().CreatedAt().Key())
		case *operations.Move:
			fmt.Fprintf(&out, " Move(par=%s prev=%s el=%s at=%s)",
				o.ParentCreatedAt().Key(), o.PrevCreatedAt().Key(), o.CreatedAt().Key(), o.ExecutedAt().Key())
		case *operations.Remove:
			fmt.Fprintf(&out, " Remove(par=%s el=%s at=%s)",
				o.ParentCreatedAt().Key(), o.CreatedAt().Key(), o.ExecutedAt().Key())
		case *operations.ArraySet:
			fmt.Fprintf(&out, " ArraySet(par=%s el=%s at=%s)",
				o.ParentCreatedAt().Key(), o.CreatedAt().Key(), o.ExecutedAt().Key())
		default:
			fmt.Fprintf(&out, " %T", op)
		}
	}
	out.WriteString(" ]")
	return out.String()
}

// TestAdvArrayPairedTrace replays ADV_SEED with collection on and prints the
// change log, keeping lines that contain ADV_KEY.
func TestAdvArrayPairedTrace(t *testing.T) {
	m := advMixFromEnv(strings.Contains(envOr("ADV_MIX", "flat"), "nested"))
	key := os.Getenv("ADV_KEY")
	m.traceHook = func(srv *advServer) {
		for i, ch := range srv.log {
			if d := advDescribe(ch); key == "" || strings.Contains(d, key) {
				t.Logf("log[%d] %s", i, d)
			}
		}
	}
	t.Logf("%s seed=%d err=%v", m, advEnv("ADV_SEED", 0), runAdvMixSeed(t, int64(advEnv("ADV_SEED", 0)), true, m))
}

// TestAdvDisableGCProducer: a DisableGC attachment has no row, so minVV does
// not wait for it (I4). It appends after a tail the others purged. Expected to
// fail until decision K3 (reject its position ops, or count it in minVV).
func TestAdvDisableGCProducer(t *testing.T) {
	seenPaired(t, func(t *testing.T, gc bool) error {
		srv := newAdvServer()
		cs := newAdvClients(t, 3)
		a, b, d := cs[0], cs[1], cs[2]
		d.noRow = true

		if err := seenUpdate(a, func(r *json.Object) { r.SetNewArray("arr").AddString("a", "b", "c") }); err != nil {
			return err
		}
		if err := srv.syncAll(2, gc, a, b, d); err != nil {
			return err
		}
		if err := seenUpdate(a, func(r *json.Object) { r.GetArray("arr").Delete(2) }); err != nil {
			return err
		}
		if err := srv.syncAll(3, gc, a, b); err != nil {
			return err
		}
		// D has not pulled the removal: "c" is its last live slot.
		if err := seenUpdate(d, func(r *json.Object) { r.GetArray("arr").AddString("z") }); err != nil {
			return err
		}
		if err := srv.syncAll(2, gc, d, a, b); err != nil {
			return err
		}
		require.Equal(t, `{"arr":["a","b","z"]}`, a.doc.Marshal())
		return seenConverged(a, b, d)
	})
}

// TestAdvSetOnMovedElementGap: a set on a moved element is an ArraySet, which
// names the element's first slot. Its producer has seen that slot dead, and a
// peer that collected it places the value elsewhere and diverges. Without
// collection the value lands at that first slot, not where the element is. Expected to fail until decision
// K2 (replace at the current slot, or keep ArraySet and fence its slot).
func TestAdvSetOnMovedElementGap(t *testing.T) {
	seenPaired(t, func(t *testing.T, gc bool) error {
		srv := newAdvServer()
		cs := newAdvClients(t, 3)
		a, b, c := cs[0], cs[1], cs[2]

		if err := seenUpdate(a, func(r *json.Object) { r.SetNewArray("arr").AddString("a", "b", "c") }); err != nil {
			return err
		}
		if err := srv.syncAll(2, gc, a, b, c); err != nil {
			return err
		}
		// "a" moves after "c": its first slot is now dead. b and c collect
		// it while a holds it uncollected.
		if err := seenUpdate(a, func(r *json.Object) { r.GetArray("arr").MoveAfterByIndex(2, 0) }); err != nil {
			return err
		}
		if err := srv.syncAll(1, gc, a, b, c, b, c); err != nil {
			return err
		}
		if err := seenUpdate(a, func(r *json.Object) { r.GetArray("arr").SetInteger(2, 7) }); err != nil {
			return err
		}
		if err := srv.syncAll(2, gc, a, b, c); err != nil {
			return err
		}
		// As on main, the value lands after the first slot: [7,"b","c"].
		require.Equal(t, `{"arr":[7,"b","c"]}`, a.doc.Marshal())
		return seenConverged(a, b, c)
	})
}

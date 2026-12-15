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

// Oracles for the undo/redo regression class that killed attempt 5 of the
// producer rule (docs/tasks/active/20260912-collection-changes-rga-insertion-todo.md):
// a change to how history replays, visible without any collection. A
// candidate fix that lowers onlyGCFails in TestAdvArrayPaired must not move
// these numbers.
//
// TestAdvUndoOracleSingle drives one replica through random Array edits and
// Undo/Redo and checks every Undo against the Marshal() taken before the
// change it reverses, and every Redo against the one taken after. It runs
// each seed with collection off and with local collection at random points.
//
//	ORACLE single gc=<off|on> mismatch=N error=N seeds=N ...
//
// Knobs: ADV_SEEDS=200, ADV_SEED_START=0, ADV_MIX=flat,nested, ADV_NOSET=0,
// ADV_ORACLE_STEPS=60 steps per seed, ADV_ORACLE_UNDO=35 percent of steps that
// are Undo or Redo, ADV_ORACLE_GC=20 percent of steps followed by a collection
// (gc=on only), ADV_ORACLE_VERBOSE=1 to log the first failures,
// ADV_ORACLE_TRACE=<seed> to log the state before every step of that seed.
// ADV_SINGLE_GOLDEN_WRITE=<path> appends each seed's outcome to a golden file
// and ADV_SINGLE_GOLDEN=<path> compares against one, adding
// "regress=N fixed=N changed=N missing=N" to the line. Main itself is not at
// mismatch=0: an Array element is named by identity, not by slot, so a set
// on a moved element (K2), or a reverse whose anchor element moved since it
// was captured, does not always land where the element was. The golden is
// what separates a regression from those.
//
// TestAdvUndoGolden runs the TestAdvArrayPaired seed loop (same knobs, same
// draws) with collection off and records every replica's final Marshal() per
// seed. ADV_GOLDEN_WRITE=<path> appends the results to a golden file;
// ADV_GOLDEN=<path> compares against one, keyed by mix configuration and seed.
//
//	ORACLE golden differs=N diverged=N seeds=N missing=N errors=N
//
// differs counts seeds whose result is not the golden one, diverged seeds
// whose replicas end in different states, missing seeds the golden has no
// entry for (another configuration or seed range), errors seeds that failed
// with an error rather than ending in a state.

package document_test

import (
	"bufio"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/yorkie-team/yorkie/pkg/document"
	"github.com/yorkie-team/yorkie/pkg/document/json"
)

// oracleCounts is what one TestAdvUndoOracleSingle configuration measured.
type oracleCounts struct {
	seeds    int
	mismatch int
	errors   int
	drift    int
	lost     int
	steps    int
	undos    int
	purged   int
	first    []string

	// outcome is the per-seed result compared against a single golden:
	// "ok <final state>", "mismatch@<step>" or "error@<step>".
	outcome string
}

func (o *oracleCounts) add(p oracleCounts) {
	o.seeds += p.seeds
	o.mismatch += p.mismatch
	o.errors += p.errors
	o.drift += p.drift
	o.lost += p.lost
	o.steps += p.steps
	o.undos += p.undos
	o.purged += p.purged
	o.first = append(o.first, p.first...)
}

// oracleEntry is the model of one history entry: the states the document had
// before and after the change the entry reverses.
type oracleEntry struct{ before, after string }

func oraclePush(s []oracleEntry, e oracleEntry) []oracleEntry {
	if len(s) >= document.MaxUndoRedoStackDepth {
		s = s[1:]
	}
	return append(s, e)
}

func oracleTop(s []document.HistoryOperation) *document.HistoryOperation {
	if len(s) == 0 {
		return nil
	}
	return &s[0]
}

// runOracleSingleSeed runs one seed and reports into its own counts. The
// stacks of the model follow the real stacks' pushes (an entry is pushed only
// when the real stack gained one), so the oracle checks the states the
// history restores, not which edits are undoable.
func runOracleSingleSeed(t *testing.T, seed int64, nested, gc bool) (res oracleCounts) {
	res.seeds = 1
	steps := advEnv("ADV_ORACLE_STEPS", 60)
	undoPct := advEnv("ADV_ORACLE_UNDO", 35)
	gcPct := advEnv("ADV_ORACLE_GC", 20)
	noSet := advEnv("ADV_NOSET", 0) == 1
	verbose := advEnv("ADV_ORACLE_VERBOSE", 0) == 1

	var step int
	fail := func(kind *int, format string, args ...any) {
		*kind++
		label := "mismatch"
		switch kind {
		case &res.errors:
			label = "error"
		case &res.drift:
			label = "drift"
		}
		res.outcome = fmt.Sprintf("%s@%d", label, step)
		if verbose {
			res.first = append(res.first, fmt.Sprintf("seed=%d nested=%v gc=%v step=%d: %s",
				seed, nested, gc, step, fmt.Sprintf(format, args...)))
		}
	}
	defer func() {
		if r := recover(); r != nil {
			fail(&res.errors, "panic: %v", r)
		}
	}()

	rnd := rand.New(rand.NewSource(seed)) //nolint:gosec // seeded so a failing seed reproduces
	c := newAdvClients(t, 1)[0]
	d := c.doc
	if err := seenUpdate(c, func(r *json.Object) {
		arr := r.SetNewArray("arr")
		if nested {
			arr.AddNewArray().AddString("a", "b")
			arr.AddNewArray().AddString("c", "d")
		} else {
			arr.AddString("a", "b", "c")
		}
	}); err != nil {
		fail(&res.errors, "init: %v", err)
		return res
	}
	if err := d.ClearHistory(); err != nil {
		fail(&res.errors, "clear history: %v", err)
		return res
	}

	m := advMix{nested: nested, noSet: noSet}
	var undo, redo []oracleEntry
	trace := os.Getenv("ADV_ORACLE_TRACE") == strconv.FormatInt(seed, 10)
	for step = range steps {
		if trace {
			t.Logf("trace step=%d undo=%d %s", step, len(undo), d.Marshal())
		}
		res.steps++
		before := d.Marshal()
		undoTop := oracleTop(d.UndoStackTopForTest())
		redoTop := oracleTop(d.RedoStackTopForTest())

		if rnd.Intn(100) < undoPct {
			res.undos++
			isUndo := rnd.Intn(2) == 0
			var err error
			if isUndo {
				err = d.Undo()
			} else {
				err = d.Redo()
			}
			if err != nil {
				fail(&res.errors, "undo=%v: %v", isUndo, err)
				return res
			}
			after := d.Marshal()
			from, to := &undo, &redo
			if !isUndo {
				from, to = &redo, &undo
			}
			if len(*from) == 0 {
				if after != before {
					fail(&res.mismatch, "undo=%v on an empty stack changed %s to %s", isUndo, before, after)
					return res
				}
			} else {
				e := (*from)[len(*from)-1]
				*from = (*from)[:len(*from)-1]
				want := e.before
				if !isUndo {
					want = e.after
				}
				if after != want {
					fail(&res.mismatch, "undo=%v: want %s, got %s", isUndo, want, after)
					return res
				}
				// The reverse lands on the other stack only when the replay
				// produced operations.
				pushed := oracleTop(d.RedoStackTopForTest()) != redoTop
				if !isUndo {
					pushed = oracleTop(d.UndoStackTopForTest()) != undoTop
				}
				if pushed {
					*to = oraclePush(*to, e)
				} else {
					res.lost++
				}
			}
		} else {
			tag := fmt.Sprintf("v%d", step)
			if err := seenUpdate(c, func(r *json.Object) {
				if m.nested {
					advNestedOp(r, rnd, tag, m.noSet)
				} else {
					advFlatOp(r, rnd, tag, m.noSet)
				}
			}); err != nil {
				fail(&res.errors, "update: %v", err)
				return res
			}
			after := d.Marshal()
			if oracleTop(d.UndoStackTopForTest()) != undoTop {
				undo = oraclePush(undo, oracleEntry{before: before, after: after})
			}
			if d.RedoStackTopForTest() == nil {
				redo = nil
			}
		}

		if len(undo) != d.UndoStackLenForTest() {
			fail(&res.drift, "model undo depth %d, real %d", len(undo), d.UndoStackLenForTest())
			return res
		}

		if gc && rnd.Intn(100) < gcPct {
			res.purged += d.GarbageCollect(d.VersionVector())
		}
	}
	res.outcome = "ok " + strconv.Quote(d.Marshal())
	return res
}

// TestAdvUndoOracleSingle is the single-replica history oracle. On main both
// configurations report mismatch=0 error=0 unless noted in the task document.
func TestAdvUndoOracleSingle(t *testing.T) {
	seeds := advEnv("ADV_SEEDS", 200)
	from := int64(advEnv("ADV_SEED_START", 0))
	mixes := strings.Split(envOr("ADV_MIX", "flat,nested"), ",")
	golden, w, closeW := goldenOpen(t, "ADV_SINGLE_GOLDEN", "ADV_SINGLE_GOLDEN_WRITE")
	defer closeW()
	cfg := fmt.Sprintf("single steps=%d undo=%d gcpct=%d noSet=%v",
		advEnv("ADV_ORACLE_STEPS", 60), advEnv("ADV_ORACLE_UNDO", 35),
		advEnv("ADV_ORACLE_GC", 20), advEnv("ADV_NOSET", 0) == 1)
	for _, gc := range []bool{false, true} {
		var total oracleCounts
		regress, fixed, changed, missing := 0, 0, 0, 0
		for _, name := range mixes {
			var mix oracleCounts
			for s := from; s < from+int64(seeds); s++ {
				r := runOracleSingleSeed(t, s, name == oracleNestedMix, gc)
				mix.add(r)
				key := fmt.Sprintf("%s gc=%s mix=%s\t%d", cfg, onOff(gc), name, s)
				if w != nil {
					if _, err := fmt.Fprintf(w, "%s\t%s\n", key, r.outcome); err != nil {
						t.Fatalf("write golden: %v", err)
					}
				}
				if golden == nil {
					continue
				}
				want, ok := golden[key]
				wantOK, gotOK := strings.HasPrefix(want, "ok "), strings.HasPrefix(r.outcome, "ok ")
				switch {
				case !ok:
					missing++
				case wantOK && !gotOK:
					regress++
					total.first = append(total.first, fmt.Sprintf("regress %s: %s", key, r.outcome))
				case !wantOK && gotOK:
					fixed++
				case want != r.outcome:
					changed++
				}
			}
			t.Logf("ORACLE-MIX single gc=%s mix=%s mismatch=%d error=%d seeds=%d drift=%d lost=%d steps=%d undos=%d purged=%d",
				onOff(gc), name, mix.mismatch, mix.errors, mix.seeds, mix.drift, mix.lost, mix.steps, mix.undos, mix.purged)
			total.add(mix)
		}
		for i, f := range total.first {
			if i >= 5 {
				break
			}
			t.Logf("  first %s", f)
		}
		// Printed on stdout as well so that a summary survives without -v.
		line := fmt.Sprintf("ORACLE single gc=%s mismatch=%d error=%d seeds=%d drift=%d lost=%d steps=%d undos=%d purged=%d",
			onOff(gc), total.mismatch, total.errors, total.seeds, total.drift, total.lost,
			total.steps, total.undos, total.purged)
		if golden != nil {
			// regress: passed on the golden, fails now. fixed: the reverse.
			// changed: both pass (or both fail) with a different outcome.
			line += fmt.Sprintf(" regress=%d fixed=%d changed=%d missing=%d", regress, fixed, changed, missing)
		}
		t.Log(line)
		fmt.Println(line)
	}
}

// oracleNestedMix is the ADV_MIX name of the nested mix.
const oracleNestedMix = "nested"

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// runAdvGoldenSeed is runAdvMixSeed with collection off, returning every
// replica's final state. It must draw from rnd exactly as runAdvMixSeed does
// so that a seed means the same workload in both tests.
func runAdvGoldenSeed(t *testing.T, seed int64, m advMix) (states []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	const gc = false
	rnd := rand.New(rand.NewSource(seed)) //nolint:gosec // seeded so a failing seed reproduces
	srv := newAdvServer()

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
		return nil, err
	}
	if err := cs[0].doc.ClearHistory(); err != nil {
		return nil, err
	}
	for i, c := range cs {
		if start[i] > 0 {
			continue
		}
		if err := srv.sync(c, gc); err != nil {
			return nil, fmt.Errorf("bootstrap sync: %w", err)
		}
		attached[i] = true
	}

	for round := range m.rounds {
		for i, c := range cs {
			if attached[i] && rnd.Intn(100) < 70 {
				if err := advMixOp(c, rnd, m); err != nil {
					return nil, err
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
					return nil, fmt.Errorf("attach sync: %w", err)
				}
				attached[i] = true
			case rnd.Intn(100) >= 55:
			case m.inflight && rnd.Intn(100) < 40:
				r := srv.request(c)
				if err := advMixOp(c, rnd, m); err != nil {
					return nil, err
				}
				if err := srv.reply(r, gc); err != nil {
					return nil, fmt.Errorf("sync: %w", err)
				}
			default:
				if err := srv.sync(c, gc); err != nil {
					return nil, fmt.Errorf("sync: %w", err)
				}
			}
		}
	}
	if err := srv.syncAll(6, gc, cs...); err != nil {
		return nil, fmt.Errorf("final sync: %w", err)
	}
	for _, c := range cs {
		states = append(states, c.doc.Marshal())
	}
	return states, nil
}

func goldenKey(m advMix, seed int64) string {
	return fmt.Sprintf("%s\t%d", m, seed)
}

func goldenRead(t *testing.T, path string) map[string]string {
	f, err := os.Open(path) //nolint:gosec // test-only path from the environment
	if err != nil {
		t.Fatalf("open golden: %v", err)
	}
	defer func() { _ = f.Close() }()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		parts := strings.SplitN(sc.Text(), "\t", 3)
		if len(parts) != 3 {
			continue
		}
		out[parts[0]+"\t"+parts[1]] = parts[2]
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read golden: %v", err)
	}
	return out
}

// goldenOpen reads the golden named by readEnv and opens the one named by
// writeEnv for appending. Either may be unset.
func goldenOpen(t *testing.T, readEnv, writeEnv string) (map[string]string, *bufio.Writer, func()) {
	var golden map[string]string
	if p := os.Getenv(readEnv); p != "" {
		golden = goldenRead(t, p)
	}
	p := os.Getenv(writeEnv)
	if p == "" {
		return golden, nil, func() {}
	}
	// test-only path from the environment
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec
	if err != nil {
		t.Fatalf("open golden for write: %v", err)
	}
	w := bufio.NewWriter(f)
	return golden, w, func() {
		_ = w.Flush()
		_ = f.Close()
	}
}

// TestAdvUndoGolden compares the collection-off outcome of the paired seeds
// with a golden file recorded on main.
func TestAdvUndoGolden(t *testing.T) {
	seeds := advEnv("ADV_SEEDS", 200)
	from := int64(advEnv("ADV_SEED_START", 0))
	golden, w, closeW := goldenOpen(t, "ADV_GOLDEN", "ADV_GOLDEN_WRITE")
	defer closeW()

	differs, diverged, missing, errs, total := 0, 0, 0, 0, 0
	var first []string
	for name := range strings.SplitSeq(envOr("ADV_MIX", "flat,nested"), ",") {
		m := advMixFromEnv(name == oracleNestedMix)
		for s := from; s < from+int64(seeds); s++ {
			total++
			states, err := runAdvGoldenSeed(t, s, m)
			var result string
			if err != nil {
				errs++
				result = "err " + advCategory(err)
			} else {
				for _, st := range states[1:] {
					if st != states[0] {
						diverged++
						break
					}
				}
				result = "ok " + strconv.Quote(strings.Join(states, "\x1f"))
			}
			key := goldenKey(m, s)
			if w != nil {
				if _, err := fmt.Fprintf(w, "%s\t%s\n", key, result); err != nil {
					t.Fatalf("write golden: %v", err)
				}
			}
			if golden != nil {
				want, ok := golden[key]
				switch {
				case !ok:
					missing++
				case want != result:
					differs++
					if len(first) < 5 {
						first = append(first, fmt.Sprintf("%s: want %.160s got %.160s", key, want, result))
					}
				}
			}
		}
	}
	for _, f := range first {
		t.Logf("  differs %s", f)
	}
	line := fmt.Sprintf("ORACLE golden differs=%d diverged=%d seeds=%d missing=%d errors=%d",
		differs, diverged, total, missing, errs)
	t.Log(line)
	fmt.Println(line)
}

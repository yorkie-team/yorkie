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

package document_test

import (
	"fmt"
	"os"
	"strconv"
	"testing"
)

// TestTextUndoPaired attributes Text undo failures to collection: every seed
// of the undoFuzzSeed model runs with GC off and with GC on, and
// onlyGCFails counts the seeds where only the GC run fails. It only reports.
//
//	TP_SEEDS=4000 TP_CLIENTS=3 TP_STEPS=80 TP_INS=100 \
//	  go test -tags rgafuzz ./pkg/document/ -run 'TestTextUndoPaired$' -v
//
// TP_DISABLEGC=1 attaches the first client with DisableGC.
func TestTextUndoPaired(t *testing.T) {
	env := func(key string, def int) int {
		if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
			return v
		}
		return def
	}
	seeds, start := env("TP_SEEDS", 1000), env("TP_START", 0)
	clients, steps, ins := env("TP_CLIENTS", 3), env("TP_STEPS", 40), env("TP_INS", 100)
	disableGC := os.Getenv("TP_DISABLEGC") != ""
	verbose := os.Getenv("TP_V") != ""

	onlyGC, onlyControl, both := 0, 0, 0
	for seed := int64(start); seed < int64(start+seeds); seed++ {
		off := undoFuzzSeed(t, seed, false, disableGC, ins, clients, steps)
		on := undoFuzzSeed(t, seed, true, disableGC, ins, clients, steps)
		switch {
		case off == "" && on != "":
			onlyGC++
			if verbose {
				t.Logf("seed %d: %s", seed, on)
			}
		case off != "" && on == "":
			onlyControl++
			t.Logf("control seed %d: %s", seed, off)
		case off != "" && on != "":
			both++
			t.Logf("both seed %d: %s | %s", seed, off, on)
		}
	}
	fmt.Printf("TEXTPAIRED ins=%d clients=%d steps=%d seeds=%d onlyGCFails=%d onlyControlFails=%d bothFail=%d\n",
		ins, clients, steps, seeds, onlyGC, onlyControl, both)
}

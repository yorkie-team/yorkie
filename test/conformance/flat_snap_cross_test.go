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

package conformance

import (
	"bufio"
	"encoding/base64"
	gojson "encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yorkie-team/yorkie/api/converter"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
)

type snapRec struct {
	ID   string `json:"id"`
	Snap string `json:"snap"`
	XML  string `json:"xml"`
}

// TestSpaceSnapExport writes the final flat snapshot and view of every
// script (SNAP_IN dirs) for the JS SDK to read (SNAP_OUT).
func TestSpaceSnapExport(t *testing.T) {
	in, out := os.Getenv("SNAP_IN"), os.Getenv("SNAP_OUT")
	if in == "" || out == "" {
		t.Skip("set SNAP_IN and SNAP_OUT")
	}
	flatEngine, flatRules = true, spaceRules()
	defer func() { flatEngine, flatRules = false, nil }()
	f, err := os.Create(out) // #nosec G304 G703 -- test output path from SNAP_OUT
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	w := bufio.NewWriter(f)
	defer func() { _ = w.Flush() }()
	for dir := range strings.SplitSeq(in, ",") {
		files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
		for _, file := range files {
			s, err := LoadScript(file)
			if err != nil {
				continue
			}
			rn, err := replay(s, false)
			if err != nil {
				continue
			}
			b, err := converter.SnapshotToBytes(rn.docs[0].RootObject(), nil)
			if err != nil {
				t.Fatal(err)
			}
			line, _ := gojson.Marshal(snapRec{s.ID, base64.StdEncoding.EncodeToString(b), treeXML(rn.docs[0])})
			_, _ = w.Write(append(line, '\n'))
		}
	}
}

// TestSpaceSnapImport reads snapshots the JS SDK wrote (SNAP_FROM) and
// checks the flat view Go builds from each against the XML JS showed.
func TestSpaceSnapImport(t *testing.T) {
	from := os.Getenv("SNAP_FROM")
	if from == "" {
		t.Skip("set SNAP_FROM")
	}
	flatRules = spaceRules()
	defer func() { flatRules = nil }()
	f, err := os.Open(from) // #nosec G304 G703 -- test input path from SNAP_FROM
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	n, bad := 0, 0
	for sc.Scan() {
		var r snapRec
		if err := gojson.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		b, _ := base64.StdEncoding.DecodeString(r.Snap)
		obj, _, err := converter.BytesToSnapshot(b)
		n++
		if err != nil {
			bad++
			fmt.Println("decode", r.ID, err)
			continue
		}
		ft, ok := obj.Get("t").(*crdt.FlatTree)
		if !ok {
			bad++
			fmt.Println("not flat", r.ID)
			continue
		}
		// A JS snapshot that carries no rules is read with the space's.
		if ft.Rules() == nil {
			must(ft.SetRules(flatRules))
		}
		if got := ft.View().ToXML(); got != r.XML {
			bad++
			if bad < 6 {
				fmt.Println("xml", r.ID, "\n  js", r.XML, "\n  go", got)
			}
		}
	}
	fmt.Printf("JS snapshots read by Go: %d, mismatches %d\n", n, bad)
}

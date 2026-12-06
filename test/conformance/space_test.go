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
	"crypto/sha256"
	"encoding/hex"
	gojson "encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/json"
	yjson "github.com/yorkie-team/yorkie/pkg/document/yson"
)

// The tree space runs script sets and writes one judged record per script,
// so two runs (before and after a Tree change) can be compared cell by cell.
//
//	SPACE_IN=<dir>[,<dir>...]  scripts to run (every *.json)
//	SPACE_OUT=<file>           one JSON line per script
//	SPACE_ENGINE=tree|flat     engine under test: Tree, or FlatTree (Tree v3)
//
// Judgments: L0 converge (the same XML on every replica, and in minvv mode), L1 no error (I2), L2 preserve (no text
// lost or duplicated; computed when every replica makes at most one op before
// a single exchange, as the pair cells do), L3 shape (recorded, not judged,
// without a schema: empty elements, text under the root, mixed parents).

// SpaceRecord is one judged run.
type SpaceRecord struct {
	ID     string `json:"id"`
	File   string `json:"file"`
	Engine string `json:"engine"`
	Result string `json:"result"`
	Checks string `json:"checks"`
	L0     bool   `json:"L0"`
	// ShapeOnly is a divergence of the internal shape (tombstones, node
	// splits) while every replica shows the same XML. It is kept out of L0.
	ShapeOnly bool    `json:"shapeOnly,omitempty"`
	L1        bool    `json:"L1"`
	L2        *bool   `json:"L2"`
	L2Detail  string  `json:"L2detail,omitempty"`
	L3        SpaceL3 `json:"L3"`
	// L3s is L3 judged against the context's schema (a/ scripts only).
	L3s      *SpaceSchemaL3 `json:"L3s,omitempty"`
	L4       *bool          `json:"L4,omitempty"`
	L4Detail string         `json:"L4detail,omitempty"`
	// L5 is the change events judgment (flat engine only, see eventsJudge).
	L5       *bool  `json:"L5,omitempty"`
	L5Detail string `json:"L5detail,omitempty"`
	// Mat and Clash count the materializations of the run and the ones
	// where a real node inside the virtual ones has a level their markers
	// close, Moved the ones that changed the view (flat engine only).
	Mat      int      `json:"mat,omitempty"`
	Clash    int      `json:"clash,omitempty"`
	Moved    int      `json:"moved,omitempty"`
	XML      []string `json:"xml"`
	Vis      string   `json:"vis"`
	Internal string   `json:"internal"`
	// Steps are the step lines of the run (SPACE_STEPS=1): what each near
	// or pick step resolved to.
	Steps []string `json:"steps,omitempty"`
	Err   string   `json:"err,omitempty"`
}

// SpaceL3 is the shape of the final tree.
type SpaceL3 struct {
	Empty      int `json:"empty"`
	TextAtRoot int `json:"textAtRoot"`
	Mixed      int `json:"mixed"`
}

func TestSpaceRun(t *testing.T) {
	in, out := os.Getenv("SPACE_IN"), os.Getenv("SPACE_OUT")
	if in == "" || out == "" {
		t.Skip("set SPACE_IN and SPACE_OUT")
	}
	engine := os.Getenv("SPACE_ENGINE")
	if engine == "" {
		engine = "tree"
	}
	switch engine {
	case "tree":
	case spaceEngineFlat:
		flatEngine = true
		if os.Getenv("SPACE_SCHEMA") != "none" {
			flatRules = spaceRules()
		}
		json.FlatMaterializeHook = func(clash, moved bool) {
			flatMaterializations++
			if clash {
				flatLevelClashes++
			}
			if moved {
				flatMoved++
			}
		}
		defer func() {
			flatEngine, flatRules, json.FlatMaterializeHook = false, nil, nil
		}()
	default:
		t.Fatalf("SPACE_ENGINE=%s: tree or flat", engine)
	}
	var files []string
	for _, dir := range strings.Split(in, ",") {
		matches, err := filepath.Glob(filepath.Join(dir, "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, matches...)
	}
	sort.Strings(files)
	f, err := os.Create(out) // #nosec G304 G703 -- test output path from SPACE_OUT
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	w := bufio.NewWriter(f)
	defer func() { _ = w.Flush() }()
	for _, file := range files {
		rec := runSpace(file, engine)
		b, err := gojson.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(append(b, '\n'))
	}
	t.Logf("%d scripts → %s", len(files), out)
	if engine == spaceEngineFlat {
		t.Logf("materializations %d, level clashes %d, view moved %d", flatMaterializations, flatLevelClashes, flatMoved)
		// what the block index did, next to the records
		st := crdt.FlatIndexStats()
		b, err := gojson.MarshalIndent(st, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(out+".index.json", b, 0o600); err != nil { // #nosec G703 -- test output path from SPACE_OUT
			t.Fatal(err)
		}
		t.Logf("block index: scripts' views %d incremental, %d full, check %d/%d mismatches",
			st.Incremental, st.Full, st.Mismatches, st.Checked)
	}
}

func runSpace(file, engine string) SpaceRecord {
	rec := SpaceRecord{File: filepath.Base(file), Engine: engine}
	s, err := LoadScript(file)
	if err != nil {
		rec.Result, rec.Err = ResultError, err.Error()
		return rec
	}
	rec.ID = s.ID
	if usesCellOps(s.Steps) {
		rec.Result, rec.Err = "unsupported", "cell ops are not supported"
		return rec
	}
	if engine == spaceEngineFlat && os.Getenv("SPACE_SCHEMA") == "" {
		flatRules = flatRulesFor(s.ID)
	}
	m0, c0, v0 := flatMaterializations, flatLevelClashes, flatMoved
	r := Run(s)
	rec.Mat, rec.Clash, rec.Moved = flatMaterializations-m0, flatLevelClashes-c0, flatMoved-v0
	rec.Result, rec.Checks, rec.XML, rec.Err = r.Result, r.Checks.String(), r.XML, r.Err
	xmlSame := len(r.XML) > 0
	for i := 1; i < len(r.XML); i++ {
		if r.XML[i] != r.XML[0] {
			xmlSame = false
		}
	}
	rec.L0 = xmlSame && r.Checks.I4
	rec.ShapeOnly = xmlSame && !r.Checks.I1
	rec.L1 = r.Checks.I2
	rec.Internal = r.Digest
	if os.Getenv("SPACE_STEPS") == "1" {
		rec.Steps = r.Steps
	}
	if len(r.XML) > 0 {
		rec.L3 = shapeOf(r.XML[0])
		if ok, detail, applies := preservedScript(s, r.XML[0]); applies {
			rec.L2, rec.L2Detail = &ok, detail
		}
		if sc := contextSchema(s.ID); sc != nil {
			l3 := judgeSchema(sc, r.XML[0])
			rec.L3s = &l3
		}
		if r.Result != ResultError && !hasHistory(s) && os.Getenv("SPACE_NO_L4") == "" {
			ok, detail := snapContinues(s, r.XML)
			rec.L4, rec.L4Detail = &ok, detail
		}
		if engine == spaceEngineFlat && os.Getenv("SPACE_NO_L5") == "" {
			ok, detail := eventsJudge(s)
			rec.L5, rec.L5Detail = &ok, detail
		}
	}
	h := sha256.New()
	for _, x := range r.XML {
		h.Write([]byte(x + "\n"))
	}
	h.Write([]byte(rec.Result))
	rec.Vis = hex.EncodeToString(h.Sum(nil))[:16]
	return rec
}

var tagRe = regexp.MustCompile(`<[^>]*>`)

// tokensOf lists the root's index tokens: an element's open and close, and
// each character of a text.
func tokensOf(n *yjson.TreeNode, out *[]rune, root bool) {
	if n.Type == textType {
		*out = append(*out, []rune(n.Value)...)
		return
	}
	if !root {
		*out = append(*out, 0)
	}
	for i := range n.Children {
		tokensOf(&n.Children[i], out, false)
	}
	if !root {
		*out = append(*out, 0)
	}
}

func textOfNodes(ns []*yjson.TreeNode) string {
	var sb strings.Builder
	var walk func(n *yjson.TreeNode)
	walk = func(n *yjson.TreeNode) {
		if n.Type == textType {
			sb.WriteString(n.Value)
			return
		}
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	for _, n := range ns {
		walk(n)
	}
	return sb.String()
}

var tokRe = regexp.MustCompile(`<(/?)([a-zA-Z0-9_-]+)[^>]*?(/?)>|[^<]+`)

// shapeOf counts empty elements, text directly under the root and parents
// holding both text and elements in a final XML.
func shapeOf(xml string) SpaceL3 {
	type frame struct {
		hasText, hasElem bool
		children         int
	}
	var l3 SpaceL3
	var stack []*frame
	for _, m := range tokRe.FindAllStringSubmatch(xml, -1) {
		switch {
		case m[2] == "":
			if len(stack) == 1 {
				l3.TextAtRoot++
			}
			if len(stack) > 0 {
				stack[len(stack)-1].hasText = true
				stack[len(stack)-1].children++
			}
		case m[1] == "/":
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if top.children == 0 && len(stack) > 0 {
				l3.Empty++
			}
			if top.hasText && top.hasElem {
				l3.Mixed++
			}
		case m[3] == "/":
			if len(stack) > 0 {
				stack[len(stack)-1].hasElem = true
				stack[len(stack)-1].children++
			}
			l3.Empty++
		default:
			if len(stack) > 0 {
				stack[len(stack)-1].hasElem = true
				stack[len(stack)-1].children++
			}
			stack = append(stack, &frame{})
		}
	}
	return l3
}

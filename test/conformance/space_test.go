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

	yjson "github.com/yorkie-team/yorkie/pkg/document/yson"
)

// The tree space runs script sets and writes one judged record per script,
// so two runs (before and after a Tree change) can be compared cell by cell.
//
//	SPACE_IN=<dir>[,<dir>...]  scripts to run (every *.json)
//	SPACE_OUT=<file>           one JSON line per script
//	SPACE_ENGINE=tree          engine under test (only tree exists yet)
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
	ShapeOnly bool     `json:"shapeOnly,omitempty"`
	L1        bool     `json:"L1"`
	L2        *bool    `json:"L2"`
	L2Detail  string   `json:"L2detail,omitempty"`
	L3        SpaceL3  `json:"L3"`
	XML       []string `json:"xml"`
	Vis       string   `json:"vis"`
	Internal  string   `json:"internal"`
	Err       string   `json:"err,omitempty"`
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
	if engine != "tree" {
		t.Fatalf("SPACE_ENGINE=%s: only tree exists yet", engine)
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
}

func runSpace(file, engine string) SpaceRecord {
	rec := SpaceRecord{File: filepath.Base(file), Engine: engine}
	s, err := LoadScript(file)
	if err != nil {
		rec.Result, rec.Err = ResultError, err.Error()
		return rec
	}
	rec.ID = s.ID
	r := Run(s)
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
	if len(r.XML) > 0 {
		rec.L3 = shapeOf(r.XML[0])
		if ok, detail, applies := preserved(s, r.XML[0]); applies {
			rec.L2, rec.L2Detail = &ok, detail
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

// preserved checks L2 for scripts whose replicas each make at most one op on
// the initial tree before one exchange: the final text must be the initial
// characters no op removed plus every inserted text, nothing more or less.
func preserved(s *Script, finalXML string) (ok bool, detail string, applies bool) {
	if s.Init.Node == nil || len(s.Steps) == 0 || s.Steps[len(s.Steps)-1].Op != opExchange {
		return false, "", false
	}
	var toks []rune
	tokensOf(s.Init.Node, &toks, true)
	removed := make([]bool, len(toks))
	var inserted strings.Builder
	seen := map[int]bool{}
	for _, st := range s.Steps[:len(s.Steps)-1] {
		if seen[st.R] {
			return false, "", false
		}
		seen[st.R] = true
		switch st.Op {
		case opEdit:
			if st.From < 0 || st.To > len(toks) || st.From > st.To {
				return false, "", false
			}
			for i := st.From; i < st.To; i++ {
				removed[i] = true
			}
			inserted.WriteString(st.Text)
			inserted.WriteString(textOfNodes(st.nodes))
		case opStyle, opRemoveStyle:
		default:
			return false, "", false
		}
	}
	want := map[rune]int{}
	for i, c := range toks {
		if c != 0 && !removed[i] {
			want[c]++
		}
	}
	for _, c := range inserted.String() {
		want[c]++
	}
	got := map[rune]int{}
	for _, c := range tagRe.ReplaceAllString(finalXML, "") {
		got[c]++
	}
	var lost, extra []string
	for c, n := range want {
		if got[c] < n {
			lost = append(lost, strings.Repeat(string(c), n-got[c]))
		}
	}
	for c, n := range got {
		if want[c] < n {
			extra = append(extra, strings.Repeat(string(c), n-want[c]))
		}
	}
	sort.Strings(lost)
	sort.Strings(extra)
	if len(lost) == 0 && len(extra) == 0 {
		return true, "", true
	}
	return false, "lost=" + strings.Join(lost, "") + " extra=" + strings.Join(extra, ""), true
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

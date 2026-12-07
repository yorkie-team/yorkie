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
	"html"
	"strings"
	"unicode/utf16"
)

// Near actions: type the step's text right after the marker, split there
// (level 1 or 2), or style the element holding the marker.
const (
	nearType   = "type"
	nearEnter  = "enter"
	nearEnter2 = "enter2"
	nearStyle  = "style"
)

// nearStep resolves a near step against the view XML of its replica: the
// edit or style it stands for, or false when the marker is not in the view
// (or, for style, sits right under the root).
func nearStep(xml string, st Step) (Step, bool) {
	after, open, ok := nearIndex(xml, []rune(st.Find)[0])
	if !ok {
		return Step{}, false
	}
	switch st.Do {
	case nearType:
		return Step{Op: opEdit, From: after, To: after, Text: st.Text}, true
	case nearEnter:
		return Step{Op: opEdit, From: after, To: after, Split: 1}, true
	case nearEnter2:
		return Step{Op: opEdit, From: after, To: after, Split: 2}, true
	case nearStyle:
		if open < 0 {
			return Step{}, false
		}
		return Step{Op: opStyle, From: open, To: open + 1, Attrs: st.Attrs}, true
	}
	return Step{}, false
}

// nearIndex finds the first marker rune in a view XML and returns the tree
// index right after it and the index of the open tag of the element that
// holds it (-1 under the root). The root's own tags take no index; every
// other tag takes one, and every character its UTF-16 length.
func nearIndex(xml string, marker rune) (after, open int, ok bool) {
	var stack []int
	idx := 0
	for i := 0; i < len(xml); {
		if xml[i] == '<' {
			j := strings.IndexByte(xml[i:], '>')
			if j < 0 {
				return 0, 0, false
			}
			tag := xml[i : i+j+1]
			i += j + 1
			switch {
			case strings.HasPrefix(tag, "</"):
				stack = stack[:len(stack)-1]
				if len(stack) > 0 {
					idx++
				}
			case strings.HasSuffix(tag, "/>"):
				if len(stack) > 0 {
					idx += 2
				}
			case len(stack) == 0:
				stack = append(stack, -1)
			default:
				stack = append(stack, idx)
				idx++
			}
			continue
		}
		j := strings.IndexByte(xml[i:], '<')
		if j < 0 {
			j = len(xml) - i
		}
		for _, c := range html.UnescapeString(xml[i : i+j]) {
			idx += len(utf16.Encode([]rune{c}))
			if c == marker {
				return idx, stack[len(stack)-1], true
			}
		}
		i += j
	}
	return 0, 0, false
}

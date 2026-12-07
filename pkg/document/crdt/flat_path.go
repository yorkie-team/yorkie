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

package crdt

import (
	"errors"
	"slices"
)

// Paths on the flat view, with the tree engine's rules (index.Tree
// PathToTreePos and TreePosToPath): the last element of a path is a
// character offset when every child of the element is text, otherwise a
// child offset. A text node with no characters left is not counted (the
// tree engine does not show it).

// ErrFlatUnreachablePath is returned when a path leads nowhere.
var ErrFlatUnreachablePath = errors.New("unreachable path")

// pathKids are the children paths count.
func (n *FlatNode) pathKids() []*FlatNode {
	var out []*FlatNode
	for _, c := range n.Children {
		if c.IsText() && c.Size() == 0 {
			continue
		}
		out = append(out, c)
	}
	return out
}

// allText is the tree engine's HasTextChild: every child is text.
func allText(kids []*FlatNode) bool {
	if len(kids) == 0 {
		return false
	}
	for _, c := range kids {
		if !c.IsText() {
			return false
		}
	}
	return true
}

func sizeOfNodes(ns []*FlatNode) int {
	s := 0
	for _, c := range ns {
		s += c.Size()
	}
	return s
}

// contentStart is the index of the first position inside n.
func (v *FlatView) contentStart(n *FlatNode) int {
	if n.Parent == nil {
		return 0
	}
	return v.IndexOf(n) + 1
}

// PathToIndex converts a path to an index.
func (v *FlatView) PathToIndex(path []int) (int, error) {
	if len(path) == 0 {
		return 0, ErrFlatUnreachablePath
	}
	node := v.Root
	for _, k := range path[:len(path)-1] {
		kids := node.pathKids()
		if k < 0 || k >= len(kids) {
			return 0, ErrFlatUnreachablePath
		}
		node = kids[k]
	}
	last := path[len(path)-1]
	base := v.contentStart(node)
	kids := node.pathKids()
	if allText(kids) {
		if last < 0 || last > sizeOfNodes(kids) {
			return 0, ErrFlatUnreachablePath
		}
		return base + last, nil
	}
	if last < 0 || last > len(kids) {
		return 0, ErrFlatUnreachablePath
	}
	return base + sizeOfNodes(kids[:last]), nil
}

// IndexToPath converts an index to a path.
func (v *FlatView) IndexToPath(index int) ([]int, error) {
	g, err := v.GapAt(index)
	if err != nil {
		return nil, err
	}
	var path []int
	node := g.Parent
	if g.Text != nil {
		node = g.Text.Parent
	}
	kids := node.pathKids()
	// the children before the gap, as paths count them
	var before []*FlatNode
	if g.Text != nil {
		for _, c := range node.Children {
			if c == g.Text {
				break
			}
			if !c.IsText() || c.Size() > 0 {
				before = append(before, c)
			}
		}
	} else {
		for _, c := range node.Children[:g.Child] {
			if !c.IsText() || c.Size() > 0 {
				before = append(before, c)
			}
		}
	}
	switch {
	case g.Text != nil && g.Text.Size() > 0:
		path = append(path, sizeOfNodes(before)+g.Text.units(g.Offset))
	case allText(kids):
		path = append(path, sizeOfNodes(before))
	default:
		path = append(path, len(before))
	}
	for ; node.Parent != nil; node = node.Parent {
		parent := node.Parent
		if parent.Parent == nil {
			parent = v.Root
		}
		path = append(path, slices.Index(parent.pathKids(), node))
	}
	slices.Reverse(path)
	return path, nil
}

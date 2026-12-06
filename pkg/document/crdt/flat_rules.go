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

// The view schema of a FlatTree comes from tree node rules, the format of a
// project schema's yorkie.Tree rules (types.TreeNodeRule) with two more
// fields for the view: table_role and scoped. NewFlatSchema derives the
// FlatSchema the view is corrected with. The JS SDK derives the same: keep
// the two in step with the vectors in testdata/flat_rules.json.

import (
	"errors"
	"fmt"
	"slices"

	"github.com/yorkie-team/yorkie/pkg/document/resource"
	"github.com/yorkie-team/yorkie/pkg/schema/contentexpr"
)

// ErrInvalidFlatTreeRules is returned when tree node rules do not make a
// view schema.
var ErrInvalidFlatTreeRules = errors.New("invalid flat tree rules")

// The table roles of FlatTreeRule.TableRole.
const (
	FlatTableRoleTable = "table"
	FlatTableRoleRow   = "row"
	FlatTableRoleCell  = "cell"
)

// FlatTreeRule is a tree node rule of a FlatTree's view schema. NodeType,
// Content, Marks and Group are those of types.TreeNodeRule; TableRole
// ("table", "row", "cell" or empty) names the grid types, and Scoped marks a
// container that takes what was put inside it away with it (a type with a
// table role is scoped anyway). Marks is kept, not read.
type FlatTreeRule struct {
	NodeType  string `json:"node_type"`
	Content   string `json:"content"`
	Marks     string `json:"marks"`
	Group     string `json:"group"`
	TableRole string `json:"table_role,omitempty"`
	Scoped    bool   `json:"scoped,omitempty"`
}

// dataSize is what the rule adds to its tree's data: its strings as UTF-16
// (2 bytes a unit) and one byte when scoped. The JS SDK counts the same.
func (r FlatTreeRule) dataSize() int {
	size := 0
	for _, s := range []string{r.NodeType, r.Content, r.Marks, r.Group, r.TableRole} {
		size += flatUTF16Len(s) * 2
	}
	if r.Scoped {
		size++
	}
	return size
}

// flatRulesDataSize is the data the rules add to their tree.
func flatRulesDataSize(rules []FlatTreeRule) resource.DataSize {
	size := resource.DataSize{}
	for _, r := range rules {
		size.Data += r.dataSize()
	}
	return size
}

// NewFlatSchema derives the view schema of the rules (nil for no rules):
//
//   - Accept[type]: the types its content names (groups resolved), in
//     expression order, without repeats. A type with no rule has no entry
//     and takes anything.
//   - Atomic[type]: its content is empty and it is not the text type (proto3
//     cannot tell an empty content from none, so a listed type with no
//     content is a leaf).
//   - Default[type]: the first type that can come first in its content and
//     is not the text type, as ProseMirror's ContentMatch.defaultType.
//   - Required[type]: its content matches no children (e.g. "li+").
//   - Scoped[type]: scoped, or has a table role.
//   - Grid: the types of the roles row and cell, and of table if a type has
//     it. With no table type, a table is a node that holds a row (a block
//     that is a table or a paragraph cannot have the role).
//
// It fails on a rule with no node type, two rules of one type, content that
// does not parse, an unknown table role, two types of one role, a grid
// that misses the row or the cell role, or roles that disagree: a row whose
// content does not name the cell type, or a table whose content does not
// name the row type.
func NewFlatSchema(rules []FlatTreeRule) (*FlatSchema, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	groupRules := make([]contentexpr.Rule, 0, len(rules))
	for _, r := range rules {
		groupRules = append(groupRules, contentexpr.Rule{NodeType: r.NodeType, Group: r.Group})
	}
	resolve := contentexpr.GroupResolver(groupRules)
	s := &FlatSchema{
		Accept:   map[string][]string{},
		Atomic:   map[string]bool{},
		Default:  map[string]string{},
		Required: map[string]bool{},
		Scoped:   map[string]bool{},
	}
	seen := map[string]bool{}
	roles := map[string]string{}
	for _, r := range rules {
		if r.NodeType == "" {
			return nil, fmt.Errorf("rule without node_type: %w", ErrInvalidFlatTreeRules)
		}
		if seen[r.NodeType] {
			return nil, fmt.Errorf("two rules of %q: %w", r.NodeType, ErrInvalidFlatTreeRules)
		}
		seen[r.NodeType] = true
		expr, err := contentexpr.Parse(r.Content)
		if err != nil {
			return nil, fmt.Errorf("content of %q: %w: %w", r.NodeType, err, ErrInvalidFlatTreeRules)
		}
		switch r.TableRole {
		case "":
		case FlatTableRoleTable, FlatTableRoleRow, FlatTableRoleCell:
			if other, ok := roles[r.TableRole]; ok {
				return nil, fmt.Errorf(
					"%q and %q both have table_role %q: %w", other, r.NodeType, r.TableRole, ErrInvalidFlatTreeRules,
				)
			}
			roles[r.TableRole] = r.NodeType
		default:
			return nil, fmt.Errorf("table_role %q of %q: %w", r.TableRole, r.NodeType, ErrInvalidFlatTreeRules)
		}
		if r.Scoped || r.TableRole != "" {
			s.Scoped[r.NodeType] = true
		}

		if expr.Kind == contentexpr.Sequence && len(expr.Children) == 0 {
			if r.NodeType != FlatTextType {
				s.Atomic[r.NodeType] = true
			}
			continue
		}
		s.Accept[r.NodeType] = expr.Names(resolve)
		for _, typ := range expr.First(resolve) {
			if typ != FlatTextType {
				s.Default[r.NodeType] = typ
				break
			}
		}
		if !expr.Nullable() {
			s.Required[r.NodeType] = true
		}
	}
	if len(roles) == 0 {
		return s, nil
	}
	row, cell, table := roles[FlatTableRoleRow], roles[FlatTableRoleCell], roles[FlatTableRoleTable]
	if row == "" || cell == "" {
		return nil, fmt.Errorf("a grid needs row and cell roles: %w", ErrInvalidFlatTreeRules)
	}
	if !slices.Contains(s.Accept[row], cell) {
		return nil, fmt.Errorf("row %q does not take cell %q: %w", row, cell, ErrInvalidFlatTreeRules)
	}
	if table != "" && !slices.Contains(s.Accept[table], row) {
		return nil, fmt.Errorf("table %q does not take row %q: %w", table, row, ErrInvalidFlatTreeRules)
	}
	s.Grid = &FlatGrid{Table: table, Row: row, Cell: cell}
	return s, nil
}

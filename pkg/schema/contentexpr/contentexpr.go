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

// Package contentexpr parses ProseMirror-compatible content expressions, the
// `content` of a tree node rule. It is a port of the JS SDK's
// document/schema/content-expression.ts (parse and match) and of
// buildGroupResolver in tree-validator.ts, kept line for line so the two
// stay in step. It imports nothing of Yorkie, so the CRDT layer and the
// schema validator can both use it.
//
// The grammar:
//
//	expr       -> sequence ('|' sequence)*     // alternatives
//	sequence   -> element+                     // sequence
//	element    -> atom quantifier?             // element + quantifier
//	atom       -> name | '(' expr ')'          // node type or group
//	quantifier -> '+' | '*' | '?'              // 1+, 0+, 0-1
//
// A name is a run of letters, digits, '_' and '-' ("inline-text"). The JS
// tokenizer takes no '-' yet; it must take it too.
package contentexpr

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// ErrInvalidExpression is returned when a content expression does not
// parse.
var ErrInvalidExpression = errors.New("invalid content expression")

// MaxDepth is how deep parentheses may nest in an expression, and MaxLength
// how long an expression may be. Rules come with a document and are parsed
// on the server; the parser and the walks over what it builds recurse once
// per nesting, so an expression past these is refused rather than parsed.
const (
	MaxDepth  = 64
	MaxLength = 4096
)

// Kind is the kind of an expression node.
type Kind int

// The kinds of expression nodes.
const (
	// Node is a node type or a group name.
	Node Kind = iota
	// Sequence is its children one after another.
	Sequence
	// Alternative is one of its children.
	Alternative
	// Repeat is its one child repeated Min to Max times.
	Repeat
)

// Unbounded is the Max of '+' and '*'.
const Unbounded = math.MaxInt

// Expr is a parsed content expression.
type Expr struct {
	Kind     Kind
	Children []*Expr
	NodeType string
	Min, Max int
}

type tokenKind int

const (
	tokName tokenKind = iota
	tokPlus
	tokStar
	tokQuestion
	tokPipe
	tokLParen
	tokRParen
)

type token struct {
	kind  tokenKind
	value string
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isNameChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

// tokenize splits a content expression into tokens.
func tokenize(expr string) ([]token, error) {
	var tokens []token
	i := 0
	for i < len(expr) {
		if isSpace(expr[i]) {
			i++
			continue
		}
		switch expr[i] {
		case '+':
			tokens = append(tokens, token{tokPlus, "+"})
			i++
		case '*':
			tokens = append(tokens, token{tokStar, "*"})
			i++
		case '?':
			tokens = append(tokens, token{tokQuestion, "?"})
			i++
		case '|':
			tokens = append(tokens, token{tokPipe, "|"})
			i++
		case '(':
			tokens = append(tokens, token{tokLParen, "("})
			i++
		case ')':
			tokens = append(tokens, token{tokRParen, ")"})
			i++
		default:
			start := i
			for i < len(expr) && isNameChar(expr[i]) {
				i++
			}
			if i == start {
				return nil, fmt.Errorf(
					"unexpected character '%c' at position %d: %w", expr[i], i, ErrInvalidExpression,
				)
			}
			tokens = append(tokens, token{tokName, expr[start:i]})
		}
	}
	return tokens, nil
}

// parseAlternatives parses alternatives separated by '|'.
func parseAlternatives(tokens []token, pos, depth int) (*Expr, int, error) {
	expr, pos, err := parseSequence(tokens, pos, depth)
	if err != nil {
		return nil, 0, err
	}
	seqs := []*Expr{expr}
	for pos < len(tokens) && tokens[pos].kind == tokPipe {
		expr, pos, err = parseSequence(tokens, pos+1, depth)
		if err != nil {
			return nil, 0, err
		}
		seqs = append(seqs, expr)
	}
	if len(seqs) == 1 {
		return seqs[0], pos, nil
	}
	return &Expr{Kind: Alternative, Children: seqs}, pos, nil
}

// parseSequence parses a sequence of elements.
func parseSequence(tokens []token, pos, depth int) (*Expr, int, error) {
	var elements []*Expr
	for pos < len(tokens) && tokens[pos].kind != tokPipe && tokens[pos].kind != tokRParen {
		expr, next, err := parseElement(tokens, pos, depth)
		if err != nil {
			return nil, 0, err
		}
		elements = append(elements, expr)
		pos = next
	}
	if len(elements) == 1 {
		return elements[0], pos, nil
	}
	return &Expr{Kind: Sequence, Children: elements}, pos, nil
}

// parseElement parses an atom optionally followed by a quantifier.
func parseElement(tokens []token, pos, depth int) (*Expr, int, error) {
	expr, pos, err := parseAtom(tokens, pos, depth)
	if err != nil {
		return nil, 0, err
	}
	if pos < len(tokens) {
		switch tokens[pos].kind {
		case tokPlus:
			expr = &Expr{Kind: Repeat, Children: []*Expr{expr}, Min: 1, Max: Unbounded}
			pos++
		case tokStar:
			expr = &Expr{Kind: Repeat, Children: []*Expr{expr}, Min: 0, Max: Unbounded}
			pos++
		case tokQuestion:
			expr = &Expr{Kind: Repeat, Children: []*Expr{expr}, Min: 0, Max: 1}
			pos++
		}
	}
	return expr, pos, nil
}

// parseAtom parses a name or a parenthesized sub-expression, depth being
// how many parentheses are open around it.
func parseAtom(tokens []token, pos, depth int) (*Expr, int, error) {
	if pos >= len(tokens) {
		return nil, 0, fmt.Errorf("unexpected end: %w", ErrInvalidExpression)
	}
	if tokens[pos].kind == tokLParen {
		if depth >= MaxDepth {
			return nil, 0, fmt.Errorf("parentheses nest deeper than %d: %w", MaxDepth, ErrInvalidExpression)
		}
		expr, next, err := parseAlternatives(tokens, pos+1, depth+1)
		if err != nil {
			return nil, 0, err
		}
		if next >= len(tokens) || tokens[next].kind != tokRParen {
			return nil, 0, fmt.Errorf("unmatched parenthesis: %w", ErrInvalidExpression)
		}
		return expr, next + 1, nil
	}
	if tokens[pos].kind != tokName {
		return nil, 0, fmt.Errorf(
			"expected node type name but got '%s': %w", tokens[pos].value, ErrInvalidExpression,
		)
	}
	return &Expr{Kind: Node, NodeType: tokens[pos].value}, pos + 1, nil
}

// Parse parses a content expression. An empty (or blank) one is the empty
// sequence: no children. One longer than MaxLength, or whose parentheses
// nest deeper than MaxDepth, is refused.
//
// Examples:
//   - "paragraph+": 1+ paragraphs
//   - "text*": 0+ text nodes
//   - "heading paragraph+": one heading then 1+ paragraphs
//   - "paragraph | heading": one paragraph or one heading
//   - "(paragraph | heading)+": 1+ of paragraph or heading
//   - "block+": 1+ nodes of the "block" group (resolved by a Resolver)
func Parse(expr string) (*Expr, error) {
	if len(expr) > MaxLength {
		return nil, fmt.Errorf("longer than %d: %w", MaxLength, ErrInvalidExpression)
	}
	trimmed := strings.TrimSpace(expr)
	if len(trimmed) == 0 {
		return &Expr{Kind: Sequence}, nil
	}
	tokens, err := tokenize(trimmed)
	if err != nil {
		return nil, err
	}
	result, pos, err := parseAlternatives(tokens, 0, 0)
	if err != nil {
		return nil, err
	}
	if pos < len(tokens) {
		return nil, fmt.Errorf(
			"unexpected token '%s' at position %d: %w", tokens[pos].value, pos, ErrInvalidExpression,
		)
	}
	return result, nil
}

// Resolver maps a name of an expression to the node types it stands for: a
// group's members, or the name itself.
type Resolver func(name string) []string

// Rule is what a group resolver reads of a tree node rule.
type Rule struct {
	NodeType string
	Group    string
}

// GroupResolver builds the resolver of the given rules: a group (a name in
// the space-separated group of some rule) stands for the node types of the
// rules in it, in rule order; any other name stands for itself.
func GroupResolver(rules []Rule) Resolver {
	groups := map[string][]string{}
	for _, r := range rules {
		if r.Group == "" {
			continue
		}
		for _, g := range strings.Fields(r.Group) {
			groups[g] = append(groups[g], r.NodeType)
		}
	}
	return func(name string) []string {
		if members, ok := groups[name]; ok {
			return members
		}
		return []string{name}
	}
}

// matchExpr matches the types from each of the given positions against the
// expression, and returns every position reachable after it (backtracking
// for ambiguous expressions like `a* a`).
func matchExpr(expr *Expr, types []string, positions map[int]bool, resolve Resolver) map[int]bool {
	switch expr.Kind {
	case Node:
		allowed := resolve(expr.NodeType)
		result := map[int]bool{}
		for pos := range positions {
			if pos < len(types) && contains(allowed, types[pos]) {
				result[pos+1] = true
			}
		}
		return result
	case Sequence:
		current := positions
		for _, child := range expr.Children {
			current = matchExpr(child, types, current, resolve)
			if len(current) == 0 {
				return current
			}
		}
		return current
	case Alternative:
		result := map[int]bool{}
		for _, child := range expr.Children {
			for pos := range matchExpr(child, types, positions, resolve) {
				result[pos] = true
			}
		}
		return result
	case Repeat:
		current := positions
		reachable := map[int]bool{}
		if expr.Min == 0 {
			for p := range current {
				reachable[p] = true
			}
		}
		for count := 1; count <= expr.Max; count++ {
			next := matchExpr(expr.Children[0], types, current, resolve)
			fresh := map[int]bool{}
			for p := range next {
				if !reachable[p] || count < expr.Min {
					fresh[p] = true
				}
			}
			if len(fresh) == 0 {
				break
			}
			current = fresh
			if count >= expr.Min {
				for p := range current {
					reachable[p] = true
				}
			}
		}
		return reachable
	}
	return map[int]bool{}
}

// Match tells whether the child types match the expression.
func Match(expr *Expr, childTypes []string, resolve Resolver) bool {
	return matchExpr(expr, childTypes, map[int]bool{0: true}, resolve)[len(childTypes)]
}

// Names returns the node types the expression names anywhere, groups
// resolved, in expression order and without repeats.
func (e *Expr) Names(resolve Resolver) []string {
	var out []string
	var walk func(e *Expr)
	walk = func(e *Expr) {
		if e.Kind == Node {
			out = appendNew(out, resolve(e.NodeType)...)
			return
		}
		for _, c := range e.Children {
			walk(c)
		}
	}
	walk(e)
	return out
}

// Nullable tells whether the expression matches no children: its start
// state is accepting.
func (e *Expr) Nullable() bool {
	switch e.Kind {
	case Node:
		return false
	case Sequence:
		for _, c := range e.Children {
			if !c.Nullable() {
				return false
			}
		}
		return true
	case Alternative:
		for _, c := range e.Children {
			if c.Nullable() {
				return true
			}
		}
		return false
	case Repeat:
		return e.Min == 0 || e.Children[0].Nullable()
	}
	return false
}

// First returns the node types that can come first, groups resolved, in
// expression order and without repeats: the edges of the start state of
// ProseMirror's ContentMatch, in their order.
func (e *Expr) First(resolve Resolver) []string {
	switch e.Kind {
	case Node:
		return appendNew(nil, resolve(e.NodeType)...)
	case Sequence:
		var out []string
		for _, c := range e.Children {
			out = appendNew(out, c.First(resolve)...)
			if !c.Nullable() {
				break
			}
		}
		return out
	case Alternative:
		var out []string
		for _, c := range e.Children {
			out = appendNew(out, c.First(resolve)...)
		}
		return out
	case Repeat:
		if e.Max == 0 {
			return nil
		}
		return e.Children[0].First(resolve)
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// appendNew appends the items not in out yet.
func appendNew(out []string, items ...string) []string {
	for _, s := range items {
		if !contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

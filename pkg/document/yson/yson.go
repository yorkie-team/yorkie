/*
 * Copyright 2025 The Yorkie Authors. All rights reserved.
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

// Package yson provides serialization and deserialization of CRDT values.
// It defines the YSON (Yorkie Serialized Object Notation) format which
// preserves type information of CRDT values for accurate reconstruction.
package yson

import (
	"encoding/base64"
	gojson "encoding/json"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/errors"
	"github.com/yorkie-team/yorkie/pkg/index"
)

var (
	// ErrUnsupported is returned when the given request is not
	// supported.
	ErrUnsupported = errors.InvalidArgument("unsupported element")

	// ErrInvalidYSON is returned when the given YSON is not
	// valid.
	ErrInvalidYSON = errors.InvalidArgument("invalid YSON")

	// ErrInvalidUTF8 is returned when a string cannot be marshalled because
	// it is not valid UTF-8, which a JSON string literal cannot carry.
	ErrInvalidUTF8 = errors.InvalidArgument("invalid UTF-8 string")

	// dedupCounterRe matches DedupCounter(Int(N),"base64") in YSON text. The
	// registers group is the base64 alphabet, and may be empty so that
	// whatever Counter.Marshal emits can be read back. Restricting it to that
	// alphabet is what keeps the argument from reshaping the rewritten JSON:
	// the group is copied into "hll":"$2", so a quote would end the value
	// early and a trailing backslash would escape the closing quote and let
	// the string run on into the rest of the document.
	// Only Int is supported. If Long is added, extend both this regex
	// and parseDedupCounter.
	dedupCounterRe = regexp.MustCompile(`DedupCounter\(Int\((-?\d+)\),"([A-Za-z0-9+/=]*)"\)`)
)

const (
	// DefaultRootNodeType is the default type of root node.
	DefaultRootNodeType = "root"

	// tagKeyPrefix is the object-key namespace reserved for preprocessing's own
	// bookkeeping. Document data may use keys in this namespace: Unmarshal
	// escapes them on the way in (escapeReservedKeys) and restores them on the
	// way out (unescapeKey), so the namespace is private to preprocessing
	// without being denied to callers.
	tagKeyPrefix = "$$yson$$"

	// tagKeyEscape is the marker escapeReservedKeys prepends to a caller's key
	// that already lies in the reserved namespace. It lies in the namespace
	// itself, so escaping is injective: unescapeKey strips exactly one marker,
	// recovering keys that happen to spell tagKey or tagKeyEscape verbatim.
	tagKeyEscape = tagKeyPrefix + "~"

	// tagKey is the object key under which preprocessing records which YSON
	// constructor a rewritten value came from. It is deliberately not "type":
	// a plain object is free to carry a "type" field of its own (for example
	// {"type":"sheet","name":"Sheet1"}), and tagging typed values with that
	// key made every such object parse as a typed value and fail. The key is
	// internal to Unmarshal: Marshal always writes typed values as
	// constructors, so it never appears in stored YSON, and a caller's key of
	// the same spelling is escaped out of the way before any rewrite runs.
	tagKey = tagKeyPrefix + "type"

	// counterTypeInt is the YSON token for 32-bit integer counters.
	counterTypeInt = "Int"

	// counterTypeLong is the YSON token for 64-bit integer counters.
	counterTypeLong = "Long"

	// ctorText and ctorTree are the constructors that carry a container
	// argument and may therefore be written with no argument at all.
	ctorText = "Text"
	ctorTree = "Tree"

	// ctorFlatTree is the constructor of a FlatTree:
	// FlatTree({"root":<root as in Tree(...)>,"rules":[<rule>,...]}), rules
	// left out when the tree has none.
	ctorFlatTree = "FlatTree"
)

var (
	// TextNodeType is the type of text node.
	TextNodeType = index.TextNodeType
)

// Element represents a serializable CRDT value.
// It includes type information along with values, enabling
// reconstruction of Document from serialized data.
type Element interface {
	isElement()

	// Marshal marshals the element into a string representation.
	Marshal() (string, error)
}

// Counter represents a counter CRDT value.
type Counter struct {
	Type      crdt.CounterType
	Value     any    // counter value (int32 for IntegerCnt, int64 for LongCnt)
	Registers []byte // HLL registers (dedup only; nil for normal counters)
}

// Array represents an array CRDT value.
type Array []any

// Object represents an object CRDT value.
type Object map[string]any

// TreeNode is a node of Tree.
type TreeNode struct {
	// Type is the type of this node. It is used to distinguish between text
	// nodes and element nodes.
	Type string

	// Children is the children of this node. It is used to represent the
	// descendants of this node. If this node is a text node, it is nil.
	Children []TreeNode

	// Value is the value of text node. If this node is an element node, it is
	// empty string.
	Value string

	// Attributes is the attributes of this node.
	Attributes map[string]string
}

// Tree represents a tree CRDT value.
type Tree struct {
	Root TreeNode
}

// FlatTreeRule is a rule of a FlatTree's view schema. In YSON it is written
// as the JSON of types.TreeNodeRule plus table_role and scoped when set:
// {"node_type":..,"content":..,"marks":..,"group":..[,"table_role":..][,"scoped":true]}.
type FlatTreeRule = crdt.FlatTreeRule

// FlatTree represents a FlatTree value: its view as a tree, and the rules of
// its view schema (none: no schema).
type FlatTree struct {
	Root  TreeNode
	Rules []FlatTreeRule
}

// TextNode represents a text node in the tree.
type TextNode struct {
	// Value is the text content of this node.
	Value string

	// Attributes is the attributes of this node.
	Attributes map[string]string
}

// Text represents a text CRDT value.
type Text struct {
	Nodes []TextNode
}

func (y Object) isElement()   {}
func (y Array) isElement()    {}
func (y Counter) isElement()  {}
func (y Text) isElement()     {}
func (y Tree) isElement()     {}
func (y FlatTree) isElement() {}

// Validate reports whether the counter is one the apply path can build.
// json.Object.SetYSONElement and json.Array.AddYSON panic rather than return
// when building it fails, so the two ways it can fail are checked here:
// crdt.NewCounter rejects an unknown type and a value the type cannot hold,
// and RestoreHLL rejects registers of the wrong length. A counter decoded
// from YSON text was already checked in parseDedupCounter, so this is for
// values built in Go — client.WithInitialRoot takes one straight from the
// caller.
// An empty payload is accepted like a nil one: setNewCounter skips the
// restore for it and the decoder hands an empty payload back as nil.
func (y Counter) Validate() error {
	// A dedup counter ignores Value, and constructing one to learn that
	// would allocate a 16KB HLL this check has no use for.
	if y.Type != crdt.IntegerDedupCnt {
		if _, err := crdt.NewCounter(y.Type, y.Value, nil); err != nil {
			return fmt.Errorf("validate counter: %w: %w", err, ErrInvalidYSON)
		}
	}

	// Registers are raw HLL state. RestoreHLL takes them for whatever type
	// carries them, creating the HLL when there is none, so the length is
	// checked for a normal counter too rather than for dedup alone.
	if len(y.Registers) == 0 {
		return nil
	}

	if err := crdt.ValidateHLLPayload(y.Registers); err != nil {
		return fmt.Errorf("validate counter: %w: %w", err, ErrInvalidYSON)
	}

	return nil
}

// Validate reports whether every element of the object is one the apply path
// accepts, recursing into nested objects and arrays.
func (y Object) Validate() error {
	for key, value := range y {
		if err := ValidateElement(value); err != nil {
			return fmt.Errorf("validate %q: %w", key, err)
		}
	}

	return nil
}

// Validate reports whether every element of the array is one the apply path
// accepts, recursing into nested objects and arrays.
func (y Array) Validate() error {
	for i, elem := range y {
		if err := ValidateElement(elem); err != nil {
			return fmt.Errorf("validate %d: %w", i, err)
		}
	}

	return nil
}

// Validate reports whether the tree is one the apply path can build. Its root
// is built by buildRoot, which takes the root's children itself and ignores
// its Value, so a text-typed root fails only when it carries children:
// index.Node.Append refuses a text node as a parent.
func (y Tree) Validate() error {
	if y.Root.Type == TextNodeType && len(y.Root.Children) > 0 {
		return fmt.Errorf("validate tree: text root with children: %w", ErrInvalidYSON)
	}

	for i, child := range y.Root.Children {
		if err := validateTreeNode(child); err != nil {
			return fmt.Errorf("validate tree %d: %w", i, err)
		}
	}

	return nil
}

// Validate reports whether the FlatTree is one the apply path can build:
// json's FlatTree builder takes any root, so only the rules are checked,
// which must make a view schema.
func (y FlatTree) Validate() error {
	if _, err := crdt.NewFlatSchema(y.Rules); err != nil {
		return fmt.Errorf("validate flat tree: %w: %w", err, ErrInvalidYSON)
	}
	return nil
}

// validateTreeNode validates a descendant of the tree root the way
// json.buildDescendants builds it: a text node must carry a value, and the
// children it may also carry are ignored rather than appended, so only an
// element node is recursed into.
func validateTreeNode(node TreeNode) error {
	if node.Type == TextNodeType {
		if len(node.Value) == 0 {
			return fmt.Errorf("validate tree node: empty text node: %w", ErrInvalidYSON)
		}

		return nil
	}

	for i, child := range node.Children {
		if err := validateTreeNode(child); err != nil {
			return fmt.Errorf("validate %d: %w", i, err)
		}
	}

	return nil
}

// ValidateElement reports whether the given element is one the apply path
// accepts. It mirrors json.Object.SetYSONElement and json.Array.AddYSON,
// which panic rather than return for anything else: a value of a type they
// do not carry reaches their default branch and panics there.
func ValidateElement(elem any) error {
	switch v := elem.(type) {
	case Counter:
		return v.Validate()
	case Object:
		return v.Validate()
	case Array:
		return v.Validate()
	case Tree:
		return v.Validate()
	case FlatTree:
		return v.Validate()
	case Text:
		// Every node is applied with Text.Edit at the position the nodes
		// before it end, which is in range by construction.
		return nil
	case nil, bool, int32, int64, float64, string, []byte, time.Time:
		return nil
	default:
		return fmt.Errorf("validate %T: %w: %w", v, ErrUnsupported, ErrInvalidYSON)
	}
}

// marshalElement marshals any element type
func marshalElement(elem any) (string, error) {
	switch v := elem.(type) {
	case Element:
		return v.Marshal()
	default:
		return marshalPrimitive(v)
	}
}

// quoteString returns s as a JSON string literal. strconv.Quote is a Go
// literal quoter, not a JSON one: for bytes below 0x20 outside \b \f \n \r \t
// and for DEL it emits \v or \x00, escapes JSON has no reading for, so what
// Marshal emitted could not always be read back. crdt.EscapeString is the
// escaper the CRDT marshaler already uses.
//
// A JSON string literal cannot carry invalid UTF-8 at all: the decoder
// substitutes U+FFFD for it, so emitting it would return a different document
// than the one that was marshalled. Reject it instead.
func quoteString(s string) (string, error) {
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("quote string: %w", ErrInvalidUTF8)
	}

	return `"` + crdt.EscapeString(s) + `"`, nil
}

func marshalPrimitive(v any) (string, error) {
	switch v := v.(type) {
	case nil:
		return "null", nil
	case bool:
		return fmt.Sprintf("%v", v), nil
	case float64:
		return fmt.Sprintf("%v", v), nil
	case string:
		return quoteString(v)
	case int32:
		return fmt.Sprintf("Int(%d)", v), nil
	case int64:
		return fmt.Sprintf("Long(%d)", v), nil
	case []byte:
		encoded := base64.StdEncoding.EncodeToString(v)
		return fmt.Sprintf(`BinData("%s")`, encoded), nil
	case time.Time:
		return fmt.Sprintf(`Date("%s")`, v.Format(time.RFC3339Nano)), nil
	default:
		return "", fmt.Errorf("marshal primitive: %w", ErrUnsupported)
	}
}

func (y Object) Marshal() (string, error) {
	var pairs []string
	keys := slices.AppendSeq(make([]string, 0, len(y)), maps.Keys(y))
	slices.Sort(keys)

	for _, key := range keys {
		marshalled, err := marshalElement(y[key])
		if err != nil {
			return "", err
		}

		quoted, err := quoteString(key)
		if err != nil {
			return "", err
		}

		pairs = append(pairs, fmt.Sprintf(`%s:%s`, quoted, marshalled))
	}
	return fmt.Sprintf("{%s}", strings.Join(pairs, ",")), nil
}

func (y Array) Marshal() (string, error) {
	var elements []string
	for _, elem := range y {
		marshalled, err := marshalElement(elem)
		if err != nil {
			return "", err
		}

		elements = append(elements, marshalled)
	}
	return fmt.Sprintf("[%s]", strings.Join(elements, ",")), nil
}

func (y Counter) Marshal() (string, error) {
	switch y.Type {
	case crdt.IntegerCnt:
		return fmt.Sprintf("Counter(Int(%v))", y.Value), nil
	case crdt.LongCnt:
		return fmt.Sprintf("Counter(Long(%v))", y.Value), nil
	case crdt.IntegerDedupCnt:
		// Refuse what Unmarshal refuses: encoding a register slice the
		// decoder rejects would produce a string that does not round-trip,
		// and admin.Client.CreateDocument marshals a caller-built root, so
		// the failure belongs here rather than at the server.
		if err := y.Validate(); err != nil {
			return "", err
		}
		encoded := base64.StdEncoding.EncodeToString(y.Registers)
		return fmt.Sprintf(`DedupCounter(Int(%v),"%s")`, y.Value, encoded), nil
	default:
		return "", fmt.Errorf("marshal counter: %w", ErrUnsupported)
	}
}

func (y Text) Marshal() (string, error) {
	var nodes []string
	for _, node := range y.Nodes {
		value, err := quoteString(node.Value)
		if err != nil {
			return "", err
		}

		if len(node.Attributes) == 0 {
			nodes = append(nodes, fmt.Sprintf(`{"val":%s}`, value))
			continue
		}

		attrs, err := marshalAttributes(node.Attributes)
		if err != nil {
			return "", err
		}

		nodes = append(nodes, fmt.Sprintf(`{"val":%s,"attrs":{%s}}`, value, attrs))
	}
	return fmt.Sprintf("Text([%s])", strings.Join(nodes, ",")), nil
}

// marshalAttributes marshals the given attributes into a sorted list of
// quoted pairs, shared by Text and TreeNode.
func marshalAttributes(attributes map[string]string) (string, error) {
	attrs := make([]string, 0, len(attributes))
	for k, v := range attributes {
		key, err := quoteString(k)
		if err != nil {
			return "", err
		}

		value, err := quoteString(v)
		if err != nil {
			return "", err
		}

		attrs = append(attrs, fmt.Sprintf(`%s:%s`, key, value))
	}
	slices.Sort(attrs)

	return strings.Join(attrs, ","), nil
}

func (y Tree) Marshal() (string, error) {
	root, err := y.Root.Marshal()
	if err != nil {
		return "", err
	}

	return fmt.Sprintf("Tree(%s)", root), nil
}

// Marshal marshals the FlatTree: FlatTree({"root":..,"rules":[..]}), rules
// left out when there are none.
func (y FlatTree) Marshal() (string, error) {
	root, err := y.Root.Marshal()
	if err != nil {
		return "", err
	}
	if len(y.Rules) == 0 {
		return fmt.Sprintf(`FlatTree({"root":%s})`, root), nil
	}

	rules := make([]string, 0, len(y.Rules))
	for _, r := range y.Rules {
		rule, err := marshalFlatTreeRule(r)
		if err != nil {
			return "", err
		}
		rules = append(rules, rule)
	}
	return fmt.Sprintf(`FlatTree({"root":%s,"rules":[%s]})`, root, strings.Join(rules, ",")), nil
}

func marshalFlatTreeRule(r FlatTreeRule) (string, error) {
	fields := []struct{ key, value string }{
		{"node_type", r.NodeType}, {"content", r.Content}, {"marks", r.Marks}, {"group", r.Group},
	}
	if r.TableRole != "" {
		fields = append(fields, struct{ key, value string }{"table_role", r.TableRole})
	}
	parts := make([]string, 0, len(fields)+1)
	for _, f := range fields {
		value, err := quoteString(f.value)
		if err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprintf(`"%s":%s`, f.key, value))
	}
	if r.Scoped {
		parts = append(parts, `"scoped":true`)
	}
	return "{" + strings.Join(parts, ",") + "}", nil
}

func (n *TreeNode) Marshal() (string, error) {
	typ, err := quoteString(n.Type)
	if err != nil {
		return "", err
	}

	if n.Type == "text" {
		value, err := quoteString(n.Value)
		if err != nil {
			return "", err
		}

		return fmt.Sprintf(`{"type":%s,"value":%s}`, typ, value), nil
	}

	var children []string
	for _, child := range n.Children {
		marshalled, err := child.Marshal()
		if err != nil {
			return "", err
		}

		children = append(children, marshalled)
	}

	if len(n.Attributes) == 0 {
		return fmt.Sprintf(`{"type":%s,"children":[%s]}`, typ, strings.Join(children, ",")), nil
	}

	attrs, err := marshalAttributes(n.Attributes)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf(`{"type":%s,"attrs":{%s},"children":[%s]}`,
		typ, attrs, strings.Join(children, ",")), nil
}

// Unmarshal parses a string representation of a YSON element into the
// corresponding Element type.
func Unmarshal(data string, elem Element) error {
	processedData, err := preprocessTypeValues(data)
	if err != nil {
		return err
	}

	// Parse the processed JSON data. UseNumber keeps numeric lexemes as
	// json.Number so that integer typed values can be validated exactly
	// instead of being coerced through float64 (which truncates fractional
	// values, wraps out-of-range values, and loses precision beyond 2^53).
	var raw any
	dec := gojson.NewDecoder(strings.NewReader(processedData))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("unmarshal JSON: %w", ErrInvalidYSON)
	}
	// Reject any trailing data after the top-level value. json.Decoder
	// tolerates trailing bytes whereas json.Unmarshal did not, and dec.More()
	// alone misses stray closing tokens such as "]" or "}". Require the stream
	// to be at EOF after the single top-level value.
	if err := dec.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("unmarshal JSON: %w", ErrInvalidYSON)
	}

	// Convert the raw data into the appropriate Element type
	switch e := elem.(type) {
	case *Array:
		arr, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("unmarshal array: %w", ErrInvalidYSON)
		}
		parsed, err := parseArray(arr)
		if err != nil {
			return err
		}
		*e = parsed
	case *Object:
		obj, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("unmarshal object: %w", ErrInvalidYSON)
		}
		parsed, err := parseObject(obj)
		if err != nil {
			return err
		}
		*e = parsed
	case *Tree:
		tree, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("unmarshal tree: %w", ErrInvalidYSON)
		}

		if v, ok := tree["value"].(map[string]any); ok {
			parsed, err := parseTree(v)
			if err != nil {
				return err
			}
			*e = parsed
		} else {
			return fmt.Errorf("unmarshal tree: %w", ErrInvalidYSON)
		}
	case *FlatTree:
		tree, ok := raw.(map[string]any)
		if !ok || tree[tagKey] != ctorFlatTree {
			return fmt.Errorf("unmarshal flat tree: %w", ErrInvalidYSON)
		}
		v, ok := tree["value"].(map[string]any)
		if !ok {
			return fmt.Errorf("unmarshal flat tree: %w", ErrInvalidYSON)
		}
		parsed, err := parseFlatTree(v)
		if err != nil {
			return err
		}
		*e = parsed
	case *Text:
		text, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("unmarshal text: %w", ErrInvalidYSON)
		}

		if v, ok := text["value"].([]any); ok {
			parsed, err := parseText(v)
			if err != nil {
				return err
			}
			*e = parsed
		} else {
			return fmt.Errorf("unmarshal text: %w", ErrInvalidYSON)
		}

	case *Counter:
		rawMap, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("unmarshal counter: %w", ErrInvalidYSON)
		}
		var counter Counter
		var err error
		if t, ok := rawMap[tagKey].(string); ok && t == "DedupCounter" {
			counter, err = parseDedupCounter(rawMap)
		} else {
			counter, err = parseCounter(rawMap)
		}
		if err != nil {
			return err
		}
		*e = counter
	default:
		return ErrUnsupported
	}

	return nil
}

// parseIntValue decodes a numeric YSON value into an integer of the given bit
// size (32 or 64). Because the JSON is decoded with UseNumber, the value is a
// json.Number and is parsed with strconv.ParseInt so that fractional or
// out-of-range values are rejected with ErrInvalidYSON instead of being
// silently truncated, wrapped, or rounded through float64.
func parseIntValue(v any, bitSize int) (int64, error) {
	n, ok := v.(gojson.Number)
	if !ok {
		return 0, ErrInvalidYSON
	}
	i, err := strconv.ParseInt(n.String(), 10, bitSize)
	if err != nil {
		return 0, ErrInvalidYSON
	}
	return i, nil
}

func parseTypedValue(raw map[string]any) (any, error) {
	t, ok := raw[tagKey].(string)
	if !ok {
		return nil, ErrUnsupported
	}

	switch t {
	case counterTypeInt:
		v, err := parseIntValue(raw["value"], 32)
		if err != nil {
			return nil, fmt.Errorf("parse int value: %w", err)
		}
		return int32(v), nil
	case counterTypeLong:
		v, err := parseIntValue(raw["value"], 64)
		if err != nil {
			return nil, fmt.Errorf("parse long value: %w", err)
		}
		return v, nil
	case "BinData":
		s, ok := raw["value"].(string)
		if !ok {
			return nil, fmt.Errorf("parse BinData: %w", ErrInvalidYSON)
		}
		val, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("parse BinData: %w", ErrInvalidYSON)
		}

		return val, nil
	case "Date":
		s, ok := raw["value"].(string)
		if !ok {
			return nil, fmt.Errorf("parse date: %w", ErrInvalidYSON)
		}
		val, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, fmt.Errorf("parse date: %w", ErrInvalidYSON)
		}

		return val, nil
	case "Counter":
		return parseCounter(raw)
	case "DedupCounter":
		return parseDedupCounter(raw)
	case ctorTree:
		if value, ok := raw["value"].(map[string]any); ok {
			return parseTree(value)
		}

		return nil, fmt.Errorf("parse counter: %w", ErrInvalidYSON)
	case ctorFlatTree:
		if value, ok := raw["value"].(map[string]any); ok {
			return parseFlatTree(value)
		}
		return nil, fmt.Errorf("parse flat tree: %w", ErrInvalidYSON)
	case ctorText:
		if value, ok := raw["value"].([]any); ok {
			return parseText(value)
		}
		return nil, fmt.Errorf("parse text: %w", ErrInvalidYSON)
	}

	return nil, ErrUnsupported
}

func parseObject(raw map[string]any) (Object, error) {
	// A map carrying tagKey is a marker object preprocessing produced for a
	// constructor, never an object: a caller's key of that spelling was escaped
	// before the rewrite ran. Reached only at the top level, where it means the
	// input was a bare constructor such as Int(1) decoded into an Object; the
	// nested callers below already checked for the tag. Without this, the tag
	// would be stored as an ordinary member and leak into document state.
	if _, ok := raw[tagKey].(string); ok {
		return nil, fmt.Errorf("unmarshal object: %w", ErrUnsupported)
	}

	obj := Object{}
	for k, v := range raw {
		key := unescapeKey(k)
		switch v := v.(type) {
		case map[string]any:
			if _, ok := v[tagKey].(string); ok {
				val, err := parseTypedValue(v)
				if err != nil {
					return nil, err
				}

				obj[key] = val
			} else {
				val, err := parseObject(v)
				if err != nil {
					return nil, err
				}

				obj[key] = val
			}
		case []any:
			val, err := parseArray(v)
			if err != nil {
				return nil, err
			}

			obj[key] = val
		default:
			val, err := parsePlainValue(v)
			if err != nil {
				return nil, err
			}
			obj[key] = val
		}
	}
	return obj, nil
}

// parsePlainValue normalizes a non-typed decoded value. Numbers decoded with
// UseNumber arrive as json.Number; untyped (non-integer-typed) numbers are
// converted to float64 to preserve the previous parsing behavior for plain
// JSON numbers.
func parsePlainValue(v any) (any, error) {
	if n, ok := v.(gojson.Number); ok {
		f, err := n.Float64()
		if err != nil {
			return nil, fmt.Errorf("parse number: %w", ErrInvalidYSON)
		}
		return f, nil
	}
	return v, nil
}

// Helper functions to parse specific types
func parseArray(raw []any) (Array, error) {
	var arr Array
	for _, item := range raw {
		switch v := item.(type) {
		case map[string]any:
			if _, ok := v[tagKey].(string); ok {
				val, err := parseTypedValue(v)
				if err != nil {
					return nil, err
				}
				arr = append(arr, val)
			} else {
				val, err := parseObject(v)
				if err != nil {
					return nil, err
				}
				arr = append(arr, val)
			}
		case []any:
			val, err := parseArray(v)
			if err != nil {
				return nil, err
			}
			arr = append(arr, val)
		default:
			val, err := parsePlainValue(v)
			if err != nil {
				return nil, err
			}
			arr = append(arr, val)
		}
	}
	return arr, nil
}

func parseCounter(raw map[string]any) (Counter, error) {
	counter := Counter{}
	if value, ok := raw["value"].(map[string]any); ok {
		if t, ok := value[tagKey].(string); ok {
			switch t {
			case counterTypeInt:
				v, err := parseIntValue(value["value"], 32)
				if err != nil {
					return Counter{}, fmt.Errorf("parse counter value: %w", err)
				}
				counter.Type = crdt.IntegerCnt
				counter.Value = int32(v)
			case counterTypeLong:
				v, err := parseIntValue(value["value"], 64)
				if err != nil {
					return Counter{}, fmt.Errorf("parse counter value: %w", err)
				}
				counter.Type = crdt.LongCnt
				counter.Value = v
			default:
				return Counter{}, fmt.Errorf("parse counter type: %w", ErrUnsupported)
			}
		} else {
			return Counter{}, fmt.Errorf("parse counter type: %w", ErrUnsupported)
		}
	} else {
		return Counter{}, fmt.Errorf("parse counter value: %w", ErrUnsupported)
	}
	return counter, nil
}

func parseDedupCounter(raw map[string]any) (Counter, error) {
	counterType, ok := raw["counterType"].(string)
	if !ok {
		return Counter{}, fmt.Errorf("parse dedup counter type: %w", ErrUnsupported)
	}
	hllStr, ok := raw["hll"].(string)
	if !ok {
		return Counter{}, fmt.Errorf("parse dedup counter hll: %w", ErrUnsupported)
	}

	registers, err := base64.StdEncoding.DecodeString(hllStr)
	if err != nil {
		return Counter{}, fmt.Errorf("parse dedup counter hll: %w", ErrInvalidYSON)
	}
	// DecodeString returns a non-nil empty slice for "", while the counter
	// that marshalled to "" had nil registers. Hand back the nil so the value
	// round-trips to an equal one.
	if len(registers) == 0 {
		registers = nil
	}
	// The apply path cannot report a bad payload: json.Object.setNewCounter
	// and json.Array.AddNewCounter panic when RestoreHLL fails. This decodes
	// untrusted input — admin CreateDocument/UpdateDocument bodies and
	// RestoreRevision snapshots — so reject a malformed payload here, where
	// it is still an error.
	if registers != nil {
		if err := crdt.ValidateHLLPayload(registers); err != nil {
			return Counter{}, fmt.Errorf("parse dedup counter hll: %w: %w", err, ErrInvalidYSON)
		}
	}

	switch counterType {
	case counterTypeInt:
		v, err := parseIntValue(raw["value"], 32)
		if err != nil {
			return Counter{}, fmt.Errorf("parse dedup counter value: %w", err)
		}
		return Counter{
			Type:      crdt.IntegerDedupCnt,
			Value:     int32(v),
			Registers: registers,
		}, nil
	default:
		return Counter{}, fmt.Errorf("parse dedup counter type: %w", ErrUnsupported)
	}
}

func parseText(raw []any) (Text, error) {
	var text Text

	for _, node := range raw {
		n, ok := node.(map[string]any)
		if !ok {
			return text, fmt.Errorf("parse text node: %w", ErrInvalidYSON)
		}
		textNode := TextNode{}

		if val, ok := n["val"].(string); !ok {
			return text, fmt.Errorf("parse text value: %w", ErrInvalidYSON)
		} else {
			textNode.Value = val
		}

		if attrsVal, present := n["attrs"]; present {
			attrs, ok := attrsVal.(map[string]any)
			if !ok {
				return text, fmt.Errorf("parse text attribute: %w", ErrInvalidYSON)
			}
			textNode.Attributes = make(map[string]string)
			for k, v := range attrs {
				s, ok := v.(string)
				if !ok {
					return text, fmt.Errorf("parse text attribute: %w", ErrInvalidYSON)
				}
				textNode.Attributes[unescapeKey(k)] = s
			}
		}

		text.Nodes = append(text.Nodes, textNode)
	}
	return text, nil
}

func parseTree(raw map[string]any) (Tree, error) {
	root, err := parseTreeNode(raw)
	if err != nil {
		return Tree{}, err
	}

	return Tree{Root: root}, nil
}

// parseFlatTree parses the argument of FlatTree(...): the root, a tree node
// as in Tree(...), and the rules, if any. The rules are checked to make a
// view schema.
func parseFlatTree(raw map[string]any) (FlatTree, error) {
	for k := range raw {
		if k != "root" && k != "rules" {
			return FlatTree{}, fmt.Errorf("parse flat tree: unknown key %q: %w", k, ErrInvalidYSON)
		}
	}
	rawRoot, ok := raw["root"].(map[string]any)
	if !ok {
		return FlatTree{}, fmt.Errorf("parse flat tree root: %w", ErrInvalidYSON)
	}
	root, err := parseTreeNode(rawRoot)
	if err != nil {
		return FlatTree{}, err
	}
	tree := FlatTree{Root: root}

	if rulesVal, present := raw["rules"]; present {
		rawRules, ok := rulesVal.([]any)
		if !ok {
			return FlatTree{}, fmt.Errorf("parse flat tree rules: %w", ErrInvalidYSON)
		}
		for _, item := range rawRules {
			rawRule, ok := item.(map[string]any)
			if !ok {
				return FlatTree{}, fmt.Errorf("parse flat tree rule: %w", ErrInvalidYSON)
			}
			rule, err := parseFlatTreeRule(rawRule)
			if err != nil {
				return FlatTree{}, err
			}
			tree.Rules = append(tree.Rules, rule)
		}
	}
	if err := tree.Validate(); err != nil {
		return FlatTree{}, err
	}
	return tree, nil
}

func parseFlatTreeRule(raw map[string]any) (FlatTreeRule, error) {
	var rule FlatTreeRule
	for k, v := range raw {
		if k == "scoped" {
			b, ok := v.(bool)
			if !ok {
				return FlatTreeRule{}, fmt.Errorf("parse flat tree rule scoped: %w", ErrInvalidYSON)
			}
			rule.Scoped = b
			continue
		}
		s, ok := v.(string)
		if !ok {
			return FlatTreeRule{}, fmt.Errorf("parse flat tree rule %q: %w", k, ErrInvalidYSON)
		}
		switch k {
		case "node_type":
			rule.NodeType = s
		case "content":
			rule.Content = s
		case "marks":
			rule.Marks = s
		case "group":
			rule.Group = s
		case "table_role":
			rule.TableRole = s
		default:
			return FlatTreeRule{}, fmt.Errorf("parse flat tree rule: unknown key %q: %w", k, ErrInvalidYSON)
		}
	}
	return rule, nil
}

func parseTreeNode(raw map[string]any) (TreeNode, error) {
	node := TreeNode{}
	if value, ok := raw["type"].(string); ok {
		node.Type = value
	} else {
		node.Type = DefaultRootNodeType
	}

	if value, ok := raw["value"].(string); ok {
		node.Value = value
	}

	if attrsVal, present := raw["attrs"]; present {
		attrs, ok := attrsVal.(map[string]any)
		if !ok {
			return TreeNode{}, fmt.Errorf("parse tree node attribute: %w", ErrInvalidYSON)
		}
		node.Attributes = make(map[string]string)
		for k, v := range attrs {
			s, ok := v.(string)
			if !ok {
				return TreeNode{}, fmt.Errorf("parse tree node attribute: %w", ErrInvalidYSON)
			}
			node.Attributes[unescapeKey(k)] = s
		}
	}

	if childrenVal, present := raw["children"]; present {
		children, ok := childrenVal.([]any)
		if !ok {
			return TreeNode{}, fmt.Errorf("parse tree node children: %w", ErrInvalidYSON)
		}
		for _, child := range children {
			childRaw, ok := child.(map[string]any)
			if !ok {
				return TreeNode{}, fmt.Errorf("parse tree node child: %w", ErrInvalidYSON)
			}
			childNode, err := parseTreeNode(childRaw)
			if err != nil {
				return TreeNode{}, err
			}

			node.Children = append(node.Children, childNode)
		}
	}

	return node, nil
}

// ysonConstructor maps a YSON constructor name to its intermediate JSON
// object type. The scanner rewrites Name(<arg>) into
// {"type":"<type>","value":<arg>} for these constructors.
type ysonConstructor struct {
	name string
	typ  string
}

// ysonConstructors lists the value-carrying YSON constructors. Longer names
// must precede any name that is a prefix of them so a prefix never shadows a
// longer name (e.g. DedupCounter before Counter). Names are matched only at a
// token boundary, so this ordering is defensive rather than strictly required.
var ysonConstructors = []ysonConstructor{
	{ctorFlatTree, ctorFlatTree},
	{"Counter", "Counter"},
	{ctorText, ctorText},
	{ctorTree, ctorTree},
	{"Int", "Int"},
	{"Long", "Long"},
	{"BinData", "BinData"},
	{"Date", "Date"},
}

// preprocessTypeValues rewrites custom YSON constructors into JSON-compatible
// forms so the result can be decoded with encoding/json.
//
// The rewrite is a single left-to-right, string-aware scan. String literals
// are copied verbatim (honoring \" and \\ escapes) so that brackets, parens,
// or constructor-like substrings appearing inside string values are never
// interpreted as structure. Earlier revisions used global strings.ReplaceAll
// calls (notably ")" → "}"), which silently corrupted such values.
func preprocessTypeValues(data string) (string, error) {
	// Escape keys in the reserved namespace before anything is rewritten, while
	// every object key in data is still one the caller wrote. Both passes below
	// emit tagKey themselves, so this cannot run after them.
	data = escapeReservedKeys(data)

	// DedupCounter is handled first by its precise regex. Its compound shape
	// (Int(...) plus a bare base64 string argument) does not fit the generic
	// Name(<arg>) rewrite, and the regex only matches at real DedupCounter
	// call sites. The scanner then leaves the produced JSON untouched. Prose
	// containing the literal text DedupCounter(...) inside a string value is
	// protected because both passes copy string literals verbatim, so the
	// malformed-call-site error below cannot fire on document content.
	data, err := rewriteDedupCounters(data)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.Grow(len(data) + len(data)/4)
	if err := scanConstructors(&b, data, 0); err != nil {
		return "", err
	}
	return b.String(), nil
}

// escapeReservedKeys prefixes every object key that lies in the reserved
// tagKeyPrefix namespace with tagKeyEscape, so that preprocessing's own tagKey
// cannot be spoofed by document data. The alternative — rejecting such input —
// would be one-sided: Marshal writes member and attribute keys verbatim, so a
// document carrying the key would marshal into YSON that could never be read
// back, turning ordinary content into an unrestorable snapshot. parseObject,
// parseText and parseTreeNode run unescapeKey over the decoded keys, so the
// round trip is transparent.
//
// Only keys are escaped: a plain string value spelling tagKey is ordinary data
// and cannot be confused with a tag. A literal counts as a key when the next
// non-space byte is ':', matching how encoding/json reads the same bytes.
func escapeReservedKeys(data string) string {
	var b strings.Builder
	i, copied := 0, 0
	for i < len(data) {
		if data[i] != '"' {
			i++
			continue
		}

		start := i
		end := scanStringLiteral(data, i)
		literal := data[start:end]
		i = end

		j := end
		for j < len(data) && isJSONSpace(data[j]) {
			j++
		}
		if j >= len(data) || data[j] != ':' || !isReservedKeyLiteral(literal) {
			continue
		}

		// The marker needs no escaping of its own, and the remainder of the
		// literal is already a well-formed body, so splicing the two keeps the
		// literal valid whatever escapes the caller used.
		b.WriteString(data[copied:start])
		b.WriteString(`"` + tagKeyEscape)
		b.WriteString(literal[1:])
		copied = end
	}
	if copied == 0 {
		return data
	}

	b.WriteString(data[copied:])
	return b.String()
}

// isReservedKeyLiteral reports whether the given JSON string literal decodes to
// a key in the reserved tagKeyPrefix namespace. JSON can spell the same key in
// more than one way, so a literal that does not carry the prefix in plain bytes
// is decoded before it is compared.
func isReservedKeyLiteral(literal string) bool {
	if strings.HasPrefix(literal, `"`+tagKeyPrefix) {
		return true
	}
	if !strings.Contains(literal, `\`) {
		return false
	}

	var decoded string
	if err := gojson.Unmarshal([]byte(literal), &decoded); err != nil {
		return false
	}
	return strings.HasPrefix(decoded, tagKeyPrefix)
}

// unescapeKey undoes escapeReservedKeys for a single decoded object key.
func unescapeKey(key string) string {
	if rest, ok := strings.CutPrefix(key, tagKeyEscape); ok {
		return rest
	}
	return key
}

// isJSONSpace reports whether c is JSON insignificant whitespace.
func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// rewriteDedupCounters substitutes DedupCounter(Int(N),"b64") occurrences that
// lie outside string literals with complete intermediate JSON. Occurrences
// inside string literals are left untouched. A DedupCounter call site that
// does not have the expected shape is rejected here rather than being left for
// the JSON decoder, so the error names the constructor at fault.
func rewriteDedupCounters(data string) (string, error) {
	var b strings.Builder
	b.Grow(len(data))
	i := 0
	for i < len(data) {
		c := data[i]
		if c == '"' {
			j := scanStringLiteral(data, i)
			b.WriteString(data[i:j])
			i = j
			continue
		}
		// Gate the regex on a cheap prefix check. Only a match anchored at the
		// current position is used, so without the "DedupCounter(" prefix the
		// regex cannot contribute; skipping it keeps this pass linear instead of
		// rescanning the whole suffix at every byte.
		atBoundary := i == 0 || !isIdentChar(data[i-1])
		if atBoundary && strings.HasPrefix(data[i:], "DedupCounter(") {
			loc := dedupCounterRe.FindStringSubmatchIndex(data[i:])
			if loc == nil || loc[0] != 0 {
				return "", fmt.Errorf(
					"DedupCounter expects an Int value and a registers string: %w",
					ErrInvalidYSON,
				)
			}
			// Both groups always participate in a match, so their indices are
			// valid. They are read from loc rather than re-run through
			// ReplaceAllString because the tag key contains '$', which the
			// template expander would read as a capture reference.
			value := data[i+loc[2] : i+loc[3]]
			hll := data[i+loc[4] : i+loc[5]]
			fmt.Fprintf(&b, `{"%s":"DedupCounter","counterType":"Int","value":%s,"hll":"%s"}`,
				tagKey, value, hll)
			i += loc[1]
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), nil
}

// maxConstructorDepth bounds how deeply YSON constructors may nest during
// preprocessing. Real YSON nests constructors at most two deep (for example
// Counter(Int(0))); anything past this generous bound is malformed. Bounding
// the depth keeps preprocessing from recursing without limit on adversarial
// input such as Int(Int(...Int(0)...)), which would otherwise exhaust the
// goroutine stack and crash the process instead of returning ErrInvalidYSON.
const maxConstructorDepth = 100

// scanConstructors walks data left to right, copying string literals verbatim
// and rewriting known constructors at token boundaries. It writes the result
// into b. depth carries the current constructor nesting so that pathologically
// nested input is rejected rather than crashing the process.
//
// Every constructor argument is validated before it is interpolated into the
// emitted marker object. Malformed input is rejected here, naming the
// constructor at fault, rather than being copied through for the JSON decoder
// to reject with a message about the rewritten text.
func scanConstructors(b *strings.Builder, data string, depth int) error {
	i := 0
	for i < len(data) {
		c := data[i]
		if c == '"' {
			j := scanStringLiteral(data, i)
			b.WriteString(data[i:j])
			i = j
			continue
		}

		if name, typ, argStart, ok := matchConstructor(data, i); ok {
			if depth >= maxConstructorDepth {
				return fmt.Errorf("%s is nested too deeply: %w", name, ErrInvalidYSON)
			}

			argEnd, found := findMatchingParen(data, argStart)
			if !found {
				return fmt.Errorf("%s has unbalanced parentheses: %w", name, ErrInvalidYSON)
			}

			inner := strings.TrimSpace(data[argStart:argEnd])
			if err := validateConstructorArg(name, inner); err != nil {
				return err
			}

			b.WriteString(constructorPrefix(name, typ, inner))
			if err := scanConstructors(b, inner, depth+1); err != nil {
				return err
			}
			b.WriteByte('}')
			i = argEnd + 1 // skip past ')'
			continue
		}

		b.WriteByte(c)
		i++
	}
	return nil
}

// allowsEmptyArg reports whether the constructor may be written without an
// argument. Text() and Tree() collapse to an empty text and an empty tree.
func allowsEmptyArg(name string) bool {
	return name == ctorText || name == ctorTree
}

// matchingOpen returns the opening bracket that closer closes, or 0 if closer
// is not a closing bracket.
func matchingOpen(closer byte) byte {
	switch closer {
	case ')':
		return '('
	case ']':
		return '['
	case '}':
		return '{'
	default:
		return 0
	}
}

// validateConstructorArg checks that arg, the text between a constructor's
// parentheses, is a single well-formed argument.
//
// Both checks close a hole in the rewrite. Because arg is interpolated into
// {"<tagKey>":...,"value":<arg>}, a second argument becomes a sibling key of
// the marker object: Int(42,"value":1) would emit a duplicate "value" key and
// decode as the second one. And because findMatchingParen balances only
// parentheses, a stray '}' inside them would close the marker object early, so
// the text after it would escape into the parent: Int(1},"y":{"a":2) would
// decode to an object carrying a "y" key that was never in the document.
func validateConstructorArg(name, arg string) error {
	if arg == "" {
		if allowsEmptyArg(name) {
			return nil
		}
		return fmt.Errorf("%s expects one argument, got none: %w", name, ErrInvalidYSON)
	}

	var stack []byte
	args := 1
	i := 0
	for i < len(arg) {
		switch c := arg[i]; c {
		case '"':
			// Defence in depth: scanConstructors only reaches here once
			// findMatchingParen has closed the argument, which it cannot do
			// while a literal inside it is unterminated. The check keeps this
			// function correct on its own terms if that ever changes.
			end, closed := scanStringLiteralEnd(arg, i)
			if !closed {
				return fmt.Errorf("%s has an unterminated string: %w", name, ErrInvalidYSON)
			}
			i = end
			continue
		case '(', '[', '{':
			stack = append(stack, c)
		case ')', ']', '}':
			if len(stack) == 0 || stack[len(stack)-1] != matchingOpen(c) {
				return fmt.Errorf("%s has unbalanced brackets: %w", name, ErrInvalidYSON)
			}
			stack = stack[:len(stack)-1]
		case ',':
			if len(stack) == 0 {
				args++
			}
		}
		i++
	}

	if len(stack) != 0 {
		return fmt.Errorf("%s has unbalanced brackets: %w", name, ErrInvalidYSON)
	}
	if args != 1 {
		return fmt.Errorf("%s expects one argument, got %d: %w", name, args, ErrInvalidYSON)
	}
	return nil
}

// matchConstructor reports whether data at position i begins a known
// constructor name that is immediately followed by '(' and sits at a token
// boundary (the preceding char is not an identifier char). On success it
// returns the name, its intermediate type, and the index just after '('.
func matchConstructor(data string, i int) (name, typ string, argStart int, ok bool) {
	if i > 0 && isIdentChar(data[i-1]) {
		return "", "", 0, false
	}
	for _, ctor := range ysonConstructors {
		end := i + len(ctor.name)
		if end < len(data) && data[i:end] == ctor.name && data[end] == '(' {
			return ctor.name, ctor.typ, end + 1, true
		}
	}
	return "", "", 0, false
}

// constructorPrefix returns the JSON prefix emitted before a constructor's
// processed argument. The closing '}' is written separately by the caller.
// Empty Text()/Tree() collapse to a fixed empty value so that Text() and
// Tree() decode as an empty array and object respectively.
func constructorPrefix(name, typ, inner string) string {
	if inner == "" {
		switch name {
		case ctorText:
			return fmt.Sprintf(`{"%s":"Text","value":[]`, tagKey)
		case ctorTree:
			return fmt.Sprintf(`{"%s":"Tree","value":{}`, tagKey)
		}
	}
	return fmt.Sprintf(`{"%s":"%s","value":`, tagKey, typ)
}

// findMatchingParen returns the index of the ')' that closes the '(' whose
// argument starts at argStart, counting nested parens and skipping string
// literals. found is false if no matching paren exists.
func findMatchingParen(data string, argStart int) (int, bool) {
	depth := 1
	i := argStart
	for i < len(data) {
		switch data[i] {
		case '"':
			i = scanStringLiteral(data, i)
			continue
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i, true
			}
		}
		i++
	}
	return 0, false
}

// scanStringLiteral returns the index just past the JSON string literal that
// starts at the opening quote data[start]. It honors \" and \\ escapes. If the
// string is unterminated it returns len(data).
func scanStringLiteral(data string, start int) int {
	end, _ := scanStringLiteralEnd(data, start)
	return end
}

// scanStringLiteralEnd is scanStringLiteral with an explicit report of whether
// the literal was closed. An unterminated literal ending in an escaped quote is
// indistinguishable from a closed one by index alone, so callers that must
// reject truncated input use this form.
func scanStringLiteralEnd(data string, start int) (int, bool) {
	i := start + 1
	for i < len(data) {
		switch data[i] {
		case '\\':
			i += 2
			continue
		case '"':
			return i + 1, true
		}
		i++
	}
	return len(data), false
}

// isIdentChar reports whether c can appear in a YSON constructor identifier.
func isIdentChar(c byte) bool {
	return c == '_' ||
		('a' <= c && c <= 'z') ||
		('A' <= c && c <= 'Z') ||
		('0' <= c && c <= '9')
}

// ParseObject parses a string representation of a YSON object into the
// corresponding Object type.
func ParseObject(data string) Object {
	var obj Object
	if err := Unmarshal(data, &obj); err != nil {
		panic("parse object" + err.Error())
	}
	return obj
}

// ParseArray parses a string representation of a YSON array into the
// corresponding Array type.
func ParseArray(data string) Array {
	var arr Array
	if err := Unmarshal(data, &arr); err != nil {
		panic("parse array" + err.Error())
	}
	return arr
}

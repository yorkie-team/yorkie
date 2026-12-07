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
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/yorkie-team/yorkie/pkg/document/resource"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// FlatLevel is where a marker sits in the tree. A node closes before the
// first later marker whose level is not greater than its own. A marker
// stores its level less the deepening it lies in (see FlatMarker.DeepenEnd),
// so a stored level can be 0 or less; the view reads the level in the tree.
type FlatLevel struct {
	n int
}

// IntLevel returns the level n.
func IntLevel(n int) FlatLevel {
	return FlatLevel{n: n}
}

// Int returns the level as an integer.
func (l FlatLevel) Int() int {
	return l.n
}

// Compare returns -1, 0 or 1 as l is lower than, the same as or higher
// than other.
func (l FlatLevel) Compare(other FlatLevel) int {
	switch {
	case l.n < other.n:
		return -1
	case l.n > other.n:
		return 1
	}
	return 0
}

// Next returns the level of a child of a node at this level.
func (l FlatLevel) Next() FlatLevel {
	return IntLevel(l.n + 1)
}

// Add returns the level d deeper (shallower when d is negative).
func (l FlatLevel) Add(d int) FlatLevel {
	return IntLevel(l.n + d)
}

// String returns the level as text.
func (l FlatLevel) String() string {
	return strconv.Itoa(l.n)
}

// FlatAnchor is where a virtual node started when an edit made it real: its
// first token, or for an empty node the token before it (After). A nil ID
// is the start of the document.
type FlatAnchor struct {
	ID    *RGATreeSplitNodeID
	After bool
}

// key returns a string that identifies the anchor.
func (a *FlatAnchor) key() string {
	if a.ID == nil {
		return ""
	}
	key := a.ID.key()
	if a.After {
		key += "+"
	}
	return key
}

// Key returns a string that identifies the anchor.
func (a *FlatAnchor) Key() string {
	return a.key()
}

// FlatAttr is one LWW attribute register of a marker. Removed means the
// value is null; the register is kept so an older write cannot bring it back.
type FlatAttr struct {
	Key       string
	Value     string
	Removed   bool
	UpdatedAt *time.Ticket
}

// FlatAttrWrite is one attribute write of a style.
type FlatAttrWrite struct {
	Key     string
	Value   string
	Removed bool
}

// FlatPendingRange is a range style write that starts at a marker and is
// kept there until every replica knows it (Ticket): the split copies of the
// marker up to Last get its writes, including ones a concurrent change
// inserts there later. A nil Last reaches the end of the
// document.
type FlatPendingRange struct {
	Ticket *time.Ticket
	Last   *RGATreeSplitNodeID
	Writes []FlatAttrWrite
}

// dataSize returns the data size of the range.
func (r *FlatPendingRange) dataSize() resource.DataSize {
	size := resource.DataSize{Meta: time.TicketSize}
	if r.Last != nil {
		size.Meta += time.TicketSize
		size.Data += 4
	}
	for _, w := range r.Writes {
		size.Data += (flatUTF16Len(w.Key) + flatUTF16Len(w.Value)) * 2
	}
	return size
}

// FlatMarker is the open marker of an element. Attrs keep the order they
// were first written in.
type FlatMarker struct {
	Type  string
	level FlatLevel
	Attrs []*FlatAttr

	// ColKey is a table cell's column identity ("" when none).
	ColKey string

	// Materialized, when not nil, marks a marker an edit made for a node the
	// view showed as virtual. Markers with the same type, level and anchor
	// are one node, so concurrent edits that make the same virtual node real
	// make it once.
	Materialized *FlatAnchor

	// DeepenEnd, only on a materialized marker, makes every token after the
	// marker up to and including DeepenEnd one level deeper, live or
	// removed: what the virtual node held when the marker was made, and what
	// a concurrent change puts there. A marker written inside stores its
	// level less that deepening (see FlatTree.Deepening). Two markers of one
	// identity deepen a token once.
	DeepenEnd *RGATreeSplitNodeID

	// SplitOf, on a marker a split copied, is the first marker of the
	// element the copy is a piece of, where the copy's own stored level and
	// type do not tell (see FlatTree.elementOf).
	SplitOf *RGATreeSplitNodeID

	// Pending are the range style writes starting at this marker that not
	// every replica knows yet, in ticket order.
	Pending []*FlatPendingRange
}

// NewFlatMarker creates a marker of the given type at the given level.
func NewFlatMarker(typ string, level FlatLevel) *FlatMarker {
	return &FlatMarker{Type: typ, level: level}
}

// Level returns the stored level of the marker: its level in the tree less
// the deepening it lies in.
func (m *FlatMarker) Level() FlatLevel {
	return m.level
}

// Deepen stores the level of a marker not yet inserted less d, the
// deepening where it goes in.
func (m *FlatMarker) Deepen(d int) {
	m.level = m.level.Add(-d)
}

// identity returns what makes markers made for the same virtual node one
// node, given the marker's level in the tree (false: the marker was not
// made for a virtual node). A cell's column is part of it: the empty
// virtual cells a row is padded with are anchored after the same token.
func (m *FlatMarker) identity(level FlatLevel) (flatIdentity, bool) {
	if m.Materialized == nil {
		return flatIdentity{}, false
	}
	return flatIdentity{typ: m.Type, level: level, anchor: m.Materialized.key(), col: m.ColKey}, true
}

// flatIdentity is the identity of a materialized marker.
type flatIdentity struct {
	typ    string
	level  FlatLevel
	anchor string
	col    string
}

// Set writes one attribute with last-writer-wins. It returns the register
// before the write (nil: none) and whether the write applied.
func (m *FlatMarker) Set(key, value string, removed bool, ticket *time.Ticket) (*FlatAttr, bool) {
	at := -1
	var prev *FlatAttr
	for i, attr := range m.Attrs {
		if attr.Key == key {
			at, prev = i, attr
			break
		}
	}
	if prev != nil && !ticket.After(prev.UpdatedAt) {
		return prev, false
	}
	attr := &FlatAttr{Key: key, Value: value, Removed: removed, UpdatedAt: ticket}
	if at < 0 {
		m.Attrs = append(m.Attrs, attr)
	} else {
		m.Attrs[at] = attr
	}
	return prev, true
}

// addPending keeps a pending range write, in ticket order.
func (m *FlatMarker) addPending(r *FlatPendingRange) {
	at := len(m.Pending)
	for i, p := range m.Pending {
		if c := p.Ticket.Compare(r.Ticket); c == 0 {
			return
		} else if c > 0 {
			at = i
			break
		}
	}
	m.Pending = slices.Insert(m.Pending, at, r)
}

// removePending drops the pending range write of the given ticket.
func (m *FlatMarker) removePending(ticket *time.Ticket) {
	for i, p := range m.Pending {
		if p.Ticket.Compare(ticket) == 0 {
			m.Pending = slices.Delete(m.Pending, i, i+1)
			return
		}
	}
}

// DeepCopy copies this marker. Pending ranges are immutable and shared.
func (m *FlatMarker) DeepCopy() *FlatMarker {
	attrs := make([]*FlatAttr, len(m.Attrs))
	for i, attr := range m.Attrs {
		cp := *attr
		attrs[i] = &cp
	}
	cp := &FlatMarker{Type: m.Type, level: m.level, Attrs: attrs, ColKey: m.ColKey}
	if m.Materialized != nil {
		anchor := *m.Materialized
		cp.Materialized = &anchor
	}
	cp.DeepenEnd, cp.SplitOf = m.DeepenEnd, m.SplitOf
	if len(m.Pending) > 0 {
		cp.Pending = slices.Clone(m.Pending)
	}
	return cp
}

// dataSize returns the data size of a marker.
func (m *FlatMarker) dataSize() resource.DataSize {
	size := resource.DataSize{Data: flatUTF16Len(m.Type)*2 + 4}
	for _, attr := range m.Attrs {
		size.Data += (flatUTF16Len(attr.Key) + flatUTF16Len(attr.Value)) * 2
		size.Meta += time.TicketSize
	}
	size.Data += flatUTF16Len(m.ColKey) * 2
	if m.Materialized != nil && m.Materialized.ID != nil {
		size.Meta += time.TicketSize
		size.Data += 4
	}
	for _, id := range []*RGATreeSplitNodeID{m.DeepenEnd, m.SplitOf} {
		if id != nil {
			size.Meta += time.TicketSize
			size.Data += 4
		}
	}
	for _, r := range m.Pending {
		size.Add(r.dataSize())
	}
	return size
}

// marshal returns the JSON encoding of the marker. Attributes and pending
// writes are objects: their order is not part of the state.
func (m *FlatMarker) marshal() string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"type":"%s","level":"%s","attrs":{`, EscapeString(m.Type), EscapeString(m.level.String()))
	first := true
	for _, attr := range m.Attrs {
		if attr.Removed {
			continue
		}
		if !first {
			b.WriteString(",")
		}
		first = false
		fmt.Fprintf(&b, `"%s":"%s"`, EscapeString(attr.Key), EscapeString(attr.Value))
	}
	b.WriteString("}")
	if m.ColKey != "" {
		fmt.Fprintf(&b, `,"colKey":"%s"`, EscapeString(m.ColKey))
	}
	if m.Materialized != nil {
		fmt.Fprintf(&b, `,"materialized":"%s"`, EscapeString(m.Materialized.key()))
	}
	if m.DeepenEnd != nil {
		fmt.Fprintf(&b, `,"deepenEnd":"%s"`, EscapeString(m.DeepenEnd.key()))
	}
	if m.SplitOf != nil {
		fmt.Fprintf(&b, `,"splitOf":"%s"`, EscapeString(m.SplitOf.key()))
	}
	if len(m.Pending) > 0 {
		b.WriteString(`,"pending":{`)
		for i, r := range m.Pending {
			if i > 0 {
				b.WriteString(",")
			}
			last := ""
			if r.Last != nil {
				last = r.Last.key()
			}
			fmt.Fprintf(&b, `"%s":{"last":"%s","writes":[`, EscapeString(r.Ticket.Key()), EscapeString(last))
			for k, w := range r.Writes {
				if k > 0 {
					b.WriteString(",")
				}
				if w.Removed {
					fmt.Fprintf(&b, `["%s",null]`, EscapeString(w.Key))
				} else {
					fmt.Fprintf(&b, `["%s","%s"]`, EscapeString(w.Key), EscapeString(w.Value))
				}
			}
			b.WriteString("]}")
		}
		b.WriteString("}")
	}
	b.WriteString("}")
	return b.String()
}

// FlatToken is a character (Marker nil) or a marker. Ghost marks a character
// a ghost purge dropped; a restore refills it from its span. The fields are
// in the order that packs a token in 16 bytes (24 with Char first): a run
// holds one per character.
type FlatToken struct {
	Marker *FlatMarker
	Char   rune
	Ghost  bool
}

// FlatTokens is the value of an RGATreeSplitNode of a FlatTree: a run of
// tokens of one insertion. Scope is the scoped marker the run was inserted
// in (nil: none); the run lives only while that marker does. Ghost tells
// that a ghost purge stripped the run (see toGhost): a ghost is not garbage,
// GC leaves it alone and it counts in live.
type FlatTokens struct {
	Tokens []FlatToken
	Scope  *RGATreeSplitNodeID
	Ghost  bool
}

// NewFlatTokens creates a run of tokens.
func NewFlatTokens(tokens []FlatToken, scope *RGATreeSplitNodeID) *FlatTokens {
	return &FlatTokens{Tokens: tokens, Scope: scope}
}

func copyFlatTokens(tokens []FlatToken) []FlatToken {
	cp := make([]FlatToken, len(tokens))
	for i, t := range tokens {
		cp[i] = t
		if t.Marker != nil {
			cp[i].Marker = t.Marker.DeepCopy()
		}
	}
	return cp
}

// Split keeps [0, offset) and returns [offset, len). The two parts share
// the tokens' storage and its markers: each token is in one part only, and
// each part's capacity ends where its tokens do, so growing one (a ghost
// absorbing the next) copies it rather than writing over the other. Nothing
// is copied, so a split of a long run costs nothing however long it is.
func (z *FlatTokens) Split(offset int) RGATreeSplitValue {
	n := len(z.Tokens)
	right := &FlatTokens{Tokens: z.Tokens[offset:n:n], Scope: z.Scope, Ghost: z.Ghost}
	z.Tokens = z.Tokens[:offset:offset]
	return right
}

// additiveSize tells that the data size of a run is the sum of its tokens'
// (see additiveSizer).
func (z *FlatTokens) additiveSize() {}

// toGhost drops the characters (GC). Markers stay: their attributes are LWW
// registers a concurrent write may still change. The run gets new storage:
// a view keeps the characters it shows as a view of the old one (see
// FlatTok), which a view not yet updated may still read.
func (z *FlatTokens) toGhost() {
	tokens := make([]FlatToken, len(z.Tokens))
	for i, t := range z.Tokens {
		if t.Marker == nil {
			tokens[i] = FlatToken{Ghost: true}
		} else {
			tokens[i] = t
		}
	}
	z.Tokens = tokens
	z.Ghost = true
}

// isGhost tells whether a ghost purge stripped this run.
func (z *FlatTokens) isGhost() bool {
	return z.Ghost
}

// canAbsorb tells whether ghost next can join this ghost: both are ghosts
// in the same scope.
func (z *FlatTokens) canAbsorb(next RGATreeSplitValue) bool {
	other, ok := next.(*FlatTokens)
	return ok && z.Ghost && other.Ghost && sameFlatScope(z.Scope, other.Scope)
}

func sameFlatScope(a, b *RGATreeSplitNodeID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(b)
}

// absorb appends the tokens of ghost next.
func (z *FlatTokens) absorb(next RGATreeSplitValue) {
	z.Tokens = append(z.Tokens, next.(*FlatTokens).Tokens...)
}

// fits tells whether a restore span value starting offset tokens before
// this run has a token of the same kind at every token of the run it covers:
// a character, never a ghost, for a character or a ghost character, and a
// marker for a marker. A token keeps its kind for good, a ghost included
// (see toGhost), so every replica answers the same whatever its GC has done;
// one that fits gives refill a character for every ghost.
func (z *FlatTokens) fits(from RGATreeSplitValue, offset int) bool {
	source := from.(*FlatTokens).Tokens
	for i, t := range z.Tokens {
		if offset+i < 0 || offset+i >= len(source) {
			continue
		}
		if s := source[offset+i]; s.Ghost || (s.Marker == nil) != (t.Marker == nil) {
			return false
		}
	}
	return true
}

// refill puts back the characters of a ghost from a restore span value. The
// run stops being a ghost only when no ghost character is left, so a value
// that misses one is an error, and the run is left as it was.
func (z *FlatTokens) refill(from RGATreeSplitValue, offset int) error {
	source := from.(*FlatTokens).Tokens
	for i, t := range z.Tokens {
		if !t.Ghost {
			continue
		}
		if offset+i < 0 || offset+i >= len(source) || source[offset+i].Marker != nil || source[offset+i].Ghost {
			return fmt.Errorf("refill a ghost: the span has no character at %d: %w", offset+i, ErrInvalidRestoreValue)
		}
	}
	for i, t := range z.Tokens {
		if t.Ghost {
			z.Tokens[i] = source[offset+i]
		}
	}
	z.Ghost = false
	return nil
}

// Len returns the number of tokens.
func (z *FlatTokens) Len() int {
	return len(z.Tokens)
}

// DeepCopy copies this run.
func (z *FlatTokens) DeepCopy() RGATreeSplitValue {
	return &FlatTokens{Tokens: copyFlatTokens(z.Tokens), Scope: z.Scope, Ghost: z.Ghost}
}

// String shows markers as <type:level> between the characters.
func (z *FlatTokens) String() string {
	var b strings.Builder
	for _, t := range z.Tokens {
		if t.Marker == nil {
			b.WriteRune(t.Char)
		} else {
			fmt.Fprintf(&b, "<%s:%s>", t.Marker.Type, t.Marker.level)
		}
	}
	return b.String()
}

// Marshal returns the JSON encoding of the tokens.
func (z *FlatTokens) Marshal() string {
	parts := make([]string, 0, len(z.Tokens))
	for _, t := range z.Tokens {
		if t.Marker == nil {
			parts = append(parts, fmt.Sprintf(`"%s"`, EscapeString(string(t.Char))))
			continue
		}
		parts = append(parts, t.Marker.marshal())
	}
	return strings.Join(parts, ",")
}

func (z *FlatTokens) toTestString() string {
	return z.String()
}

func flatUTF16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// DataSize is the data size of the run.
func (z *FlatTokens) DataSize() resource.DataSize {
	size := resource.DataSize{}
	for _, t := range z.Tokens {
		if t.Marker == nil {
			// A ghost keeps no character, only a count of them.
			if !t.Ghost {
				size.Data += 2
			}
			continue
		}
		size.Add(t.Marker.dataSize())
	}
	return size
}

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

package converter

// Protobuf conversion of crdt.FlatTree and its operations. Consecutive
// characters travel as one string, a run of ghost characters as its length,
// and a node links its insPrev only to a node written before it.

import (
	goerrors "errors"
	"fmt"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	api "github.com/yorkie-team/yorkie/api/yorkie/v1"
	"github.com/yorkie-team/yorkie/pkg/document/crdt"
	"github.com/yorkie-team/yorkie/pkg/document/operations"
	"github.com/yorkie-team/yorkie/pkg/document/time"
)

// hasFlatGhostChars tells whether the run holds a character a ghost purge
// dropped.
func hasFlatGhostChars(value *crdt.FlatTokens) bool {
	for _, t := range value.Tokens {
		if t.Ghost {
			return true
		}
	}
	return false
}

func toFlatTreeTokens(value *crdt.FlatTokens) *api.FlatTreeTokens {
	if value == nil {
		return nil
	}
	// A run of ghost characters tells a ghost by itself: the flag is written
	// only for a ghost that kept nothing but markers.
	pbTokens := &api.FlatTreeTokens{Ghost: value.Ghost && !hasFlatGhostChars(value)}
	if value.Scope != nil {
		pbTokens.Scope = toTextNodeID(value.Scope)
	}
	var chars []rune
	ghosts := uint32(0)
	flush := func() {
		if len(chars) > 0 {
			pbTokens.Tokens = append(pbTokens.Tokens, &api.FlatTreeToken{
				Body: &api.FlatTreeToken_Chars{Chars: string(chars)},
			})
			chars = nil
		}
		if ghosts > 0 {
			pbTokens.Tokens = append(pbTokens.Tokens, &api.FlatTreeToken{
				Body: &api.FlatTreeToken_Ghost{Ghost: ghosts},
			})
			ghosts = 0
		}
	}
	for _, t := range value.Tokens {
		if t.Ghost {
			if len(chars) > 0 {
				flush()
			}
			ghosts++
			continue
		}
		if ghosts > 0 {
			flush()
		}
		if t.Marker == nil {
			chars = append(chars, t.Char)
			continue
		}
		flush()
		pbTokens.Tokens = append(pbTokens.Tokens, &api.FlatTreeToken{
			Body: &api.FlatTreeToken_Marker{Marker: toFlatTreeMarker(t.Marker)},
		})
	}
	flush()
	return pbTokens
}

func toFlatTreeMarker(m *crdt.FlatMarker) *api.FlatTreeMarker {
	pbMarker := &api.FlatTreeMarker{
		Type: m.Type, ColKey: m.ColKey, Level: int32(m.Level().Int()),
	}
	if m.Materialized != nil {
		pbMarker.Materialized = &api.FlatTreeAnchor{After: m.Materialized.After}
		if m.Materialized.ID != nil {
			pbMarker.Materialized.Id = toTextNodeID(m.Materialized.ID)
		}
	}
	if m.DeepenEnd != nil {
		pbMarker.DeepenEnd = toTextNodeID(m.DeepenEnd)
	}
	if m.SplitOf != nil {
		pbMarker.SplitOf = toTextNodeID(m.SplitOf)
	}
	for _, r := range m.Pending {
		pbRange := &api.FlatTreePendingRange{
			Ticket: ToTimeTicket(r.Ticket),
			Writes: toFlatTreeAttrWrites(r.Writes),
		}
		if r.Last != nil {
			pbRange.Last = toTextNodeID(r.Last)
		}
		pbMarker.PendingRanges = append(pbMarker.PendingRanges, pbRange)
	}
	for _, attr := range m.Attrs {
		pbMarker.Attrs = append(pbMarker.Attrs, &api.FlatTreeAttr{
			Key:       attr.Key,
			Value:     attr.Value,
			UpdatedAt: ToTimeTicket(attr.UpdatedAt),
			IsRemoved: attr.Removed,
		})
	}
	return pbMarker
}

// MaxFlatTreeTokens bounds what FlatTree tokens decode into. A run of ghost
// characters travels as its length, so a few bytes could ask for any number
// of tokens; every character and marker takes bytes of the message, which
// bounds them already. So two counts are kept, both checked before anything
// is allocated: a token run (an edit's content, a restore span, or the nodes
// of one tree) holds at most this many tokens, and one message -- a change
// pack with its snapshot, an operation list or a snapshot -- holds at most
// this many ghost characters across all its runs, so that trees each under
// it cannot add up past it.
const MaxFlatTreeTokens = 1 << 24

// flatBudget is how many ghost characters a message may still decode into,
// shared by every token run the message holds.
type flatBudget struct {
	left int
}

// newFlatBudget returns the budget of one message.
func newFlatBudget() *flatBudget {
	return &flatBudget{left: MaxFlatTreeTokens}
}

// flatTokensRule is what a decoded token run may hold: ghosts tells
// whether it may hold ghost characters and the ghost flag (only a removed
// node of a snapshot, where the purge made them), limit how many tokens the
// run itself may hold, and budget how many ghost characters the message has
// left.
type flatTokensRule struct {
	ghosts bool
	limit  int
	budget *flatBudget
}

// countFlatTreeTokens counts the tokens the run decodes into and how many of
// them are ghost characters, refusing a body it may not hold before any of
// them is made.
func countFlatTreeTokens(pbTokens *api.FlatTreeTokens, rule flatTokensRule) (count, ghosts int, err error) {
	if pbTokens.Ghost && !rule.ghosts {
		return 0, 0, fmt.Errorf("ghost flag where no ghost may be: %w", ErrInvalidFlatTreeTokens)
	}
	for _, pbToken := range pbTokens.Tokens {
		switch body := pbToken.GetBody().(type) {
		case *api.FlatTreeToken_Chars:
			count += utf8.RuneCountInString(body.Chars)
		case *api.FlatTreeToken_Ghost:
			if !rule.ghosts {
				return 0, 0, fmt.Errorf("ghost characters where no ghost may be: %w", ErrInvalidFlatTreeTokens)
			}
			// compared as ints: a budget spent past zero leaves nothing
			if left := rule.budget.left - ghosts; left < 0 || int64(body.Ghost) > int64(left) {
				return 0, 0, fmt.Errorf("more than %d ghost characters: %w", rule.budget.left, ErrInvalidFlatTreeTokens)
			}
			count += int(body.Ghost)
			ghosts += int(body.Ghost)
		case *api.FlatTreeToken_Marker:
			count++
		default:
			return 0, 0, fmt.Errorf("token body missing: %w", ErrInvalidFlatTreeTokens)
		}
		if count > rule.limit {
			return 0, 0, fmt.Errorf("more than %d tokens: %w", rule.limit, ErrInvalidFlatTreeTokens)
		}
	}
	return count, ghosts, nil
}

func fromFlatTreeTokens(pbTokens *api.FlatTreeTokens, rule flatTokensRule) (*crdt.FlatTokens, error) {
	if pbTokens == nil {
		return nil, goerrors.New("flat tree tokens missing")
	}
	count, ghosts, err := countFlatTreeTokens(pbTokens, rule)
	if err != nil {
		return nil, err
	}
	rule.budget.left -= ghosts
	tokens := make([]crdt.FlatToken, 0, count)
	for _, pbToken := range pbTokens.Tokens {
		switch body := pbToken.GetBody().(type) {
		case *api.FlatTreeToken_Chars:
			for _, r := range body.Chars {
				tokens = append(tokens, crdt.FlatToken{Char: r})
			}
		case *api.FlatTreeToken_Ghost:
			for range body.Ghost {
				tokens = append(tokens, crdt.FlatToken{Ghost: true})
			}
		case *api.FlatTreeToken_Marker:
			marker, err := fromFlatTreeMarker(body.Marker)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, crdt.FlatToken{Marker: marker})
		}
	}
	scope, err := fromTextNodeID(pbTokens.Scope)
	if err != nil {
		return nil, err
	}
	value := crdt.NewFlatTokens(tokens, scope)
	value.Ghost = pbTokens.Ghost || hasFlatGhostChars(value)
	return value, nil
}

func fromFlatTreeMarker(pbMarker *api.FlatTreeMarker) (*crdt.FlatMarker, error) {
	if pbMarker == nil {
		return nil, fmt.Errorf("marker missing: %w", ErrInvalidFlatTreeMarker)
	}
	marker := crdt.NewFlatMarker(pbMarker.Type, crdt.IntLevel(int(pbMarker.Level)))
	marker.ColKey = pbMarker.ColKey
	if pbAnchor := pbMarker.Materialized; pbAnchor != nil {
		id, err := fromTextNodeID(pbAnchor.Id)
		if err != nil {
			return nil, err
		}
		// The start of the document has no id and is never after a token.
		if id == nil && pbAnchor.After {
			return nil, fmt.Errorf("materialized after no token: %w", ErrInvalidFlatTreeMarker)
		}
		marker.Materialized = &crdt.FlatAnchor{ID: id, After: pbAnchor.After}
	}
	if pbMarker.DeepenEnd != nil {
		// Only a marker made for a virtual node deepens what it held.
		if marker.Materialized == nil {
			return nil, fmt.Errorf("deepen_end on a marker not materialized: %w", ErrInvalidFlatTreeMarker)
		}
		end, err := fromTextNodeID(pbMarker.DeepenEnd)
		if err != nil {
			return nil, err
		}
		marker.DeepenEnd = end
	}
	splitOf, err := fromTextNodeID(pbMarker.SplitOf)
	if err != nil {
		return nil, err
	}
	marker.SplitOf = splitOf
	var prev *time.Ticket
	for _, pbRange := range pbMarker.PendingRanges {
		if pbRange == nil {
			return nil, fmt.Errorf("pending range missing: %w", ErrInvalidFlatTreeMarker)
		}
		ticket, err := fromRequiredTimeTicket(pbRange.Ticket, "flat_tree_pending_range.ticket")
		if err != nil {
			return nil, err
		}
		if prev != nil && !ticket.After(prev) {
			return nil, fmt.Errorf("pending ranges out of ticket order: %w", ErrInvalidFlatTreeMarker)
		}
		prev = ticket
		last, err := fromTextNodeID(pbRange.Last)
		if err != nil {
			return nil, err
		}
		marker.Pending = append(marker.Pending, &crdt.FlatPendingRange{
			Ticket: ticket,
			Last:   last,
			Writes: fromFlatTreeAttrWrites(pbRange.Writes),
		})
	}
	for _, pbAttr := range pbMarker.Attrs {
		if pbAttr == nil {
			return nil, fmt.Errorf("attribute missing: %w", ErrInvalidFlatTreeMarker)
		}
		updatedAt, err := fromRequiredTimeTicket(pbAttr.UpdatedAt, "flat_tree_attr.updated_at")
		if err != nil {
			return nil, err
		}
		marker.Attrs = append(marker.Attrs, &crdt.FlatAttr{
			Key:       pbAttr.Key,
			Value:     pbAttr.Value,
			Removed:   pbAttr.IsRemoved,
			UpdatedAt: updatedAt,
		})
	}
	return marker, nil
}

func toFlatTreeRestoreSpans(spans []*crdt.FlatRestoreSpan) []*api.FlatTreeRestoreSpan {
	pbSpans := make([]*api.FlatTreeRestoreSpan, 0, len(spans))
	for _, span := range spans {
		pbSpans = append(pbSpans, &api.FlatTreeRestoreSpan{
			CreatedAt: ToTimeTicket(span.CreatedAt),
			Start:     int32(span.Start),
			End:       int32(span.End),
			Value:     toFlatTreeTokens(span.Value),
		})
	}
	return pbSpans
}

func fromFlatTreeRestoreSpans(
	pbSpans []*api.FlatTreeRestoreSpan,
	budget *flatBudget,
) ([]*crdt.FlatRestoreSpan, error) {
	spans := make([]*crdt.FlatRestoreSpan, 0, len(pbSpans))
	for _, pbSpan := range pbSpans {
		if pbSpan == nil {
			return nil, ErrInvalidRestoreSpan
		}
		createdAt, err := fromRequiredTimeTicket(pbSpan.CreatedAt, "flat_tree_restore_span.created_at")
		if err != nil {
			return nil, err
		}
		if pbSpan.Start < 0 || pbSpan.End < pbSpan.Start {
			return nil, ErrInvalidRestoreSpan
		}
		// A span names what its tokens were when removed, never a ghost,
		// and holds exactly End-Start of them.
		value, err := fromFlatTreeTokens(pbSpan.Value, flatTokensRule{
			limit:  int(pbSpan.End - pbSpan.Start),
			budget: budget,
		})
		if err != nil {
			return nil, err
		}
		if value.Len() != int(pbSpan.End-pbSpan.Start) {
			return nil, ErrInvalidRestoreSpan
		}
		spans = append(spans, &crdt.FlatRestoreSpan{
			CreatedAt: createdAt,
			Start:     int(pbSpan.Start),
			End:       int(pbSpan.End),
			Value:     value,
		})
	}
	return spans, nil
}

// toFlatTreeEdit encodes an edit; the scope of its content travels as
// FlatTreeEdit.scope.
func toFlatTreeEdit(e *operations.FlatTreeEdit) *api.Operation_FlatTreeEdit_ {
	pbEdit := &api.Operation_FlatTreeEdit{
		ParentCreatedAt: ToTimeTicket(e.ParentCreatedAt()),
		From:            toTextNodePos(e.From()),
		To:              toTextNodePos(e.To()),
		Content:         toFlatTreeTokens(e.Content()),
		ExecutedAt:      ToTimeTicket(e.ExecutedAt()),
	}
	if pbEdit.Content != nil {
		pbEdit.Scope, pbEdit.Content.Scope = pbEdit.Content.Scope, nil
	}
	if e.RestoreMode() != crdt.RestoreModeNone {
		pbEdit.RestoreSpans = toFlatTreeRestoreSpans(e.RestoreSpans())
		pbEdit.RetombstoneSpans = toFlatTreeRestoreSpans(e.RetombstoneSpans())
		pbEdit.RestoreMode = toRestoreMode(e.RestoreMode())
	}
	return &api.Operation_FlatTreeEdit_{FlatTreeEdit: pbEdit}
}

func fromFlatTreeEdit(pbEdit *api.Operation_FlatTreeEdit, budget *flatBudget) (*operations.FlatTreeEdit, error) {
	if pbEdit == nil {
		return nil, goerrors.New("operation flat tree edit missing")
	}
	parentCreatedAt, err := fromRequiredTimeTicket(pbEdit.ParentCreatedAt, "flat_tree_edit.parent_created_at")
	if err != nil {
		return nil, err
	}
	from, err := fromTextNodePos(pbEdit.From)
	if err != nil {
		return nil, err
	}
	to, err := fromTextNodePos(pbEdit.To)
	if err != nil {
		return nil, err
	}
	executedAt, err := fromRequiredTimeTicket(pbEdit.ExecutedAt, "flat_tree_edit.executed_at")
	if err != nil {
		return nil, err
	}
	var content *crdt.FlatTokens
	if pbEdit.Content != nil {
		// What an edit inserts is new, so it holds no ghost.
		if content, err = fromFlatTreeTokens(pbEdit.Content, flatTokensRule{
			limit:  MaxFlatTreeTokens,
			budget: budget,
		}); err != nil {
			return nil, err
		}
		if content.Scope, err = fromTextNodeID(pbEdit.Scope); err != nil {
			return nil, err
		}
	}
	restoreSpans, err := fromFlatTreeRestoreSpans(pbEdit.RestoreSpans, budget)
	if err != nil {
		return nil, err
	}
	retombstoneSpans, err := fromFlatTreeRestoreSpans(pbEdit.RetombstoneSpans, budget)
	if err != nil {
		return nil, err
	}
	mode := fromRestoreMode(pbEdit.RestoreMode)
	if mode == crdt.RestoreModeNone && (len(restoreSpans) > 0 || len(retombstoneSpans) > 0) {
		return nil, ErrInvalidRestoreSpan
	}
	return operations.NewFlatTreeEdit(parentCreatedAt, from, to, content, executedAt,
		restoreSpans, mode, retombstoneSpans), nil
}

func toFlatTreeStyle(e *operations.FlatTreeStyle) *api.Operation_FlatTreeStyle_ {
	pbStyle := &api.Operation_FlatTreeStyle{
		ParentCreatedAt: ToTimeTicket(e.ParentCreatedAt()),
		MarkerId:        toTextNodeID(e.MarkerID()),
		Writes:          toFlatTreeAttrWrites(e.Writes()),
		ExecutedAt:      ToTimeTicket(e.ExecutedAt()),
	}
	if last := e.Last(); last != nil {
		pbStyle.Last = toTextNodeID(last)
	}
	return &api.Operation_FlatTreeStyle_{FlatTreeStyle: pbStyle}
}

func toFlatTreeAttrWrites(writes []crdt.FlatAttrWrite) []*api.FlatTreeAttrWrite {
	var out []*api.FlatTreeAttrWrite
	for _, w := range writes {
		out = append(out, &api.FlatTreeAttrWrite{Key: w.Key, Value: w.Value, IsRemoved: w.Removed})
	}
	return out
}

func fromFlatTreeAttrWrites(pbWrites []*api.FlatTreeAttrWrite) []crdt.FlatAttrWrite {
	writes := make([]crdt.FlatAttrWrite, 0, len(pbWrites))
	for _, w := range pbWrites {
		if w == nil {
			continue
		}
		writes = append(writes, crdt.FlatAttrWrite{Key: w.Key, Value: w.Value, Removed: w.IsRemoved})
	}
	return writes
}

func fromFlatTreeStyle(pbStyle *api.Operation_FlatTreeStyle) (*operations.FlatTreeStyle, error) {
	if pbStyle == nil {
		return nil, goerrors.New("operation flat tree style missing")
	}
	parentCreatedAt, err := fromRequiredTimeTicket(pbStyle.ParentCreatedAt, "flat_tree_style.parent_created_at")
	if err != nil {
		return nil, err
	}
	markerID, err := fromTextNodeID(pbStyle.MarkerId)
	if err != nil {
		return nil, err
	}
	if markerID == nil {
		return nil, goerrors.New("flat tree style marker missing")
	}
	executedAt, err := fromRequiredTimeTicket(pbStyle.ExecutedAt, "flat_tree_style.executed_at")
	if err != nil {
		return nil, err
	}
	last, err := fromTextNodeID(pbStyle.Last)
	if err != nil {
		return nil, err
	}
	return operations.NewFlatTreeStyle(
		parentCreatedAt, markerID, fromFlatTreeAttrWrites(pbStyle.Writes), last, executedAt,
	), nil
}

func toFlatTree(tree *crdt.FlatTree) *api.JSONElement {
	pbTree := &api.JSONElement_FlatTree{
		CreatedAt: ToTimeTicket(tree.CreatedAt()),
		MovedAt:   ToTimeTicket(tree.MovedAt()),
		RemovedAt: ToTimeTicket(tree.RemovedAt()),
		RootType:  tree.RootType(),
		Rules:     toFlatTreeRules(tree.Rules()),
	}
	emitted := make(map[string]bool)
	for _, node := range tree.Nodes() {
		pbNode := &api.FlatTreeNode{
			Id:        toTextNodeID(node.ID()),
			Value:     toFlatTreeTokens(node.Value()),
			RemovedAt: ToTimeTicket(node.RemovedAt()),
		}
		for _, t := range node.RemovalEvents() {
			pbNode.RemovalEvents = append(pbNode.RemovalEvents, ToTimeTicket(t))
		}
		// insPrev only to a node written before this one: a reader links
		// what it has already read.
		if insPrevID := node.InsPrevID(); insPrevID != nil && emitted[flatNodeIDKey(insPrevID)] {
			pbNode.InsPrevId = toTextNodeID(insPrevID)
		}
		emitted[flatNodeIDKey(node.ID())] = true
		pbTree.Nodes = append(pbTree.Nodes, pbNode)
	}
	return &api.JSONElement{Body: &api.JSONElement_FlatTree_{FlatTree: pbTree}}
}

// toFlatTreeRules and fromFlatTreeRules carry the view schema of a
// FlatTree as TreeNodeRule, the message of a project schema's rules.
func toFlatTreeRules(rules []crdt.FlatTreeRule) []*api.TreeNodeRule {
	if len(rules) == 0 {
		return nil
	}
	pbRules := make([]*api.TreeNodeRule, 0, len(rules))
	for _, r := range rules {
		pbRules = append(pbRules, &api.TreeNodeRule{
			NodeType:  r.NodeType,
			Content:   r.Content,
			Marks:     r.Marks,
			Group:     r.Group,
			TableRole: r.TableRole,
			Scoped:    r.Scoped,
		})
	}
	return pbRules
}

func fromFlatTreeRules(pbRules []*api.TreeNodeRule) []crdt.FlatTreeRule {
	if len(pbRules) == 0 {
		return nil
	}
	rules := make([]crdt.FlatTreeRule, 0, len(pbRules))
	for _, r := range pbRules {
		rules = append(rules, crdt.FlatTreeRule{
			NodeType:  r.GetNodeType(),
			Content:   r.GetContent(),
			Marks:     r.GetMarks(),
			Group:     r.GetGroup(),
			TableRole: r.GetTableRole(),
			Scoped:    r.GetScoped(),
		})
	}
	return rules
}

func flatNodeIDKey(id *crdt.RGATreeSplitNodeID) string {
	return fmt.Sprintf("%s:%d", id.CreatedAt().Key(), id.Offset())
}

func fromJSONFlatTree(pbTree *api.JSONElement_FlatTree, budget *flatBudget) (*crdt.FlatTree, error) {
	createdAt, err := fromRequiredTimeTicket(pbTree.CreatedAt, "json_flat_tree.created_at")
	if err != nil {
		return nil, err
	}
	movedAt, err := fromTimeTicket(pbTree.MovedAt)
	if err != nil {
		return nil, err
	}
	removedAt, err := fromTimeTicket(pbTree.RemovedAt)
	if err != nil {
		return nil, err
	}

	rga := crdt.NewRGATreeSplit(crdt.InitialFlatTreeNode())
	decoded := make(map[string]*crdt.RGATreeSplitNode[*crdt.FlatTokens])
	current := rga.InitialHead()
	// The tokens of every node count against the tree's limit, and their
	// ghost characters against the message's budget, checked before any node
	// is decoded.
	probe, total := *budget, 0
	for _, pbNode := range pbTree.Nodes {
		if pbNode == nil || pbNode.Value == nil {
			continue
		}
		count, ghosts, err := countFlatTreeTokens(pbNode.Value, flatTokensRule{
			ghosts: true, limit: MaxFlatTreeTokens - total, budget: &probe,
		})
		if err != nil {
			return nil, err
		}
		total += count
		probe.left -= ghosts
	}
	rule := flatTokensRule{ghosts: true, limit: MaxFlatTreeTokens, budget: budget}
	for _, pbNode := range pbTree.Nodes {
		if pbNode == nil {
			return nil, goerrors.New("flat tree node missing")
		}
		id, err := fromTextNodeID(pbNode.Id)
		if err != nil {
			return nil, err
		}
		if id == nil {
			return nil, goerrors.New("flat tree node id missing")
		}
		value, err := fromFlatTreeTokens(pbNode.Value, rule)
		if err != nil {
			return nil, err
		}
		node := crdt.NewRGATreeSplitNode(id, value)
		nodeRemovedAt, err := fromTimeTicket(pbNode.RemovedAt)
		if err != nil {
			return nil, err
		}
		// Only GC makes a ghost, of a removed node.
		if value.Ghost && nodeRemovedAt == nil {
			return nil, fmt.Errorf("ghost on a live node: %w", ErrInvalidFlatTreeTokens)
		}
		node.SetRemovedAt(nodeRemovedAt)
		if len(pbNode.RemovalEvents) > 0 {
			events := make([]*time.Ticket, 0, len(pbNode.RemovalEvents))
			for _, e := range pbNode.RemovalEvents {
				ticket, err := fromRequiredTimeTicket(e, "flat_tree_node.removal_events")
				if err != nil {
					return nil, err
				}
				events = append(events, ticket)
			}
			// Refused rather than dropped, as fromTextNode does.
			if err := node.SetRemovalEvents(events); err != nil {
				return nil, fmt.Errorf("flat_tree_node.removal_events: %w", err)
			}
		}
		current = rga.InsertAfter(current, node)
		if pbNode.InsPrevId != nil {
			insPrevID, err := fromTextNodeID(pbNode.InsPrevId)
			if err != nil {
				return nil, err
			}
			insPrev, ok := decoded[flatNodeIDKey(insPrevID)]
			if !ok || insPrevID.CreatedAt().Compare(id.CreatedAt()) != 0 || insPrevID.Offset() >= id.Offset() {
				return nil, goerrors.New("flat tree insPrev must name an earlier piece of the same insertion")
			}
			current.SetInsPrev(insPrev)
		}
		decoded[flatNodeIDKey(id)] = current
	}
	tree := crdt.NewFlatTreeFromRGA(rga, createdAt, pbTree.RootType)
	if err := tree.SetRules(fromFlatTreeRules(pbTree.Rules)); err != nil {
		return nil, fmt.Errorf("json_flat_tree.rules: %w: %w", err, ErrInvalidFlatTreeRules)
	}
	tree.SetMovedAt(movedAt)
	tree.SetRemovedAt(removedAt)
	return tree, nil
}

// flatTreeToBytes and bytesToFlatTree carry a FlatTree inside
// JSONElementSimple (the value of a Set or Add), as TreeToBytes does.
func flatTreeToBytes(tree *crdt.FlatTree) ([]byte, error) {
	bytes, err := proto.Marshal(toFlatTree(tree))
	if err != nil {
		return nil, fmt.Errorf("marshal flat tree: %w", err)
	}
	return bytes, nil
}

func bytesToFlatTree(bytes []byte, budget *flatBudget) (*crdt.FlatTree, error) {
	pbElem := &api.JSONElement{}
	if err := proto.Unmarshal(bytes, pbElem); err != nil {
		return nil, fmt.Errorf("unmarshal flat tree: %w", err)
	}
	pbTree, ok := pbElem.Body.(*api.JSONElement_FlatTree_)
	if !ok {
		return nil, ErrUnsupportedElement
	}
	return fromJSONFlatTree(pbTree.FlatTree, budget)
}

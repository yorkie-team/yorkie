# Harden FlatTree (Tree v3) after local review

**Created**: 2026-12-07

A local review of the FlatTree branch (`feat/flat-tree`) in this repository
and in the JS SDK found unbounded decoding, an unbounded parser, restores
that could half apply, a range-style undo that overwrote other writes, and
event paths taken from the wrong tree. Each behavioral finding gets a test
that fails before the fix, in both SDKs where it applies; the encoding does
not change. Design: [flat-tree.md](../../design/flat-tree.md).

## Plan

1. Reproduce each finding with a failing test (Go and JS where it applies).
2. Fix it in both SDKs with the same behavior and encoding.
3. Write the design document.
4. Verify: unit and conformance tests, lint, the test space (Go a3 and sets,
   JS sets) against the last baseline, the JS events against Go's
   `FlatTreeChanges`, Go integration with `-race`, and the JS FlatTree
   integration tests against a server built from this branch.

## Checklist

- [x] Bound the ghost count a message decodes into: tokens counted before
      allocation under `MaxFlatTreeTokens`; 2^25 ghosts took 3 GB before
      (92c92be3; the budget was per tree, made per message in round 2)
- [x] Re-issue the tickets inside a `FLAT_TREE` value before attach
      (e0be4e61; the JS SDK already did, now tested)
- [x] Bound content expressions: `MaxDepth` 64, `MaxLength` 4096 bytes; 8M
      nested parentheses overflowed the stack before (675273f1)
- [x] Refuse ghosts in edit content and restore spans; make refill strict and
      atomic (92c92be3, 78dda122)
- [x] Undo a range style marker by marker (22328887)
- [x] Investigate the ghost ledger join: no divergence, pinned by
      `TestFlatTreeGhostJoinLedger` (60facf63)
- [x] Validate a restore in full before it changes anything (78dda122)
- [x] License header on `flat_path.go` (b3c6a4cf)
- [x] Unlink a purged value that cannot be a ghost (fdbb6fba)
- [x] Event paths: Go computes none; the JS SDK locates each event in the
      tree the events before it left
- [x] Design document and this task pair
- [x] `go test ./pkg/... ./api/... ./test/conformance/` and `make lint`
- [x] Test space: a3 and sets judgments unchanged (no `L*` broke); 17 sets
      cells change XML, all from the range-style undo, the same 17 in the JS
      run; JS sets equal to Go's in judgments, XML and views; JS events equal
      to `FlatTreeChanges` in every set
- [x] Integration: `TestFlatTree|TestTree$|TestGarbageCollection|TestRevision`
      with `-race`; JS `flat_tree_test.ts` against this branch's server
- [x] Round 2 review: undo of a range style as one range write per piece,
      up to the next piece, so a copy split off concurrently with the undo is
      reached and the redo is symmetric; a piece split off since gets the
      previous value of the last changed marker before it, not the origin's,
      and is undone even when the origin kept a newer value (ab50cc7f)
- [x] Round 2: one `MaxFlatTreeTokens` budget per message (change pack,
      operation list, snapshot), not per tree; a refusal names the limit the
      run had (fc139f10)
- [x] Round 2: a bad restore value is `ErrInvalidArgument` with code
      `ErrInvalidRestoreValue`; canRefill checked before a ghost's removal is
      cancelled, which `ValidateRestore` already made unreachable (401799de)
- [x] Round 2 verification: the gate and `make lint`; test space `cr2`
      against `cr`: a3 no XML change, no `L*` broke; sets 16 cells change XML
      and views, the same 16 in the JS run, all back to their result before
      round 1, 9 of them now equal to `Tree`'s converged result (none was in
      round 1), the other 7 where `Tree` diverges or neither matched; Go and
      JS `cr2` equal in XML and views; JS events equal to `FlatTreeChanges`
      (1,144,786 events); integration with `-race` (6 tests, 183 subtests)
      and JS `flat_tree_test.ts` (11) against this branch's server
- [x] Round 3: a restore failing past its check (only a broken invariant)
      returns `ErrBrokenRestore` with what it did, never the refusal whose
      results `FlatTree.Restore` drops; a ghost whose refill failed is
      counted in live once (c1be2c52)
- [x] Round 3: the message budget counts ghost characters only, so a pull
      pack of large pastes still decodes; a token run keeps its own limit;
      a change pack shares the budget with its snapshot (`Pack.FlatGhosts`)
      (5e5a787d)
- [x] Round 3 verification: the gate and `make lint`; test space `cr3`
      against `cr2`: no cell changes (judgments, XML, views, internal), Go
      and JS `cr3` equal in XML and views; JS events equal to
      `FlatTreeChanges` (1,144,786 events, 0 mismatches); integration with `-race` (6 tests, 183 subtests, no race)
      and JS `flat_tree_test.ts` (11)
- [x] Round 4: a ghost budget spent past zero (a pack that over-spent)
      refuses instead of wrapping around as uint64; `BytesToSnapshotAfter`
      clamps what was spent to [0, `MaxFlatTreeTokens`] (6298228c)
- [x] Round 4 verification: the gate and `make lint`; test space `cr4`
      against `cr3`: a3 and sets no cell changes, no `L*` broke; Go and JS
      `cr4` equal in XML and views; JS events equal to `FlatTreeChanges`
      (1,144,786 events, 0 mismatches); integration with `-race` (6 tests,
      183 subtests, no race) and JS `flat_tree_test.ts` (11)
- [x] Round 5: a restore span whose tokens are not of the kinds of the
      tokens they name is refused alike on every replica, the check run on
      every piece (live, removed, ghost), and the edit is a no-op rather
      than an error, so a stored change carrying one replays; the push path
      cannot check it without the document; isolateRange failing is
      `ErrBrokenRestore`; a `Text` identity op checks its restore spans
      before it re-removes (cfe35331); a first split stays counted when the
      second fails (3bd95449)
- [x] Round 5 verification: the gate and `make lint`; test space `cr5`
      against `cr4`: a3 and sets no cell changes, no `L*` broke (no honest
      restore names a token of another kind); Go and JS `cr5` equal in XML
      and views; JS events equal to `FlatTreeChanges` (1,144,786 events, 0
      mismatches); integration with `-race` (7 tests with
      `TestFlatTreeForgedRestore`, 183 subtests, no race) and JS
      `flat_tree_test.ts` (11)
- [x] Round 6: a FlatTree restore span naming a range no piece covers (past
      its run, or an insertion with no piece) is refused, which made up
      tokens before; a refusal is a no-op on replay only, an error for a
      local undo or redo; a failed refill repairs the node's weight; the
      messages say what the check means; executeRestore checks once
      (`RestoreValidated`) (bb3461ae)
- [x] Round 6 verification: the gate and `make lint`; test space `cr6`
      against `cr5`: a3 and sets no cell changes, no `L*` broke (no honest
      restore names a range no piece covers); Go and JS `cr6` equal in XML
      and views; JS events equal to `FlatTreeChanges` (1,144,786 events, 0
      mismatches); integration with `-race` (7 tests, 185 subtests, no
      race) and JS `flat_tree_test.ts` (11)
- [x] Round 7: no blocking finding, the review loop ends; nits fixed: the
      ghostDiff and chainAnchor comment sits in restoreValidated, and
      ErrBrokenRestore's message no longer reads like the client's refusal.
      Verified: the gate and `make lint`; sets `cr7` against `cr6` no cell
      changes, Go and JS `cr7` equal in XML and views
- [ ] Table merged cells (deferred; see the design's Known Limitations)
- [ ] Archive this pair before the pull request merges

## Known limitations for the PR body

Non-blocking findings of the review rounds, with the design's Known
Limitations:

- Table merged cells are deferred.
- A column insert concurrent with a row insert at the same token may
  misorder the columns of the new row.
- The undo of a range style gives a concurrently pasted marker between two
  pieces the previous value of the piece before it.
- The ghost budget is per message (2^24 ghost characters), so a document
  whose FlatTrees together hold more cannot load from a snapshot.
- One tree holds at most 2^24 tokens.
- JS event paths after a structural change in the same event are read from
  a tree with adjacent text joined.
- Only the kinds of a restore span's tokens are checked; a forged span with
  other characters leaves a ghosted replica and one holding the tombstone
  with different text. The push path checks no kinds; a wrong kind replays
  as a no-op.
- Found before this work: yorkie's `Text` restore failing past its check
  drops what it did (the JS SDK accounts it); `findRestoreAnchor`'s fallback
  split drops its size, in both.

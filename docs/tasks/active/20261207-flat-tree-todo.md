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
- [ ] Table merged cells (deferred; see the design's Known Limitations)
- [ ] Archive this pair before the pull request merges

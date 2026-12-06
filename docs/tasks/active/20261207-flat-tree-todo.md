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
      allocation, one budget per message (`MaxFlatTreeTokens`); 2^25 ghosts
      took 3 GB before (92c92be3)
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
- [ ] Table merged cells (deferred; see the design's Known Limitations)
- [ ] Archive this pair before the pull request merges

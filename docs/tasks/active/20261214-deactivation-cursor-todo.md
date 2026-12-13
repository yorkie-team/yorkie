# Advance the deactivation cursor past pages without candidates

**Created**: 2026-12-14

`DeactivateInactives` reset its cursor to `ZeroID` whenever
`FindDeactivateCandidates` returned no candidates. Candidates are filtered
in Go by each project's `ClientDeactivateThreshold` after the DB page is
read, so a full page of still-fresh clients looked like the end of the
collection. When the oldest `CandidatesLimit` (default 2000) active clients
are all fresh, every cycle rescanned that page and the stale clients beyond
it were never deactivated. The housekeeping task logs only when something
is deactivated, so nothing showed it.

## Plan

- [x] `FindDeactivateCandidates` returns `ZeroID` only when the DB page is
      empty. MongoDB already reports `ZeroID` there; the memory DB echoes
      the input cursor, so normalize it in the caller rather than the DB
- [x] `DeactivateInactives` returns the advanced cursor when the page had
      no candidates
- [x] `TestDeactivateInactives_SkipsWhenLockHeld`: drop the comment and
      message that encoded the old `ZeroID` contract
- [x] Tests: memory DB unit test `TestDeactivateInactivesCursor`, MongoDB
      subtest in `test/integration/housekeeping_test.go`. Both fail before
      the fix (cursor `ZeroID`, stale client left active)
- [x] Design doc: cursor behavior in `docs/design/housekeeping.md`

## Notes

- Compaction (`server/documents/housekeeping.go`) has the same early return
  but does not filter after the query: both DB backends apply
  `CompactionMinChanges` (and the memory DB the attached check) inside the
  query, so an empty candidate list does mean the end. Left unchanged.
- `test/integration/housekeeping_test.go` builds only on `amd64`
  (monkey patching). On Apple Silicon run it with `GOARCH=amd64` under
  Rosetta, without `-race`.

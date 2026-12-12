# Actor change query: lessons

**Created**: 2026-12-12

- Compaction resets `server_seq` to 1 and bumps the epoch, so a seq-only
  bound check (`previous_seq < first_seq`) can never detect a compacted
  window. Both independent design reviewers caught this; anchors carry the
  epoch instead.
- `make proto` with a locally installed `protoc-gen-connect-go` older than
  the Makefile pin rewrote every `*.connect.go`. Run `make tools` (or install
  the pinned versions) before regenerating.

## Self review

Round 1 ran three reviewers in parallel, one per lens (correctness and
tests, design fit, security and docs).

- Blocking, fixed: no cap on `actor_ids` + `client_keys`; a request could
  carry about a million filters. Now at most 100 (`ErrTooManyChangeFilters`).
- Fixed before merge because it is wire-format: `ChangeView` used `FULL = 0`
  in resources.proto, which only passed lint through an exemption meant for
  stored operations. Moved to admin.proto with `UNSPECIFIED = 0` mapped to
  full.
- Fixed: a compaction between the epoch check and the query could label
  new-epoch rows with the old epoch; the epoch is re-read after the query.
- Fixed: client-key resolution did one uncached-in-practice lookup per
  distinct actor and filled the shared client cache. Lookups now skip the
  cache and documents with more than 1000 distinct actors are refused for
  client-key filters.
- Fixed: comma-splitting CLI flags, renamed `ListChangesOptions`,
  `FindDistinctActorIDsOfDoc` and the types file, removed dead
  `ToChangeView`, documented `operation_counts` keys and the attribution
  caveat in proto comments and CLI help, and the doc's `next_seq` wording.
- Known limitations, not fixed: `compacted_base` also flags a system change
  written to seq 1 after a compaction that left no changes; MongoDB may stop
  using the actor index for large `$in` lists (results stay correct); the
  Mongo run of the presence-only testcase measures nothing because MongoDB
  never stores those rows; `operation_counts` labels other than set and
  edit are not asserted.

Round 2 (one reviewer over the fixes and the full diff):

- Blocking, fixed: the epoch re-read used `FindDocInfoByRefKey`, which in
  MongoDB goes through the per-node document cache. A compaction on another
  node could leave the cache at the old epoch, so an empty page would come
  back as if the agent had changed nothing. The re-read now uses
  `FindDocInfoByKey`, which reads MongoDB directly, and a unit test compacts
  the document during the query (it fails with the re-read disabled).
- Fixed: the filter cap is also checked in the handler before converting
  actor IDs; removed an unreachable empty-actor-set branch; the proto and
  doc say `changes` is filled for UNSPECIFIED as well as FULL.
- Known limitation, not fixed: `FindActorIDsByDocRefKey` runs the full
  distinct before the 1000-actor cap and can hit MongoDB's 16 MB distinct
  limit on huge documents (an error, not wrong results).

Round 3 (security, operability, docs): no blocking findings; the loop
stops here.

- Fixed: the post-query re-read also fails when the document was removed
  and recreated under the same key; `history` on the legacy path is
  documented as best-effort; the handler's filter cap has an integration
  test.
- Known limitation, not fixed: an anchor carries no document identity, so
  after a remove and recreate with the same key, `expected_epoch = 0` can
  match the new document and a forward page from an old seq comes back
  empty. Adding a document ID to `HistoryRange` and the request is the
  fix if this matters.

## CodeRabbit (PR #2448)

- Fixed: memory forward paging from `previous_seq = MaxInt64` wrapped to
  the start; presence-only actors counted toward the 1000-actor cap in the
  memory backend; an empty client key matched every actor without a client
  row (now `ErrInvalidChangeFilter`); `history.last_seq` could be older than
  a returned row when a push landed between the document read and the
  query (the query is now bounded by the reported `last_seq`).
- Partly fixed: rows a running compaction has not purged yet could be
  returned under the new epoch. The `last_seq` bound excludes them, since
  compaction's claim sets `server_seq` to 1 before the purge. What remains is
  the old record at seq 1 for the instant between the claim and the
  replacement write; closing it needs a compaction-in-progress marker that
  survives a partial failure, which is out of scope here.
- Second CodeRabbit pass: the early empty-page return added for the
  `last_seq` bound skipped the post-query epoch recheck, so a compaction
  between the read and that return was reported as success. Both paths now
  call `checkDocUnchanged`. A fix that adds an early return needs the same
  invariants as the path it short-circuits.

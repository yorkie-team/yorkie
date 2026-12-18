# Changelog

All notable changes to Yorkie will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and Yorkie adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [v0.7.34] - 2026-12-18

### Added

- Add `yorkie_snapshot_rebuilds_total{reason}`, which counts documents whose
  cached or stored base was dropped, by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2460.

### Changed

- Garbage-collect the documents in the snapshot cache again by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2460. Since v0.7.31 they kept every tombstone. A cached document
  that a stored change cannot be applied on, or that differs from the stored
  changes when a snapshot is stored, is dropped and rebuilt from the stored
  snapshot. Compaction and `CreateRevision` no longer use the cache. Use
  `--backend-snapshot-disable-gc` to turn this off.
- Send a set on a moved array element as an `Add` after the element's current
  slot plus a `Remove` by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2458. The new value now lands
  where the element is, not where it was before the move. Moving and setting
  an element in one `Update` works as before: the value lands where the element
  was before that `Update`. Other clients
  receive it as an `add` and a `remove` instead of an `array-set`, and
  `ListChanges` counts two operations. Stored documents need no migration: a
  stored or received `ArraySet` keeps its meaning.

- Refuse to start with an unacknowledged MongoDB write concern (`w=0`) by
  @hackerwins in https://github.com/yorkie-team/yorkie/pull/2464. The change
  store reads refusals from write results, which such a write does not report.
- Refuse an admin `UpdateDocument` or a revision restore with
  `FailedPrecondition` when it cannot land after five attempts, by @hackerwins
  in https://github.com/yorkie-team/yorkie/pull/2465. A restore is retried when
  a client removes or sets a root member the restore removes; other client
  changes do not refuse it.
- Rename the `undo` reason of `yorkie_snapshot_rebuilds_total` to `collected`
  by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2467. It now also
  counts a replayed `Tree` restore, `Add` or `ArraySet` that names a node or
  slot the cache collected.

### Fixed

- Keep `Array` replicas converged when garbage collection runs during moves,
  sets, undo and redo by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2458. Clients no longer send
  positions that a peer may already have collected, also from documents
  attached with `DisableGC`. While clients on v0.7.33
  or earlier share a document, their own edits can still diverge as before.
  `Text` undo diverges less often, but is not fully fixed.
- Bring array elements back in their original order when several moves, sets and
  removals are undone one after another, and keep `Root()` in step with the
  document when an undo runs below a restored container, by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2458.
- Keep queued array edits applicable when a document is attached under another
  actor by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2458.
- Keep a `Tree` node inserted into a concurrently removed parent until its
  inserter has seen the removal by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2461. Other replicas collected it
  too early, and the inserter's next edit beside it failed to apply with
  `node not found` on every sync. Such a node no longer lowers
  `DocSize.Live` either.
- Bring back collected `Text` that an undo restores in its place, also when
  the document is loaded from a snapshot, by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2462.
- Raise the version vector of a loaded snapshot to the tickets it holds by
  @hackerwins in https://github.com/yorkie-team/yorkie/pull/2466. A snapshot
  stored with an empty or lower vector lost `Text` and `Tree` deletions after a
  cache miss.
- Stop a node whose cached document is behind from overwriting changes another
  node stored, by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2464.
  Changes are inserted instead of upserted, and a refused push removes only its
  own changes.
- Keep concurrent admin updates and restores from storing changes with the same
  tickets, and stop them from holding garbage collection back, by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2465. A write from an epoch that a
  compaction ended is refused instead of being dropped while reporting success.
- Rebuild the cached document when a replayed `Tree` undo or an `ArraySet` from
  an SDK before v0.7.34 names a node or slot the cache collected, and collect the
  cache after an SDK attach, by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2467. A client could attach a
  document in a different order than the stored one.
- Apply a push answered with a snapshot after a lost reply only once, delete the
  version vector row of a detaching client, drop rows of deactivated clients,
  and skip a remote removal of an element the replica collected, by @hackerwins
  in https://github.com/yorkie-team/yorkie/pull/2467.

## [v0.7.33] - 2026-12-14

### Added

- Deliver app-defined events attached to a change through the event webhook
  by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2456. A change carries up to 10 `events` (`type` plus a JSON
  `payload`); once the change is stored, the server sends each one as its own
  `DocumentChangeEvent` webhook with the change's `serverSeq`, `clientSeq`,
  actor and an `id` to dedupe on, outside the per-document debounce, at most
  100 per push. Delivery is best effort and may repeat an `id`, so receivers
  dedupe on it. Events are never stored or pulled. The auth webhook may answer
  an allowed request with a `subject` (at most 256 bytes) naming the end user,
  which is stamped on those webhooks. Servers advertise the `change-events`
  capability. The Go SDK takes `document.UpdateOptions{Message, Events}` on
  `Document.Update` as public API and validates the events before applying the
  change.

### Changed

- Bound the cluster fan-out of admin `GetDocuments` by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2455. A call that asks for
  presences of many documents no longer sends one cluster `GetDocument` per
  key at once: presence-only requests for documents nobody watches return
  without building the document, at most `--max-concurrent-get-documents-rpcs`
  (default 16) cluster RPCs run per call, and a call with the root or
  presences for more than `--max-get-documents-keys` (default 500) keys fails
  with `ErrTooManyDocumentKeys`. A presence-only request no longer fails when
  an unwatched document cannot be built; it returns empty presences.

### Fixed

- Advance the client deactivation cursor past pages without candidates by
  @hackerwins in https://github.com/yorkie-team/yorkie/pull/2454. When the
  oldest page of active clients was all fresh, housekeeping rescanned that page
  every cycle and never reached stale clients beyond it.

## [v0.7.32] - 2026-12-13

### Added

- List a document's changes by who made them through the admin `ListChanges`
  by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2448. The
  request takes `actor_ids`, `client_keys` (resolved to stable and session
  actors), `expected_epoch` and a digest view that returns each change's
  sequence, actor, client key, time and operation counts without the
  operations. Compaction renumbers `server_seq`, so a page is anchored on
  `(epoch, server_seq)` and fails with `ErrHistoryCompacted` instead of
  returning a shorter history. A request with none of the new fields is
  answered as before, plus the document's `history` range. The Go admin
  client gains `ListChangeDigests` and the CLI `yorkie document changes`.
- Record the `server_seq` and `epoch` each revision was taken at by
  @hackerwins in https://github.com/yorkie-team/yorkie/pull/2450, for manual
  and automatic revisions, and return them on `RevisionSummary` so a revision
  can anchor a `ListChanges` request. Revisions created earlier read `(0, 0)`,
  which means no anchor.

## [v0.7.31] - 2026-12-11

### Fixed

- Keep admin and snapshot builds of a document working after a client anchors
  on a tombstone the server had collected by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2445. A client that attached
  late could append after a tail tombstone that every replica had seen
  removed, and once the server's cached build had collected it, every later
  build from that cache failed with `child not found` until the entry was
  evicted (#2443). Seeing a removal is not the same as never naming the node
  again, so the server no longer collects the builds it keeps in the snapshot
  cache or stores, and older SDKs that still anchor on tombstones apply. A
  cached or stored base that cannot apply a later change is evicted and the
  document is rebuilt from the first change. A pull reply's version vector no
  longer covers a change the reply omits. Snapshot replies are still
  collected. The Go `Array` producers no longer anchor on elements they have
  seen removed: append and `MoveLast` anchor on the last live element, a move
  of a removed element produces nothing, and the losing slot of a concurrent
  move takes the winning move as its `removedAt`. As a result, an append next
  to a removal that races a concurrent insert now lands before that insert.
  The wire format is unchanged. Cached documents keep their tombstones, so
  the snapshot cache uses more memory and admin and cluster summaries report
  them in `DocSize.GC`; `DocSize.Live`, which the size limit checks, is
  unchanged. Bounding this is tracked in #2446. The JS half is
  yorkie-team/yorkie-js-sdk#1580.

## [v0.7.30] - 2026-12-08

### Changed

- Sign event and auth webhook requests with a per-project webhook signing key
  instead of the project secret key, which is also the admin API credential,
  by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2437. A
  receiver that only verifies `X-Signature-256` no longer holds Admin
  authority over the project. New projects get their own key. A project
  created before this keeps signing with its secret key until its keys are
  next rotated: `RotateProjectKeys` then keeps the old secret key as the
  signing key, so the webhooks keep their signature and rotating the API keys
  no longer cuts them off. The key is returned in `Project.webhook_signing_key`
  to the same roles that see the secret key, and the new admin RPC
  `RotateWebhookSigningKey` replaces it. The header format is unchanged.
- Send the browser of a failed dashboard login through GitHub or an external
  provider back to the dashboard by @chacha912 in
  https://github.com/yorkie-team/yorkie/pull/2441, with `login_error` set to
  the kind of failure (`invalid_state`, `rejected`, `invalid_username`,
  `username_taken`, `provider_error`, `server_error` or `busy`), instead of
  leaving it on a plain error page, so the dashboard can say why the login
  failed. Every callback failure is now logged, and a failed GitHub token
  exchange or user request logs its cause, such as a refused code, a canceled
  request or the status GitHub answered. A login refused as `busy` is not
  logged, so that whoever keeps the pending-login store full cannot also flood
  the log. The dashboard that reads `login_error` is already deployed
  (yorkie-team/dashboard#351); an older dashboard drops the code and shows the
  login page without a message.
- Name the project, client, document and change in server logs by @chacha912
  in https://github.com/yorkie-team/yorkie/pull/2436. The Yorkie, Admin and
  Cluster interceptors attach the project and the client ID, document ID and
  document keys a request names to its logger, and an operation that fails to
  apply names the change's server seq, client seq and actor. An auth webhook's
  denial reason is now also written to the RPC error line.

### Fixed

- Answer a dashboard password login for a username that does not exist with
  401 `Incorrect username or password`, like a wrong password, instead of 500,
  by @chacha912 in https://github.com/yorkie-team/yorkie/pull/2440. The
  database has wrapped `ErrUserNotFound` since #1445, so the handler's `==`
  check missed it and the dashboard showed `Unknown error`. The 500 also told
  which usernames exist, and it and a failed token sign sent the internal error
  text to the browser; both now answer `Internal server error` and log the
  cause. The response time still differs for an unknown username, as only an
  existing user's password is hashed.
- Remove the user's project memberships and invites when the account is
  deleted by @yorkie-team-agent[bot] in
  https://github.com/yorkie-team/yorkie/pull/2395. `DeleteAccount` used to
  delete the user document alone, leaving `members` rows that no API path
  could reach: `RemoveMember` resolves the user by username and failed with
  `ErrUserNotFound`, and `ListMembers` failed for the whole project on the
  missing user. Invite links the account created also kept granting their
  role, because `AcceptInvite` never consults the invite's creator.
  `UpsertMemberInfo` now refuses a membership for a user that does not exist,
  so an accept racing the deletion cannot re-create an orphan row. Existing
  orphan rows from accounts deleted before this change are not cleaned up;
  removing them needs a manual delete of the `members` rows whose `user_id`
  has no user.
- Refuse `DeleteAccount` while the account still owns a project
  (`ErrOwnedProjectExists`), in the same PR. A project records its owner as a
  bare user ID and nothing transfers or deletes it, so deleting the owner left
  a live project that no one could administer: its secret key kept granting
  full project-scoped authority and could never be rotated.
- Stop serving a project for a revoked secret or API key from the project
  cache, in https://github.com/yorkie-team/yorkie/pull/2437. Replacing a cache
  entry skipped its eviction, so a rotated project's old key index survived
  and a node could accept the revoked key indefinitely.
- Refuse a Tree identity-preserving edit whose restore spans the change never
  observed, or whose span has a negative offset, before storing it, by
  @hackerwins in https://github.com/yorkie-team/yorkie/pull/2431. PushPull
  stores changes without executing them, so such a change used to be stored
  and break every later rebuild; it now answers `InvalidArgument`. A change
  of this kind already stored fails replay. The size gate now also counts the
  spans a retombstone-mode edit revives.
- Tighten five server guards by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2432. `UpdateMemberRole` refuses
  a grant above the caller's own role, so an Admin can no longer grant Owner.
  Cluster `DetachDocument` and `GetDocument` no longer send the project's
  secret key between nodes. A pushed presence change of type `UNSPECIFIED` or
  `DELETE`, which used to wipe the sender's presence, is refused. Admin
  `CreateDocument` and `UpdateDocument` validate the YSON root before
  applying it and answer `InvalidArgument` instead of panicking. Removing a
  document no longer lets a racing read re-cache it without `removed_at`,
  which blocked its purge on that node.

## [v0.7.29] - 2026-11-20

### Added

- Support external identity providers for dashboard login by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2380. An operator-run broker
  posts a short-lived ES256 JWT through the browser, and brokers are
  configured with `Auth.ExternalProviders`, `--auth-external-providers-file`
  or the helm value `yorkie.args.externalProviders`, and listed at
  `GET /auth/providers`. GitHub login becomes one provider among them. The
  login state is now bound to the browser through a `__Host-` cookie and
  expires after 10 minutes, which closes login CSRF. Users gain a `subject`
  field: every start backfills it from the username before building a
  unique index on `(auth_provider, subject)`, so no manual migration is
  needed and users written by an older server during a rolling update can
  still sign in. The auth callback now redirects with 303 instead of 307,
  and a GitHub login started before the upgrade and finished after it fails
  once with "invalid state".

### Changed

- Sign auth webhook requests with the project's secret key, so one HMAC
  verifier accepts both the auth and the event webhook, by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2417.
  A receiver that ignores `X-Signature-256` sees no difference. Rotating the
  project's secret key now also changes auth webhook signatures, so a
  verifying receiver must switch keys at the same time.

### Fixed

- Repair, on the server, presence values that peers cannot parse by
  JSON-encoding them, so a value written as plain text by a Go app or a raw
  RPC client no longer stops every JS peer from syncing the document, by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2386.
  The repair is budgeted at 4 KiB per presence.
- Bound the presence fold per pack, so a push of many small presence patches
  can no longer be stored and fanned out as up to 10^5 full puts, by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2384
- Read only the project ID from the request in cluster `GetDocument`, so a
  request that omits the project no longer panics the handler, by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2387
- Reject malformed HLL register payloads when YSON is parsed instead of
  panicking, by @yorkie-team-agent[bot] in
  https://github.com/yorkie-team/yorkie/pull/2385, and validate a Go-built
  `yson.Counter` passed to `WithInitialRoot` before attach, by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2402
- Leave a released element's release record alone on move, so a move inside
  an orphaned subtree no longer leaves an uncollectable GC entry, by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2398
- Invalidate the document cache on every node when a document is purged, so
  a purged document no longer reads back as present, by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2397
- Store the auto revision default when a project is created on MongoDB, so
  new projects get automatic revisions, by @yorkie-team-agent[bot] in
  https://github.com/yorkie-team/yorkie/pull/2392. New projects also leave
  the channel session TTL empty and inherit `--channel-session-ttl`. Projects
  already stored keep auto revisions off until updated.
- Give `ErrTooManyAttachments` its error code, so the JS SDK's
  `Code.ErrTooManyAttachments` check matches, by @yorkie-team-agent[bot] in
  https://github.com/yorkie-team/yorkie/pull/2391

## [v0.7.28] - 2026-11-16

### Fixed

- Match GitHub login users by auth provider by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2375. GitHub login used to look
  a user up by username alone, so it could return a user that another auth
  provider created under the same name. It now matches the username and
  `auth_provider: "github"`, and the GitHub callback answers `409 Conflict`
  when the username belongs to a user of another provider. No migration is
  needed; a local user who also used GitHub login under the same name keeps
  the password login only.
- Tag YSON typed values with a reserved key instead of `type`, so
  `RestoreRevision` no longer fails with "unsupported element" on a document
  that holds ordinary data such as `{type: "sheet"}`, by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2365.
  Keys that start with the reserved `$$yson$$` prefix are escaped and still
  round-trip. The marshalled YSON is unchanged.
- Detach a document the client row lists as attached or attaching but that
  no longer exists, instead of failing deactivation, so housekeeping can
  deactivate such a client, by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2344

## [v0.7.27] - 2026-11-10

### Added

- Throttle channel events with a configurable window by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2341. An event on an idle
  channel now goes out at once instead of waiting for the next 100ms tick,
  and a busy channel delivers at most once per window. The window is the
  new `--channel-batch-window` server flag (default `100ms`, within
  `[0s, 1s]`) or a project's `ChannelBatchWindow`, set through the admin API
  or `yorkie project update --channel-batch-window`; empty means the server
  default. An open channel picks up a project change when its next
  subscriber joins. Document events keep their ticker.

### Fixed

- Key the presence base to the stored checkpoint, so a client that leaves a
  pull unapplied, as the JS SDK does during IME composition, no longer has
  its next presence patch refused with `ErrPresenceBaseUnavailable`, by
  @chacha912 in https://github.com/yorkie-team/yorkie/pull/2339
- Skip the presence clears of a server-side detach on a presenceless
  document, so a detach no longer reads every client attached to it, and
  load the stored project instead of trusting the one the cluster request
  carries, so a forged `RemoveOnDetach` cannot turn a detach into a removal,
  by @chacha912 in https://github.com/yorkie-team/yorkie/pull/2330

## [v0.7.26] - 2026-11-03

### Upgrade Notes

- **Build `rl_session_daily` before the server.** The sessions stats now read
  the rollup by name. A cluster with `starrocksSummaryEnabled` whose
  `sum_session_hll_daily_ch` lacks it, or is still building it, falls back to
  that table's channel-day index and logs `read sum_session_hll_daily_ch
  instead of rl_session_daily` until it is queryable — correct, but slow
  enough on a large project to miss the dashboard's deadline. Clusters that
  followed v0.7.20 already have it. The analytics init job adds it when
  missing, waits up to two minutes for the build, and logs `rl_session_daily
  is not queryable yet` instead of failing when it is not done, so a finished
  job does not mean a finished build. Upgrade `yorkie-analytics` first, and
  roll out the server once `SELECT 1 FROM rl_session_daily [_SYNC_MV_] LIMIT
  1` returns rather than erroring. Provisioning kept outside the chart
  should wait on that read too, not on `desc ... all`, which lists the index
  while it is still building.
- **Text undo removal ledger (#2310): upgrade the server first, and roll
  forward only.** Snapshots gain `TextNode.removal_events`, which records the
  deletions and undos a piece of text has seen. The server builds snapshots
  with the new rules and starts writing ledgers as soon as it runs, even from
  changes sent by older clients. An older server drops the field when it
  re-encodes a document, so finish the server rollout before releasing an
  SDK that writes ledgers (yorkie-js-sdk#1514), keep the rollout short so
  no older pod re-writes a snapshot in between, and do not roll the server
  back once such clients are connected. SDKs without the ledger — earlier
  JS SDK releases, iOS and Android — can still disagree with the server when
  an undo meets a concurrent deletion of the same text, as they do today.
- **Held text tombstones (#2310).** A piece of text removed by two concurrent
  deletions that nobody undoes is no longer collected: either deletion could
  still be undone. It stays in `GarbageLen` and the GC size for the life of
  the document. The server's `MaxSizePerDocument` gate reads only the live
  size; the JS SDK's local size check counts both.
- **Go SDK presence values are JSON on the boundary (#2280).**
  `Presence.Set` and the presence given to `WithPresence` on attach now
  JSON-encode their values, which is the form every other SDK reads. Callers
  that already passed JSON text, such as an object or a number, must switch
  to `Presence.SetJSON`, or the value is encoded twice. In the other
  direction, the `Document` presence getters and presence events now return
  decoded values, so code that ran `json.Unmarshal` on what it read must drop
  that step.

### Changed

- Encode presence values as JSON on the Go SDK boundary, and add
  `Presence.SetJSON` for values that are already encoded by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2280
- Mark the proto fields no SDK writes or reads as `deprecated`
  (`ChangePack.min_synced_ticket`, every `created_at_map_by_actor`,
  `JSONElementSimple.moved_at`/`removed_at` and `RGANode.next`). Their
  numbers stay declared, so the wire format is unchanged, by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2279
- Bump `golang.org/x/net`, `x/text`, `x/crypto`, `grpc`, `mongo-driver`,
  `klauspost/compress` and `edwards25519` past their open security advisories
  by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2314

### Removed

- Remove the MCP server. `/mcp/` is no longer served: a request to it gets
  404 (a CORS preflight still gets 204), so assistants configured against it
  must be removed from their client. The Admin API still serves document and
  schema reads. By @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2272

### Fixed

- Keep Text undo converging through GC with a removal ledger: an undo no
  longer revives text a concurrent deletion removed, and a deletion no longer
  removes text a concurrent undo revived, by @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2310
- Keep text attributes when redo recreates a collected run by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2277
- Reconcile undo stacks against where a peer's Tree undo landed by
  @hackerwins in https://github.com/yorkie-team/yorkie/pull/2232
- Clear a server-detached client's presence under both its session ID and
  its stable actor, so a client that left without detaching no longer stays
  in its peers' presences by @yorkie-team-agent[bot] in
  https://github.com/yorkie-team/yorkie/pull/2291
- Read the sessions summary through `rl_session_daily` by name, so project
  stats over long windows stay on one sketch per day on StarRocks 3.3.22, by
  @hackerwins in https://github.com/yorkie-team/yorkie/pull/2296
- Reject restored HLL registers above what `Add` can write, and pin the
  dedup hash across SDKs with a conformance fixture by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2278
- Make the lazy ticket and node-ID key caches race-free by
  @yorkie-team-agent[bot] and @hackerwins in
  https://github.com/yorkie-team/yorkie/pull/2301 and
  https://github.com/yorkie-team/yorkie/pull/2308
- Skip node GC worklist entries whose removal was cleared by
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2300
- Send the `yorkie version` server-fetch error to stderr, so
  `--output json` stays a well-formed document by @yorkie-team-agent[bot] in
  https://github.com/yorkie-team/yorkie/pull/2298

## [v0.7.25] - 2026-10-13

### Upgrade Notes

- **Shared admin token signing key (#2176).** Yorkie no longer signs admin
  tokens with the public default `yorkie-secret`. Set the same key, at least 32
  characters, on every node with `--backend-secret-key` or
  `YORKIE_BACKEND_SECRET_KEY`. A blank key, a shorter one, or `yorkie-secret`
  stops startup; with no key at all, each process generates a random one that
  other nodes reject. The `yorkie-cluster` chart requires
  `yorkie.args.secretKey` or `yorkie.args.secretKeyExistingSecret`. Tokens
  signed with the old key stop working, so every dashboard and CLI user must
  log in again.
- **Cluster secret required by the chart (#2193).** The `yorkie-cluster` chart
  refuses to render without `yorkie.args.clusterSecret` or
  `yorkie.args.clusterSecretExistingSecret`. When a release turns the secret
  on, cluster RPCs from old pods to new ones are refused until the rollout
  completes.
- **MongoDB passwords required by the chart (#2210).** When `mongodb.enabled`
  is true, `mongodb.credentials.{databaseAdmin,userAdmin,clusterAdmin}.password`
  must be set, and the old published defaults are rejected. Releases that used
  those defaults must replace them before upgrading.
- **Watch heartbeats are per-stream opt-in and on by default (#2209).** The
  server sends heartbeats only to streams that ask for them, within
  `--backend-watch-heartbeat-interval-min` (default `5s`) and
  `--backend-watch-heartbeat-interval-max` (default `60s`; `0s` turns
  heartbeats off). `--backend-watch-heartbeat-interval` is deprecated and
  ignored: it is not an off switch, even at `0s`. Clients older than v0.7.25
  never ask, so they never receive a heartbeat.
- **No rollback below v0.7.25 once JS 0.7.25 clients connect (#2164).** JS SDK
  0.7.25 sends presence as patches to a server that advertises
  `presence-patch`. An older server stores such a patch as an unspecified
  presence change, and later pulls of that document fail. Roll the server out
  to every node before publishing or deploying JS SDK 0.7.25, and do not roll
  it back afterwards.
- **Members no longer receive the project secret key (#2196).** `GetProject`
  and `ListProjects` return an empty `secret_key` to roles below `Admin`.
  Clients must fall back to the session token plus the `x-yorkie-project`
  header for project-scoped `AdminService` calls, and proxies must pass that
  header through. Owners should rotate the project keys after demoting or
  removing an admin.

### Added

- Let a Watch stream ask for the heartbeat interval it wants, through
  `WatchRequest.heartbeat_interval_ms`, and serve heartbeats only to the
  streams that asked. Watch responses gain a heartbeat, and the Go client
  times out a stream that stays silent past three advertised intervals. The
  server clamps the request to `--backend-watch-heartbeat-interval-min` /
  `-max` and advertises the effective value. The Go client gains
  `WithWatchHeartbeatInterval`, defaulting to 20s, with
  `client.NoWatchHeartbeat` to opt out. By @yorkie-team-agent[bot] in
  https://github.com/yorkie-team/yorkie/pull/2163 and
  https://github.com/yorkie-team/yorkie/pull/2209
- Fold presence patches into full puts on the server and advertise the `presence-patch` capability by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2164

### Changed

- **Breaking for API clients.** Stop returning the project's secret key to
  users whose project role is below `Admin`. `GetProject` and `ListProjects`
  answer a `member` with an empty `secret_key`; the key was the whole
  credential of the project-scoped `AdminService` procedures, so handing it to
  a member let that member act with the project owner's authority.

  Those procedures now accept a second credential so members keep the reads
  they are entitled to: a session token (`Authorization: Bearer <token>`)
  together with the project named in the `x-yorkie-project` header. The
  caller's role in that project is checked against a per-procedure minimum —
  reads need `Member`, anything that changes documents, schemas or sessions
  needs `Admin`.

  **Any client that authenticates project-scoped calls with a key read from
  `GetProject` must fall back to the session when that key comes back empty**,
  or its member-role users will start seeing `PermissionDenied`. The Go
  `admin.Client` does this already; the dashboard, which lives in a separate
  repository, needs the same change. Proxies must also pass
  `x-yorkie-project` through. See `docs/design/admin-credentials.md`.

  A key copied before this change keeps working: it is a bearer credential and
  nothing revokes it implicitly. Owners should run `RotateProjectKeys` after
  demoting or removing an admin. Rotation is left to the owner because the same
  key signs the event webhook and authenticates the MCP endpoint, and replacing
  it cuts those off.

  By @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2196

- Stop serving the pprof `/debug/pprof/cmdline` endpoint. It wrote the process
  arguments, disclosing any credential passed as a flag to whoever could reach
  the unauthenticated profiling port. It now answers `404 Unknown profile`;
  every other pprof route and `/metrics` are unchanged. By
  @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2200
- Heartbeats are now on by default, which is safe because they are opt-in per
  stream: a client older than the heartbeat does not ask for one and so is
  never sent one.
- Omit minVersionVector from a push-only PushPull reply, so no client version garbage-collects with a vector it has not pulled by @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2195
- Hold off a refused push instead of resending it every round, and retry only the failing attachment in the Go client by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2173
- Skip the auto revision when only presence changed since the previous snapshot by @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2157

### Deprecated

- `--backend-watch-heartbeat-interval` / `WatchHeartbeatInterval` is ignored
  and logs a warning at startup. Use `--backend-watch-heartbeat-interval-min`
  / `-max`; a `0s` maximum turns heartbeats off.

### Fixed

- Keep a buffered change's version vector across remote applies by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2212
- Resolve the index before a text that follows an element by @shjohw12 in https://github.com/yorkie-team/yorkie/pull/2079
- Refuse a merge that would move a node under itself by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2186
- Skip Tree restore spans that no honest replica sends by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2175
- Stop the split-sibling cascade at a sibling the editor saw alive by @easylogic in https://github.com/yorkie-team/yorkie/pull/2143
- Join paragraphs right after an Enter in the middle of a span by @easylogic in https://github.com/yorkie-team/yorkie/pull/2149
- Decide document removal by the method, not the pack flag by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2144

### Security

- Stop signing admin tokens with a public default key, and require a shared key of at least 32 characters by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2176
- Require the MongoDB passwords in the yorkie-cluster chart and percent-encode them in the connection URI by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2210
- Read the cluster RPC secret from an existing Secret and require one in the yorkie-cluster chart by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2193
- Guard cluster Compact/Purge keys and warn on empty cluster secret by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2145
- Keep the GitHub OAuth client secret off the command line by @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2198
- Redact the MongoDB password before logging the URI by @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2197
- Reject a keyless API-Key on the admin path by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2174
- Reject the admin auth scheme a method does not expect with PermissionDenied, and recover handler panics instead of resetting the connection by @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2158
- Fail closed when a role is outside the role hierarchy by @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2219
- Reject pushed changes stamped with another client's actor by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2146

## [v0.7.24] - 2026-10-06

### Added

- Expose cache hit and miss counts as Prometheus metrics by @mr8356 in https://github.com/yorkie-team/yorkie/pull/2039
- Add an auth webhook cache switch and a 100ms cache TTL floor by @easylogic in https://github.com/yorkie-team/yorkie/pull/2076
- Revalidate open Watch streams on demand by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2095
- Tell the auth webhook which change packs carry only presence by @chacha912 in https://github.com/yorkie-team/yorkie/pull/2129

### Changed

- Partition raw event tables by day with a 90-day TTL by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2043
- Bump the Go toolchain from 1.25 to 1.26 by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2059
- Format config errors with Fprintf and align the project cache TTL default by @lemon0333 in https://github.com/yorkie-team/yorkie/pull/2109
- Send only passed options from project update and fix ALL by @chacha912 in https://github.com/yorkie-team/yorkie/pull/2130

### Fixed

- End Watch stream when all its subscriptions close by @mr8356 in https://github.com/yorkie-team/yorkie/pull/2025
- Order concurrent splits of one boundary by ticket by @easylogic in https://github.com/yorkie-team/yorkie/pull/2030
- Drop split links from the payload a reverse operation carries by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2033
- Record split text length in UTF-16 units, not runes by @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2035
- Make docSize agree with a rebuild in three places by @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2037
- Decide a style's reached nodes from the change, not the tree by @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2038
- Tombstone merge-moved children a delete range spans by @yorkie-team-agent[bot] in https://github.com/yorkie-team/yorkie/pull/2042
- Guard empty-text anchors and reset the clone on failed applies by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2064
- Mark LWW losers removed and stop leaking GC size records by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2069
- Style a split family reached by End only if the change began in it by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2070
- Apply fractional Counter deltas and reject duplicate attaches by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2071
- Keep Document.Events draining across a Watch reconnect by @easylogic in https://github.com/yorkie-team/yorkie/pull/2084
- Reject indexes that split UTF-16 surrogate pairs by @Yeongeunn in https://github.com/yorkie-team/yorkie/pull/2085
- Take the reply to a push-only request as a push ack only by @chacha912 in https://github.com/yorkie-team/yorkie/pull/2096
- Read Text.normalizePos from the index tree instead of the chain by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2107
- Keep a document intact when its compacted change is too large by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2108
- Re-issue pre-attach tickets to the client's actor on attach by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2111
- Fix the client cache race and test state behind size gate flakes by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2112
- Reject change packs that name another document by @chacha912 in https://github.com/yorkie-team/yorkie/pull/2128

## [v0.7.23] - 2026-09-22

### Changed

- Precompute the daily peak sessions per channel by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1997

### Fixed

- Charge Live only for the tree sizes it was actually holding by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2000
- Report a split's boundary growth to undo/redo reconciliation by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2001
- Give a split's copied tree attribute tombstone its own place in GC by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2005
- Recreate a restored node tombstoned, and carry a text attribute's removal through snapshots by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2009
- Charge an attribute to Live only while it is the live value by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2010
- Stop canStyle reading removal state, and charge a tombstone's style by @hackerwins in https://github.com/yorkie-team/yorkie/pull/2012

## [v0.7.22] - 2026-09-17

### Fixed

- Emit an object's members in a stable order when encoding by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1984
- Fix docSize accounting for elements removed before registration by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1990
- Reject malformed YSON constructor argument lists by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1991
- Quote object keys and strings as JSON when marshalling YSON by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1993

## [v0.7.21] - 2026-09-13

### Added

- Add the element-restore wire fields and a capability handshake, and stop generated code from drifting by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1981

### Fixed

- Stop garbage collection from deleting a restored object member by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1978
- Stop collection from moving the RGA forward skip's stopping point by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1980

## [v0.7.20] - 2026-09-09

### Added

- Add server-side offline-resumable attach (stable actor, resume, epoch) by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1969

### Changed

- Key watch subscriptions by the client's stable actor by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1970

### Fixed

- Keep the project-stats dual read on the HLL rollups and split at real coverage by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1976

## [v0.7.19] - 2026-09-03

### Added

- Serve long-retention project-stats windows via decoupled HLL summaries by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1961

### Fixed

- Make YSON parser string-aware to avoid corrupting values by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1967

## [v0.7.18] - 2026-08-31

### Fixed

- Anchor Array.Add on the last node's position identity by @lemon0333 in https://github.com/yorkie-team/yorkie/pull/1958
- Recover style ranges collapsed by a merge at the from anchor by @Nahee-Park in https://github.com/yorkie-team/yorkie/pull/1954
- Relink insertion chain when restore recreates a purged fragment by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1953
- Harden yson.Unmarshal against panics on malformed payloads by @lemon0333 in https://github.com/yorkie-team/yorkie/pull/1945
- Keep the watch event pump alive while detaching by @lshtar13 in https://github.com/yorkie-team/yorkie/pull/1959

## [v0.7.17] - 2026-08-18

### Added

- Port the JS SDK's undo/redo history layer to the Go SDK by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1932

### Changed

- Read project stats from daily HLL materialized views by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1939

### Fixed

- Count a removed container's descendants in the GC total by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1934

## [v0.7.16] - 2026-08-15

### Fixed

- Keep a document loadable when two tree nodes share one ID by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1927
- Stamp merge-bound inserts and filter style-range interlopers by @Nahee-Park in https://github.com/yorkie-team/yorkie/pull/1928
- Stop ordinary editing from putting two nodes under one ID by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1929

## [v0.7.15] - 2026-08-13

### Changed

- Speed up GetProjectStats with approximate, concurrent reads by @raararaara in https://github.com/yorkie-team/yorkie/pull/1925
- Validate Checkpoint in ChangePack for PushPull API requests by @YBSeok in https://github.com/yorkie-team/yorkie/pull/1910

### Fixed

- Isolate spans in Tree restore so overlapping undo converges by @harrykim8672 in https://github.com/yorkie-team/yorkie/pull/1924
- Add fuzz coverage for tree and snapshot decoding by @lemon0333 in https://github.com/yorkie-team/yorkie/pull/1920

## [v0.7.14] - 2026-08-09

### Added

- Identity-preserving restore for Tree undo/redo by @harrykim8672 in https://github.com/yorkie-team/yorkie/pull/1893
- Add an Admin REST API for broadcasting channel events by @lshtar13 in https://github.com/yorkie-team/yorkie/pull/1895

### Changed

- Add HTTP server timeouts to prevent Slowloris attacks by @nasagong in https://github.com/yorkie-team/yorkie/pull/1902

### Fixed

- Recreate purged text runs in order on restore, not reversed by @harrykim8672 in https://github.com/yorkie-team/yorkie/pull/1913
- Keep style ranges from crossing a concurrent merge anchor by @Nahee-Park in https://github.com/yorkie-team/yorkie/pull/1909
- Flatten chained merge to converge an anchored concurrent insert by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1906
- Move tombstones with merge to preserve tree RGA anchors by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1905

## [v0.7.13] - 2026-07-23

### Added

- Identity-preserving restore for Text undo/redo (server + wire) by @harrykim8672 in https://github.com/yorkie-team/yorkie/pull/1875

### Changed

- Unify client presence event delivery into a single ordered path by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1852
- Parallelize per-candidate Deactivate within a cycle by @raararaara in https://github.com/yorkie-team/yorkie/pull/1849
- Expose housekeeping flags in yorkie-cluster chart by @raararaara in https://github.com/yorkie-team/yorkie/pull/1850
- Migrate to sync.WaitGroup.Go for goroutine spawning by @mr8356 in https://github.com/yorkie-team/yorkie/pull/1881

### Fixed

- Prevent panic when splitLevel walks past the tree root by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1866
- Register GC pairs for pieces split off tombstoned nodes by @harrykim8672 in https://github.com/yorkie-team/yorkie/pull/1874
- Set updated_at on project creation by @lemon0333 in https://github.com/yorkie-team/yorkie/pull/1879

## [v0.7.12] - 2026-06-18

### Added

- Add disable_presence Document option for presence-free docs by @raararaara in https://github.com/yorkie-team/yorkie/pull/1841

### Fixed

- Self-prune leaked Subscription via consecutive Publish failures by @raararaara in https://github.com/yorkie-team/yorkie/pull/1833

## [v0.7.11] - 2026-06-01

### Added

- Add per-project ChannelSessionTTL with admin override by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1827

### Changed

- Introduce treelist to optimize random access in Array by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1685

### Fixed

- Fix close-of-closed-channel and nil deref panics in test/bench by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1825
- Stop disable_gc clients from accumulating per-Change VV and lamport drift by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1826

## [v0.7.10] - 2026-05-27

### Added

- Support wildcard patterns in Project.AllowedOrigins by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1810
- Add disable_gc opt-out for GC-free attach workloads by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1822

### Changed

- Log session-not-found events at info level by @raararaara in https://github.com/yorkie-team/yorkie/pull/1814
- Cache project stats counts to keep GetProjectStats fast at scale by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1819
- Avoid getMore by sizing cursor batch to query limit by @raararaara in https://github.com/yorkie-team/yorkie/pull/1821

### Fixed

- Fix flaky leadership revocation and LRU hit-rate tests by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1820

## [v0.7.9] - 2026-05-14

### Added

- Channel RPC consolidation + PeekChannel by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/1805

### Fixed

- Skip leadership write when active leader exists by @raararaara in https://github.com/yorkie-team/yorkie/pull/1804

## [v0.7.8] - 2026-05-05

### Changed

- Reduce lock contention in channel manager for high-concurrency skew by @raararaara in https://github.com/yorkie-team/yorkie/pull/1786
- Replace single LRU with sharded LRU to reduce lock contention by @raararaara in https://github.com/yorkie-team/yorkie/pull/1783

## [v0.7.7] - 2026-04-26

### Added

- Support IntegerDedupCnt in YSON serialization with HLL round-trip by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1774

### Changed

- Simplify Tree.Edit with typed options and extracted helper by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1777

### Fixed

- Fix splitLevel>=2 concurrent convergence (Fixes 13-18) by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1776
- Fix SplitElement computing VisibleLength with removed children by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1772

## [v0.7.6] - 2026-04-23

### Added

- Add shared secret authentication for ClusterService by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1770
- Add mongodb-exporter to yorkie-monitoring chart by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1758

### Changed

- Unify presence event emission with ReconcilePresence by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1766
- Garbage collect before building snapshot response by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1765
- Copy attributes to split node in TreeNode.SplitElement by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1759
- Upgrade golangci-lint to v2.11.4 by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1769
- Remove simple t.Skip calls by fixing root causes by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1760
- Remove t.Skip in Update doc size test by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1764

### Fixed

- Fix Array.MoveAfter convergence with LWW position register by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1762
- Register LWW-losing element in gcElementPairMap on Set conflict by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1761

## [v0.7.5] - 2026-04-20

### Added

- Add Counter dedup mode with HyperLogLog for UV measurement by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1733
- Add podAnnotations support to Helm deployment template by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1746

### Changed

- Simplify Counter interface with type inference by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1738
- Remove hardcoded healthcheck-port from Ingress template by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1739
- Remove deprecated yorkie-argocd Helm chart by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1748
- Replace n8n webhook with inline CI result reporting by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1749

### Fixed

- Discard stale-epoch changes in pushPack before cache insertion by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1742
- Acquire DocPushKey lock before epoch check in pushPack by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1745

## [v0.7.4] - 2026-04-11

### Fixed

- Fix tree style divergence on concurrent split via End-token guard by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1731
- Fix tree divergence across snapshot by persisting MergedFrom by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1729
- Fix tree divergence on concurrent split inside merge range by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1727
- Fix split + delete divergence by skipping merge for concurrent elements by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1725
- Fix multi-level split + merge divergence via mergedFrom by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1724
- Fix split sibling convergence via position forwarding by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1723
- Fix convergence bugs in concurrent tree merge/split by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1722

## [v0.7.3] - 2026-04-02

### Added

- Add StyleByPath and RemoveStyleByPath for Tree by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1717
- Add document epoch for compaction-aware client recovery by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1714
- Add ALB health check config for Istio gateway by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1710

### Changed

- Migrate Istio installation from IstioOperator to Helm charts by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1709

### Fixed

- Fix Helm chart default values for Percona MongoDB by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1708

## [v0.7.2] - 2026-03-20

### Added

- Add zstd snapshot compression and external body storage to prevent 16MB overflow by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1704
- Add CompactDocumentByAdmin RPC to AdminService by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1702

### Fixed

- Fix ElementRHT.Set() producing duplicate keys on timestamp reversal by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1701

## [v0.7.1] - 2026-03-19

### Added

- Add tree-level schema support by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1691
- Add 2026 roadmap for Yorkie v0.7

## [v0.7.0] - 2026-03-05

### Added

- Add undo/redo design document for CRDT operations by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1686

### Fixed

- Fix flaky TestBatchExpiration by removing racy per-batch assertions by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1688

## [v0.6.49] - 2026-02-23

### Added

- Add attributes_to_remove support to Operation.Style for text undo/redo by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1678

### Changed

- Optimize FindCompactionCandidates query with compound index by @raararaara in https://github.com/yorkie-team/yorkie/pull/1677

### Fixed

- Fix inverted revision sort order in memory database by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1676
- Fix empty documentSize in GetDocument response by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1687

## [v0.6.48] - 2026-02-11

### Added

- Add cluster RPC and client timeout configurations by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1665
- Add max concurrent cluster RPCs configuration by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1667
- Add connection pool size configuration for cluster client by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1669

### Changed

- Deduplicate k6 test code and update k6/README.md by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1663
- Extract shared generic abstractions for pubsub and stream handling by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1664
- Replace WatchDocument and WatchChannel with unified Watch RPC by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1666
- Refactor logging to use shared core for named loggers by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1672
- Rename DisableWebhookValidation to EnableWebhookValidation by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1673
- Enhance configuration tests and refactor backend config initialization by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1674

## [v0.6.47] - 2026-02-06

### Added

- Add MCP server for AI-assisted document migration by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1659
- Add active clients metric to project stats by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1660

### Changed

- Refactor channel terminology from presence to session by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1655

### Fixed

- Fix channel session configuration flags by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1661

## [v0.6.46] - 2026-01-30

### Changed

- Refine shard key routing logic in Envoy Lua filter by @raararaara in https://github.com/yorkie-team/yorkie/pull/1649
- Enable h2c support for cluster communication by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1651
- Introduces ShardedPathTrie for channel manager by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1652
- Add channel session count caching in GetChannels API by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1653

### Fixed

- Add webhook URL validation to prevent SSRF attacks by @kokodak in https://github.com/yorkie-team/yorkie/pull/1650

## [v0.6.45] - 2026-01-23

### Added

- Introduce lock-free PathTrie for channel and path indexing by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1644

### Fixed

- Update locking and lifecycle design docs to reflect recent changes by @raararaara in https://github.com/yorkie-team/yorkie/pull/1625
- Index attaching documents to avoid dynamic field scans by @raararaara in https://github.com/yorkie-team/yorkie/pull/1645

## [v0.6.44] - 2026-01-19

### Added

- Batch cluster.GetChannels to reduce cluster RPC calls by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1636

### Changed

- Bump yorkie-monitoring version to 0.6.43 by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1637
- Bump yorkie-analytics version to 0.6.43 by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1638

### Fixed

- Remove index name from unique constraint to follow conventions by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1634
- Handle invite error for owner accepting invites by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1635
- Fix SplayTree Find semantics for CRDT Array by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1639

## [v0.6.43] - 2026-01-13

### Added

- Enhance project caching with secret key support by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1621
- Add ClusterServiceInterceptor for internal traffic metrics by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1624
- Add call path tracing to MongoDB slow query monitoring by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1623
- Add project member management functionality by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1616
- Add role-based authorization to project management by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1628

### Changed

- Fix to use b.Loop() in benchmark test introduced in Go 1.24 by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1627
- Enforce globally unique project names by @kokodak in https://github.com/yorkie-team/yorkie/pull/1629
- Remove non-expiring option for project invite tokens by @kokodak in https://github.com/yorkie-team/yorkie/pull/1630

### Fixed

- Restore ingress-shard-key-header-filter EnvoyFilter by @raararaara in https://github.com/yorkie-team/yorkie/pull/1620
- Handle stuck attaching documents during deactivate/detach by @raararaara in https://github.com/yorkie-team/yorkie/pull/1622

## [v0.6.42] - 2025-12-19

### Added

- Improve Project Caching and Invalidation Consistency by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1600
- Add ListChannels to AdminService and ClusterService by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1602
- Enhance statistics with active documents and channel count by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1610

### Changed

- Enable MongoDB by Default and Update Installation Guide by @krapie in https://github.com/yorkie-team/yorkie/pull/1601
- Refactor channel metrics to be project-aware by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1603

### Fixed

- Prevent empty API key routing and disable default tenant in cluster by @raararaara in https://github.com/yorkie-team/yorkie/pull/1586
- Allow bitnami legacy images explicitly in yorkie-analytics by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1609

## [v0.6.41] - 2025-12-09

### Added

- Introduce GetRevision RPC and fix revision restore by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1595

### Changed

- Replace Bitnami MongoDB chart with Percona Operator by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1594
- Bump up Go to 1.24 by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1593

### Fixed

- Add missing document locks to RestoreRevision APIs by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1598
- Implement reset functions for channel metrics by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1597
- Change queryCount to use sql.NullInt64 for count handling by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1591

## [v0.6.40] - 2025-12-02

### Added

- Collect active channel and session metrics by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1588

### Changed

- Refactor revision handling by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1587
- Update revision creation with YSON format by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1584

## [v0.6.39] - 2025-11-27

### Added

- Add document revision management by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1582
- Add channel metrics and heap-based top-N session tracking by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1569

### Changed

- Update Kafka and MongoDB to use legacy Bitnami by @hackerwins
- Update Docker Compose configuration for Yorkie Analytics by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1576

## [v0.6.38] - 2025-11-14

### Changed

- Update clients shard key and indexing by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1548

## [v0.6.37] - 2025-11-11

### Added

- Introduce hierarchical channel keys by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1559
- Use FirstKeyPath for shard key in channel methods by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1566

### Fixed

- Fix nil pointer dereference in LLRB Floor function by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1561

## [v0.6.36] - 2025-11-06

### Added

- Add InvalidateCache RPC for cluster-wide cache invalidation by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1553

### Changed

- Move project cache to DB layer by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1552
- Move Broadcast from Document to Presence by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1556
- Rename Presence to Channel by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1557

### Fixed

- Fix incorrect condition placement in deployment.yaml by @raararaara in https://github.com/yorkie-team/yorkie/pull/1551

## [v0.6.35] - 2025-10-30

### Added

- Enhance presence with manual and realtime sync by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1546

### Fixed

- Fix removedAt timestamp handling in concurrent tree deletions by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1538
- Fix missing Tombstone nodes during ElementRHT encoding by @raararaara in https://github.com/yorkie-team/yorkie/pull/1547

## [v0.6.34] - 2025-10-24

### Added

- Add presence management for real-time user tracking by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1526

### Fixed

- Fix leadership renewal failure in MemDB by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1537
- Improve diagnostics by including details on Webhook failure by @downfa11 in https://github.com/yorkie-team/yorkie/pull/1539

## [v0.6.33] - 2025-10-14

### Added

- Optimize cmap.values slices and client activation by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1518
- Add Membership Design Document by @raararaara in https://github.com/yorkie-team/yorkie/pull/1521

### Changed

- Refactor leadership to membership by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1522
- Refactor packages for preparing multiple document types by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1525
- Move Snapshot configuration to project level by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1527

### Fixed

- Update expected failure check for leadership competition by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1519

## [v0.6.32] - 2025-09-24

### Added

- Introduce clusternodes collection to manage cluster nodes by @raararaara in https://github.com/yorkie-team/yorkie/pull/1502
- Introduce presence memory cache by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1515

### Changed

- Add configurable cache sizes for MongoDB by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1513
- Improve operation cache hit rate by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1516

## [v0.6.31] - 2025-09-17

### Added

- Move webhook configuration to project level by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1498
- Reduce unnecessary DB updates when vectors are already in sync by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1509
- Reduce unnecessary DB updates when CPs are already in sync by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1510

### Changed

- Simplify RPC logging and its dependency by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1499
- Enhance project listing command with verbose output option by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1501
- Unify error handling with structured status and metadata by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1504

## [v0.6.30] - 2025-09-11

### Added

- Add project-level RemoveOnDetach setting by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1496

### Changed

- Refactor housekeeping logic for simpler candidate fetching by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1492
- Enhance QueryMonitor with detailed collections and filter by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1494

### Fixed

- Count only successfully compacted documents by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1495

## [v0.6.29] - 2025-09-05

### Fixed

- Add SecretKey Fallback for UseDefaultProject by @kokodak in https://github.com/yorkie-team/yorkie/pull/1475
- Copy deep cached client info by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1476
- Ignore test helpers or generated files from test coverage by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1479
- Ensure deactivation by adding skipCache to FindClientInfoByRefKey by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1480
- Increase cache hit rate with refined logging and DB fixes by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1482
- Fix garbage size accounting for Text nodes by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1483
- Use ClusterClient for GetDocumentSummary by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1484

## [v0.6.28] - 2025-09-02

### Added

- Introduce client cache for faster client retrieval by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1472
- Enhance deactivation with asynchronous opts by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1473

### Changed

- Introduce auth scheme and remove projectName from API requests by @SANGHEEJEONG in https://github.com/yorkie-team/yorkie/pull/1471

## [v0.6.27] - 2025-08-29

### Added

- Add metrics for response latency and PushPull errors by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1459
- Optimize Client.Deactivate by removing N+1 query by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1463
- Optimize queries by removing N+1 problem by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1468

### Fixed

- Fix Housekeeping failures by allowing Deactivate in Attaching by @kokodak in https://github.com/yorkie-team/yorkie/pull/1460

### Changed

## [v0.6.26] - 2025-08-20

### Changed

- Improve error for better context in DB by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1445
- Improve changes fetching with database-level pagination by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1448

### Fixed

- Fix incorrect tombstone in Tree.Remove for overlapping ranges by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1435
- Refine server configuration defaults and tests by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1450
- Fix removedAt timestamp handling in text deletions by @sigmaith in https://github.com/yorkie-team/yorkie/pull/1447

## [v0.6.25] - 2025-08-12

### Fixed

- Add missing deepcopy in TryAttaching by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1433
- Fix incorrect SnapshotCache removal timing by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1436
- Fix incorrect deletion of compacted documents by @kokodak in https://github.com/yorkie-team/yorkie/pull/1437

## [v0.6.24] - 2025-08-06

### Added

- Add Document-Client Lifecycle Design Document by @kokodak in https://github.com/yorkie-team/yorkie/pull/1431
- Add functionality and benchmark test for GetDocuments API by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1427

### Fixed

- Prevent project secret key from granting full user access by @SANGHEEJEONG in https://github.com/yorkie-team/yorkie/pull/1425
- Resolve flaky TestBatchExpiration/Process_Expire_Batch test by @minwoo1999 in https://github.com/yorkie-team/yorkie/pull/1413
- Use MongoDB time for lease expiration to avoid clock skew by @raararaara in https://github.com/yorkie-team/yorkie/pull/1426

## [v0.6.23] - 2025-08-01

### Added

- Add MongoDB-based leader election mechanism by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1373
- Add MoveFront/MoveLast and port array tests from JS SDK by @KMSstudio in https://github.com/yorkie-team/yorkie/pull/1415

### Fixed

- Fix race condition between Attach/PushPull and Deactivation by @kokodak in https://github.com/yorkie-team/yorkie/pull/1414
- Remove deprecated SelectOperation by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1417
- Fix garbage collection design document typo by @kokodak in https://github.com/yorkie-team/yorkie/pull/1421

### Removed

## [v0.6.22] - 2025-07-28

### Added

- Add VSCode setting guide in CONTRIBUTING.md for test files by @ggyuchive in https://github.com/yorkie-team/yorkie/pull/1406

### Changed

- Migrate MongoDB Go driver from v1.17 to v2.2 by @krapie in https://github.com/yorkie-team/yorkie/pull/1405
- Refactor actorID encoding from hex to Base64 for efficiency by @mnnseong in https://github.com/yorkie-team/yorkie/pull/1388

## [v0.6.21] - 2025-07-23

### Changed

- Allow additional API host by @raararaara in https://github.com/yorkie-team/yorkie/pull/1396
- Remove gopkg.in/yaml.v2 and unify YAML usage by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1403

### Fixed

- Add feature to filter out stale presences by @kokodak in https://github.com/yorkie-team/yorkie/pull/1402
- Resolve convergence issues in Array.Move and Array.Set by @KMSstudio in https://github.com/yorkie-team/yorkie/pull/1395

## [v0.6.20] - 2025-07-17

### Added

- Add gRPC stream load test for presence using k6 by @kokodak in https://github.com/yorkie-team/yorkie/pull/1366
- Add include_presences option to GetDocuments API by @kokodak https://github.com/yorkie-team/yorkie/pull/1391

### Changed

- Update shardKeys for document-wide collections to hashed by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1323
- Reflect recent updates to MongoDB Sharding by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1378
- Reflect recent updates to the locking document by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1379

### Fixed

- Fix the 'Pushing Changes to Server' link in document-editing.md by @jojaeng2 in https://github.com/yorkie-team/yorkie/pull/1380
- Fix the code link and description in pub-sub.md by @jojaeng2 in https://github.com/yorkie-team/yorkie/pull/1386
- Restrict Default Project Usage in Cluster Mode by @raararaara in https://github.com/yorkie-team/yorkie/pull/1390

## [v0.6.19] - 2025-07-09

### Added

- Add signup, document create/update commands by @KMSstudio in https://github.com/yorkie-team/yorkie/pull/1372

### Changed

- Add dedicated VV encoder/decoder for MongoDB by @raararaara in https://github.com/yorkie-team/yorkie/pull/1358
- Apply Copy-on-Write to Presence by @blurfx in https://github.com/yorkie-team/yorkie/pull/1361
- Rename pprof flags and update documentation for consistency by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1364
- Update housekeeping documentation to reflect current features by @hackerwins https://github.com/yorkie-team/yorkie/pull/1365
- Replace FindOneAndUpdate with UpdateOne for Clients by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1370

### Fixed

- Rollback Changes bulk insert to upsert in CreateChangeInfos by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1356
- Fix invalid k6 installation link by @kokodak in https://github.com/yorkie-team/yorkie/pull/1360

### Removed

- Remove legacy CLI-based migration tool used in v0.5.x by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1362

## [v0.6.18] - 2025-07-01

### Added

- Enhance document attachment with schema validation by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1345

### Changed

- Rollback dedicated vv encoder and presence slice encoder by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1343
- Adjust logging level in QueryMonitor by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1346
- Introduce Go 1.23 functions by @SANGHEEJEONG in https://github.com/yorkie-team/yorkie/pull/1348
- Bump github.com/go-viper/mapstructure/v2 from 2.2.1 to 2.3.0 by @dependabot in https://github.com/yorkie-team/yorkie/pull/1347
- Replace wildcard index with regular index on attached_docs by @sigmaith in https://github.com/yorkie-team/yorkie/pull/1315
- Replace SnapshotRefKey with DocRefKey and ServerSeq by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1350

### Fixed

- Fix memDB iteration logic to match MongoDB behavior by @raararaara in https://github.com/yorkie-team/yorkie/pull/1354

## [v0.6.17] - 2025-06-23

### Added

- Add MongoDB query monitoring using CommandMonitor by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1341
- Introduce B-tree-based cache for ChangeInfos in Pull phase by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1338
- Add log level and MongoDB monitoring args to Helm chart by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1342

### Changed

- Refactor Presence data structure to repeated string by @raararaara in https://github.com/yorkie-team/yorkie/pull/1339
- Add dedicated VV encoder/decoder for MongoDB by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1232

## [v0.6.16] - 2025-06-20

### Changed

- Replace individual caches with a centralized cache manager by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1316
- Extract encodeOperations outside the push lock by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1331
- Update modules by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1334
- Bump up JWT to v5 by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1337
- Introduce a cache for document info for push pack by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1333

### Fixed

- Fix race condition by initializing server_seq with setOnInsert by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1321
- Rollback lock-free implementation due to CPU overhead by @hackerwins https://github.com/yorkie-team/yorkie/pull/1318
- Add missing condition for load-test job by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1324

## [0.6.15] - 2025-06-09

### Added

- Refactor CI workflow for benchmark and load testing by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1297
- Implement project API key rotation with auth checks by @minwoo1999 in https://github.com/yorkie-team/yorkie/pull/1296

### Changed

- Improve Shard Key for Client Requests to Prevent Load Skew by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1306
- Replace Push Lock with lock-free implementation by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1309

### Fixed

- Fix invalid env by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1303
- Fix garbage collection design document typo by @blurfx in https://github.com/yorkie-team/yorkie/pull/1301
- Invalidate snapshot cache on compaction and purging by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1307

## [0.6.14] - 2025-06-02

### Changed

- Simplify and unify PushPull-related logic by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1293
- Split the monolithic document lock into separate locks by @hackerwins https://github.com/yorkie-team/yorkie/pull/1295

### Fixed

- Correct size calculation in deepcopy during registerElement by @raararaara in https://github.com/yorkie-team/yorkie/pull/1290
- Resolve data races in snapshot caching logic by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1291
- Separate correction logic in RegisterGCPair for editing and build by @raararaara in https://github.com/yorkie-team/yorkie/pull/1294
- Modify conditions for benchmark comments in CI by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1298

## [0.6.13] - 2025-05-27

### Added

- Add presence load test for Yorkie using k6 by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1273
- Introduce document size limit by @raararaara in https://github.com/yorkie-team/yorkie/pull/1270

### Changed

- Update garbage collection related TCs by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/1277
- Adjust snapshot configurations by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1279
- Optimize snapshot handling with in-memory cache by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1280
- Adjust lock scope for improved concurrency by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1287

## [0.6.12] - 2025-05-16

### Added

- Add PurgeDocument to ClusterService by @raararaara in https://github.com/yorkie-team/yorkie/pull/1266

### Changed

- Remove logical clock from presence only changes by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1257
- Refactor UpdateVersionVector method to be unexported by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1268

## [0.6.11] - 2025-05-13

### Added

- Add compaction to housekeeping process by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1255
- Add CreateDocument RPC to AdminService by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1259
- Add UpdateDocument RPC to AdminService by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1265

### Changed

- Introduce connection pooling for inter-node communication by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1258
- Optimize document compaction by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1260

## [0.6.10] - 2025-05-09

- Enhance YSON String Representation by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1252
- Fix invalid user agent parsing by @hackerwins in #c3652c5
- Replace literals-based initialization with YSON by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1253
- Remove deprecated MinSyncedTicket and MaxCreatedAtMapByActor by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1208

## [0.6.9] - 2025-04-29

### Added

- Introduce Document Compaction by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1241

## [0.6.8] - 2025-04-28

### Added

- Improve MinVersionVector calculation by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1240
- Add presence concurrency benchmark by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1243
- Add size tracking to CRDT elements Doc size by @raararaara in https://github.com/yorkie-team/yorkie/pull/1244

### Changed

- Revise benchmark code by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1245
- Remove VersionVector from presence only change by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1246

## [0.6.7] - 2025-04-17

### Added

- Add concurrency sync benchmark test by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1224
- Implement cache for VV in MongoDB client by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1231
- Add clients count to project stats by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1236

### Changed

- Set replicaCount for standalone controller by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1221
- Replace cache to use hashicorp/golang-lru/v2 by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1230
- Use ActorID as value by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1234

### Removed

- Remove purging changes feature and MinSyncedTicket by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1233

### Fixed

- Validate userID before processing active users by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1228

## [0.6.6] - 2025-04-07

### Added

- Add benchmarks for concurrent range deletions in Text and Tree by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1214
- Add attached_clients field to ListDocumentSummaries by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1215

## [0.6.5] - 2025-03-28

### Added

- Add AllowedOrigins field to Project for CORS support by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1205

### Changed

- Add a note on keeping tools up to date by @kokodak https://github.com/yorkie-team/yorkie/pull/1206

## [0.6.4] - 2025-03-21

### Added

- Add project stats retrieval functionality by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1202
- Add GitHubCallbackRedirectURL for OAuth authentication by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1200

## [0.6.3] - 2025-03-19

### Added

- Add OLAP stack proposal for MAU tracking by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1197
- Add MaxAttachmentsPerDocument to limit Attachments per document by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1196
- Add GetOrCreateUserInfoByGitHubID to manage users by GitHub by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1193

### Fixed

- Fix CORS issue in Dashboard by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1192

## [0.6.2] - 2025-03-14

### Added

- Add support for building arm64 binaries on macOS by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1180
- Introduce AuthHandler for cookie-based session management by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1187
- Add MaxSubscribersPerDocument to limit subscriptions per document by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1178
- Introduce EventTimingControl with Throttling and Debouncing by @window9u in https://github.com/yorkie-team/yorkie/pull/1166

### Changed

- Update golangci-lint version to 1.64.6 by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1181
- Improve Benchmark CI Comments Management by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1189

## [0.6.1] - 2025-03-06

### Added

- Add Event Webhook Support with DocRootChanged Event by @window9u in https://github.com/yorkie-team/yorkie/pull/1156
- Add yorkie-analytics Helm chart with Starrocks and Kafka by @emplam27 https://github.com/yorkie-team/yorkie/pull/1161
- Enhance Benchmark Results with n8n by @chacha912 https://github.com/yorkie-team/yorkie/pull/1162

### Changed

- Optimize max VersionVector in ApplyChanges to improve memory efficiency by @raararaara in https://github.com/yorkie-team/yorkie/pull/1164
- Replaced gRPC dependency with ConnectRpc by @hugehoo in https://github.com/yorkie-team/yorkie/pull/1167
- Update VersionVector Operations for In-Place Comparison by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1170
- Prevent duplicate DocChangedEvents in batch processing by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1173

### Fixed

- Store Benchmark Results in Dedicated CI Branch by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1172

## [0.6.0] - 2025-02-17

### Added

- Add HMAC Signing Support for Webhook Client Security by @window9u in https://github.com/yorkie-team/yorkie/pull/1134
- Add Request Timing Controls for Auth Webhook Client by @window9u in https://github.com/yorkie-team/yorkie/pull/1142
- Extend RWMutex Interface for locker package by @raararaara in https://github.com/yorkie-team/yorkie/pull/1135
- Add Kafka Producer for Analytics and User Metrics by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1143
- Add Benchmarks for VersionVector Performance Analysis by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1150
- Add Kafka options to yorkie-cluster and missing WriteTimeout by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1149
- Optimize Minimum VersionVector Computation for Performance by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1153

### Changed

- Extract `pkg/webhook` package from `rpc/auth` package by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1133
- Simplify Coordinator by Refactoring to Locker and PubSub by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1136
- Extract DocEvent into events package by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1137
- Update go.mod to use v1.23 by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1141
- Send UserEvent Message if userID exists by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1154

### Fixed

- Fix invalid yaml file by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1108
- Modify `--backend-gateway-addr` argument in helm deployment resource by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1115
- Fix complex complex test failures by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1148

## [0.5.8] - 2024-12-19

### Changed

- Extract db name as an argument to value.yaml by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1107

### Fixed

- Fix panic in pubsub by deleting subs in callback by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1101
- Fix invalid version vector check logic for backward compatibility by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/1105

## [0.5.7] - 2024-12-11

### Changed

- Refactor webhook method configuration and add CLI commands by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1082
- Replace MaxCreatedAtMapByActor with VersionVector by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1088
- Add migration script to remove version vector by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1091
- Simplify unique constraint for documents by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1098

### Fixed

- Fix Sharding Initialization with Dynamic Replica Set Configuration by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1087
- Preserve Detached Client's Lamport in Version Vector by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/1090
- Improve Version Vector Handling for Legacy SDK and Snapshots by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1096
- Add missing MongoDB sharding configuration for version vectors by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1097

## [0.5.6] - 2024-11-22

### Added

- Add migration script to detach documents from deactivated clients by @raararaara in https://github.com/yorkie-team/yorkie/pull/1062

### Changed

- Upate garbage collection algorithm design by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/1061
- Convert `presence change` from string to binary by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1069

### Fixed

- Add minLamport for proper GC of deactivated clients by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/1060
- Optimize document detachment in Cluster Server by @raararaara in https://github.com/yorkie-team/yorkie/pull/1055
- Fix version vector cleanup during client deactivation by @raararaara in https://github.com/yorkie-team/yorkie/pull/1068
- Correct ReverseLowerBound behavior in MemDB by setting unique index by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1074
- Update presence_change migration for JSON to Protobuf conversion by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1075

## [0.5.5] - 2024-11-07

### Added

- Introduce dedicated event publisher per document by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1052

### Changed

- Update Authorization Webhook Response Format and Handling by @chacha912 in https://github.com/yorkie-team/yorkie/pull/1037

### Fixed

- Fix version vector validation when running migration by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/1057

## [0.5.4] - 2024-10-28

### Added

- Introduce cmap for distributing mutexes per documents by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1051
- Implement lock striping for cmap by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1053

### Fixed

- Fix transaction in UpdateAndFindMinSyncedVersionVector by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1050

## [0.5.3] - 2024-10-23

## Changed

- Introduce VersionVector by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/1047

## [0.5.2] - 2024-10-22

## Changed

- Detach documents when client is deactivated by @hackerwins in https://github.com/yorkie-team/yorkie/pull/1036
- Remove `jstype=string` from resources.proto by @Aswinr24 in https://github.com/yorkie-team/yorkie/pull/1040
- Include yorkie-mongodb to yorkie-cluster Helm Chart by @hyun98 in https://github.com/yorkie-team/yorkie/pull/1031

## [0.5.1] - 2024-09-15

### Added

- Add all-in-one Docker Compose and Grafana configuration by @window9u in https://github.com/yorkie-team/yorkie/pull/997
- Add metrics for WatchDocuments and enhance pushpull metrics by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1008
- Add nginx-ingress-controller option by @emplam27 in https://github.com/yorkie-team/yorkie/pull/1022

### Changed

- Reduce CI test time by optimizing task execution by @binary-ho in https://github.com/yorkie-team/yorkie/pull/988
- Use random generated key by @window9u in https://github.com/yorkie-team/yorkie/pull/1010

## [0.5.0] - 2024-09-05

### Added

- Add Concurrency Tests between Array Operations by @cloneot in https://github.com/yorkie-team/yorkie/pull/985
- Add metric for WatchDocument streams by @emplam27 in https://github.com/yorkie-team/yorkie/pull/998
- Add Account Deletion and Change Password to CLI by @sigmaith in https://github.com/yorkie-team/yorkie/pull/983

### Changed

- Optimize FindChangeInfosBetweenServerSeqs to prevent unnecessary Query by @kokodak in https://github.com/yorkie-team/yorkie/pull/974
- Rename SetByIndex to ArraySet by @hackerwins in https://github.com/yorkie-team/yorkie/pull/995

### Fixed

- Set `updated_at` with `created_at` when creating Document by @window9u in https://github.com/yorkie-team/yorkie/pull/977

## [0.4.31] - 2024-08-21

### Added

- Add a metric to collect the number of background routines by @kokodak in https://github.com/yorkie-team/yorkie/pull/963

### Changed

- Modify health check endpoint and add HEAD method by @taeng0204 in https://github.com/yorkie-team/yorkie/pull/958
- [Revised] Fine-tuned CI Workflows in PR by @krapie in https://github.com/yorkie-team/yorkie/pull/965

### Fixed

- Fix invalid test case in FindDocInfosByKeys by @kokodak in https://github.com/yorkie-team/yorkie/pull/972

## [0.4.30] - 2024-08-09

### Added

- Add HTTP health check handler for server health monitoring by @taeng0204 in https://github.com/yorkie-team/yorkie/pull/952
- Show Server Version in Yorkie CLI by @hyun98 in https://github.com/yorkie-team/yorkie/pull/938

## [0.4.29] - 2024-08-05

### Added

- Support basic account action for admin by @gusah009 in https://github.com/yorkie-team/yorkie/pull/934

### Changed

- Update docker compose command to V2 by @fourjae in https://github.com/yorkie-team/yorkie/pull/950

### Fixed

- Fix FindDocInfosByKeys when keys is empty by @blurfx in https://github.com/yorkie-team/yorkie/pull/945
- Handle panic during conversion to connectCode by @blurfx in https://github.com/yorkie-team/yorkie/pull/951

## [0.4.28] - 2024-07-25

### Added

- Enhance housekeeping to add variety of tasks by @hackerwins in https://github.com/yorkie-team/yorkie/pull/932
- Enhance GetDocuments API by adding bulk retrieval by @kokodak in https://github.com/yorkie-team/yorkie/pull/931
- Improve performance for creating crdt.TreeNode by @m4ushold in https://github.com/yorkie-team/yorkie/pull/939

### Changed

- Update `updated_at` only when there are operations in changes by @window9u in https://github.com/yorkie-team/yorkie/pull/935

## [0.4.27] - 2024-07-11

### Changed

- Provide error codes for enhancing error handling from clients by @hackerwins in https://github.com/yorkie-team/yorkie/pull/927

### Fixed

- Prevent exposure of removed documents when searching by @hackerwins in https://github.com/yorkie-team/yorkie/pull/918
- Ensure proper deletion of documents in MemDB by @hackerwins in https://github.com/yorkie-team/yorkie/pull/920
- Handle local changes correctly when receiving snapshot by @raararaara in https://github.com/yorkie-team/yorkie/pull/923

## [0.4.26] - 2024-07-04

### Fixed

- Remove node from index during GC by @raararaara in https://github.com/yorkie-team/yorkie/pull/913

## [0.4.25] - 2024-07-03

### Added

- Add GetDocuments API returning document summaries by @hackerwins in https://github.com/yorkie-team/yorkie/pull/909

### Changed

- Update CI workflow to trigger Pull Request CI only on code-level changes by @kokodak in https://github.com/yorkie-team/yorkie/pull/906
- Return ErrAlreadyDetached when reattaching by @hackerwins in https://github.com/yorkie-team/yorkie/pull/908
- Add Project field to YorkieService logs by @hackerwins in https://github.com/yorkie-team/yorkie/pull/911

### Fixed

- Remove commit revision in version command by @hackerwins in https://github.com/yorkie-team/yorkie/pull/905
- Fix missing document detachments when client is deactivated by @raararaara in https://github.com/yorkie-team/yorkie/pull/907

## [0.4.24] - 2024-06-14

### Fixed

- Fix duplicate changes when syncing and detaching by @hackerwins in https://github.com/yorkie-team/yorkie/pull/896

## [0.4.23] - 2024-06-07

### Fixed

- Fix miscalculation of tree size in concurrent editing by @raararaara in https://github.com/yorkie-team/yorkie/pull/891

## [0.4.22] - 2024-06-04

## Added

- Add RHTNode removal to converter for consistency by @hackerwins in https://github.com/yorkie-team/yorkie/pull/888

## [0.4.21] - 2024-06-03

### Added

- Handle concurrent Tree.RemoveStyle by @hackerwins in https://github.com/yorkie-team/yorkie/pull/883

### Changed

- Return ErrClientNotActivated for deactivated clients on WatchDocument by @hackerwins in https://github.com/yorkie-team/yorkie/pull/877

### Fixed

- Fix incorrect tree snapshot encoding/decoding by @raararaara in https://github.com/yorkie-team/yorkie/pull/881

## [0.4.20] - 2024-05-24

### Added

- Implement RHT.GC by @hackerwins in https://github.com/yorkie-team/yorkie/pull/864
- Add Resource Configuration in `yorkie-mongodb` Helm chart by @krapie in https://github.com/yorkie-team/yorkie/pull/872
- Add snapshot-disable-gc flag by @hackerwins in https://github.com/yorkie-team/yorkie/pull/874

### Changed

- Move ToXML from RHT to TreeNode by @raararaara in https://github.com/yorkie-team/yorkie/pull/863
- Apply GCPair to TreeNode, TextNode by @hackerwins in https://github.com/yorkie-team/yorkie/pull/866

## [0.4.19] - 2024-05-10

### Fixed

- Handle concurrent editing and styling in Tree by @hackerwins in https://github.com/yorkie-team/yorkie/pull/854
- Fix inconsistent garbage collection for multiple nodes in text and tree type by @chacha912 in https://github.com/yorkie-team/yorkie/pull/855

## [0.4.18] - 2024-04-23

### Added

- Support `yorkie-monitoring` and `yorkie-argocd` Charts on NCP by @krapie in https://github.com/yorkie-team/yorkie/pull/846

## [0.4.17] - 2024-04-19

### Added

- Support NCP ALB by @hackerwins in https://github.com/yorkie-team/yorkie/pull/835

### Changed

- Move Client.Watch inside Client.Attach by @krapie in https://github.com/yorkie-team/yorkie/pull/803
- Use DBConnectionURI directly by @hackerwins in https://github.com/yorkie-team/yorkie/pull/833
- Move `istio-ingressgateway` to Yorkie Namespace by @krapie in https://github.com/yorkie-team/yorkie/pull/836

### Fixed

- Provide CODECOV_TOKEN to codecov-action by @hackerwins in https://github.com/yorkie-team/yorkie/pull/843

## [0.4.16] - 2024-03-29

### Fixed

- Fix incorrect calculation in `indexTree.treePosToPath` operation by @raararaara in https://github.com/yorkie-team/yorkie/pull/824
- Fix logic errors in TreeNode.DeepCopy by @raararaara in https://github.com/yorkie-team/yorkie/pull/821
- Fix missing escapeString in Tree Marshal by @chacha912 https://github.com/yorkie-team/yorkie/pull/830

## [0.4.15] - 2024-03-11

### Added

- Add Swagger Serving Command by @devleejb in https://github.com/yorkie-team/yorkie/pull/812
- Add MongoDB sharding document by @sejongk in https://github.com/yorkie-team/yorkie/pull/781
- Add merge and split concurrency tests by @justiceHui in https://github.com/yorkie-team/yorkie/pull/780

### Fixed

- Prevent RunTestConcurrency from creating garbage clients by @justiceHui in https://github.com/yorkie-team/yorkie/pull/793
- Add Test Server Wait Helper Function by @krapie in https://github.com/yorkie-team/yorkie/pull/787
- Update Design Document for Missing Document Link and Instructon by @krapie in https://github.com/yorkie-team/yorkie/pull/782

## [0.4.14] - 2024-01-29

### Added

- Introduce MongoDB sharding rules to Project-wide and Document-wide collections by @sejongk in https://github.com/yorkie-team/yorkie/pull/776
- Add Helm chart for MongoDB sharded cluster by @sejongk in https://github.com/yorkie-team/yorkie/pull/769
- Improve object creation with an initial value of specific types by @highcloud100 in https://github.com/yorkie-team/yorkie/pull/766

### Changed

- Refactor concurrency tests for basic Tree.Edit by @justiceHui in https://github.com/yorkie-team/yorkie/pull/772
- Remove unnecessary `String()` calls with `stringer` interface by @sejongk in https://github.com/yorkie-team/yorkie/pull/777

## [0.4.13] - 2024-01-19

### Added

- Add API for Retrieving All Documents by @raararaara in https://github.com/yorkie-team/yorkie/pull/755
- Introduce object creation interface with initial values by @highcloud100 in https://github.com/yorkie-team/yorkie/pull/756
- Implement Tree.RemoveStyle by @justiceHui in https://github.com/yorkie-team/yorkie/pull/748

### Fixed

- Fix RHT.Remove and Add test code by @justiceHui in https://github.com/yorkie-team/yorkie/pull/752
- FIx Finding Housekeeping Candidates and Modify Housekeeping Structure by @devleejb in https://github.com/yorkie-team/yorkie/pull/749
- Add concurrent editing test cases in Tree by @sejongk in https://github.com/yorkie-team/yorkie/pull/751

## [0.4.12] - 2024-01-05

### Changed

- Introduce TreeToken and tokensBetween to Tree by @sejongk in https://github.com/yorkie-team/yorkie/pull/747
- Add RPC and profiling ports to Yorkie deployment by @hackerwins in https://github.com/yorkie-team/yorkie/pull/727

### Fixed

- Change CLI TLS configuration to HTTP2 by @krapie in https://github.com/yorkie-team/yorkie/pull/742
- Replace grpcstatus.Errorf with connect.Error by @chacha912, @highcloud100 in https://github.com/yorkie-team/yorkie/pull/741
- Fix `getGarbageLen` to retrun correct size by @devleejb in https://github.com/yorkie-team/yorkie/pull/743
- Fix typo in `MAINTAINING.md` by @devleejb in https://github.com/yorkie-team/yorkie/pull/739

## [0.4.11] - 2023-12-18

### Added

- Support concurrent insertion and splitting in Tree by @sejongk in https://github.com/yorkie-team/yorkie/pull/725

### Changed

- Migrate RPC to ConnectRPC by @krapie, @hackerwins https://github.com/yorkie-team/yorkie/pull/703

### Fixed

- Address duplicate nodeIDs in Tree.Split @sejongk https://github.com/yorkie-team/yorkie/pull/724

## [0.4.10] - 2023-12-04

### Added

- Add Rate Limit using Istio Envoy by @joonhyukchoi in https://github.com/yorkie-team/yorkie/pull/674
- Implement splitLevel of Tree.Edit by @hackerwins in https://github.com/yorkie-team/yorkie/pull/705

### Changed

- Bump github.com/spf13/viper from 1.15.0 to 1.17.0 by @dependabot in https://github.com/yorkie-team/yorkie/pull/693
- Bump github.com/jedib0t/go-pretty/v6 from 6.4.0 to 6.4.9 by @dependabot in https://github.com/yorkie-team/yorkie/pull/695
- Bump actions/setup-go from 3 to 4 by @dependabot in https://github.com/yorkie-team/yorkie/pull/698
- Bump helm/chart-releaser-action from 1.5.0 to 1.6.0 by @dependabot in https://github.com/yorkie-team/yorkie/pull/699
- Bump docker/login-action from 2 to 3 by @dependabot in https://github.com/yorkie-team/yorkie/pull/700
- Bump google.golang.org/grpc from 1.58.2 to 1.58.3 by @dependabot in https://github.com/yorkie-team/yorkie/pull/701
- Bump golang.org/x/crypto from 0.14.0 to 0.16.0 by @dependabot in https://github.com/yorkie-team/yorkie/pull/702
- Bump github.com/rs/xid from 1.4.0 to 1.5.0 by @dependabot in https://github.com/yorkie-team/yorkie/pull/697

## [0.4.9] - 2023-11-25

### Added

- Implement merge elements in Tree.Edit by @hackerwins in https://github.com/yorkie-team/yorkie/pull/659
- Add PushPull benchmark test by @sejongk in https://github.com/yorkie-team/yorkie/pull/658
- Setup Dependabot by @jongwooo in https://github.com/yorkie-team/yorkie/pull/675

### Changed

- Bump up golangci-lint and fix lint errors by @hackerwins in https://github.com/yorkie-team/yorkie/pull/660
- Modify converter to allow setting values for object and array by @chacha912 and @hackerwins in https://github.com/yorkie-team/yorkie/pull/687

## [0.4.8] - 2023-11-01

### Changed

- Bump golang.org/x/net from 0.10.0 to 0.17.0 by @dependabot in https://github.com/yorkie-team/yorkie/pull/649
- Bump google.golang.org/grpc from 1.54.0 to 1.56.3 by @dependabot in https://github.com/yorkie-team/yorkie/pull/654
- Fix ArgoCD version to v2.7.10 by @krapie in https://github.com/yorkie-team/yorkie/pull/653
- Rename StructureAsString to toTestString by @hackerwins in https://github.com/yorkie-team/yorkie/pull/656

### Fixed

- Revise Prometheus PVC Spec Syntax Error by @krapie in https://github.com/yorkie-team/yorkie/pull/650
- Remove skip storing MinSyncedTicket when the ticket is initial by @hackerwins in https://github.com/yorkie-team/yorkie/pull/655

## [0.4.7] - 2023-10-06

### Added

- Introduce Broadcast API by @sejongk in https://github.com/yorkie-team/yorkie/pull/631
- Add context to CLI for simplifying CLI commands by @Wu22e and @hackerwins in https://github.com/yorkie-team/yorkie/pull/647
- Add Tree.Edit benchmark by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/637

### Changed

- Bump checkout from v3 to v4 by @Yaminyam in https://github.com/yorkie-team/yorkie/pull/641
- Remove panic from crdt.Primitive @fourjae and @hackerwins in https://github.com/yorkie-team/yorkie/pull/636

### Removed

- Remove unused trie by @hackerwins in https://github.com/yorkie-team/yorkie/pull/646

### Fixed

- Support concurrent formatting of Text by @MoonGyu1 in https://github.com/yorkie-team/yorkie/pull/639
- Fix typo in retention design document by @LakHyeonKim in https://github.com/yorkie-team/yorkie/pull/633
- Update Design Document for Missing Document Links and Ordering by @krapie in https://github.com/yorkie-team/yorkie/pull/630
- Recover Select to prevent unsupported operation by @hackerwins in https://github.com/yorkie-team/yorkie/pull/629

## [0.4.6] - 2023-08-25

### Added

- Set cobra default output to stdout by @blurfx in https://github.com/yorkie-team/yorkie/pull/599
- Fetch latest snapshot metadata to determine snapshot creation need by @hyemmie in https://github.com/yorkie-team/yorkie/pull/597
- Update contributing docs by @MoonGyu1 in https://github.com/yorkie-team/yorkie/pull/601
- Add Pagination to Listing Projects for Housekeeping by @tedkimdev in https://github.com/yorkie-team/yorkie/pull/587
- Update workflow with latest versions of the actions which runs on Node16 by @jongwooo in https://github.com/yorkie-team/yorkie/pull/620
- Add integration tree test for sync with js-sdk by @MoonGyu1 in https://github.com/yorkie-team/yorkie/pull/611
- Add testcases for sync with js-sdk by @MoonGyu1 in https://github.com/yorkie-team/yorkie/pull/621
- Add tree document by @MoonGyu1 in https://github.com/yorkie-team/yorkie/pull/608
- Cache ProjectInfo by @blurfx in https://github.com/yorkie-team/yorkie/pull/586
- Handle concurrent editing of Tree.Edit by @hackerwins, @MoonGyu1, @sejongk in https://github.com/yorkie-team/yorkie/pull/607
- Support multi-level and partial element selection by @sejongk, @hackerwins in https://github.com/yorkie-team/yorkie/pull/624

### Changed

- Remove Select operation from Text by @joonhyukchoi in https://github.com/yorkie-team/yorkie/pull/589
- Change 'Documents' from plural to singular in DocEvent by @chacha912 in https://github.com/yorkie-team/yorkie/pull/613
- Cleanup proto by @chacha912 in https://github.com/yorkie-team/yorkie/pull/614
- Replace matrix strategy with environment variable by @jongwooo in https://github.com/yorkie-team/yorkie/pull/619
- Change TreeNode to have IDs instead of insPrev, insNext by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/622

### Fixed

- Fix typos and invalid link in the yorkie design document by @g2hhh2ee in https://github.com/yorkie-team/yorkie/pull/591
- Clean up code by @hackerwins in https://github.com/yorkie-team/yorkie/pull/595
- Clean up methods related to presence by @chacha912 in https://github.com/yorkie-team/yorkie/pull/594
- Remove panic from crdt.RGATreeList by @sejongk in https://github.com/yorkie-team/yorkie/pull/596
- Fix treePos calculating logic for text node by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/615

## [0.4.5] - 2023-07-20

### Added

- Move Presence from Client to Document by @chacha912, @hackerwins in https://github.com/yorkie-team/yorkie/pull/582
- Add include-snapshot flag to ListDocuments API by @YoonKiJin, @hackerwins in https://github.com/yorkie-team/yorkie/pull/575

### Changed

- Revise log messages by @hackerwins in https://github.com/yorkie-team/yorkie/pull/574
- Bump google.golang.org/grpc from 1.50.0 to 1.53.0 by @dependabot in https://github.com/yorkie-team/yorkie/pull/576
- Allow users to pass multi nodes when calling Tree.edit by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/579

### Fixed

- Remove unnecessary codes from gc by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/581

## [0.4.4] - 2023-07-04

### Added

- Add logout command to CLI by @blurfx in https://github.com/yorkie-team/yorkie/pull/571
- Add RemoveIfNotAttached flag to Detach by @emplam27 in https://github.com/yorkie-team/yorkie/pull/560

### Fixed

- Make attributes display properly in dashboard by @YoonKiJin in https://github.com/yorkie-team/yorkie/pull/564
- Remove panic from crdt.Tree and index.Tree by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/570

## [0.4.3] - 2023-06-29

### Added

- Add force flag to RemoveDocument command by @emplam27 in https://github.com/yorkie-team/yorkie/pull/558
- Apply garbage collection for tree by @JOOHOJANG in https://github.com/yorkie-team/yorkie/pull/566

### Fixed

- Resolve CI failure with longer MaxConnectionAge by @krapie in https://github.com/yorkie-team/yorkie/pull/556
- Update ClientInfo with ID and extract `testcases` package by @emplam27 in https://github.com/yorkie-team/yorkie/pull/557
- Filter out removed documents from ListDocuments API by @hackerwins in https://github.com/yorkie-team/yorkie/pull/563
- Add a workaround to prevent retrieving removed documents from MemDB by @hackerwins in https://github.com/yorkie-team/yorkie/pull/565

## [0.4.2] - 2023-06-19

### Added

- Add TLS Option & Insecure Flag in Admin CLI by @krapie in https://github.com/yorkie-team/yorkie/pull/548
- Implement Tree.Style for setting attributes to nodes by @krapie, @hackerwins in https://github.com/yorkie-team/yorkie/pull/549

### Changed

- Abstract the workflow to base-docker-publish.yml by @jongwooo in https://github.com/yorkie-team/yorkie/pull/552
- Change k8s version of yorkie-cluster chart to 1.23 by @emplam27 in https://github.com/yorkie-team/yorkie/pull/550

## [0.4.1] - 2023-06-09

### Fixed

- Support UTF16 Code Units in yorkie.Tree by @krapie in https://github.com/yorkie-team/yorkie/pull/545

## [0.4.0] - 2023-06-05

### Added

- Implement yorkie.Tree for text editors using tree model by @hackerwins in https://github.com/yorkie-team/yorkie/pull/535
- Add remove document command to CLI by @emplam27 in https://github.com/yorkie-team/yorkie/pull/540

### Fixed

- Remove panic method in crdt array by @emplam27 in https://github.com/yorkie-team/yorkie/pull/524
- Revise Helm Charts for Production Installations by @krapie in https://github.com/yorkie-team/yorkie/pull/537
- Resolve concurrent map issue by @chacha912 in https://github.com/yorkie-team/yorkie/pull/538

## [0.3.5] - 2023-05-22

### Added

- Add Sharded Cluster Mode Design Document by @krapie in https://github.com/yorkie-team/yorkie/pull/523

### Changed

- Remove panic and wrapping informational error from server by @emplam27 in https://github.com/yorkie-team/yorkie/pull/519
- Remove panic method in crdt text by @emplam27 in https://github.com/yorkie-team/yorkie/pull/522
- Integrate SDK RPC Server and Admin RPC Server to Single RPC Server by @krapie in https://github.com/yorkie-team/yorkie/pull/532

### Fixed

- Update Helm Chart Releaser Action by @krapie in https://github.com/yorkie-team/yorkie/pull/516
- Revise Helm charts & README.md by @krapie in https://github.com/yorkie-team/yorkie/pull/525
- Resolve Helm Chart Installation Fail on Custom Release Name by @krapie in https://github.com/yorkie-team/yorkie/pull/531

## [0.3.4] - 2023-04-18

### Added

- Add Yorkie Helm Charts by @krapie in https://github.com/yorkie-team/yorkie/pull/507
- Add gRPC MaxConnectionAge & MaxConnectionAgeGrace Options by @krapie in https://github.com/yorkie-team/yorkie/pull/512
- Extend PushPull to support sync mode by adding push-only flag by @humdrum in https://github.com/yorkie-team/yorkie/pull/500

### Removed

- Remove etcd-based cluster mode and replace it with sharding by @hackerwins in https://github.com/yorkie-team/yorkie/pull/504

### Fixed

- Lock watchDocuments depending on the client and doc by @chacha912 in https://github.com/yorkie-team/yorkie/pull/506
- Fixed a guide about path of docker-compose.xml file by @maruldy in https://github.com/yorkie-team/yorkie/pull/511

## [0.3.3] - 2023-03-24

### Added

- Add ClientDeactivateThreshold field in admin CLI project list by @krapie in https://github.com/yorkie-team/yorkie/pull/477
- Add RemoveDocument API by @hackerwins in https://github.com/yorkie-team/yorkie/pull/484
- Add user agent metrics by @emplam27 in https://github.com/yorkie-team/yorkie/pull/492
- Add shard key in context by @hackerwins in https://github.com/yorkie-team/yorkie/pull/499
- Add pagination flags to document ls command by @emplam27 in https://github.com/yorkie-team/yorkie/pull/489

### Changed

- Allow uppercase letters(A-Z) for document keys by @shiningsoo in https://github.com/yorkie-team/yorkie/pull/483
- Bump golang.org/x/net from 0.0.0-20221004154528-8021a29435af to 0.7.0 by @dependabot in https://github.com/yorkie-team/yorkie/pull/486
- Change the structure of WatchDocument API by @chacha912 in https://github.com/yorkie-team/yorkie/pull/491

### Fixed

## [0.3.1] - 2023-02-27

### Added

- Add ClientDeactivateThreshold in Project by @krapie in https://github.com/yorkie-team/yorkie/pull/454
- Add validation module and document key validation by @easylogic in https://github.com/yorkie-team/yorkie/pull/467

### Changed

- Filter out unsubscribed documents key in DocEvent by @chacha912 in https://github.com/yorkie-team/yorkie/pull/463
- Remove priority queue from RHTPQMap and entire project by @blurfx in https://github.com/yorkie-team/yorkie/pull/462

### Fixed

- Remove duplicated backslash in string escaping by @cozitive in https://github.com/yorkie-team/yorkie/pull/458
- Fix invalid index of SplayTree with single node by @hackerwins in https://github.com/yorkie-team/yorkie/pull/470

## [0.3.0] - 2023-01-31

### Changed

- Merge Text and RichText by @hackerwins in https://github.com/yorkie-team/yorkie/pull/438
- Fix the value type of Counter and remove double type from Counter by @cozitive in https://github.com/yorkie-team/yorkie/pull/441

### Fixed

- Fix wrong string escape in Text's attrs by @cozitive in https://github.com/yorkie-team/yorkie/pull/443
- Increase CRDT Counter in local change by @cozitive in https://github.com/yorkie-team/yorkie/pull/449

## [0.2.20] - 2022-12-30

### Changed

- Bump up Go to 1.19.2 by @hackerwins in https://github.com/yorkie-team/yorkie/pull/425
- Bump up libraries to the latest version by @hackerwins in https://github.com/yorkie-team/yorkie/pull/426
- Remove use of bou.ke/monkey library by @chromato99 in https://github.com/yorkie-team/yorkie/pull/427
- Replace deprecated ioutil library by @chromato99 in https://github.com/yorkie-team/yorkie/pull/428
- Remove duplicate logging when the function returns error by @hackerwins in https://github.com/yorkie-team/yorkie/pull/429

### Fixed

- Fix typo by @ppeeou in https://github.com/yorkie-team/yorkie/pull/421
- Fix invalid JSON from marshaling dates and use UNIX ms for Date by @hackerwins in https://github.com/yorkie-team/yorkie/pull/432
- Add additional unwrap code in ToStatusError gRPC error handler by @Krapi0314 in https://github.com/yorkie-team/yorkie/pull/434

## [0.2.19] - 2022-10-04

### Added

- Add signup validation: #407

### Fixed

- Remove unused nodeMapByCreatedAt in RHT: #408
- Remove size cache from RGATreeList and use SplayTree instead: #415
- Adjust indexes so that each user has separate project names: #418

## [0.2.18] - 2022-09-05

### Added

- Bind project and user with owner field: #398
- Validate fields when creating or updating a project: #399

## [0.2.17] - 2022-08-25

### Added

- Add `--backend-snapshot-with-purging-changes` flag: #370

### Fixed

- Fix history command authentication error: #397

## [0.2.16] - 2022-08-16

### Added

- Add `--auth-webhook-url`, `--name` flag to updateProject command: #376

### Changed

- Rename package names to match JS SDK: #395

## [0.2.15] - 2022-08-08

### Added

- Introduce `buf` to enforce lint rules designed to guarantee consistency: #382
- Extract admin settings with flags and configurations: #384

### Changed

- Change uint64 to int64 among data inserted into the DB: #381
- Add `[jstype = JS_STRING]` field option in admin.proto: #380

## [0.2.14] - 2022-08-03

### Added

- Add signup and login commands and APIs: #357

### Fixed

- Fix the problem local changes were applied twice: #375

## [0.2.13] - 2022-07-27

### Added

- Add document list command to CLI: #366
- Add SearchDocuments admin API: #363

## [0.2.12] - 2022-07-20

### Fixed

- Fix incorrect index for nodes newly created then concurrently removed: #364

## [0.2.11] - 2022-07-14

### Added

- Apply gRPC error details to update project api: #354
- Implement pagination flags to history command: #360

## [0.2.10] - 2022-07-06

### Added

- Add MaxCallRecvMsgSize option to client: #353

### Changed

- Improve performance of deletion in Text: #356

### Fixed

- Fix a bug when deleting blocks concurrently: #b645cf1

## [0.2.9] - 2022-06-30

### Added

- Add history command to CLI: #349
- Introduce validator for project name: #345

### Fixed

- Revert text delection improvements: #350

## [0.2.8] - 2022-06-22

### Added

- Add UpdateProject admin API: #338

### Changed

- Improve performance of deletion in Text: #341

## [0.2.7] - 2022-06-14

### Fixed

- Expose the missing exit code: #e87d9d3
- Skip storing the initial ticket to prevent GC interruption: #339
- Cache removed elements when creating a document from a snapshot: #340
- Detach the attached documents when deactivating the client: #342

## [0.2.6] - 2022-05-25

### Changed

- Update Go version to 1.18: #326
- Add trylock to memory locker: #234
- Print projects in table format: #324
- Fetch documents by project: #330
- Add time attributes to document API: #325

### Fixed

- Fix invalid JSON returns from document.Marshal: #328, #332

## [0.2.5] - 2022-05-11

### Added

- Add the missing admin-port flag for CLI

### Fixed

- Rename projectID written in invalid conventions to project_id

## [0.2.4] - 2022-05-10

### Added

- Add Project(Multi-tenancy): #313, #319
- Add Admin API(ListDocuments, GetDocument, ListProjects): #309, #312, #315, #320

### Changed

- Cache ActorID.String to reduce memory usage: #308
- Rename Agent to Server: #311
- Rename Client Metadata to Presence: #323

### Fixed

- Fix LRU cache expiration when updating same key: #314

### Removed

- Remove collection from document: #318

## [0.2.3] - 2022-04-07

### Changed

- Introduce named logging to separate logs by request or routine: #296
- Add missing serverSeq of change.ID in Protobuf: #f5a0c49
- Cache the key of RGATreeSplitNodeID to prevent instantiation: #306
- Cache the key of TimeTicket to prevent instantiation: #307

### Fixed

- Fix for use on Windows: #295
- Fix snapshot interval to make them trigger properly in memdb: #297
- Run tests using monkey patch only on amd64: #299
- Fix a warning that directory does not exist when running make proto: #c441b7b

## [0.2.2] - 2022-01-24

### Added

- Add log-level flag: #290

### Fixed

- Fix a bug that reads config file incorrectly: #4cf184d
- Calculate minSyncedTicket based on time.Ticket: #289

## [0.2.1] - 2022-01-04

### Added

- Allow users to set up logger of the client: #285
- Housekeeping to deactivate clients that have not been updated: #286
- Run GC when saving snapshots: #287

### Changed

- Clean up client options: #284

2nd year release

## [0.2.0] - 2021-12-19

2nd year release

### Added

- Monitoring #155
- Supporting TLS and Auth webhook #6
- Providing Cluster Mode #11
- Improved Peer Awareness #153
- Providing MemoryDB for Agent without MongoDB #276

### Changed

### Removed

### Deprecated

## [0.1.12] - 2021-12-04

### Fixed

- Fix a bug to pull changes from other documents in MemDB: #9c2af2e

## [0.1.11] - 2021-12-04

### Added

- Add MemDB to run Yorkie without MongoDB: #276
- Add rpc-max-requests-bytes flag to set client request limit: #e544cdb

### Changed

- Avoid creating snapshots of a document at the same time in ETCD: #274
- Extract auth-webhook-cache-size as config and flag: #3256b95

### Fixed

- Fix a bug where text nodes with tombstones were not counted: #277

## [0.1.10] - 2021-11-16

### Added

- Add enable-pprof flag to open pprof via profiling server: #265
- Build multiple architecture docker images: #10d8c8b
- Add operations metrics in PushPull API: #d23fc14

### Changed

- Replace XXXGauges with XXXCounters: #266
- Reduce memory usage in PushPull API: #268

### Fixed

- Fix goroutine leaks on subscriptions: #265
- Add missing go process collector on metrics: #35cefdb
- Fix missing gRPC interceptors for metrics: #901e4fa

## [0.1.9] - 2021-10-31

### Added

- Add ETCD username and password flags: #259

### Changed

- Change the flag missed when renaming to AuthWebHookXXX: #feb831d

### Fixed

- Fix a bug that gRPC metrics were not displayed: #02c1995
- Fix a bug that Go process metrics were not displayed: #262

## [0.1.8] - 2021-10-21

### Fixed

- Revert "Replace hex.EncodeTostring with ActorID.key in Text and RichText (#255)"

## [0.1.7] - 2021-10-19

### Added

- Improve Client's metadata to be updatable: #153
- Build binaries for environments when releasing a new version: #175

### Changed

- Add config validation: #206
- Clean up flags in AuthXXX and XXXSec patterns: #168
- Update MaxConcurrentStreams to max: #227
- Clear performance bottlenecks: #251
- Change config format to YAML: #223

### Fixed

- Fix reduce array size when deleting the same position: #235
- Fix invalid version package path: #241
- Add registry missing in PR 185 to Metrics: #e65d5bb

## [0.1.6] - 2021-07-24

### Added

- Add Cluster Mode: #183
- Add Authorization check to Watch API: #209
- Add authorization-webhook-methods flag: #193
- Add retry logic to Authorization webhook: #194
- Add authorization webhook cache: #192

### Changed

- Change Watch events to be similar to JS SDK: #137
- Close Watch streams on agent shutdown: #208

### Fixed

- Fix a bug where deleted values from objects are revivded after GC: #202

## [0.1.5] - 2021-06-05

### Added

- Add basic behavior of authorization webhook: #188

### Fixed

- Fix the concurrent editing issue of Move Operation: #196

### Removed

- Delete RequestHeader in Protobuf: #188

## [0.1.4] - 2021-05-15

### Added

- Add gRPC health checking: #176
- Add ca-certificates to access remote DBs such as MongoDB Atlas: #6d3e176

### Changed

- Expose only basic command in Dockerfile: #317320b

### Fixed

- Fix incorrect sequences when detaching documents: #173

## [0.1.3] - 2021-04-04

### Added

- Add more metrics related to PushPull API: #166
- Add command-line flags for agent command: #167
- Support for null values: #160

### Changed

- Update Go version to 1.16: #161
- Calculate the size of Text in UTF-16 code units: #165

### Fixed

- Fix invalid states of SplayTree: #162
- Remove errors that occur when insPrev does not exist: #164

## [0.1.2] - 2021-02-14

### Added

- Add customizable metadata for peer awareness: #138

### Changed

- Use Xid instead of UUID for SubscriptionID: #142
- Replace the type of client_id to a byte array to reduce payload: #145

### Fixed

- Fix actorID loss while converting Change to ChangeInfo: #144

## [0.1.1] - 2021-01-01

### Added

- Add version tag when pushing image: #102
- Add garbage collection for TextElement: #104

### Changed

- Use multi-stage build for docker image: #107
- Wrap additional information to sentinel errors: #129
- Use status for one-dimensional value: #131
- Remove panics in the converter: #132, #135

### Fixed

- Fix check already attached document: #111
- Delete removed elements from the clone while running GC: #103
- Fix to use internal document when pulling snapshot from agent: #120

## [0.1.0] - 2020-11-07

First public release

### Added

- Add basic structure of Yorkie such as `Document`, `Client`, and Agent(`yorkie`)
- Add Custom CRDT data type `Text` for code editor: #2
- Add Snapshot API to reduce payload: #9
- Add Garbage Collection to clean CRDT meta: #3
- Add Custom CRDT data type `RichText` for WYSIWYG editor: #7
- Add Peer Awareness API: #48
- Add Prometheus metrics: #76
- Add Custom CRDT data type `Counter`: #82

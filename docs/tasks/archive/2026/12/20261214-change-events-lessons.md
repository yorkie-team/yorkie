# Lessons: deliver change events through the event webhook

**Created**: 2026-12-14

- `pushPack` returns `ChangeInfo`s, which do not carry events and must not:
  the memory backend keeps the struct itself, so even a `bson:"-"` field
  would be stored there. The events are read back from the request by
  clientSeq for the changes `pushedChanges` holds.
- Two places copy a `Change` with `change.New` and would drop a field the
  constructor does not take: `InternalDocument.CreateChangePack` and the
  pre-attach re-issue. Both now copy the events.
- `verifyAccess` has a dozen test callers, so it keeps its signature and
  wraps `verifyAccessWithSubject`, which the exported
  `VerifyAccessWithSubject` uses.
- The replay check in the integration test was confirmed to bite:
  collecting events from `reqPack.Changes` instead of `pushedChanges` makes
  the replayed push deliver twice more and the test fail.
- Integration tests ran against a throwaway `mongo:8` on 127.0.0.1:27018,
  with `test/helper/helper.go` pointed at it only while running.
- Review round 1: an unvalidated event in the Go client is worse than a
  missing one. It is applied locally, and the pending change then fails
  every later push with `ErrInvalidChangeEvent`, so validation belongs
  before the updater runs, not only on the server.
- Capping per change is not enough: a pack holds many changes. The per-push
  cap drops instead of refusing, since a refused push can never succeed.
- "Delivered once" was wrong: a step after the store can fail, and the retry
  stores the change again. The id is what makes redelivery safe.
- `Background` keeps its closing channel private, so the delivery loop does
  not stop on shutdown; the delay is documented instead.
- Review round 2 found nothing blocking. Two follow-ups were applied: the Go
  client copies the events before validating them, so an updater cannot
  change them through the caller's slice afterwards, and the compatibility
  table says the Go client, unlike JS, does not check the capability.
- Cross-repo check: the JS SDK's integration test passed against a server
  built from this branch, as did the existing document, presence and
  history suites (59 tests).
- Review round 2 (CodeRabbit): `json.Valid` accepts invalid UTF-8 inside a
  string, which protobuf refuses to serialize, so the payload needs
  `utf8.ValidString` too. A 100-event batch against a 503 receiver retried
  for about 35 minutes and held shutdown; one push's delivery now has a
  one-minute deadline. A fixed project name broke `-count=2`.

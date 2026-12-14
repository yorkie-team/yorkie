# Deliver change events through the event webhook

**Created**: 2026-12-14

An app backend (first: Wafflebase) needs a trustworthy, server-ordered
signal that a specific change was stored, with the end user the app's auth
webhook verified. Design: `docs/design/change-events.md`. The JS SDK sends
`Change.events` only when the server advertises `change-events`.

## Plan

- [x] Proto: `Change.events = 5`, `ChangeEvent{type, payload}`; `make proto`
- [x] Capability `change-events` appended to `ServerCapabilities`
- [x] `change.Event`, `Change.Events/SetEvents`, `change.ValidateEvents`
      (10 per change, type regex 1–64, payload valid JSON ≤ 4096 bytes);
      converters both ways; events survive `CreateChangePack` and re-issue
- [x] `AuthWebhookResponse.Subject` (≤ 256 bytes, honoured only on an
      allowing 200, a longer one is `ErrInvalidWebhookResponse` and not
      cached); `auth.VerifyAccessWithSubject`; four PushPull RPCs pass it in
      `PushPullOptions.Subject`
- [x] Push path: validate before storing (`ErrInvalidChangeEvent`); deliver
      events of `pushedChanges` only, one webhook each, through
      `Manager.SendNow` (no limiter), in a goroutine of its own
- [x] Event webhook type `DocumentChangeEvent`: `IsValidEventType`, CLI
      `ALL`, body builder with raw JSON payload
- [x] Go client: `document.UpdateOptions{Message, Events}` on `Update`
- [x] Tests: limits, subject parsing and cache, body shape, converter round
      trip, stored-event selection, integration (two deliveries, replayed
      push delivers nothing, pull carries no events, invalid push refused)
- [x] CHANGELOG, design doc and index

## Review round 1

- [x] Go client validates events before the updater, clones the slice,
      accepts `*UpdateOptions`; tests for both and for re-issue and
      `CreateChangePack` keeping events
- [x] Deliver at most 100 events per push, drop the rest with one warning
- [x] Document unbounded delivery goroutines and the shutdown delay
- [x] Delivery wording: best effort, may repeat an id, no cross-push order
- [x] Compatibility section and drop cases in the design doc
- [x] `UpdateOptions{Events}` is public Go API in CHANGELOG and design doc

## Review round 2

- [x] Payload and type must be valid UTF-8
- [x] One-minute deadline on one push's delivery, warning on undelivered
- [x] Unique project name in the integration test (`-count=2`)
- [x] Document the scope of `id` uniqueness

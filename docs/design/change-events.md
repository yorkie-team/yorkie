---
title: change-events
target-version: 0.7.33
---

# Change Events

## Problem

An app backend often needs to act on a specific edit: a comment that
mentions someone should notify that person. Today the backend has two ways
to learn about it, and neither is trustworthy:

- The client calls the backend directly after the edit. The call can arrive
  for an edit that was never stored, or twice, and the backend has to trust
  the client about who made it.
- `DocumentRootChanged` says that the document changed, debounced per
  document, with no detail. The backend would have to diff the document to
  find the comment, and still not know who wrote it.

The server is the one place that knows a change was stored, in which order
and by which client. What it lacks is the app's meaning of the change and
the app's identity of the end user. The first is the app's to say; the
second is what the auth webhook already verifies on every request, but
throws away after the decision.

### Goals

- A client attaches app-defined events to a change. The server delivers each
  one to the project's event webhook after the change is stored, with the
  change's `serverSeq`, actor and an id a receiver can dedupe on.
- The auth webhook may name the end user it verified (`subject`). The server
  stamps it on the events of the changes that request pushed.
- An SDK can tell whether the server delivers events before it sends any.

### Non-Goals

- Storing events or the subject, or returning them to any client. Pull never
  carries events.
- At-least-once delivery (an outbox). Delivery is best effort, like
  `DocumentRootChanged`.
- Parsing document content on the server.
- Stamping the subject on `ChangeInfo` for attribution. A possible follow-up.

## Design

### Wire format

`Change` gets a repeated field; older servers and SDKs skip it.

```proto
message Change {
  ...
  repeated ChangeEvent events = 5;
}

message ChangeEvent {
  string type = 1;
  string payload = 2; // a JSON document, as text
}
```

The server advertises `change-events` in `ChangePack.capabilities`. A server
without it drops `events` silently, so a client must not send events unless
the capability is present.

### Limits

`change.ValidateEvents` enforces the same limits the SDKs check before
sending:

| Limit | Value |
|-------|-------|
| Events per change | at most 10 |
| `type` | 1–64 bytes, `^[a-z0-9][a-z0-9._-]*$` |
| `payload` | valid UTF-8 and valid JSON, at most 4096 bytes; an empty string is invalid. `json.Valid` alone accepts invalid UTF-8 inside a string, which protobuf then refuses to serialize |

`PushPull` validates the changes it would store (clientSeq above the
checkpoint) next to the other push validations, before anything is stored.
A violation fails the whole push with `InvalidArgument`
(`ErrInvalidChangeEvent`).

One push delivers at most 100 events (`packs.MaxChangeEventsPerPush`), in
the order below; the rest are dropped with one warning log that counts them.
Events are capped per change, but a pack may carry many changes, so without
this one push could fan out into a webhook per event across megabytes of
changes. The excess is dropped, not refused: refusing would leave a client
that queued many updates offline unable to push ever again.

### Subject

`AuthWebhookResponse` gets `subject`, at most 256 bytes. It is honoured only
on a 200 that allows the access; every other answer's subject is ignored. A
longer subject on an allowing answer fails the request with
`ErrInvalidWebhookResponse` and, like a body that does not parse, is not
cached, so a fixed webhook takes effect at once. A valid subject is cached
with the decision, whose key already contains the token.

`auth.VerifyAccessWithSubject` returns it. The four RPCs that go through
`packs.PushPull` (`AttachDocument`, `DetachDocument`, `PushPullChanges`,
`RemoveDocument`) pass it in `PushPullOptions.Subject`. With no webhook for
the method, or none at all, the subject is empty.

### Delivery

After `pushPack` stores the changes, `PushPull` collects the events of the
changes it actually stored (`pushedChanges`), reading them from the request
by clientSeq, since `ChangeInfo` does not carry them. A change dropped as
already pushed, for a stale epoch or by the size gate delivers nothing. On a
document with `disable_presence`, a presence-only change is stripped before
it is stored, and its events with it.

When the project lists `DocumentChangeEvent` in `EventWebhookEvents`, one
background goroutine sends each event, in serverSeq order and then in the
order the client attached them, as its own webhook:

```json
{
  "type": "DocumentChangeEvent",
  "attributes": {
    "key": "<document key>",
    "issuedAt": "2026-12-14T10:00:00.000Z",
    "id": "<document key>:<actor hex>:<clientSeq>:<event index>",
    "serverSeq": 123,
    "clientSeq": 7,
    "actor": "<actor hex>",
    "subject": "user:42",
    "event": { "type": "comment.mention", "payload": { "any": "json" } }
  }
}
```

`subject` is omitted when empty, and `payload` is embedded as JSON, not as a
string. The `{type, attributes: {key, issuedAt}}` shape is kept, so a
receiver that reads only those keeps working.

Sends go through `webhook.Manager.SendNow`, which skips the per-(document,
type) throttle and debounce of `Send`: a debounce would merge events whose
payloads differ. Signing (`X-Signature-256` with the project's webhook
signing key) and retries (the project's event webhook options) are the same
as `DocumentRootChanged`.

Delivery is best effort, and receivers must dedupe on `id`:

- An event may be lost when the server crashes, when the receiver stays down
  through the retries, or when the push's delivery deadline passes (below).
- An event may be delivered again with the same `id`. When a step after the
  store fails (`preparePack`, `UpdateMinVersionVector`,
  `UpdateClientInfoAfterPushPull`), the client retries the push, the server
  stores the change again and delivers its events again, possibly with
  another `serverSeq`. `serverSeq` may therefore differ between deliveries of
  one `id`.
- There is no ordering across concurrent pushes, which deliver from
  goroutines of their own.
- `id` is unique within one attachment of a document by one client; a client
  that detaches and attaches a fresh document with the same key restarts
  clientSeq and can reuse an id, so receivers that need stronger uniqueness
  should dedupe on an app-level key (e.g. a comment id) carried in the
  payload.

Each push that stored events starts one goroutine, with no bound on how many
run at once, like the `DocumentRootChanged` path minus its throttle. Its
events are sent one after another within `packs.ChangeEventDeliveryTimeout`
(one minute). The webhook client stops its request and backoff when the
deadline passes, no further event is started, and one warning counts the
events left undelivered. A healthy batch finishes well inside it. The
goroutine does not watch for shutdown, but since the backend waits for it on
close, the deadline also bounds how long a receiver that is down can delay
shutdown: at most one minute.

### Go client

`Document.Update` takes a `document.UpdateOptions{Message, Events}`, or a
pointer to one, in place of the message: the shape of the JS SDK's options
argument, and public API of the Go SDK. It validates the events with
`change.ValidateEvents` before running the updater and returns the error, so
a change the server would refuse never becomes pending and blocks every later
push. The change gets a copy of the caller's slice. Events ride on the change
the updater makes and survive the copies `CreateChangePack` and the
pre-attach re-issue make. The Go client does not check the capability; the
caller reads it from the server, as the JS SDK's `supportsChangeEvents` does.

### Compatibility

| Case | Behavior |
|------|----------|
| Old SDK, new server | Unchanged: no events are sent |
| New SDK, old server | The server does not advertise `change-events`. The JS SDK refuses to send events; the Go client does not check the capability, so the old server drops its events silently |
| Rolling upgrade or rollback | A client that saw the capability from a new node can push to an old node, which drops the events silently. Enable `DocumentChangeEvent` on a project only after the whole cluster runs this version |
| New CLI `ALL` against an old server | Rejected: the old `IsValidEventType` does not know `DocumentChangeEvent` |
| New CLI `ALL` against a new server | Opts the project into per-event traffic. Receivers must answer 2xx to event types they do not handle |
| Receivers parsing `DocumentRootChanged` | Unchanged |

### Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| A receiver is down and events are lost | Documented as best effort. Retries use the project's options. A receiver that needs every event keeps its direct path and dedupes on `id` |
| A large burst of events from one push holds a goroutine | At most 10 events per change and 100 per push, the rest dropped with a warning. Sends are sequential within one push |
| Delivery goroutines pile up while a receiver is down | Unbounded per push, like `DocumentRootChanged` minus its throttle; each ends within the one-minute delivery deadline, so shutdown waits at most that long |
| A receiver trusts a subject it did not issue | It comes only from the project's own auth webhook, and only on an allowing answer; a client cannot set it |
| An old SDK sends events to a server that drops them | SDKs send events only when the server advertises `change-events` |

### Design Decisions

| Decision | Reason |
|----------|--------|
| Events read from the request, keyed by clientSeq, for the changes in `pushedChanges` | `ChangeInfo` is what is stored; adding events to it, even untagged for BSON, would keep them in the memory backend |
| Delivery right after the store, before the pull | A pull that fails after the store does not skip the events. A retry may deliver them again, which the `id` dedupes |
| A goroutine of its own, not the `DocumentRootChanged` one | A slow receiver does not delay the snapshot, and a failed `DocumentRootChanged` (which returns early) does not skip the events |
| Validate only changes above the checkpoint | Matches the other push validations; an already-stored change is dropped anyway |
| A too-long subject fails only an allowing answer | A denied request reads no subject, so it should not fail for one |
| `id` from document key, actor, clientSeq and index | Stable across retries of the same change, unique per event, computable by the receiver |
| Drop events beyond 100 per push instead of refusing the push | A refused push is stuck for good; a client that queued many updates offline must still sync |

## Alternatives Considered

| Alternative | Why not |
|-------------|---------|
| Route events through the existing limiter | The limiter debounces per (document, type) and would merge events with different payloads |
| Store events with the change and deliver from an outbox | At-least-once is not needed by the first consumer, which already dedupes, and storing app payloads grows every document's history |
| Let the client send the subject | The point is that the subject is verified by the app, not claimed by the client |

## Tasks

Track execution plans in `docs/tasks/active/` as separate task documents.

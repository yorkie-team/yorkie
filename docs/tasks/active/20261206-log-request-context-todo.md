# Name the project, document and client in server logs

**Created**: 2026-12-06

## Problem

A production log line rarely says which document or client it is about, so a
failure seen in the logs cannot be traced back to its data.

The case that surfaced this: a document whose admin `GetDocuments`
(`includeRoot`) failed three times with `internal`. Every line the server
wrote about it was

```text
a15468 RPC : "/yorkie.v1.AdminService/GetDocuments" 3.7ms => "internal: insertAfter 15:1:+0QdVS41wh0pDVyt: child not found"
c108153985 RPC : "/yorkie.v1.ClusterService/GetDocument" 1.6ms => "insertAfter 15:1:+0QdVS41wh0pDVyt: child not found"
```

Neither line names the project or the document key, and the error does not
say which stored change failed to apply. Finding the document meant asking
the service team for its key, and finding the change means replaying the whole
change log by hand.

A pass over ~1.6M lines from the ten production pods found the same gap in the
rest of the WARN/ERROR traffic:

| Line (count over ~1.5 days) | Missing |
|---|---|
| `RPC : "…/PushPullChanges" => "unauthenticated"` (5,208), `Watch` (5,177) | project, client, document, and the webhook's `reason` |
| `mongo FAIL: <id> find context canceled` (~120k across find/findAndModify/insert/update) | collection, filter keys and call path, all of which `SLOW` already prints |
| `failed to produce {session,document,client} event: …` | project, client, document |
| `change already pushed, clientSeq: N, cp: N` | client, document |
| `broadcast client cache invalidation: …` (~59k) | client |

## Scope

Only what tracing a broken document back to its data needs.

In:

1. **Request logger carries identifiers.** The Yorkie, Admin and Cluster
   interceptors already give each request a named logger (`r…`, `a…`, `c…`).
   Attach the project and the client ID, document ID and document key(s) the
   request message names, so every line logged under that request carries
   them. Fields are added with `zap.WithLazy`, so a request that logs nothing
   does not pay for encoding them. Streaming handlers get the project only:
   the interceptor does not see their message.
2. **Change identity in replay errors.** `InternalDocument.applyChanges`
   returns an operation's error bare. Wrap it with the change's server seq,
   client seq and actor, so the change that no longer replays is named.
   `%w` keeps every `errors.Is` check working. A change not yet stored (one
   a client just pushed, applied by `pullSnapshot`) has no server seq, so it
   is named by client seq and actor only. The Go SDK reaches the same path
   through `Document.ApplyChanges`; its errors gain the prefix too, which is
   harmless since SDKs branch on the code, not the message.
3. A request naming more than five document keys logs their count instead,
   since the field repeats on every line logged under it.
4. **Webhook reason in the RPC error line.** An auth webhook's denial carries
   its `reason` only as error metadata, which reaches the client but not the
   log; ~10k `unauthenticated` lines a day and a half said nothing more.

Example, the `GetDocument` line above after the change:

```text
WARN c108153985 RPC : "/yorkie.v1.ClusterService/GetDocument" 1.6ms => "apply change serverSeq=1234 clientSeq=56 actor=6b03…: insertAfter 15:1:+0QdVS41wh0pDVyt: child not found"	{"project": "edu_teamboard", "doc_key": "board-abc"}
```

Out (each is a separate change if wanted):

- `mongo FAIL` printing the collection, filter and call path `SLOW` prints.
- Channel keys in the request fields.
- Log levels for `context canceled` noise (mongo `FAIL`, broadcast
  invalidation), and why broadcast invalidation runs on a cancelled request
  context (~59k lines in a day and a half in production).

## Steps

- [x] `server/rpc/interceptors`: `requestLogger(ctx, name, msg)` builds the
  named logger with lazy fields; wired into the three `buildContext`s.
- [x] `pkg/document`: wrap the replay error with the change's identity.
- [x] `logRPC`: append the webhook `reason` when present.
- [x] Tests: `TestRequestFields`, `TestApplyChangeErrorNamesChange`,
  `TestApplyChangeErrorOmitsUnsetServerSeq`, `TestLogRPCWebhookReason`.
- [x] `make verify`, `make test`.
- [x] Self review, PR #2436.

# Lessons: name the project, document and client in server logs

**Created**: 2026-12-06

## What the production logs showed

- The line that reports a failed RPC is written by `DefaultInterceptor`,
  innermost of the four interceptors, with the logger the service
  interceptor put in the context. So identifiers attached to that logger
  reach the error line and every line a handler logs, without touching the
  handlers.
- Pod logs rotate within a day or two; NELO keeps about 14 days. A document
  failure reported a week later can still be found in NELO, but only by time
  and message, because no line carries a document key.
- The server rebuilds documents through `InternalDocument`, not `Document`;
  a test written against `Document.ApplyChangePack` does not reach the
  wrapped error.

## Scope kept narrow

Several other WARN/ERROR lines lack context (webhook `reason`, `mongo FAIL`'s
collection and call path, channel keys). The webhook `reason` was added
after review asked for it; the rest were left out on purpose: this
change carries only what tracing a broken document back to its data needs.
See the todo's Out list.

## Self review

Round 1 (correctness/tests, subagent): no blocking findings. Nits taken:

- `pullSnapshot` applies changes the client just pushed, which have no server
  seq yet; the error printed `serverSeq=0`. It now names client seq and actor
  only for such a change.
- `GetDocuments` has no cap on its key list, and the field repeats on every
  line of the request; more than five keys now log as a count.
- The todo wrongly said the Go SDK path was untouched; corrected.

Not taken: streaming RPCs (Watch) still log the project only, since the
interceptor never sees their message; Cluster `CompactDocument` and
`PurgeDocument` carry no project in their message, so they log `doc_id` and
`doc_key` only. Both are noted as known limitations.

## Review (CodeRabbit)

- `goconst` on the repeated `"edu"` in `logging_test.go`: the pinned
  golangci-lint v2.11.4 and CI pass it, but CodeRabbit's v2.15.0 flags it.
  Replaced with a constant so a lint bump does not trip on it.
- Webhook `reason` in the log may carry whatever a webhook writes, credentials
  included. Kept as is: the reason is operator-defined text already sent to
  the client, `handleWebhookResponse` already logs it raw for any other
  status, and it is what tells a denial's cause apart in production.

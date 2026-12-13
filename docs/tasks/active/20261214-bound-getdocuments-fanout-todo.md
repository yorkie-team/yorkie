# Bound the admin GetDocuments fan-out

**Created**: 2026-12-14

## Problem

A backend calls `AdminService/GetDocuments` with ~330 keys and
`include_presences: true` (no root) to show editor avatars.
`documents.GetDocumentSummaries` starts one goroutine and one cluster
`GetDocument` RPC per key with no cap. Each cluster RPC reads the project and
the document info and then builds the whole document
(`packs.BuildInternalDocForServerSeq`: snapshot load, change replay,
DeepCopy) before it filters the presences by the clients that watch the
document. Most of these documents have no watcher, so the build is wasted.
The caller gives up at 800ms, so a burst of 409 cluster RPCs in 8s on 2-vCPU
pods is all wasted and slows unrelated document queries to 300ms+.

## Plan

- [x] Skip the build in cluster `GetDocument` when only presences are asked
      for and no client watches the document; return the same empty
      presences map as today.
- [x] Bound the per-request fan-out in `GetDocumentSummaries` with
      `errgroup.WithContext` + `SetLimit`; first error cancels the rest.
      New backend config `MaxConcurrentGetDocumentsRPCs` (default 16).
- [x] Reject an admin `GetDocuments` call with more keys than the new backend
      config `MaxGetDocumentsKeys` (default 500) with `InvalidArgument`.
- [x] Tests: no-watcher presences + skipped build, config validation and
      defaults, over-limit request; bench keeps 1000 keys by raising the cap.
- [x] `make verify`; integration tests for doc presence, admin and REST API.

## Out of scope

Rate limiting, logging changes, a presence-only cache path, partial results.

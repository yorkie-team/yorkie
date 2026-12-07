**Created**: 2026-12-06

# Lessons: per-project webhook signing key (#2216)

## Notes

- `RotateProjectKeys` is not in `projectScopedMethods`, so it is user-scoped
  (session token only). The new `RotateWebhookSigningKey` follows it and is
  left out of the table on purpose: a secret key holder must not be able to
  rotate the signing key out from under the receivers.
- The auth webhook decision cache is keyed on the public key and request
  body, not the signing key, so rotating the signing key needs no cache drop.

## Self review

One bounded pass over `git diff origin/main`, correctness first, then
security. No blocking findings.

- Correctness: both senders read `Project.SigningKey()`; the mongo insert
  document carries `webhook_signing_key` (`TestNewProjectInfoDoc` would catch
  a miss); the pin is one pipeline `FindOneAndUpdate`, and the pinning tests
  fail on both backends with it removed. The event and auth webhook
  integration tests fail when either call site signs with `SecretKey`.
- Security: the new RPC is user-scoped (not in `projectScopedMethods`), so a
  secret key cannot rotate the signing key; Member redaction covers
  `ProjectAndRole` and `ListProjects`; `toWireProject` clears the signing key;
  the key is not logged by the webhook manager or client.
- Non-blocking, left as known limitations: mongo `RotateProjectKeys` still
  drops the cached project before its write rather than after, so a racing
  read can re-cache the pre-rotation project until the TTL (#2236 follow-up
  B); event webhooks already queued at rotation time go out with the old key.

## Pitfalls hit

- `newTestConfig(t)` names a new database on every call within one test, so a
  raw driver and a `mongo.Client` built from two calls looked at different
  databases. Build the config once.
- The raw mongo driver has no codec for `types.ID`; a filter on `_id` must use
  `bson.ObjectIDFromHex`, or it matches nothing silently. Assert
  `ModifiedCount`.
- `make proto` with the globally installed `protoc-gen-connect-go` rewrote
  every connect file to an older generator. Install the versions pinned in
  `make tools` into a scratch `GOBIN` and put it first on `PATH`.
- Mongo-backed tests hardcode `localhost:27017`; run them against a private
  container with `go test -overlay` that swaps the URI, without touching the
  tree.

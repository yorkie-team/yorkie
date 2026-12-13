# Bound the admin GetDocuments fan-out — Lessons

**Created**: 2026-12-14

## Findings

- `client.WatchStream` only hands back the attachment's channel; the server
  sees a watcher only for a document attached with `WithRealtimeSync`. A test
  that needs a watcher has to attach in realtime mode.
- The snapshot cache shows whether cluster `GetDocument` built a document:
  remove the entry, call, and check `Cache.Snapshot.Get`. Remove it again
  after a realtime attach, whose push-pull may build it on its own.
- `wrapcheck` flags `return err` from `errgroup.Group.Wait`; wrap it with
  `%w`. `ToConnectError` still finds the cluster `*connect.Error` or the
  `StatusError` in the chain, so the code the caller sees is unchanged.
- The key cap is a config value, unlike the `maxRevalidateKeys` constant,
  so the sentinel error carries no number and the limit is wrapped in.
- No design document described the GetDocuments fan-out or these settings,
  so none was updated.

## Self review

- Round 1 (two reviewers in parallel: correctness/tests, design/security/docs):
  no blocking findings. Fixed:
  - The key cap now applies only with the root or presences; without them
    the keys cost one database query and no cluster RPC.
  - Goroutines queued behind the limit return at once after the first error
    instead of calling the cluster with a canceled context.
  - `SetLimit` is skipped for a non-positive limit, so a `backend.Config`
    built without validation cannot block forever.
  - The presence subtest waits for the watcher with `assert.Eventually`
    instead of a fixed sleep.
- Kept as config rather than constants (unlike `maxRevalidateKeys`): the
  right concurrency depends on the node size, and the cap may be lowered
  once the Wafflebase caller sends smaller batches, both without a release.
- Known limitations: these RPCs still bypass the server-wide
  `MaxConcurrentClusterRPCs` semaphore, as before; the skip path also hides
  a build failure of an unwatched document; `GetChannels.channel_keys` has
  no cap either.

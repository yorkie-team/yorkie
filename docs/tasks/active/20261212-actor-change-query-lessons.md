# Actor change query: lessons

**Created**: 2026-12-12

- Compaction resets `server_seq` to 1 and bumps the epoch, so a seq-only
  bound check (`previous_seq < first_seq`) can never detect a compacted
  window. Both independent design reviewers caught this; anchors carry the
  epoch instead.
- `make proto` with a locally installed `protoc-gen-connect-go` older than
  the Makefile pin rewrote every `*.connect.go`. Run `make tools` (or install
  the pinned versions) before regenerating.

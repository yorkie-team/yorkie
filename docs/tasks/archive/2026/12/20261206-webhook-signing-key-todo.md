**Created**: 2026-12-06

# Sign webhooks with a per-project key (#2216)

The project secret key is both the admin API credential (`API-Key`, Admin
authority) and the HMAC key of the event webhook and, since #2417, the auth
webhook. Every receiver that verifies `X-Signature-256` therefore holds an
admin credential, and rotating the admin key cuts both webhooks off. Design:
`docs/design/webhook-signing-key.md`.

## Decisions (made by the maintainer, not reopened here)

1. Per-project `WebhookSigningKey` (`webhook_signing_key`, proto field 30),
   generated with `shortuuid.New()` like the secret key.
2. One key signs both event and auth webhooks.
3. Empty key → sign with `SecretKey`. `RotateProjectKeys` on such a project
   persists the old `SecretKey` as the signing key in the same update; it
   never touches a non-empty signing key.
4. New admin RPC `RotateWebhookSigningKey` (Admin, like `RotateProjectKeys`).
   No overlap header (follow-up).
5. Exposed wherever the secret key is, under the same `redactForRole` rule.
6. No header or format change, no timestamp.

## Plan

- [x] Design doc `docs/design/webhook-signing-key.md` + README index;
      update `admin-credentials.md` (non-goal, risks) and
      `cluster-service-auth.md` (`toWireProject` clears both keys)
- [x] `ProjectInfo.WebhookSigningKey` (bson), `NewProjectInfo`, `DeepCopy`,
      `ToProject`; `types.Project.WebhookSigningKey` + `SigningKey()`
      fallback; `WithoutSecretKey` clears both
- [x] proto `Project.webhook_signing_key = 30`, `RotateWebhookSigningKey`
      RPC; `make proto`; converters
- [x] Callers: `server/packs/pushpull.go`, `server/rpc/auth/webhook.go`
- [x] DB: `RotateProjectKeys` pins the old secret key when the signing key
      is empty (memory + mongo, atomic); new `RotateWebhookSigningKey`
- [x] `projects.RotateWebhookSigningKey` (CheckPermission Admin), admin
      server handler with project cache invalidation, Go admin client
- [x] `cluster/client.go` `toWireProject` clears the signing key too
- [x] Tests: selection (empty → secret, set → signing key), redaction for
      Member, memory DB rotation pinning, mongo client rotation pinning,
      the new RPC end to end in `TestAuthWebhookSignature` (integration)
- [x] CHANGELOG Unreleased entry
- [x] `make lint`, `make verify`, unit tests; self review (correctness, then
      security)

## Out of scope (follow-ups)

- Dashboard: show the key, rotate button; drop the webhook note from the
  secret key description
- Homepage docs (event-webhook, projects, security pages)
- Wafflebase receiver env `YORKIE_WEBHOOK_SIGNING_KEY`
- Overlap header for zero-downtime signing key rotation
- CLI `yorkie project` rotate subcommand (no rotate subcommand exists today)
- Auth webhook decision cache: keyed on public key + body; the signing key
  does not change a decision, so nothing to invalidate

---
title: webhook-signing-key
target-version: unreleased
---

# Webhook Signing Key

## Problem

Yorkie signs every event webhook request, and since #2417 every auth webhook
request, with `X-Signature-256: sha256=<hex HMAC-SHA256(body)>`
(`pkg/webhook/client.go`). The HMAC key was the project's secret key.

The secret key is also the whole credential of the project-scoped admin
procedures (`Authorization: API-Key <secretKey>`, ranked as `Admin`; see
`admin-credentials.md`). Two problems follow from using one value for both:

- **Over-delegation.** A receiver that only needs to verify signatures has to
  be configured with an admin credential. Anyone who can read the receiver's
  configuration, CI secrets or logs can call `UpdateDocument`,
  `RemoveDocumentByAdmin`, `CreateSchema` and the rest with Admin authority.
- **Coupled rotation.** Rotating the secret key, which is how an owner revokes
  a copy held by a demoted or removed admin, changes the webhook signature.
  Receivers reject the event webhook, and since #2417 the auth webhook answers
  401, so clients are refused outright until every receiver is updated.

### Goals

- Webhook receivers verify with a value that grants nothing on the admin API.
- Rotating the secret key does not change the webhook signature.
- Receivers already verifying with the secret key keep working through the
  upgrade with no action.
- No change to the header name, format or signed bytes.

### Non-Goals

- Overlap during signing key rotation (a second header carrying the next
  key's signature). A rotation is a cutover; it is a follow-up.
- A timestamp in the signature for replay protection. That changes the
  header format receivers parse.
- Asymmetric signatures. A receiver that could forge requests to itself is
  outside this threat model, and Yorkie has no storage for private keys.
- Separate keys for event and auth webhooks. #2417 signed both with one key
  so a receiver guards both endpoints with one verifier; that stays.

## Design

### The key

`ProjectInfo.WebhookSigningKey` (`webhook_signing_key` in MongoDB,
`Project.webhook_signing_key = 30` on the wire) holds the HMAC key.
`NewProjectInfo` generates it with `shortuuid.New()`, the same generator and
strength as the public and secret keys, so every new project starts with a
signing key distinct from its secret key.

Both senders read it through one method:

```go
// SigningKey returns the key that signs the project's webhook requests.
func (p *Project) SigningKey() string {
	if p.WebhookSigningKey != "" {
		return p.WebhookSigningKey
	}
	return p.SecretKey
}
```

`server/packs/pushpull.go` (event webhook) and `server/rpc/auth/webhook.go`
(auth webhook) both pass `SigningKey()` to the webhook client.

### Projects created before the key existed

There is no migration framework, so existing projects are not backfilled.
Their stored signing key is empty, and `SigningKey()` falls back to the secret
key: the signature does not change, and receivers keep working.

The first `RotateProjectKeys` on such a project pins the signature. In the
same write that replaces the public and secret keys, an empty
`webhook_signing_key` is set to the secret key being replaced. After that:

- the webhooks are still signed with the value receivers hold, so the
  rotation does not cut them off;
- that value no longer authenticates the admin API once every node has
  dropped its cached project, so receivers stop holding an admin credential
  without being touched. A node that missed the invalidation broadcast keeps
  accepting the old secret key until its cache entry expires; reporting and
  retrying that failure is a #2236 follow-up.

`RotateProjectKeys` never changes a signing key that is already set. On
MongoDB the pin is one `FindOneAndUpdate` with an update pipeline, whose
`$cond` reads the stored `secret_key` before the same stage replaces it, so
there is no read-then-write window. The memory backend does the same inside
its write transaction.

### Rotating the signing key

`AdminService.RotateWebhookSigningKey(id)` generates a new key and stores it,
touching nothing else. It checks the same permission as `RotateProjectKeys`
(`CheckPermission(..., Admin)`), takes a session token only (it is not in
`projectScopedMethods`, so a secret key cannot rotate the signing key out from
under receivers), and broadcasts a project cache invalidation so other nodes
stop signing with the old key. The local MongoDB client drops its own cached
project in the write. A failed broadcast is logged and the RPC still succeeds,
as for `RotateProjectKeys`; a node that missed it signs with the old key until
its cached project expires (`ProjectCacheTTL`). Reporting and retrying that
failure is a follow-up under #2236.

There is no overlap: receivers holding the old key reject new requests from
the rotation until they are given the new key. An event webhook request
queued before the rotation carries the key it was queued with, retries
included, so it still verifies against the old key until its retries end.
A receiver that already accepts only the new key rejects such a request with
401, which the sender does not retry, so that event is not delivered.
Requests sent between the rotation and the receiver's update are rejected the
same way, and accepting both keys afterwards cannot recover them. Without the
overlap header (a follow-up) a rotation always has this gap; a receiver that
cannot lose events has to stop webhook-producing traffic and let queued events
drain before rotating, and update the receiver before traffic resumes.

Rotating the secret key does not revoke the power to forge webhook requests:
the signing key survives `RotateProjectKeys`, and on a legacy project it is
the old secret key. An owner revoking a demoted admin's copies runs both
rotations.

The auth webhook decision cache is keyed on the public key and the request
body. A rotated signing key does not change any decision, so the cache is not
dropped.

### Exposure

The signing key is returned wherever the secret key is, under the same rule:
`Project.WithoutSecretKey`, which `redactForRole` applies for roles below
`Admin`, clears both. A `Member` sees neither. A signing key only lets its
holder forge webhook requests, so it could later be opened to members; this
change keeps one rule for both keys, since the people who configure webhook
receivers are the ones who already see the secret key. The cluster client clears both keys
before sending a project to another node (`toWireProject`).

### Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| A legacy project's receivers keep holding an admin credential until the owner rotates | Documented in the changelog; the dashboard can prompt for the rotation once it shows the signing key |
| Rotating the signing key cuts receivers off | Same as rotating the secret key used to be, but now an explicit, separate action; overlap header is a follow-up |
| A peer misses the cache invalidation after `RotateWebhookSigningKey` | It signs with the old key until its cached project expires; the failure is logged. Surfacing and retrying it is a #2236 follow-up |
| A client reads `SecretKey` to verify webhooks and breaks on new projects | Receivers must use `webhook_signing_key`; legacy projects keep working until rotated, and the changelog calls it out |
| An older node in a rolling upgrade signs with the secret key | An older node ignores the field and signs every project with its secret key. That breaks receivers of a project created mid-upgrade, and of any project whose keys are rotated mid-upgrade: after the pin, new nodes sign with the old secret key and older nodes with the new one. Complete the server rollout before rotating project keys or signing keys. For a project created during the rollout, either wait for it to complete or have the receiver accept both the project's secret key and its signing key until then; dual acceptance does not cover a rotation |

### Design Decisions

| Decision | Reason |
|----------|--------|
| A stored per-project key, not one derived from the secret key | A derived key changes the signature for every existing receiver and still rotates with the secret key |
| Fall back to the secret key when empty | Existing receivers keep working with no migration and no action |
| Pin on `RotateProjectKeys` | Rotation is what retires the old secret key as a credential (fully once every node has dropped its cached project), so it is the point where that value can become the signing key |
| One key for both webhooks | #2417's premise: one verifier on the receiver |
| Same redaction as the secret key | One rule for both keys; opening the signing key to members can be decided separately |

## Alternatives Considered

| Alternative | Why not |
|-------------|---------|
| HKDF-derive the signing key from the secret key | Changes every signature at once and keeps rotation coupled |
| Ed25519 signatures with published public keys | New header, key storage Yorkie lacks, receiver changes; protects against a threat outside this issue |
| Backfill every project's signing key at startup | Would change signatures under receivers that verify with the secret key |
| Document the risk only | Leaves the rotation coupling, which #2417 made fatal for the auth webhook |

## Tasks

Track execution plans in `docs/tasks/active/` as separate task documents.

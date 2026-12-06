---
title: admin-credentials
target-version: 0.7.25
---

# Admin API Credentials

## Problem

`AdminService` has two kinds of procedure. A user-scoped one reads the caller
out of the context (`users.From`) and answers about that user: `GetProject`,
`ListProjects`, `UpdateProject`. A project-scoped one reads the project
(`projects.From`) and answers about that project's documents, schemas and
channels: `ListDocuments`, `RemoveDocumentByAdmin`, `CreateSchema` and the rest.

Until now the project-scoped half accepted exactly one credential, the
project's secret key, sent as `Authorization: API-Key <secretKey>`. That key
names no user, so the procedures it reaches authorize on the project alone and
have no role to check. Meanwhile `GetProject` and `ListProjects` returned the
key to every user who could see the project, `member` included
(`api/converter/to_pb.go` copies `SecretKey` into the wire message).

The two facts compose into a privilege escalation: a `member` reads the key out
of a response it is entitled to make, then calls `RemoveDocumentByAdmin` with
the authority of the project's owner. Membership roles were decorative on this
surface.

### Goals

- The secret key reaches only callers whose project role already carries the
  authority the key grants.
- A `member` keeps the read-only project-scoped procedures it is entitled to.
- Every project-scoped procedure is gated on a role, whichever credential
  reached it.

### Non-Goals

- Revoking a key already copied. The key is a bearer credential; a copy
  outlives the role it was read under. Only `RotateProjectKeys` revokes it.
- Splitting the key's other meaning off (webhook signing). That is done
  separately in `webhook-signing-key.md`: webhooks are now signed with a key
  of their own, and rotating the secret key no longer changes their signature.
  Rotation is still left to the owner rather than run automatically, because
  every integration holding the key has to be updated with it. Rotating the
  secret key revokes admin API authority only: the signing key survives it
  (on a project created before the split, rotation turns the old secret key
  into the signing key). To revoke a copied key's power to forge webhook
  requests as well, the owner also runs `RotateWebhookSigningKey` and updates
  the receivers, which reject requests until they have the new key.

## Design

### Two credentials, one role check

A project-scoped procedure now accepts either credential:

| Credential | Header | Role it carries |
|------------|--------|-----------------|
| Project secret key | `Authorization: API-Key <secretKey>` | `Admin` (`secretKeyRole`) |
| Session token + project name | `Authorization: Bearer <token>` and `x-yorkie-project: <name>` | the caller's own role in that project |

Both are checked against one table, `projectScopedMethods`
(`server/rpc/interceptors/admin.go`), which maps every project-scoped procedure
to the least role that may call it. Reads are `Member`; anything that changes
documents, schemas or sessions is `Admin`.

The table lists the project-scoped side on purpose: a procedure added later is
user-scoped until it is listed, so it cannot silently inherit a scheme whose
scope it does not read.

The secret key ranks as `Admin` rather than as the project's owner because only
`Admin` and above may read it (below), so it can carry no more authority than
the role that handed it out.

A `Bearer` token without `x-yorkie-project` is still refused on a project-scoped
procedure (`ErrSchemeNotAllowed`): it populates no project scope, and the
handler would read one that was never set. A project the caller cannot see and
one that does not exist answer alike (`ErrProjectAccessDenied`), so the header
cannot be used to probe project names. A role string the server does not
recognize fails closed, because `MemberRole.IsAtLeast` answers false whenever
either role is outside the `Owner`/`Admin`/`Member` hierarchy; the same holds
for a procedure missing from `projectScopedMethods`, whose required role is
then empty.

### Redaction

`projects.CanReadSecretKey` is the single rule — a role of at least `Admin`,
which an unrecognized role never is — and `server/projects` applies it where
the role is resolved, not in the handlers, so every present and future caller
is covered:

- `ProjectAndRole` clears the key when the resolved role is below `Admin`.
  The webhook signing key is cleared with it (`Project.WithoutSecretKey`).
- `ListProjects` keeps it for owned projects (being in that list is the owner
  role) and reads the membership role back for member-sourced ones. A role that
  cannot be read is treated as no role: the key is redacted and the rest of the
  project still listed, so a membership revoked between the two queries does
  not fail the whole listing.

`CreateProject` (the caller is the owner), `UpdateProject` and
`RotateProjectKeys` (both already `CheckPermission(..., Admin)`) are unaffected.

### Role loss

Redaction decides who may *read* the key; it cannot decide who still holds a
copy. So every way of losing a role has to leave the owner able to see the loss
and rotate deliberately. Demotion and `RemoveMember` do: the membership row
changes or goes, and the member list shows it.

Account deletion (`DeleteAccount`, password-verified and reachable without a
session) did not. It removed the user document alone, and the `members` rows
naming that user survived. Those rows are keyed by user ID but only reachable
by username, so `members.Remove` could never delete one again
(`FindUserInfoByName` answers `ErrUserNotFound`), and `members.List` failed the
whole project listing on the missing user — the owner could not even see who
was left. `users.DeleteAccountByName` now sweeps the memberships, deletes the
user, and sweeps once more; none of it is one transaction, and sweeping first
leaves the recoverable state if the user deletion then fails.

The second sweep is for a concurrent `AcceptInvite`. `invites.Accept` upserts a
row keyed by user ID alone, so an accept overlapping the deletion can insert a
row after the first sweep — the same unreachable row, re-created by the user
being deleted. Once the user document is gone no later request can reach the
write, because the admin interceptor resolves the caller by username on every
call, so sweeping after the deletion removes it.

What the sweeps cannot see is an upsert already in flight when the second one
runs, so the member write checks the user itself. `UpsertMemberInfo` resolves
the user before and after its write: the check before refuses the ordinary
case, and the check after deletes the row it just wrote when the account went
in between. Mongo has no transaction spanning the two collections, but the two
checks and the second sweep cover each other — a row written before the user
document goes is swept, and one written after it fails its own re-check, since
that read necessarily follows the deletion. memdb serializes write
transactions, so the check before the write is enough there.

Invites are swept on the same schedule. An invite outlives the session that
created it and `invites.Accept` grants the invite's role without consulting its
creator, so a token created by the deleted account would keep handing out
`Admin` or `Member` on a user ID that no longer exists —
`DeleteInviteInfosByCreator` removes them alongside the memberships.

This drops the roles, not the key a role could have read. Rotation stays the
owner's deliberate act for the same reason it does after a demotion.

Deletion drops memberships, not owned projects — so an account that owns a
project is refused deletion outright (`users.ErrOwnedProjectExists`). A project
records its owner as a bare user ID (`authz.FindUserRole`), with no `members`
row, and nothing transfers or deletes it. Were the owner allowed to delete
itself, the project would keep an owner ID naming no user: rotation would fall
to whatever `Admin` member remains, and a project with none would have no
caller who can pass `CheckPermission(..., Admin)`, leaving its secret key
granting full project-scoped authority forever. Refusing keeps the account,
which can still be handed over; the lasting fix is ownership transfer or a
`DeleteProject`, neither of which exists yet.

### Client migration

This changes the wire contract for every client that authenticates
project-scoped calls with a key read from `GetProject`. Such a client must fall
back to its session when the key comes back empty:

```
if project.SecretKey != "" -> Authorization: API-Key <secretKey>
else                       -> Authorization: Bearer <session>
                              x-yorkie-project: <project.Name>
```

`admin.AuthInterceptor` (`admin/auth.go`) does this for the Go client. The
dashboard lives in a separate repository and needs the same change; until it
has one, a `member` signed into the dashboard sees its project pages fail,
because the key it used to receive is now empty. The header must also be
allowed through any proxy that filters request headers — the istio
`VirtualService` in `build/charts` lists it.

### Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| Non-Go clients break for `member` users the moment the server ships | Documented here and in the changelog as a breaking change; the Go client and the chart ship the fallback in the same change |
| A key copied before the change keeps full project authority | `RotateProjectKeys`; owners are told to run it after demoting or removing an admin |
| A demoted admin keeps the key | Same; automatic rotation was dropped because it cut the webhooks off, which the separate signing key (`webhook-signing-key.md`) has since removed. It stays manual because the integrations holding the key must be updated with it. It revokes admin API authority only; a demoted admin who read the signing key, or the secret key of a project that rotation then pinned as the signing key, can still forge webhook requests until the owner also runs `RotateWebhookSigningKey` (no overlap: receivers must be updated at once) |
| An admin self-deletes and keeps the key | `DeleteAccount` removes their memberships and the invites they created, so the owner sees the role loss and can rotate; the orphan row used to hide the whole member list |
| The project *owner* self-deletes and keeps the key | `DeleteAccount` refuses while the account owns a project, so no project is left with an owner ID naming no user. Handing the project over still needs ownership transfer or project deletion, neither of which exists |
| An invite the deleted admin created keeps granting roles | `DeleteInviteInfosByCreator` removes the account's invites on both sweeps; `invites.Accept` never consults the creator, so the token is the only thing to revoke |
| A procedure added later reads a scope its scheme never set | `projectScopedMethods` is opt-in; an unlisted procedure is user-scoped |

### Design Decisions

| Decision | Reason |
|----------|--------|
| Redact in `server/projects`, not in the handlers | The role is resolved there; a handler-level gate is one more thing each new caller must remember |
| Keep the protobuf field and empty the value | The generated `Project` message is shared with clients that still read it; removing the field is a wire break on top of a behavior break |
| The secret key ranks as `Admin`, not `Owner` | It is handed only to `Admin` and above, so it cannot carry more than that |
| `member` keeps the read procedures | Hiding the key alone would have taken `ListDocuments` from members too, which is not a privilege they were escalating |

## Alternatives Considered

| Alternative | Why not |
|-------------|---------|
| Rotate the keys whenever a membership changes | When this was decided the same key signed the event webhook, so rotation silently broke that integration; it still breaks every admin API integration without notice |
| Give every member its own project-scoped key | A second credential type to issue, store and revoke, for what the session token already proves |
| Leave the key visible and gate only the destructive procedures | The key is the credential; anything holding it can call whatever the key is allowed to call, including procedures added later |

## Tasks

Track execution plans in `docs/tasks/active/` as separate task documents.

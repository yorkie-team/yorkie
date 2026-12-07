**Created**: 2026-12-07

# Send a failed provider login back to the dashboard

A dashboard login through GitHub or an external provider that fails at the
callback leaves the browser on a plain-text error page (`invalid state`,
`Failed to sign in`), with no way back and no word of what to do. Some
failures were not logged at all, and a failed GitHub token exchange or user
request dropped its cause, so a callback canceled while waiting for GitHub
could not be told from a refused code. Design:
`docs/design/external-identity-login.md` (Providers).

## Plan

- [x] `AuthManager.failLogin`: 303 to `GitHubCallbackRedirectURL` with
      `login_error=<code>`, keeping the query of the URL; the old status and
      message when the URL is empty
- [x] Use it for every callback failure and for too many pending logins;
      log every callback failure (not the pending-login refusal, which anyone
      can trigger)
- [x] `githubProvider.Callback`: wrap the cause of a failed token exchange or
      user request, and refuse a non-2xx user response with its status
- [x] Tests: status assertions become `login_error` assertions; GitHub
      failure, kept query, fallback without a dashboard (no details in the
      body), refused user request keeps its status
- [x] Design doc and CHANGELOG
- [x] Dashboard (separate repository): read `login_error` on the login page

## Out of scope

- The OAuth callback URL scheme of a deployment. A callback configured with
  `http://` is upgraded by Chrome, which drops the upgraded request after
  about 3 seconds; a slow token exchange then never reaches this redirect.
  That is a deployment setting, not a server change.

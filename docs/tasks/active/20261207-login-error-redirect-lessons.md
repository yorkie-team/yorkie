**Created**: 2026-12-07

# Lessons: send a failed provider login back to the dashboard

## Notes

- The dashboard root redirects to `/login` and used to drop the query, so the
  dashboard has to keep the query there before it can show `login_error`.
  A server with this change and an older dashboard shows the login page with
  no message: release the dashboard first or together.
- The redirect only helps when the browser is still waiting. With an
  `http://` callback, Chrome's HTTPS upgrade gives up after about 3 seconds
  and falls back to HTTP; the server's answer is thrown away and the user
  sees Chrome's insecure-connection warning instead.

## Self review

One pass over the branch diff (correctness, removed behavior, callers,
CLAUDE.md rules). No blocking findings. Fixed from it:

- The GitHub user request ignored its status, so a 401/403 error body
  decoded into an empty login and was logged as `invalid user info`. It now
  fails with the status.
- The pending-login refusal was logged per request; anyone can reach it, so
  the line is dropped.
- The fallback test now checks that the plain error keeps provider details
  out of the body, which the redirect tests no longer cover.
- Design doc and this task pair were missing.

Non-blocking, left as known limitations:

- An older dashboard drops `login_error` (see Notes).

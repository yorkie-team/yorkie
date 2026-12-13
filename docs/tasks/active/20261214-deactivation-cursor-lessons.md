# Lessons: advance the deactivation cursor past pages without candidates

**Created**: 2026-12-14

- An empty result after an in-process filter is not the same as an empty
  page. Any cursor loop that filters after the query must decide the wrap
  from the page, not from the filtered list.
- The two DB backends disagree on the cursor for an empty page: MongoDB
  returns `ZeroID`, the memory DB returns the input cursor. Tests against
  only one backend would have hidden either half of the contract.
- Making a client stale without faking `time.Now` during activation: a
  project with a `1ms` threshold. Patching `time.Now` would also move the
  ObjectID timestamp and reorder the clients the cursor walks.
- The integration file is `amd64` only, so `go test -tags integration` on
  arm64 silently skips it. Check the `--- PASS` lines, not just `ok`.

## Self review

- Round 1 (correctness/tests): no blocking findings. Fixed: the integration
  subtest slept 1s for a MongoDB clock skew that does not exist
  (`ActivateClient` stamps `updated_at` in Go); now 10ms. Known limitation,
  pre-existing: a `FindProjectInfoByID` error for one client keeps the
  cursor on that page every cycle; left for a follow-up issue.

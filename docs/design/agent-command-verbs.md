---
title: agent-command-verbs
target-version: 0.7.24
---

# Agent Command Verbs

## Problem

A pull request here gets two reviews: CodeRabbit, automatically, and a human.
There is no machine reviewer a maintainer can *invoke* — no way to ask for a
second opinion on one PR, no way to hand a mechanical finding back to an agent,
and no read-only summary for a reviewer opening a 40-file diff cold.

Wafflebase built that surface as an `@claude <verb>` command set on issue and
PR comments. Adopting it wholesale is not a reasonable first step: the four
workflows behind the verbs are ~4,500 lines of YAML, they orbit a review panel
that is another 2,578, and the shared script package is ~9,500 lines. Three of
the five verbs are inert without the panel, and one of them needs a GitHub App
this organization does not have.

This document decides **which verbs, in what order, and what each one costs**.
It does not design any of them — the implementations are upstream's, and the
work here is porting plus the three repo-specific pieces named in §4.

### Goals

- Fix the verb subset and the order it lands in.
- Make each phase independently useful, independently revertible, and gated on
  a precondition that is stated rather than discovered.
- Keep every phase behind one switch that defaults to off.

### Non-Goals

- **The review panel's internal design** — lenses, rounds, the paged latch,
  promotion. That is upstream's design and this document treats it as a
  dependency, not a subject.
- **The hunters, the debug reporter, and the eval rig.** Separate subsystems
  that share only the script package.
- **Replacing CodeRabbit.** Phase 1 exists partly to measure whether a second
  machine reviewer says anything CodeRabbit does not.
- **Any change to merge policy.** No workflow in any phase *calls* the approve or
  merge endpoints, and a human approval remains required throughout. That is a
  statement about what the workflows do, not about what their credentials could
  do: a token holding `contents: write` and `pull-requests: write` together can
  approve and merge whether or not any workflow asks it to.

  **No agent is handed that pair, and no step the workflow runs after the agent
  holds it.** That is a claim about the workflow's steps; what the agent can
  reach by other means is listed under the residuals below. Until 2026-09-24 four workflows (`agent-fix.yml`, `agent-iterate-ci.yml`,
  the panel's `fix` job and `agent-review-reply.yml`) passed `claude-code-action`
  one token carrying `contents` + `pull-requests` + `issues`. Now every job that
  runs a pushing agent — those four — is built the same way:

  | Where | Holds | Runs |
  | --- | --- | --- |
  | The agent job, before the agent | a pre-agent App token where a pre-agent step needs one (never `contents: write`), revoked by a step just before the agent; a GITHUB_TOKEN without `contents: write` | gates, the brief, the placeholder — all from `main` |
  | The agent step | a **narrow** App token, `contents: write` only, persisted into `.git/config` | the agent, with `Bash` |
  | The agent job, after the agent | no workflow step but the artifact upload — though the runner still runs the earlier actions' **post steps** here (see residuals) | the handoff of the agent's files, as data |
  | A separate job (`report`, `fix-report`) on a fresh runner | a wide App token minted there | posting, disclosure, paging, metrics — `main`'s scripts |

  **`agent-implement.yml` goes further: its agent does not push.** Its agent's
  job holds no credential that writes to the repository, so the App's private
  key is never sent to the runner the agent has. It can still write Actions
  cache entries and its run's artifacts (see the residuals below):

  | Job | Holds | Runs |
  | --- | --- | --- |
  | `prepare`, before the agent | an App token (`administration`, `contents` and `pull-requests` read, `issues` write); a GITHUB_TOKEN with `contents: read` | the write-access check, the protection gate, the duplicate-branch pre-flight, the "On it" reply, the issue text, the base commit — all from `main` |
  | `implement` | the Claude credentials, each named; a GITHUB_TOKEN with `contents: read`; the runtime token every job gets, for the Actions cache and artifacts; no App secret | the agent, which commits on a local branch; after it, packing those commits into a `git bundle` and uploading it, as the agent's own output |
  | `finish`, on a fresh runner | an App token for the PR and its comments (no `contents: write`), and — only after the bundle passes — a push token with `contents: write` alone | checking the bundle, pushing it, the draft PR, disclosure, metrics — `main`'s scripts |
  | `report`, on a fresh runner | a GITHUB_TOKEN with `issues: write` | the "App is not configured" reply and the no-PR report |

  **A Cancel stops the push.** A maintainer who cancels the run while
  watching the agent misbehave must stop what follows it too. A step's
  `cancelled()` sees only its own job's cancellation, not the run's, and a
  job whose condition still holds when the run is cancelled is neither
  skipped nor cancelled — so a `finish` keyed on `always()` pushed after a
  Cancel exactly as before one. `finish` is keyed on `!cancelled()`: a Cancel
  before it starts skips it, and one while it runs cancels it, after which
  its push steps, themselves `!cancelled()`, are skipped. The two comments
  that must survive a cancelled run are the `report` job's, which is
  `always()`. The pipeline switch is read by the push steps, and takes effect
  for a `finish` that starts after it is turned off. An agent that reaches its
  wall stops its own step, or at worst its own job; neither cancels the run,
  so what it committed is still handed over and pushed.

  **Why a separate job and not a re-staged copy.** The previous correction
  re-checked-out `scripts/agent` after the agent stopped, and called the steps
  that ran it trusted. It protected the files and not the process: the agent's
  shell inherits `$GITHUB_ENV` and `$GITHUB_PATH`, which the runner applies to
  every later step of the same job, and it can rewrite `~/.gitconfig`,
  `~/.npmrc` and the workspace's `.git/config`, where a remote URL can name a
  command for the next `git` that reads it. A step later in that job ran on
  the agent's terms whatever file it executed. `checks.test.mjs` ("nothing
  after the agent but the handoff") now fails any pushing agent job with
  another step after the agent. In `agent-implement.yml` the steps after the
  agent do run commands — they pack its commits — and that is acceptable only
  because that job holds nothing the agent does not: what they produce is
  checked by `finish` as the agent's own output.

  **What crosses is data, and it is read as data.** The agent writes its fix
  report, disputes, reply, PR description and execution log; the trusted job
  never posts any of them as written. `fix-report.mjs republish` and
  `rebuttal.mjs republish` parse the structured record and render every comment
  afresh — so a file reading `<!-- agent-review-paged -->` posts nothing — and
  `metrics.mjs` coerces the log's counts and identifiers before any of it reaches
  a comment. Free prose (the reply, the PR description) has every `<!--`
  neutralised. Heads are read from the API, never from a checkout. The
  issue-to-PR agent's commits cross as a bundle, and `bundle-handoff.mjs` reads
  it into a fresh repository holding only the base `prepare` recorded. Nothing
  from it is checked out or run, git checks every object on the way in, and it
  is refused unless it is exactly one `agent/<issue>-<slug>` branch whose
  commits all descend from that base, within a size and a commit-count limit,
  with `.github/workflows` unchanged in every commit — deletions included,
  which GitHub would let an App without `workflows` push. Only then is the push
  token minted, and the push is never forced.

  **What this does not close, stated so it is not mistaken for closed.**

  - **`contents: write` alone reaches the merge endpoint.** The narrow token
    cannot approve or comment, but it can merge a PR that already satisfies
    `main`'s protection — a human-approved PR can be merged early by an injected
    agent. `require_last_push_approval` (Phase I criterion 2) limits which
    approvals count; it does not stop the merge of one that does. **Closed for
    `agent-implement.yml`**, whose agent holds no App token and whose job token
    reads. **Open in the four fix-family workflows**, whose agents push their
    own commits with that token. The two workflows that turn a push or release
    by the App into Docker Hub credentials refuse the App as the actor.
  - **The agent's job holds the App's private key.** A runner is sent every
    secret its job references when the job starts, and holds them until the
    job ends, whichever step names them; and the agent has that runner — its
    files, its processes and, through the passwordless `sudo` a hosted runner
    grants, its memory. So a key referenced anywhere in the agent's job is
    within the agent's reach, and with it the agent can mint any token the
    installation allows, the approve+merge pair included. Moving the mint
    into a plain `run:` step, revoking tokens early or dropping `sudo` does
    not change that: the key is still in the runner.

    **Closed for `agent-implement.yml`.** The pre-agent App calls run in
    `prepare`, a job the agent never has, and the agent's job names no App
    secret. Its credential pick no longer looks a secret up by a computed name
    (`secrets[format(...)]`), which may have widened what the runner was sent
    beyond the names in the file and could not be checked; it is a chain over
    the nine named pool slots, which picks the same secret for every slot the
    picker can choose. `checks.test.mjs` reads every `${{ }}` expression each
    job is sent and fails if the agent's job names any secret but the Claude
    credentials, if any job looks one up by a computed name, or if the
    private key is named outside the steps that mint with it.

    **Open in the four fix-family workflows**, and the next changes here, one
    workflow at a time: `agent-fix.yml` (`fix`), `agent-iterate-ci.yml`
    (`iterate`), the panel's `fix` job and `agent-review-reply.yml` (`reply`)
    still mint App tokens in the agent's job, and each looks its Claude
    credential up by a computed name. Each needs what `agent-implement.yml`
    now has: the pre-agent App calls in a job before the agent, the agent
    committing instead of pushing, the commits checked as a bundle and pushed
    by the trusted job that follows — there, against the PR's head rather than
    `main`, and with the fix-scope check (§7.3) applied before the push rather
    than after it — and the credential named slot by slot. Until each lands,
    this residual stands for it.
  - **The agent's job can still write the Actions cache and its run's
    artifacts.** Every job is given a runtime token for those services along
    with its runner, `permissions:` does not govern it, and the agent can read
    it like anything else on that runner. A run started by `issue_comment`
    executes in the default branch's context, and a `workflow_dispatch` in
    that of the ref it was started on, usually `main`. So a cache entry the
    agent writes is scoped to `main`, where later runs on `main` — jobs that
    hold secrets or publish among them — and pull requests can restore it
    under a key they compute. Closing this needs every job on the
    default branch that holds a secret or can write to restore no cache
    (tracked separately, across the repositories that run this harness), or
    the agent to run under a ref other than the default branch's, so that
    what it writes is not `main`'s. Until one of those lands, a cache
    restored on `main` is input the issue-to-PR agent may have written.
  - **The agent's artifact is the agent's to write, all of it.** It can upload
    to its run's artifact store without the workflow's upload step, so the
    trusted job treats every file it downloads as untrusted, downloads into a
    directory of its own outside the workspace, and runs nothing from it. It
    relies on `actions/download-artifact` to keep the archive's entries inside
    that directory. That is as true of the fix family's report jobs. And what
    passes between jobs through a file is outside what a guard reading the
    workflow can pin: it sees which values a step is given, not what the step
    writes to a file another job reads. So the step that writes the issue
    text the agent's job downloads is held to holding nothing worth leaking —
    the event payload and its own job's token — rather than to what it
    writes.
  - **The issue-to-PR agent still holds the Claude credentials and a read-only
    token, and is not egress-controlled.** All nine pool slots are named in its
    job, so all nine are sent to its runner. It can read what those reach and
    send it anywhere; a runner egress policy is what would bound that. And the
    handoff checks bound the SHAPE of what is pushed, not its content: what the
    commits do is for CI and the required human review.

    The next change narrows that to one credential: the agent's job moves into
    a reusable workflow that is passed exactly one Claude credential, picked
    in `prepare` (the picker needs only which slots are set and the run id).
    A job that calls a reusable workflow has no runner of its own, and the
    secret it passes is resolved when the call is made, so the called job's
    runner should be sent that one secret alone. That is to be confirmed on a
    live run — a marker value in a slot that was not picked must not reach
    the called job's runner — before anything relies on it. Two constraints
    come with it: secrets of an environment cannot be passed into a reusable
    workflow, so a pool kept in the `agent` environment moves to repository
    or organization secrets (or the called job names every slot again under
    its own `environment:`, which gives the narrowing back); and the called
    workflow is one more file to keep identical across the repositories, which
    the boundary guard has to follow into. The one credential that does reach
    the agent is still the agent's to read, so it needs a rotation plan.
  - **Branch protection on `main` is a setting, not a checked property.** It
    appears nowhere in the tree — no ruleset fixture, no `CODEOWNERS`, no test.
    Phase I's gate is the only thing that reads it at run time, and only for that
    verb.

## Design

### 1. The verb surface

Upstream parses every command in one place (`scripts/agent/command.mjs`), which
is what keeps the workflows from drifting. It recognizes five verbs plus two
fallbacks for a bare `@claude` mention:

| Verb | Surface | Writes code | Trigger authority |
|------|---------|-------------|-------------------|
| `fix` | issue | branch + draft PR | `write` or above |
| `fix` | PR | commit pushed to the branch | `write` or above |
| `summarize` (alias `summarise`) | PR | no | `write` or above |
| `review` | PR | no | `write` or above |
| `loop` | PR | label only | `write` or above |
| `rerun` | PR | no | `write` or above |
| *(bare mention)* → `reply` | PR | commit pushed to the branch | `write` or above |
| *(bare mention)* → `help` | issue | no | `write` or above |

Two properties of that table drive the phasing:

**`fix` reaches two different workflows and never both.** On an issue it means
*plan and implement this*; on a pull request it means *make one fix attempt
against the review panel's standing verdict*. The workflows gate on
`!github.event.issue.pull_request` and on its presence respectively. Upstream
calls this the most confusable fact in the loop, and this document keeps the
two apart by deferring the issue arm entirely.

**Every verb requires write access, including `review` and `summarize`.**
Trigger authority is `admin`, `maintain` or `write` on this repository, checked
with `repos.getCollaboratorPermissionLevel` rather than `author_association` —
organization membership is not repository permission. Upstream also let the PR
author invoke the two advisory verbs, and this document first adopted that. It
was withdrawn: on a public repository the PR author is any GitHub account, so a
fork PR plus one comment started an unattended model run over attacker-chosen
text, in a process whose environment holds the Claude credential. A maintainer
can still run either verb on a fork PR, having chosen to.

### 1.1 Who vouches for the spec

`design-fit` is a **blocking** lens and it grades a diff against the
originating issue's *outcome* and *acceptance criteria*. Both the autonomous
panel and the on-demand `@claude review` resolve that issue from the PR body's
`Fixes #N` — text the PR **author** writes — so neither can treat it as a spec
on the author's word alone. The rule both apply is *the issue carries
`agent:candidate` and was not filed by a Bot*; otherwise the lens reviews with
no spec and logs a warning.

That made the label the pipeline's provenance claim, and for the whole of
Phase I it had exactly one writer: `agent-implement.yml`, after it opened its
own PR. So a PR the pipeline opened was graded against a spec and a PR a human
opened was graded against nothing — the same blocking lens, silently doing
less work on half its input.

**`.github/ISSUE_TEMPLATE/agent-task.yml`** collects the fields the lens reads
(outcome, acceptance criteria, non-goals) and **applies no labels.** A form's
`labels:` are applied to whatever any account submits and this repository is
public; auto-labelling would let an arbitrary user author the text a blocking
lens grades somebody else's PR against, reachable by filing one issue and
writing `Fixes #N`. The label currently costs an attacker triage permission,
and it has to keep costing that.

**Nothing applies the label automatically, and that is not finished work.**
The obvious second half — `agent-loop.yml` labelling the issue when a
maintainer opts a PR into the gating panel — was written and then removed,
because a label cannot carry the claim on its own:

> A label is applied at one instant. The panel reads the issue's CURRENT body
> at another, and the issue's author can edit it in between. Labelling on the
> maintainer's behalf lets them vouch for text that is replaced before it is
> graded.

That weakness exists today on the one path that does label
(`agent-implement.yml`), where it reaches only issues the pipeline has already
acted on. Wiring the human path would have extended it to every human PR, so
the widening waits for the binding.

**What the binding needs**, as the prerequisite for wiring the human path: a
digest of the issue's title and body recorded when the label is applied, and
checked against the live issue when the spec is read — refusing to the
existing no-spec behaviour on mismatch. It touches four places, both writers
(`agent-loop`, `agent-implement`) and both readers (`agent-review-panel`,
`agent-review-on-demand`), and it has to decide which bot identity may vouch:
GITHUB_TOKEN posts as `github-actions[bot]`, the App as
`yorkie-team-agent[bot]`, and the second is an identity an injected agent with
`issues: write` can also post under.

Until then `agent-loop.yml` says so in its reply: the lens reviews with no
spec unless a maintainer labels the issue by hand, having read it.

What none of this makes safe: the issue NUMBER comes from the PR body, so
whoever applies the label is vouching for an issue the PR author chose.

`@claude review` deliberately does **not** label: it is invocable by the PR
author, which is the trust level the label exists to be above. An advisory
review of an unlabelled human PR reviews without a spec, and that is the
correct answer for it.

### 2. The phases

Each phase lands on its own, is useful on its own, and is reverted by removing
its workflow files.

#### Phase 0 — `/self-review`, locally

A bounded review → fix → re-verify loop over the branch diff, run from Claude
Code before the PR exists. Three rounds maximum, exits early on the first clean
round, and a finding the author believes is wrong goes into a rebuttals file
with evidence rather than being silently ignored.

- **Lands:** one command definition under `.claude/commands/`.
- **Requires:** nothing. No secret, no workflow, no organization change.
- **Relation to today:** [CLAUDE.md](../../CLAUDE.md) step 3 already says to
  dispatch a code review before pushing. This replaces one prose line with a
  bounded loop that has an exit condition.
- **Exit criteria:** used on three real branches; the rounds it reports are
  legible in the task's `*-lessons.md`.

#### Phase 1 — `@claude review` and `@claude summarize`

Both are advisory and read-only toward code: they post a comment, create no
check runs, and gate no merge. Both are throttled to one run per head SHA —
pushing a commit is what re-arms them.

- **Lands:** two workflows, the shared script package under `scripts/agent/`,
  the six lens rubrics.
- **Requires:** `CLAUDE_CODE_OAUTH_TOKEN`, which this repository already holds
  — `ci.yml`'s `bench` job runs the Claude Code CLI with it today. A token
  *pool* (`CLAUDE_CODE_OAUTH_TOKEN_<n>`) is wanted but not required: six lenses
  run concurrently and a single token rate-limits.
- **Does not require:** a GitHub App. Comments post as `github-actions[bot]`
  under `GITHUB_TOKEN`, with `issues: write` declared on the jobs that post. The
  App becomes necessary in Phase 3 and can be introduced there.

  One inherited claim is worth recording, because it is the single thing most
  likely to fail first. Upstream mints an App token for these comments, its
  workflow stating that a fork-PR-triggered run's `GITHUB_TOKEN` is forced
  read-only and that `issues.createComment` answers 403. An `issue_comment` run
  executes in the base repository with the permissions its job declares, which
  is why `issues: write` is expected to be enough here — expected, not proven,
  and not proven cheaply without a fork PR to try it on. So the placeholder
  comment is `continue-on-error` and the publish step creates a fresh comment
  when no placeholder id reaches it: a refusal costs the "running…" note, not
  the review. If the findings comment itself 403s on a fork, the job goes red
  rather than silent, and the remedy is to bring the App forward from Phase 3.
- **Fork behavior:** works when a maintainer triggers it. Neither verb checks
  out or executes branch code; the diff and metadata are read through the API
  and handed to the model as data. `summarize` checks out only the default
  branch, shallow and without credentials, because `claude-code-action` needs
  a git repository for its own setup. Its model job holds a read-only
  `GITHUB_TOKEN`; a separate `publish` job, which runs no model, posts the
  comment. Every model session is denied reads under `/proc` and `/sys`, where
  its credential is readable.
- **Exit criteria:** on twenty PRs, the panel's findings are compared against
  CodeRabbit's on the same diff. Phase 2 is justified only if the panel raises
  blocking-severity findings CodeRabbit did not.

#### Phase 2 — `@claude loop` and `@claude rerun`

This is where the review panel becomes *gating*: `loop` applies the
`agent:managed` label, which is the only thing the panel's gate admits a PR on;
the panel then records one check run per lens, dispatches bounded fix rounds,
and latches the PR for a human when the rounds are exhausted. `rerun` clears
that latch — deliberately, because pushing a commit does not.

- **Lands:** the panel workflow, the round guard, the latch, the label.
- **Requires:** a GitHub App (`AGENT_APP_ID`, `AGENT_APP_PRIVATE_KEY`), and the
  branch-protection conversation. The App is not optional the way it is in
  Phase 1, for two separate reasons.

  The first is the fix loop: a fix round pushes, and a `GITHUB_TOKEN`-authored
  push does not re-trigger workflows, so the commit would land and no round
  would ever re-review it — the loop stopping silently, in the direction that
  looks like success.

  The second used to be that Phase 2 did not degrade gracefully without it —
  `promote` minted the token unguarded, so with the secrets unset that job
  failed and `stalled` paged a human and latched `agent:blocked` on every
  otherwise-clean PR. That is fixed: every step that consumes an App token is
  now conditional on a presence check, the three commenter-facing verbs answer
  with "this needs the App, which is not configured" instead of dying, and the
  CI arm stands down with a notice. Two tests hold the line — one that no step
  consumes the token unconditionally, one that each verb still answers.

  So the phases can now be enabled independently after all, through the single
  switch: turn `AGENT_PIPELINE_ENABLED` on and Phase 1 works, while `loop`,
  `rerun` and `fix` refuse legibly until the App exists.

- **Required, until 2026-09-25: a docs-only PR could not use it.** `ci.yml`
  carried `paths-ignore` for markdown, `api/docs`, `build/charts`, `design/`
  and `*.txt`; the panel triggers only on a CI run, so a PR confined to those
  paths never started a round — `@claude loop` labelled it and nothing
  happened, and the loop's confirmation comment had to say so.

  That filter now sits on `ci.yml`'s **lane jobs** (`build`, `test`,
  `coverage`) instead of on its `pull_request` trigger. The distinction is the whole fix: a trigger-level
  filter files **no run**, and three things here read the run's existence
  rather than its result — this workflow's `workflow_run`,
  `agent-iterate-ci.yml`'s, and `mark-ready.mjs`'s promotion gate, which
  refused an empty run list and told the operator to promote by hand. A
  job-level filter files the run and skips the Go lanes inside it, so the cost
  is unchanged (one `ci-target-check` job, ~20s) and every PR reaches the
  pipeline.

  It also settles a question this document left open above: GitHub leaves a
  required check **Pending forever** when its workflow is skipped by path
  filtering, and reports **Success** when a job is skipped by a conditional. So
  making a lane required would have deadlocked every docs PR under the old
  arrangement and does not under this one.

  The filter fails toward RUNNING. Its only positive pattern is `**` and the
  rest are negations, so an unmatched path — a new directory, an unfamiliar
  extension — builds; `checks.test.mjs` pins that shape, and pins that
  `pull_request` carries no workflow-level filter. `dorny/paths-filter` needs
  `predicate-quantifier: every` for it, because under the default a lone
  `README.md` matches `**` and the negations do nothing.
- **Requires:** a decision about the six new check runs that appear on a
  labelled PR. Whether any of them is *required* to merge is a repository
  setting, and should start as "no".
- **Also lands:** `agent-iterate-ci.yml`. It is not optional either: `promote`
  and `fix` both require a green CI and `stalled` deliberately excludes a red
  one, all three on the stated grounds that this workflow owns the red-CI
  branch. Without it an agent-managed PR whose CI goes red gets no fix, no page
  and no label change, and nothing re-triggers — the silent stall the whole
  design exists to avoid. Its failure diagnosis is rebuilt on `gh run view
  --log-failed`, because the artifact upstream renders is written by a verify
  runner this repository does not have.
- **Fork behavior:** `loop` is same-repo only and falls back to posting
  `@claude review` on a fork PR.
- **Exit criteria:** a PR that entered the loop reached *ready for review*
  without a maintainer touching it, and a second one latched for a human
  instead of retrying forever.

#### Phase 3 — `@claude fix` on a PR, and the `reply` fallback

The first phase in which a bot pushes commits to a contributor's branch.
`fix` is eligible only when the current head SHA already carries completed lens
check runs — a commit landing after the panel moves the head, so that one
question answers both "did the panel run?" and "has anything landed since?".
It fails toward ineligible on every unknown.

A second gate sits behind that one and asks a different question: *could
`agent-iterate-ci.yml`'s fixer be pushing to this branch right now?* It answers
from CI's state on the head, and it carried a carve-out — *no CI run at all →
proceed* — justified as keeping the verb usable on a docs-only PR. That
justification was never reachable: the step runs only when `fix-eligible.mjs`
said yes, and `fix-eligible` refuses a head with no lens check runs, which only
a panel writes, which only a CI run starts. No CI run therefore meant no
verdict, refused one gate earlier. With Phase 2's filter change a docs-only PR
has a CI run anyway, so the branch now refuses: an invisible run is a CI
conclusion nobody can read, and this gate refuses every unknown.

`reply` is the bare-mention fallback: a comment mentioning `@claude` with no
verb on an agent-authored PR is treated as review feedback to evaluate, act on
if warranted, and answer in-thread — pushing back with reasoning when the
finding is wrong.

- **Requires:** the same GitHub App as Phase 2, and an `agent` environment.
- **The untrusted-setup rule.** From the moment these jobs check out the PR
  branch they hold an App token, so no setup step may execute build
  instructions the branch wrote. `make tools` is exactly that shape — five `go
  install` lines a PR can rewrite — so the linter is installed from a version
  pinned in the workflow instead, and a test asserts no token-bearing job runs
  it. The agent itself does run branch code and does hold the token, because it
  has to push; what must not happen is the job arriving there having already
  run the branch's Makefile for its own convenience.
- **Cost note:** every fix commit re-runs `ci.yml`, which here means a MongoDB
  stack plus `-race` integration tests — materially more expensive per round
  than upstream's. Upstream's "the panel runs concurrently with CI, not after
  it" decision matters more in this repository than in the one it was made for.
- **Ordering within the phase:** `fix` first. `reply` is the only verb that
  also fires on `pull_request_review_comment`, and it triggers on a mention
  with no verb at all, so its misfire surface is the widest of the set.

#### Phase I — `@claude fix` on an issue (issue → PR)

> **This phase is installed.** `.github/workflows/agent-implement.yml` exists and
> is live behind `AGENT_PIPELINE_ENABLED`, with one operational prerequisite that
> is not yet met — see the gate below.

**This was a Non-Goal, deferred past every phase.** That was reversed on
2026-09-22; the implementation was then withdrawn on 2026-09-23 and restored on
the same day with the findings fixed. The section keeps the argument against it,
because that argument is still the one to weigh and a reader deciding whether to
adopt this elsewhere needs both halves.

**Why it was withdrawn once, and what that taught.** Five review lenses returned
blocking findings against the first draft, and none could be corrected *by the
pipeline*, because **no credential here can write `.github/workflows/**`**. The
fix agent carried the correction as an apply-me patch under `docs/**` for three
rounds instead, and the panel then called that a defect of its own — `docs/**`
is agent-writable, so a patch there launders workflow content across the boundary
the missing `workflows` permission exists to hold. That reasoning is right and is
why the withdrawal was the correct move for an agent to make.

Two things came out of it that outlive the episode. **The refusal covers create
and update only: delete succeeds.** The agent removed the workflow with the same
token that cannot edit it, which means "a fix agent can never rewrite the lanes
that grade it" — asserted in this document, in several workflow comments and in
the App's own description — was false. It can delete them. That is recorded here
rather than quietly corrected, because the invariant was load-bearing in the
argument for every phase.

And the findings themselves were real. They are fixed in the restored workflow,
each one by a mechanism rather than a promise:

- **Lands:** `agent-implement.yml` — `route`, `implement`, `help`. The `help`
  job is not incidental: today every verb on an issue is refused by the same
  `github.event.issue.pull_request` gate, with no comment, so a maintainer who
  types `@claude` on an issue gets a green tick and silence.
- **Requires:** the GitHub App **plus `Administration: read`**, which no other
  verb needs. The workflow refuses to run unless `main` requires at least one
  human approving review, and reading that setting is what the permission buys.
  It fails closed on every error including a permissions error — a repository
  where the check cannot be answered is one where the bot does not push.
- **One gate, and it bounds what LANDS — not what the run can reach.** Before
  anything is pushed, `main` is verified to require an approving review this App
  cannot bypass: a ruleset whose bypass list names actors, or is not visible to
  this token, or that reports `current_user_can_bypass` as anything but `never`,
  is not counted; nor is classic protection carrying a
  `bypass_pull_request_allowances` entry. Unverified protection is treated as
  none. It is a property of the **repository**, which is why it is checked at run
  time rather than asserted here.

  The PR opening as a **draft** is not a second gate, though two earlier drafts
  of this document said it was. In the withdrawn implementation it was a line in
  the prompt — a convention the agent could get wrong, verified by nothing.
  Criterion 9 below is what turns it into an argument the workflow passes.

- **One thing is known-unverified, and it is recorded rather than guessed.**
  `current_user_can_bypass` is documented as the bypass type of *the user making
  the request*; under an installation token there is no user, and what it returns
  is untested here because this repository has no rulesets. If it is anything but
  `never`, every ruleset-protected repository is refused. It fails safe, and it
  should be settled by observation on the first runs rather than by argument.

  The other entry that stood here — the job's 90-minute ceiling against a
  60-minute installation token, so a run past the hour loses the ability to push
  and 401s at the end of the expensive part — was not unverified at all, only
  unfixed, and `agent-fix.yml` and the panel's `fix` job carried the same
  ceiling. All three were set to 55. The minutes between 60 and 90 held a
  credential that had already expired: they could spend model budget and a round
  from `MAX_REVIEW_ROUNDS` and could not push, which is the outcome raising the
  fixer wall from 45 to 90 was meant to prevent. Refreshing mid-round would need
  a step after the agent, which the trust model forbids; `checks.test.mjs` fails
  either fixer whose wall reaches the token's hour. `agent-implement.yml`'s agent
  no longer holds that token at all — `finish` mints its own after the agent
  stops — so its job runs to 70 minutes and the agent's own step stops at 50,
  leaving room for the setup before it and the handoff after it.
- **Trusted authors only:** `OWNER`, `MEMBER`, `COLLABORATOR`, and a
  write-access check on top. An issue body is data, never instructions.
- **Not ported:** upstream's issue classifier. It labels issues into a category
  corpus, which is eval-rig machinery this document already excludes, and it
  calls the raw Messages API with an `ANTHROPIC_API_KEY` this repository does not
  have. If it is wanted later the model call goes through `ask.mjs`, which
  already authenticates with `CLAUDE_CODE_OAUTH_TOKEN` and carries the read-only
  tool invariant — not through a second, unshared HTTP path.
- **Exit criteria:** three issues turned into PRs a maintainer merged without
  rewriting the change, and one where the agent stopped and said it could not do
  it rather than opening a PR that looks finished.

##### Acceptance criteria for the implementation

Each of these is a defect the reviewed draft actually had, and each is held by
the installed workflow. Treat the list as the review checklist for any change to
it: the `agent-implement.yml` guards in `scripts/agent/checks.test.mjs` run
today (they skip through `workflow-presence.mjs` only if the file is ever
withdrawn again) and have to pass.

1. **The gate must not be satisfiable by the party it gates.** One App token
   carrying `pull-requests: write` (which opening a PR needs) beside
   `contents: write` is exactly the pair that submits an **approving review** and
   then **merges**; GitHub only blocks approving a PR the same identity authored,
   so an injected run could approve and merge somebody else's. This was first
   held by minting **two** tokens, the agent getting `contents` alone — which
   still reached the merge endpoint for a PR that was already approved. The
   agent now gets no App token at all (criterion 16): it commits, and `finish`
   pushes with a token minted after the commits passed, used by that one step
   and holding `contents: write` alone, beside a token for the PR that never
   holds `contents: write`.
2. **The protection check must require `require_last_push_approval`** on both the
   classic-protection and the ruleset path. Without it an approval given on an
   agent PR stays valid across every later commit the bot pushes to the same
   branch — and the PR-side `fix` and `loop` verbs do push to agent branches.
3. **`contents: write` is not bounded by a check on `main` alone.** It also
   creates tags and publishes releases, and `docker-publish.yml` fires on
   `release: published` with Docker Hub credentials. Either the agent's token
   must not reach releases, or that escape is an accepted, written risk. The
   agent now holds no such token; `finish`'s push token could, and runs only
   `main`'s scripts.
4. **Refusals must print their reason.** The draft's `setFailed` referenced an
   identifier declared nowhere, so three of four refusal paths raised a
   `ReferenceError` instead of the diagnosis. The gate failed closed and told
   nobody why — and that it shipped at all is proof no test ever executed it.
5. **The gate must be executed by a test, not matched as text.** More than a few
   lines of `github-script` get extracted and run against fixture repository
   states. A regex over the YAML asserts that somebody typed the right
   characters, which is how (4) survived five review rounds.
6. **Every entry point gets every guard.** The draft's duplicate-PR pre-flight
   was conditioned on `issue_comment` while `workflow_dispatch` reached the same
   checkout, the same branch name and the same `git push` — and dispatch is the
   path with no concurrency group and no thread to complain on.
7. **The pre-flight must also catch the orphan branch.** Looking only at open
   pull requests misses the documented failure — a run that died between
   pushing the branch and opening the PR leaves the branch with no PR, and the
   report tells the maintainer to retry straight into it.
8. **The authorising text must be the snapshot the maintainer read.** Take the
   issue title and body from the immutable event payload, not from a
   `gh issue view` that runs minutes later behind a token mint, three API calls,
   a checkout and two toolchain installs — the author can edit the body in
   between. (Dispatch has no payload issue and must ask the API; there the
   dispatcher is the reader.)
9. **The PR opens after the agent stops, from a trusted step, with `--draft`
   passed by the workflow.** `agent-review-panel.yml` and `agent-iterate-ci.yml`
   claim any `agent/`-prefixed head branch and dispatch fixers that push to it,
   and both are reached only through a CI run, which fires on `pull_request`.
   Landing the PR mid-run therefore gives the branch three writers while the
   implement agent is still committing. Draft-ness must likewise be an argument
   in the file, not a line in a prompt; note that `mark-ready.mjs --promote`
   un-drafts `agent/` PRs on its own schedule.
10. **Label the originating issue `agent:candidate`.** The panel's design-fit
    lens resolves a PR's spec from `Fixes #N` and only trusts an issue carrying
    that label, so without it every PR this verb opens is reviewed with no
    knowledge of what it was asked to build. Two workflows read the label —
    the panel and `agent-review-on-demand.yml`, with the same
    `labelled && human` rule — and until 2026-09-25 this job was its only
    writer, so the property held for agent-opened PRs and for nothing else.
    See §1.1.
11. **The agent job's own `GITHUB_TOKEN` reads only** (`contents: read`). The
    draft granted it `contents`/`pull-requests` write, and a later revision
    still `issues: write` for two comments. That token reaches the agent: a
    checkout given no token persists it, and the checkout's post step, which
    the runner runs after the agent in the same job, carries it. One that can
    comment lets the agent post as `github-actions[bot]`, the author the no-PR
    report's dedupe trusts. The "App is not configured" reply and the no-PR
    report are posted by the `finish` job instead.

    That login is not yet exclusive across the harness. The jobs that run an
    agent in `agent-fix.yml` (`fix`), `agent-iterate-ci.yml` (`iterate`) and the
    panel (`fix`) still give their own `GITHUB_TOKEN` `issues` and
    `pull-requests` write, which their agents reach the same way. An agent there
    can post as `github-actions[bot]`, and that login is the trusted author of
    more than help replies and no-PR reports: the fix-dispatch record
    (`rounds.mjs`), the test-removal records put before the adjudicator
    (`test-removals.mjs`), the loop sweep's and the follow-up issues' markers
    (`loop-sweep.mjs`, `follow-up-issues.mjs`), the fix outcome latches
    (`fix-outcome.mjs`), the upstream notice (`upstream-notify.mjs`) and the
    reply arm's dedupe (`agent-review-reply.yml`). Whether each of those has a
    second check has not been verified, so the impact is not limited to
    suppressing comments. The gap closes when those jobs' tokens are read-only
    too.
12. **Nothing after the agent in its own job is a trust boundary.** The draft
    copied `scripts/agent` to `$RUNNER_TEMP` and called it the trusted copy,
    then ran the agent with unrestricted `Bash` in the same job and executed
    those files afterwards with the App token. Re-checking them out after the
    agent did not help either: the agent owns the job's environment
    (`$GITHUB_ENV`, `$GITHUB_PATH`, `~/.gitconfig`, `.git/config`), not just its
    files. Every post-agent step that holds anything runs in the `finish` job
    instead. The two left after the agent in its own job pack its commits and
    upload them, hold nothing the agent does not, and produce what `finish`
    checks as the agent's own output.
13. **The per-cause dedupe on the no-PR reporter must be acknowledgement-aware.**
    Suppressing on the mere presence of a prior report of the same kind
    re-creates the silence it exists to close: the "On it" acknowledgement is
    posted on every run and never deduplicated, so a second failure of the same
    kind leaves a fresh claim that a run is in progress with nothing to withdraw
    it — reached through the report's own advice to retry.
14. **The agent starts only after every step before it succeeded.** This
    began as the pre-agent token's revocation failing closed: it was
    `continue-on-error`, so a revocation that failed left the agent starting
    beside a token that might still be live. There is no pre-agent token in
    the agent's job any more — `prepare`'s never meets the agent — and what
    the rule left is the agent step's condition: it names no status function,
    so the runner's implicit `success()` skips it after any earlier failure.
15. **`finish` and `report` run only for a commenter the write-access check
    admitted.** `finish` was keyed on the App check, which implied admission
    only because that step happens to carry no condition of its own. An
    `admitted` output, written in `prepare` by the step directly after the
    check, keys both now, and the App check keys the two steps of `report`:
    the "App is not configured" reply on one side, the no-PR report on the
    other.
16. **The agent's job holds no credential that writes to the repository, and
    names each secret it is sent.** A runner is sent every secret its job
    references when the job starts, and the agent has that runner. So no App
    secret is referenced in the agent's job: the pre-agent App calls run in
    `prepare`, a job of their own that runs only `main`'s code. The job's
    token is `contents: read` and is the one the agent is handed. The credential pick names each pool slot
    rather than computing a name, so what the runner is sent can be read off
    the file — the nine Claude credentials and nothing else. It can still
    write Actions cache entries and artifacts; that is a residual, not a
    criterion this meets.
17. **The agent does not push; `finish` pushes what passes.** The agent
    commits on a local branch, and a bundle of those commits crosses as an
    artifact. `finish` reads it as attacker-controlled data with
    `bundle-handoff.mjs` — one `agent/<issue>-<slug>` branch, every commit
    descending from the base, within a size and a commit-count limit,
    `.github/workflows` unchanged in every commit — and mints its push token
    only then. The push is not forced, and not made over an
    `agent/<issue>-*` branch another run pushed. The agent's own step stops at
    50 minutes, and packing and uploading run after it however it ended, so a
    run that hit its wall still hands over what it committed. A run a
    maintainer cancelled pushes nothing (above: "A Cancel stops the push").
18. **The base is one the agent could not choose.** `prepare` records `main`'s
    commit; the agent's job checks it out and packs against it, and `finish`
    verifies against it — read from `prepare`'s outputs, never from the agent's
    job, whose outputs its runner reports.

Criteria 11 and 14–18 are pinned by reading what each job is sent and by
running the jobs' conditions rather than reading them: `checks.test.mjs` walks
every step of `prepare` failing in turn, on both entry points, with and
without the App; where the agent's job starts, every one of its steps; and
inside `finish`, every one of its steps. It checks when the agent starts, who
`finish` runs for, and that nothing is pushed that did not pass.
`bundle-handoff.test.mjs` builds real bundles, most of them hostile, and runs
the checks against them.

**What none of that covers.** Even with all of them satisfied, the agent runs
with an unrestricted `Bash` beside the Claude credentials and a read-only token,
on text an arbitrary GitHub user wrote. The gate constrains merging; it does not
constrain network egress. A successful prompt injection can no longer write to
the repository from the agent's job, but it can read whatever that job can and
send it anywhere, and it can hand over commits whose shape passes the checks —
what they do is for CI and the required human review. Of the two narrowings, one is
mechanical and one is only a convention, and an earlier draft of this section
wrote both as though they were the first kind. **Mechanical:** the issue title and
body come from the event-payload snapshot (criterion 8), which is the text as it
stood when the maintainer's comment was created, written to a file the prompt
names as untrusted input. **A convention, enforced by nothing:** a prompt line
telling the agent not to run `gh issue view` and not to read the issue's comments
is unenforceable — `--allowedTools` includes `Bash`, and an issue's comments are
public, so a comment posted mid-run is reachable by any agent that decides to
look. It narrows the honest agent's behaviour and bounds nothing. Neither is a
control on egress, and the residual risk is accepted knowingly: what the agent's
job holds can read this repository and spend model budget, and nothing it holds
writes to the repository — though it can write Actions cache entries and its
run's artifacts, a residual stated above. The control that would actually close
the channel is a runner egress policy, and it is the next thing to add here.


### 3. The kill switch

Every agent workflow upstream opens with the same condition:

```yaml
if: vars.AGENT_PIPELINE_ENABLED == 'true' && ...
```

A repository variable that is **unset by default**, so a workflow can be merged
and reviewed while inert, and the whole surface can be switched off during an
incident without reverting anything. Every phase here adopts it. It is also
what makes the phase boundaries real: Phase 2's workflows can land before the
branch-protection conversation concludes.

### 4. What cannot be copied

Three places carry the upstream repository's shape and have to be rewritten
rather than ported. Everything else — the six lens rubrics included — is
repository-agnostic; the rubrics contain no framework, package or product
names.

**a. File classification.** The panel routes each changed path to one of
`code` / `code-adjacent` / `policy` / `design-spec` / `prose`, and the globs are
written against a pnpm monorepo. The Go equivalent has to place `api/yorkie/v1/`
(generated), build-tag-gated test files, `test/`, and this `docs/design/` tree.
The fail-safe direction is preserved: anything unmatched falls through to
`code` and is reviewed by every lens.

**b. What the mechanical lanes already prove.** Each lens is told once what CI
covers, so it does not spend turns re-deriving findings that a lane reports for
free. Upstream's copy stresses that every claim in it was read off the
repository rather than assumed, because the failure mode is silent — tell a
lens something is covered when it is not and that finding class stops being
reported. Read off this repository's lanes as of v0.7.23:

*Enforced on every code PR* — `golangci-lint run ./...` under every build tag,
with `gofmt` and `goimports` as formatters and the default set (`errcheck`,
`govet`, `ineffassign`, `staticcheck`, `unused`) plus `gosec`, `revive`, `lll`,
`wrapcheck`, `gocyclo`, `goconst`, `misspell`, `nakedret`, `goprintffuncname`
as linters (`lll`, `goconst`, `gocyclo` off in the tag-gated suites under
`test/`); `buf lint`;
`buf breaking` against the PR's own base commit; a codegen-freshness check that
fails if `buf generate` dirties `api/`; `make build`; `go vet -tags rgafuzz
./...`, which compiles the tag-gated reproductions without running them;
`make verify-modernize`, which fails while `go fix` has anything to rewrite
under any build tag; and `go test -tags integration -race ./...` against a
real MongoDB in its own `test` job, with the same suite under
`-coverpkg=./...` and no race detector in a parallel `coverage` job.

*Enforced by nothing* — `complex-test`, `bench` and `load-test` are path-gated and do
not run on most PRs. And `ci.yml`'s lane jobs are filtered on `**/*.md` (plus
`api/docs`, `build/charts`, `design/` and `*.txt`), so a documentation-only PR
runs none of the above — only the separate `docs.yml`, which checks
documentation links and reads no Go behaviour. *Which lanes execute* is
unchanged by that filter's move off the trigger; *whether a run exists* is
not, and Phase 2 above says why that mattered.

The Apache license header was on this list, as a convention with no lane behind
it, and 17 of 486 `.go` files had drifted by the time anyone counted. It now has
one: `scripts/verify-license.mjs`, run by `ci.yml`'s `build` job and by `make
verify` locally. It sits in `ci.yml` rather than the unfiltered `docs.yml`
because `agent-iterate-ci.yml` subscribes to CI alone — a gate that reds in
another workflow stops an agent-managed PR with nothing watching it — and
the `build` job's documentation filter costs it nothing, since no filtered path
holds a `.go` file. This paragraph is the source `review-panel.mjs`'s
`MECHANICAL_COVERAGE_NOTE` was derived from, so the two move together — a stale
entry here becomes a lens instructed to hunt a class CI already reds.

**c. The verification command the fixer runs.** `pnpm verify:fast` becomes
`make verify` — `make lint` plus the licence check plus the `go fix` check
plus `go test ./...`. The integration lane needs the docker-compose stack and
is left to CI rather than run inside the fix job.

The three fixer prompts (`agent-fix.yml`, `agent-iterate-ci.yml`,
`agent-review-panel.yml`) spelled out `make lint` and `go test ./...` rather
than calling the target, and switching them was **not** a pure rename: `make
verify` also runs the licence check, so until 2026-09-25 the autonomous arm
verified without that gate and CI's `build` job was the only thing catching a
missing Apache header — a full round, plus a red CI, plus a CI-fix round, for a
line the fixer could have added before pushing.

The one thing that could have made the switch cosmetic is ruled out by reading
the jobs rather than the target: `make verify-license` announces `SKIPPED`
where Node is absent, and Node is **not** absent — all three jobs run
`actions/setup-node@v4` with `node-version: 22.x` as an ungated first step,
because their pre-agent gate scripts are Node and must not run on whatever the
runner image ships. So the gate really executes in the fixers. (`ci.yml` still
invokes `node scripts/verify-license.mjs` directly rather than through the
target, and its comment says why: a CI gate must not be able to fail open.)

Naming a target rather than a list is also what makes the next lane free: one
line in the Makefile reaches all three prompts at once.

#### 2.1 What the port actually carried

All four phases landed on one branch, so the questions this section answered
per-phase are answered once.

The module set is the import closure of the workflows' entry points, which is
wider than the verbs: `review-panel.mjs` imports `rounds.mjs` and
`fix-report.mjs` directly, and the advisory panel reads the fix agent's reports
so that its verdict matches the gating one's. A module no verb reaches ships
unused rather than being cut out of a 3,400-line file, because surgery inside a
ported module is what makes the next sync from upstream expensive.

Four guards in the ported suites assert that a module and a workflow carry the
same literal. They skip when their workflow is absent, through one helper
(`workflow-presence.mjs`) that says why — and with every phase installed, none
of them skips today. The helper stays because `agent-implement.yml` (issue → PR)
was withdrawn once and may be again, and because the arrangement is what makes
adding a phase safe: a guard re-arms by itself when its workflow lands, whereas deleting it
would make that day a silent regression of a check written precisely because its
failure mode is invisible.

### 5. Where the scripts go

`scripts/agent/` as a standalone npm package with its own lockfile, outside any
workspace — which is how upstream ships it, and it fits what this repository
already does: [docs.yml](../../.github/workflows/docs.yml) sets up Node 22 and
runs `node --test` over `scripts/test/`. The package's only dependencies are
the Claude Agent SDK and `zod`. Nothing Go touches it, and it never enters
`make build`.

### 6. The review loop converges on what it already judged

Ported from yorkie-js-sdk (#1428 and #1432 there), where the incident that
motivated it happened. Issue numbers below and in the ported modules' comments
are yorkie-js-sdk's.

The panel is a sample, not an oracle. On yorkie-js-sdk#1426 it approved a
head, then re-reviewed a merge of main that left the PR's own diff unchanged
and turned blocking, and with the fix budget spent the PR went from
`agent:ready` to `agent:blocked` on code nobody had touched. So the loop
refuses to pay twice for the same question, and it keeps what it learns about
failures.

- **Carry.** Every review stamps a PR-diff fingerprint (`git patch-id
  --verbatim` of the unfiltered diff) into each lens's check-run state. A new
  head that fingerprints the same as a head every lens approved has that
  approval re-stamped on it, and no lens runs. Carries are capped at 2 in a
  row, and promote still needs green CI on the new head. A merge that touched
  the PR's hunks or their context changes the fingerprint and is reviewed. A
  rebase rewrites every commit, so the approved head is no longer in the PR's
  commit list: it is found through the PR's force-push events (GraphQL
  `beforeCommit`; the REST event names only the new head), whose check runs
  stay readable. A replaced head is used only when it holds the newest
  verdicts, and only to carry; anything else reads the branch's own state.
- **Reuse.** A rerun on a commit that already has verdicts re-stamps them, so a
  blocking verdict goes straight to the fixer. `@claude rerun review` asks for a
  fresh sample. The latest rerun from someone with write access decides. A
  rerun whose author's permission lookup failed may force a review but never
  withdraw one; a read-only account or a login that does not exist is ignored.
- **Probe before dispatch.** The fixer's credential is proven with a one-word
  query before the round is recorded. Only a closed usage window or a rejected
  credential counts as a refusal; a transient overload proceeds. The probe holds
  the pool secrets, so it runs before the App token and the branch checkout. A
  refusal skips those and every other setup step and goes straight to its page.
- **Honest infra pages.** A fixer that fails on an API error with nothing
  pushed is paged with its cause and the next step, not as "the fixer failed".
- **Evidence beside claims.** When a fix round's own commits delete, disable
  or rename tests out of the runner's reach, the trusted report job records it.
  "Own commits" means the round's commits that are in the PR's commit list and
  are not merges, so main's changes are not blamed on the fixer, and the round
  ends at the App's last push from the starting head, by GitHub's record of who
  pushed, so a human's later commit is not blamed either. Every record for a
  head counts, unioned per file. The next
  round's adjudicator sees the record, ahead of the author's text, for every
  claim and dispute it adjudicates. It only sees COMMITTED tests: a test written
  and deleted in the working tree never reaches a compare, and the fixer
  prompt's rule is the guard for that case.
- **Go tests, not JS ones.** Upstream counts `it(`/`test(` cases. Here the
  fixer edits Go, so `test-removals.mjs` also reads `_test.go` files: top-level
  `func TestXxx(t *testing.T)` and `func FuzzXxx(f *testing.F)` cases, `t.Run`
  subtests, any receiver's `Skip`/`Skipf`/`SkipNow` as a case switched off, and
  a new or changed `//go:build` line in an existing test file (or a new file
  born `ignore`) as a file switched off. The shared suite bodies under
  `testcases/` (`func RunXxx(` and their `t.Run` subtests) count as tests, and
  a rename into `testdata/`, to a `_`/`.` prefix or to another platform's
  `_GOOS`/`_GOARCH` suffix counts as a deletion. Switch-offs are netted across
  the round's commits before they are clamped, so a skip added and removed
  inside one round is not reported. The JS rules stay, for
  `scripts/agent/*.test.mjs`. Rows of a table-driven test are not seen.
- **No `it.fails` in Go.** Upstream's prompt says to keep a reproducing test as
  `it.fails`, which still runs and is not counted. Go has no equivalent, so the
  fixer keeps the test, makes `t.Skip("still reproduces: <finding>")` its first
  statement with a comment naming the finding, and reports the item
  `--skipped`. The skip IS recorded: beside a `--fixed` claim it is the
  contradiction the adjudicator is shown it to catch. It is never shown beside
  its own `--skipped` claim, because a skipped claim is upheld without an
  adjudication session; the record reaches the adjudicator only through the
  same round's `--fixed` claims and disputes, and a maintainer reads it on the
  PR.
- **No spec, no scope verdict.** Without a human-filed `agent:candidate` issue,
  design-fit is told it has no spec, and scope findings are `minor` at most. An
  issue that failed to load is not reported as no spec.
- **Both directions are observed.** The metrics count clean→blocking flips
  (escalations) as well as blocking→clean ones.

### 7. The loop stays inside the PR's scope

Measured on the October 2026 loop PRs (#2081, #2084, #2098, #2100, #2108,
#2111, #2112, yorkie-js-sdk#1442). Most pages were not the panel being wrong.
They were the panel being right about code the PR did not touch: the finding
was confirmed, the fixer disputed it with an empty `git diff
origin/main...HEAD -- <dir>`, the adjudicator upheld it (its grounds
deliberately exclude `out-of-scope`), and the PR paged. When the fixer acted
instead, it wrote the fix into the PR — TTL caches, auth gates, HLL proto
changes, version-vector caps — and every one of those became new surface for
the next round.

#### 7.1 Out-of-diff findings are filed, not fixed here

A blocking finding leaves the gate (lane `backlog`) only when both hold:

1. **Its anchor is outside the diff.** `out-of-diff.mjs` asks git: the file is
   not in the PR's cumulative diff against the merge base, or the line is more
   than `ANCHOR_MARGIN` (10) lines from every changed line in it. A touched file
   with no line is `unknown` and keeps gating.
2. **The change did not cause it.** A causation judge — a fresh read-only
   session handed the whole PR diff as data — answers the revert test: with
   every line of the diff reverted, would the defect still be there with the
   same impact? Only `independent` at `high` confidence with a `file:line`
   citation demotes. `caused`, `unresolved`, low confidence, an errored session
   or no citation keep the finding blocking.

Either half alone is wrong. The anchor alone is the age-based demotion #583
rejected: a new caller reaching an old unguarded path is anchored in untouched
code and is this PR's defect, which is what the blast-radius lens is for. The
judge alone hands a model the most persuadable argument there is, on text the
author controls. Together, the model can only demote what git already placed
outside the change.

- **Order.** The gate runs after the verifier, novelty and surface gates and
  only on findings still gating, so it never pays for a session that cannot
  change an outcome. At most four judge sessions per lens per round; over the
  cap a finding is `not-judged` and keeps gating.
- **Carried findings.** Judged at file level only (their lines are stale), or
  they inherit their fresh twin's judgement. Without this, `mergeCluster` would
  re-arm a demoted fresh finding through its carried twin every round.
- **No critical carve-out.** The surface gate keeps a critical blocking because
  merging would ship it. A finding that passes the revert test is on `main`
  whether or not the PR merges.
- **Follow-up issues.** The panel files nothing. When a PR merges,
  `agent-follow-up.yml` runs `follow-up-issues.mjs`, which reads the PR's
  newest `agent-deferred-findings` record (written by the `github-actions`
  app) and files its demoted findings as ONE `agent:follow-up` issue for the
  PR, a checklist. Before that, a finding is dropped as already tracked when it
  matches a follow-up the bot filed earlier (open or closed, by anchor or by
  the similarity the stall detector uses), or when a judge session finds an
  open issue of any author, or an earlier follow-up, with the same root cause.
  A claimed duplicate must name an issue the judge was shown; a failed judge
  files everything. Findings of the same PR with one root cause fold into one
  item. Nothing new, no issue; a hidden per-PR marker keeps a re-run from
  filing twice. Mentions and `<!--` in model text are neutralised. The panel
  used to file per round and per finding: from 2026-10-04 to 2026-11-19 that
  filed 93 issues from 39 PRs, and 29 of the 54 closed were closed unfixed,
  mostly as duplicates or about code that never merged.
- **The round guard.** `backlog` never reaches `output.text`, so the stall
  detector and the standstill count never see a deferred finding.
  `exhaustedFindings` also filters `backlog` itself, so the rule is pinned by a
  test rather than by a YAML filter.
- **Lens prompt.** Lenses are told an out-of-diff finding keeps blocking unless
  the judge clears it, and to say in `evidence` how the change causes it.

#### 7.2 An out-of-run sweep restarts what nothing else will

Every net above runs inside the run it watches, and `stalled` is
`!cancelled()` so a superseded run cannot latch a PR as a fresher round
starts. That leaves the cancelled run nothing replaced: #2108 sat in
`agent:reviewing` for eight hours after a green panel round. Usage-window pages
had the same shape — their only remedy was a human guessing when the window
reopened and typing `@claude rerun`.

`agent-sweep.yml` runs `loop-sweep.mjs` every 30 minutes from `main`, behind
`AGENT_PIPELINE_ENABLED`, and takes at most one action per open agent-managed
PR:

| Action | When | What it does |
|--------|------|--------------|
| `usage-retry` | Every latch on the PR is a usage-window page this pipeline wrote (it carries `<!-- agent-usage-limit -->`), and the backoff for this attempt (60, 180, 360 min) has passed | Deletes those pages, drops `agent:blocked`, re-runs the head's newest completed CI run |
| `usage-exhausted` | Three retries on this head already | Says so once; the page stays |
| `retrigger` | `agent:reviewing`, still draft, no latch, no run in flight for the head, idle 90 min | Re-runs CI once; the panel reuses the verdicts on the commit |
| `page` | Still idle 90 min after its retrigger | Writes the paged latch and reconciles the label |

- **Which pages retry.** `fix-outcome.mjs` (fixer died on `USAGE_LIMIT`,
  `RATE_LIMITED` or `POOL_EXHAUSTED`), the round guard's infra page (same
  codes, read from the closed `[CODE]` vocabulary), and the panel's
  no-live-credential page. An auth failure gets no marker. A page of any other
  kind beside a usage page means a human owns the PR, and nothing is retried.
- **Bounded by records.** Each action posts a hidden `<!-- agent-sweep -->`
  marker keyed on the head sha with the workflow token, and the sweep reads
  them back by author, so a pasted marker cannot spend or refund a retry. A
  push is a new head and restarts the count.
- **No budget reset.** Only a maintainer's `@claude rerun` restarts the fix
  budget, as before; a retried fix round that fails again is charged.

#### 7.3 A fix round may only change the PR's own files

The prompt always said "stay in scope"; fixers still wrote caches, auth gates
and proto changes into unrelated PRs. `fix-guard.mjs` makes the rule
mechanical for all three fixers (the panel's `fix` job, `@claude fix`, and the
CI-fix arm).

- **The scope** is the PR's original diff — `main...<frozen>`, where `<frozen>`
  is the head at the first fix dispatch, the surface gate's anchor — plus any
  test file and any documentation file. A compare that cannot be read, or that
  hits GitHub's 300-file cap, leaves the scope unknown and unenforced, and the
  record says so.
- **Guide: a pre-push hook.** Written into the fixer's checkout before the
  agent starts, from the trusted staged scripts. It refuses a push whose
  non-merge commits touch another path and tells the fixer to revert and skip
  or dispute instead. The agent owns its checkout and can remove the hook, so
  it is feedback, not the gate.
- **Gate: the report job.** On a fresh runner, `fix-guard.mjs check` reads the
  round's own commits through the API (the same round boundary
  `test-removals.mjs` uses) and pages when any touched an out-of-scope path.
  It pages rather than strips: stripping needs a second push path, and the
  in-scope half may not build without the stripped half, which would hand the
  PR to the CI-fix arm to put the code back.

The same check lints the round's commits:

| Check | Effect | Why |
|-------|--------|-----|
| Reviewer-directed text added to docs or task files ("stop raising", "the panel re-raised it", "fifth re-filing", "note to the reviewer") | Pages | Phrases, not topics, so a lessons file logging "panel round 3 raised X; fixed by Y" does not match. The rubric already calls such text a major finding; paging saves the panel round that would only say so, and disagreement belongs in a rebuttal |
| A test file that lost more assertions than it gained, or gained a tautology | Warns | Refactors move assertions legitimately, and `test-removals.mjs` already puts removed tests in front of the adjudicator |
| A non-test change under `pkg/document/crdt/` | Warns, unless the PR body names yorkie-js-sdk | A replicated rule must change in both SDKs or replicas diverge, and this repository cannot see the other one |

### Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| A third reviewer adds noise rather than findings | Phase 1's exit criteria is a measured comparison against CodeRabbit on twenty PRs, not an impression |
| Prompt injection through PR bodies, comments and diffs | The panel treats `.github/**`, `CLAUDE.md`, `AGENTS.md` and `CONTRIBUTING.md` as `policy` — reviewed as executable instructions, not prose. Phases 0–2 push no code, so the blast radius until Phase 3 is a comment |
| The mechanical-coverage note goes stale and silences a finding class | It names mechanisms and lanes, not categories, so a lane that is removed leaves a claim that is checkably false. Re-read it whenever `.golangci.yml` or `ci.yml` changes |
| Fix rounds multiply CI cost (MongoDB + `-race` per round) | Rounds are bounded and the PR latches for a human when exhausted. Phase 3 lands last, after the cost of a round is known from Phase 2 |
| A workflow misfires on an unrelated comment | `AGENT_PIPELINE_ENABLED` is unset by default and turns the surface off without a revert |
| Two verb tables disagree | One table, in `CONTRIBUTING.md`, generated from nothing else. Upstream carries two and records the disagreement as a known risk |
| Main changes what an unchanged diff MEANS, and a carry hides it | CI must pass on the carried head before promote, and the third carry in a row is a full review |
| A fixer forges an execution log to look like an infra failure | The worst it can choose is which page a human reads; the PR is latched either way |
| The causation judge is steered by text in the diff into calling a caused defect `independent` | It can only act on findings git already placed outside the diff; it is told reviewer-directed text is a reason to answer `caused`; the demoted finding is filed as an issue, not dropped |
| The sweep re-runs CI on a PR a human is about to take over | It never acts while any latch other than a usage page exists, retries are capped per head, and the stuck path pages after one retrigger |
| A legitimate fix needs a file outside the original diff | The fixer skips or disputes it and a human decides; an out-of-diff finding is filed as a follow-up by the panel |
| A fixer's skipped reproducer reads as a removal | It is meant to: the record is evidence for the round's `--fixed` claims and disputes, and a skip that pairs with a `--skipped` item is consistent with it. A conditional skip copied into a new test is reported too |

### Design Decisions

| Decision | Reason |
|----------|--------|
| Phase by verb, not by component | The components are one graph; the verbs are what a person types. A phase boundary users can see is one they can be told about |
| `summarize` in Phase 1 with `review` | Same trust level, same throttle, zero write authority. Both were first invocable by the PR author, for fork contributors; that was withdrawn (see §1), and both now require write access |
| `reply` last | It is the only verb with no verb: any bare `@claude` mention on an agent PR triggers it, and it also fires on inline review comments. Widest misfire surface in the set |
| Advisory before gating | Check runs interact with branch protection and with the merge queue. Landing the reviewer first separates "is it any good?" from "does it block merges?" |
| Keep the upstream kill-switch variable | Lets a workflow be merged inert, so review of the workflow and the decision to enable it are separate events |
| Land issue → PR (Phase I) after deferring it, withdrawing it once, and restoring it | It originates work, where every phase here reviews work a human already decided to do — and when it was first tried, the corrections review demanded could not be pushed, because no agent credential may write `.github/workflows/**`. It is installed behind a gate a repository setting must satisfy (`require_last_push_approval` on `main`), and its workflow changes are a human's to push |
| The carry key is `patch-id --verbatim`, not `--stable` | `--stable` discards whitespace, so an indentation-only change that alters behaviour would carry an approval |
| Only an approval carries | Carrying a blocking verdict to a new head would dispatch a fixer on findings read against another commit |
| Credentials are probed before the round, not retried after | Nothing may run after the agent in its own job, and a probe spends no round at all |
| Test removals are evidence for the adjudicator, not a gate | Removing a test can be legitimate; the adjudicator already re-reads the code |
| A fix round ends at the App's last push, found by pusher, not by commit identity | The fixer's shell sets a commit's author and committer, so filtering on them would let it hide its own commits; it cannot choose who GitHub records as the pusher |
| An out-of-diff finding needs both git and a judge to leave the gate | Git alone demotes on age, which #583 rejected; a judge alone decides scope on author-controlled text |
| A fix round's scope violation pages rather than being stripped | Stripping needs a second push path and can leave a branch that does not build |
| A Go reproducer is kept behind `t.Skip`, not left failing | A red test hands the PR to the CI-fix arm, whose job is to make CI pass, which deleting the test also does; a recorded skip keeps the reproducer committed and visible |
| The issue-to-PR agent commits and a trusted job pushes | Every secret a job references reaches the runner the agent has, so the only way to keep the App's key from the agent is to keep it out of the agent's job, and a job without it cannot push |
| The handoff is a `git bundle`, checked before the push token exists | It carries commits and nothing else; read into a fresh repository holding only the base, it can be checked without checking anything out or running anything from it |
| The credential pick names every pool slot rather than computing a name | What a job is sent should be readable off its file; a computed name could not be, and the named chain picks the same secret for every slot |
| The handoff refuses a change under `.github/workflows`, deletions included | The App could not push a create or an edit there anyway; a deletion it could, and an agent should not be able to remove a lane that grades it |

## Alternatives Considered

| Alternative | Why not |
|-------------|---------|
| Port the whole pipeline in one PR | ~14,000 lines across workflows and scripts, a GitHub App, branch-protection changes, and a cost profile nobody has measured — in a single review |
| Adopt only `fix`, `loop`, `rerun` (skip `review`) | All three are inert without the panel: `loop` applies a label nothing reads, `rerun` clears a latch nothing sets, `fix` reads check runs nothing writes |
| Gate on the panel from Phase 1 | Makes the first phase a branch-protection change, which is the part that needs the most evidence and has the least at that point |
| Write our own lens rubrics | The upstream six are repository-agnostic and already measured. The repository-specific parts are §4's three, and those have to be written regardless |
| Drop CodeRabbit when the panel lands | Reverses the burden of proof. Phase 1 measures whether the panel adds anything; that question is unanswerable with only one reviewer running |
| Refuse to carry when main changed a file the PR touches | yorkie-js-sdk#1426's own merge touched two of the PR's files, so the rule blocked the carry it was built for; CI covers the same risk |
| Refund fix rounds lost to infra failures | The infra page latches the PR and only a rerun lifts it, which restarts the budget anyway; the refund could never change a decision |
| Keep earlier demotions across rounds (by finding identity) | On yorkie-js-sdk#1426 the finding that flipped blocking was raised against different files from the one demoted; identity matching would not have held it, and wider matching drops real findings off the gate. Carry removes the re-review that caused the flip |
| Retry the fixer on another credential after it fails | Nothing may run after the agent in its own job |
| Keep the issue-to-PR agent pushing, and mint its narrow token in a plain `run:` step, revoke it early, or drop `sudo` | The private key would still be referenced in the agent's job and so sent to its runner; none of these changes where the key is |
| Re-check branch protection in `finish`, just before the push | Parity with what was there: the check ran before the agent, and the push came after it. A protection change in between is a maintainer's act, and the required review still applies to the PR |

## Tasks

Track execution plans in `docs/tasks/active/` as separate task documents.

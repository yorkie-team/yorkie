// Tests for the lane runner.
//
// EVERYTHING THAT EXECUTES RUNS AGAINST A PLANTED MANIFEST IN A TEMP
// DIRECTORY. The real `LANES` manifest runs `make lint`, `buf generate` and a
// `-race` integration suite; a suite that invoked it would take twenty
// minutes, need MongoDB, and write `coverage.txt` into whatever tree it was
// launched from. `runLanes` takes the manifest as an argument precisely so
// this file never has to.
//
// The last section is the exception, and it is the same exception
// `harness-hooks.test.mjs` makes for itself: the guards there read THIS tree's
// `ci.yml` (and the one consumer, `agent-iterate-ci.yml`), because the drift they exist to catch — a lane in the manifest
// that no step invokes, which the finish step then reports as `skip` forever —
// only exists between the two files. A planted copy of that pair would assert
// only that the test agrees with itself. They read; they never write.

import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { spawnSync } from 'node:child_process';
import { tmpdir } from 'node:os';
import assert from 'node:assert/strict';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import {
  collectSummary,
  createCapture,
  filteredReason,
  LANES,
  laneByName,
  REPORT_DIR,
  reportPath,
  runLane,
  runLanes,
  writeSummary,
} from '../ci/run-lanes.mjs';

const SCRIPT = fileURLToPath(new URL('../ci/run-lanes.mjs', import.meta.url));
const REPO = fileURLToPath(new URL('../..', import.meta.url));

/** A manifest of lanes that are instant and need no toolchain. */
const FAKE = [
  { name: 'alpha', title: 'Alpha', kind: 'generic', run: 'echo alpha-ok' },
  { name: 'beta', title: 'Beta', kind: 'go-test', run: 'echo "--- FAIL: TestBeta (0.0s)"; echo "FAIL\texample.com/pkg\t0.1s"; exit 1' },
  { name: 'gamma', title: 'Gamma', kind: 'generic', run: 'echo gamma-ok' },
  {
    name: 'delta',
    title: 'Delta',
    kind: 'generic',
    precondition: { env: 'LANE_FAKE_INPUT', why: 'no fake input on this event' },
    run: 'echo delta-ok',
  },
];

/**
 * Run `body` against a fresh temp directory and remove it afterwards.
 *
 * AWAITS AN ASYNC BODY. A plain `try/finally` around `return body(dir)`
 * deletes the directory the instant the promise is RETURNED, so a lane
 * spawned with `cwd` set to it starts in a directory that no longer exists —
 * which surfaces as `getcwd: cannot access parent directories` inside the
 * assertion, several layers from the cause.
 */
function withDir(body) {
  const dir = mkdtempSync(path.join(tmpdir(), 'run-lanes-'));
  const clean = () => rmSync(dir, { recursive: true, force: true });
  let result;
  try {
    result = body(dir);
  } catch (err) {
    clean();
    throw err;
  }
  if (result && typeof result.then === 'function') return result.finally(clean);
  clean();
  return result;
}

const readReport = (dir, name) => JSON.parse(readFileSync(reportPath(dir, name), 'utf8'));
const readSummary = (dir) => JSON.parse(readFileSync(path.join(dir, 'summary.json'), 'utf8'));

test('a passing lane is reported as pass, with its output measured', async () => {
  await withDir(async (dir) => {
    const report = await runLane(FAKE[0], { cwd: dir, env: {} });
    assert.equal(report.status, 'pass');
    assert.equal(report.exitCode, 0);
    assert.equal(report.summary, undefined, 'a passing lane needs no failure summary');
    assert.ok(report.outputBytes > 0);
    assert.match(report.tail, /alpha-ok/);
  });
});

test('a failing lane carries the one-line summary the summariser produced', async () => {
  await withDir(async (dir) => {
    const report = await runLane(FAKE[1], { cwd: dir, env: {} });
    assert.equal(report.status, 'fail');
    assert.equal(report.exitCode, 1);
    assert.match(report.summary, /TestBeta failed in example\.com\/pkg/);
    assert.ok(report.notable.some((l) => l.includes('--- FAIL: TestBeta')));
  });
});

test('a lane that cannot be started is reported, not thrown', async () => {
  // `bash -c` exists everywhere this runs, so the reachable shape of this is a
  // command inside it that does not — which is still a lane that failed, with
  // a summary that says which tool is missing.
  await withDir(async (dir) => {
    const report = await runLane(
      { name: 'x', title: 'X', kind: 'golangci', run: 'definitely-not-a-real-binary --now' },
      { cwd: dir, env: {} },
    );
    assert.equal(report.status, 'fail');
    assert.match(report.summary, /not found/);
  });
});

test('stdout and stderr are captured in arrival order, into one stream', async () => {
  // A Go compile error is on stderr and the test output around it is on
  // stdout; splitting them makes a report in which neither explains the other.
  await withDir(async (dir) => {
    const report = await runLane(
      { name: 'x', title: 'X', kind: 'generic', run: 'echo out; echo err >&2; exit 1' },
      { cwd: dir, env: {} },
    );
    assert.match(report.tail, /out/);
    assert.match(report.tail, /err/);
  });
});

test('the run stops at the first failing lane and says so in the summary', async () => {
  await withDir(async (dir) => {
    const { reports, summary } = await runLanes({ dir, lanes: FAKE, env: {}, cwd: dir });
    assert.deepEqual(reports.map((r) => `${r.lane}:${r.status}`), ['alpha:pass', 'beta:fail']);
    assert.equal(summary.status, 'fail');
    assert.deepEqual(
      summary.lanes.map((l) => `${l.lane}:${l.status}`),
      ['alpha:pass', 'beta:fail', 'gamma:skip', 'delta:filtered'],
    );
    assert.equal(summary.counts.fail, 1);
    assert.equal(summary.counts.skip, 1);
    assert.equal(summary.counts.filtered, 1);
  });
});

test('skip and filtered are different states, with different reasons', () => {
  // Conflating them makes the summary state something untrue: `gamma` was cut
  // short by an earlier failure and would run on a re-run, while `delta`
  // cannot run on this event at all.
  withDir((dir) => {
    const summary = collectSummary({ dir, lanes: FAKE, env: {} });
    const by = Object.fromEntries(summary.lanes.map((l) => [l.lane, l]));
    assert.equal(by.gamma.status, 'skip');
    assert.match(by.gamma.summary, /an earlier lane failed/);
    assert.equal(by.delta.status, 'filtered');
    assert.equal(by.delta.summary, 'no fake input on this event');
  });
});

test('a satisfied precondition makes the lane applicable again', async () => {
  await withDir(async (dir) => {
    const env = { LANE_FAKE_INPUT: 'abc123' };
    assert.equal(filteredReason(FAKE[3], env), null);
    const { summary } = await runLanes({ dir, lanes: [FAKE[3]], env, cwd: dir });
    assert.equal(summary.lanes[0].status, 'pass');
  });
});

test('a whitespace-only precondition value is still unset', () => {
  // GitHub expands an absent context to the empty string, and a `env: BASE: `
  // line with nothing after it yields a space. Both mean "not a pull request".
  assert.ok(filteredReason(FAKE[3], { LANE_FAKE_INPUT: '   ' }));
});

test('a lane with no precondition is never filtered', () => {
  // The fail-safe direction: a lane wrongly reported as filtered is one the
  // fixing agent is told it need not think about.
  for (const lane of LANES.filter((l) => !l.precondition)) {
    assert.equal(filteredReason(lane, {}), null, lane.name);
  }
});

test('the summary is written from the MANIFEST, not from the files present', () => {
  // The regression: a job that died at the first lane leaves one report, and a
  // summary assembled from the directory would not mention the other eight at
  // all — a run that reported one failure and, as far as any reader could
  // tell, eight lanes that do not exist.
  withDir((dir) => {
    writeFileSync(
      reportPath(dir, 'alpha'),
      JSON.stringify({ lane: 'alpha', status: 'fail', summary: 'boom', durationMs: 5 }),
    );
    const summary = writeSummary({ dir, lanes: FAKE, env: {} });
    assert.equal(summary.lanes.length, FAKE.length);
    assert.equal(readSummary(dir).lanes.length, FAKE.length);
  });
});

test('a summary in which nothing ran is incomplete, never pass', () => {
  withDir((dir) => {
    const summary = collectSummary({ dir, lanes: FAKE, env: {} });
    assert.equal(summary.status, 'incomplete');
  });
});

test('an unreadable report leaves the lane stated, not dropped', () => {
  withDir((dir) => {
    writeFileSync(reportPath(dir, 'alpha'), '{ truncated');
    const summary = collectSummary({ dir, lanes: FAKE, env: {} });
    assert.equal(summary.lanes[0].status, 'skip');
  });
});

test('the capture bounds the tail and keeps notable lines from anywhere', () => {
  // The failure this subsystem exists to fix: a race report megabytes before
  // the end of a `-race` run. The tail cannot hold it; the notable lines must.
  const capture = createCapture('go-test', { tailBytes: 256, maxNotable: 5 });
  capture.push('WARNING: DATA RACE\n');
  capture.push(`${'filler line that is not notable at all\n'.repeat(500)}`);
  capture.push('--- FAIL: TestLate (0.0s)\n');
  const { tail, notable, bytes } = capture.finish();
  assert.ok(bytes > 10_000);
  assert.ok(tail.length <= 256, `tail was ${tail.length}`);
  assert.ok(notable.includes('WARNING: DATA RACE'), 'the early race report was dropped');
  assert.ok(notable.includes('--- FAIL: TestLate (0.0s)'));
});

test('a passing verbose run does not evict the failure that follows it', () => {
  // THE BUG A REAL RUN FOUND. The patterns used to match `ok  <pkg>` and every
  // `<file>_test.go:NN:` line; against `go test -race -v ./...` those are most
  // of the output, so the budget filled with a hundred PASSING packages before
  // the stream reached the failing one. The `--- FAIL:` never made it in and
  // the summary came out as the word `FAIL`.
  const capture = createCapture('go-test', { tailBytes: 128, maxNotable: 60 });
  for (let i = 0; i < 200; i++) {
    capture.push(`=== RUN   TestPassing${i}\n`);
    capture.push(`    thing_test.go:${i}: some passing test logging\n`);
    capture.push(`--- PASS: TestPassing${i} (0.00s)\n`);
    capture.push(`ok  \tgithub.com/yorkie-team/yorkie/pkg/p${i}\t0.01s\n`);
  }
  capture.push('=== RUN   TestTreeEdit\n');
  capture.push('    tree_test.go:214: expected <p>ab</p>, got <p>a</p><p>b</p>\n');
  capture.push('--- FAIL: TestTreeEdit (0.02s)\n');
  capture.push('FAIL\tgithub.com/yorkie-team/yorkie/pkg/document/crdt\t0.3s\n');
  const { notable } = capture.finish();

  assert.ok(notable.some((l) => l.includes('--- FAIL: TestTreeEdit')), `evicted: ${notable.length} kept`);
  assert.ok(!notable.some((l) => /^ok\s/.test(l)), 'a passing package is not evidence');
  assert.ok(!notable.some((l) => l.includes('some passing test logging')));
  // The assertion output IS kept, by lookbehind — `go test` prints it directly
  // above the `--- FAIL:` it belongs to, which is the only place it is
  // distinguishable from the identical lines a passing test prints.
  assert.ok(
    notable.some((l) => l.includes('expected <p>ab</p>')),
    'the assertion above the failure was dropped',
  );
});

test('held context lines are released only by a failure, never on their own', () => {
  const capture = createCapture('go-test', { lookbehind: 4 });
  capture.push('    thing_test.go:1: passing chatter\n');
  capture.push('--- PASS: TestX (0.00s)\n');
  capture.push('    other_test.go:9: the assertion that matters\n');
  capture.push('--- FAIL: TestY (0.00s)\n');
  const { notable } = capture.finish();
  assert.deepEqual(notable, [
    '    other_test.go:9: the assertion that matters',
    '--- FAIL: TestY (0.00s)',
  ]);
});

test("go test's own `=== RUN` does not discard the assertion above it", () => {
  // THE SHAPE THAT LOSES THE ONLY USEFUL LINE. Whenever a failing subtest is
  // not the last under its parent, `go test` prints `=== RUN Parent/next` in
  // between the assertion and the `--- FAIL:` that makes it worth keeping.
  // Treated as "something else" it clears the lookbehind, and the summary
  // becomes the test's NAME with nothing about what it expected. A small lane
  // hides this because the tail rescues the line; the 40 MB `-race` lane this
  // subsystem exists for does not.
  const capture = createCapture('go-test', { lookbehind: 8 });
  capture.push('    tree_test.go:214: expected <p>ab</p>, got <p>a</p><p>b</p>\n');
  capture.push('=== RUN   TestTreeEdit/next_case\n');
  capture.push('--- FAIL: TestTreeEdit (0.02s)\n');
  const { notable } = capture.finish();
  assert.ok(
    notable.some((l) => l.includes('tree_test.go:214')),
    `the assertion was discarded: ${JSON.stringify(notable)}`,
  );
});

test('a lane whose first command fails cannot report pass', () => {
  // GitHub's default `run:` shell is `bash -e {0}`. Without the flag a
  // multi-command lane keeps going and reports the LAST command's status, so
  // `codegen-fresh` would ignore `buf generate` failing, find `api/` clean
  // because nothing regenerated, and remove a CI gate on a green run.
  const lane = {
    name: 'probe',
    title: 'probe',
    kind: 'generic',
    run: ['definitely-not-a-real-binary', 'echo still here'].join('\n'),
  };
  return runLane(lane, { cwd: tmpdir() }).then((r) => {
    assert.equal(r.status, 'fail', `a failed first command was invisible: ${JSON.stringify(r)}`);
    assert.notEqual(r.exitCode, 0);
  });
});

test('a line split across two writes is still matched', () => {
  const capture = createCapture('go-test');
  capture.push('--- FAIL: Test');
  capture.push('Split (0.0s)\n');
  assert.deepEqual(capture.finish().notable, ['--- FAIL: TestSplit (0.0s)']);
});

test('the notable buffer is bounded, and says how many it dropped', () => {
  const capture = createCapture('go-test', { maxNotable: 2 });
  for (let i = 0; i < 10; i++) capture.push(`--- FAIL: Test${i} (0.0s)\n`);
  const { notable, notableDropped } = capture.finish();
  // The FIRST ones: the first failing test in a run is usually the cause and
  // the rest are collateral.
  assert.deepEqual(notable, ['--- FAIL: Test0 (0.0s)', '--- FAIL: Test1 (0.0s)']);
  assert.equal(notableDropped, 8);
});

test('the CLI lists exactly the manifest, in order', () => {
  // Every real lane needs the Go toolchain, so the CLI is exercised through
  // `--list` and `--finish` — the two paths `ci.yml` depends on that do not
  // execute a lane. The lane paths are covered above through `runLanes`.
  const r = spawnSync(process.execPath, [SCRIPT, '--list'], { encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.deepEqual(r.stdout.trim().split('\n'), LANES.map((l) => l.name));
});

test('the CLI refuses a lane name that is not in the manifest', () => {
  // A typo in `ci.yml` would otherwise be a step that ran nothing, exited 0,
  // and left the lane reported as `skip` — a gate silently removed from CI.
  const r = spawnSync(process.execPath, [SCRIPT, 'lnit'], { encoding: 'utf8' });
  assert.equal(r.status, 2, r.stdout);
  assert.match(r.stderr, /no such lane: lnit/);
});

test('the CLI --finish exits 0 even when a lane failed', () => {
  // It runs `if: always()` after the lane that already reported the failure;
  // failing here a second time adds a red step that names nothing.
  withDir((dir) => {
    writeFileSync(
      reportPath(dir, 'lint'),
      JSON.stringify({ lane: 'lint', status: 'fail', summary: 'boom' }),
    );
    const r = spawnSync(process.execPath, [SCRIPT, '--finish', '--dir', dir], { encoding: 'utf8' });
    assert.equal(r.status, 0, r.stderr);
    assert.match(r.stdout, /1 failed/);
    const summary = readSummary(dir);
    assert.equal(summary.status, 'fail');
    assert.equal(summary.lanes.length, LANES.length);
  });
});

test('a report lands at one predictable path per lane', () => {
  withDir((dir) => {
    assert.equal(reportPath(dir, 'test'), path.join(dir, 'lane-test.json'));
  });
});

// ---------------------------------------------------------------------------
// Against THIS tree. See the header for why these three are not planted.
// ---------------------------------------------------------------------------

const ciWorkflow = () => readFileSync(path.join(REPO, '.github', 'workflows', 'ci.yml'), 'utf8');

test('every lane in the manifest is invoked by a step in ci.yml', () => {
  // The silent failure: add a lane here, forget the step, and the finish step
  // reports it as `skip` on every green run forever — a gate that exists in
  // the manifest and runs nowhere.
  const wf = ciWorkflow();
  const invoked = new Set(
    [...wf.matchAll(/run-lanes\.mjs ([a-z-]+)/g)].map((m) => m[1]).filter((n) => n !== '--finish'),
  );
  assert.deepEqual([...invoked].sort(), LANES.map((l) => l.name).sort());
});

test('ci.yml still runs the licence gate, where the CI-fix loop can see it', () => {
  // Moved here from harness-hooks.test.mjs when the step became a lane. The
  // fact being pinned is unchanged and the reason is unchanged: `make verify`
  // needs Node locally, and CI is the only workflow `agent-iterate-ci.yml`
  // subscribes to — a gate that reds anywhere else stops an agent-managed PR
  // with nothing watching it. What changed is where the command is spelled,
  // so the assertion is now made of two halves that must BOTH hold.
  assert.match(ciWorkflow(), /run-lanes\.mjs license\b/);
  assert.equal(laneByName('license').run, 'node scripts/verify-license.mjs');
});

/**
 * `ci.yml`'s jobs, by id, as the text of each. Text, not parsed YAML: this
 * suite runs under plain `node --test` in `docs.yml`, with no `yaml` package
 * installed. A job is a two-space-indented key under `jobs:`.
 */
function ciJobs(wf = ciWorkflow()) {
  const body = wf.slice(wf.indexOf('\njobs:\n') + 1);
  const jobs = new Map();
  let name = null;
  for (const line of body.split('\n').slice(1)) {
    const m = /^  ([a-z][\w-]*):\s*$/.exec(line);
    if (m) {
      name = m[1];
      jobs.set(name, '');
    } else if (name) {
      jobs.set(name, `${jobs.get(name)}${line}\n`);
    }
  }
  return jobs;
}

/** The job ids that run at least one lane (not counting `--finish`). */
const laneJobs = (jobs) => [...jobs].filter(([, text]) => /run-lanes\.mjs [a-z]/.test(text)).map(([id]) => id);

/** The one job that runs `--finish`, as [id, text]. */
function finishJob(jobs) {
  const found = [...jobs].filter(([, text]) => text.includes('run-lanes.mjs --finish'));
  assert.equal(found.length, 1, `expected exactly one job running --finish, found ${found.map(([id]) => id)}`);
  return found[0];
}

test('the lanes run in more than one job, so the reports have to be merged', () => {
  // The premise of the three guards below. If the lanes ever move back into
  // one job, the aggregator is dead weight and these guards should go with it.
  const jobs = laneJobs(ciJobs());
  assert.deepEqual(jobs.sort(), ['build', 'coverage', 'race']);
});

test('every job that runs a lane uploads its reports, unsummarised, for the merge', () => {
  // A lane job that uploads nothing leaves its lanes reported as `skip` on
  // every run — a red `-race` suite would summarise as "did not run".
  // `summary.json` stays out of each job's artifact: every invocation writes
  // one over the lanes IT ran, and with three in one merged directory the
  // survivor would depend on unpack order unless `--finish` rewrote it.
  const jobs = ciJobs();
  for (const id of laneJobs(jobs)) {
    const text = jobs.get(id);
    const at = text.indexOf(`name: ci-lane-reports-${id}\n`);
    assert.ok(at > 0, `${id}: no upload named ci-lane-reports-${id}`);
    const step = text.slice(text.lastIndexOf('- name:', at), text.indexOf('\n      - ', at) >>> 0);
    assert.match(step, /if:\s*always\(\)/, `${id}: the upload must run on a red job`);
    assert.match(step, /uses: actions\/upload-artifact@/, `${id}: the step is not an upload`);
    assert.match(step, new RegExp(`${REPORT_DIR.replace('.', '\\.')}/`), `${id}: does not upload ${REPORT_DIR}/`);
    assert.match(step, /!\.ci-reports\/summary\.json/, `${id}: must not carry its own summary.json`);
    assert.match(step, /include-hidden-files:\s*true/, `${id}: a hidden directory uploads nothing without this`);
    assert.match(step, /overwrite:\s*true/, `${id}: a re-run must replace the earlier attempt's reports`);
    assert.doesNotMatch(text, /run-lanes\.mjs --finish/, `${id}: summarises only its own lanes`);
  }
});

test('ci.yml finishes the summary over every lane job, unconditionally, and uploads it', () => {
  // Without `--finish` under `always()` there is no summary.json on a red
  // run, which is every run the consumer cares about. It has to wait for
  // EVERY lane job — one it does not `need` may still be running — and it
  // has to see `LANE_BASE_SHA` exactly as `build` does, or `proto-breaking`
  // reports `skip` on every push instead of `filtered`.
  const jobs = ciJobs();
  const [id, text] = finishJob(jobs);
  const needs = /^    needs: \[([^\]]*)\]/m.exec(text)?.[1].split(',').map((s) => s.trim()) ?? [];
  for (const lane of laneJobs(jobs)) assert.ok(needs.includes(lane), `${id} does not wait for ${lane}`);
  assert.match(/^    if: (.*)$/m.exec(text)?.[1] ?? '', /\balways\(\)/, `${id} must run when a lane job failed`);
  const baseSha = /^      LANE_BASE_SHA: (.*)$/m;
  assert.equal(baseSha.exec(text)?.[1], baseSha.exec(jobs.get('build'))?.[1]);
  assert.ok(baseSha.exec(text), `${id} has no LANE_BASE_SHA`);
  // Downloads every lane job's artifact into the reports directory, merged.
  const download = text.indexOf('actions/download-artifact@');
  assert.ok(download > 0, `${id} downloads nothing`);
  assert.ok(download < text.indexOf('run-lanes.mjs --finish'), `${id} must download before it summarises`);
  assert.match(text, /pattern: ci-lane-reports-\*/);
  assert.match(text, /merge-multiple: true/);
  assert.match(text, new RegExp(`path: ${REPORT_DIR.replace('.', '\\.')}/`));
  // ...and uploads the merged directory, hidden files included.
  const upload = text.indexOf('actions/upload-artifact@', text.indexOf('run-lanes.mjs --finish'));
  assert.ok(upload > 0, `${id} does not upload after summarising`);
  assert.match(text.slice(upload), new RegExp(`path:\\s*${REPORT_DIR.replace('.', '\\.')}/`));
  assert.match(text.slice(upload), /include-hidden-files:\s*true/);
  assert.match(text.slice(upload), /overwrite:\s*true/, `${id}: a re-run must replace the earlier attempt's artifact`);
});

test('Codecov is uploaded from the job that writes coverage.txt, and only there', () => {
  // Since the split, the profile and its upload can drift apart: the race
  // job writes no `coverage.txt`, and codecov-action uploads nothing and
  // stays green when the file is missing — so a swapped lane would end
  // coverage reporting with no red signal anywhere.
  const jobs = ciJobs();
  const codecov = [...jobs].filter(([, text]) => text.includes('codecov/codecov-action@')).map(([id]) => id);
  const coverage = [...jobs].filter(([, text]) => /run-lanes\.mjs coverage\b/.test(text)).map(([id]) => id);
  assert.equal(coverage.length, 1, `expected one job running the coverage lane, found ${coverage}`);
  assert.deepEqual(codecov, coverage, 'the Codecov upload must sit in the job that runs the coverage lane, and nowhere else');
  const text = jobs.get(coverage[0]);
  assert.match(text.slice(text.indexOf('codecov/codecov-action@')), /files: \.\/coverage\.txt\b/);
  assert.ok(laneByName('coverage').run.includes('-coverprofile=coverage.txt'), 'the coverage lane no longer writes coverage.txt');
});

test('the merged artifact is the one agent-iterate-ci.yml downloads', () => {
  // The consumer is a shared workflow synced from upstream, and it names the
  // artifact as a literal. Renaming either side alone leaves the CI-fix loop
  // diagnosing from the log tail with nothing to say the reports went missing.
  const [, text] = finishJob(ciJobs());
  const upload = text.slice(text.indexOf('actions/upload-artifact@', text.indexOf('run-lanes.mjs --finish')));
  const produced = /^\s+name: (\S+)$/m.exec(upload)?.[1];
  const consumer = readFileSync(path.join(REPO, '.github', 'workflows', 'agent-iterate-ci.yml'), 'utf8');
  const step = consumer.slice(consumer.indexOf('- name: Download the CI lane reports'));
  assert.ok(step.length < consumer.length, 'agent-iterate-ci.yml has no lane-report download step');
  const consumed = /^\s+name: (\S+)$/m.exec(step.slice(step.indexOf('with:')))?.[1];
  assert.equal(produced, 'ci-lane-reports');
  assert.equal(consumed, produced);
});

test('the reports directory is gitignored, and is not the scratch one', () => {
  // `.harness-reports/` was already taken: `scripts/agent/novelty.test.mjs`
  // creates throwaway git repositories under it. Sharing the name would put a
  // nested `.git` inside the artifact upload's search root.
  const ignore = readFileSync(path.join(REPO, '.gitignore'), 'utf8');
  assert.match(ignore, new RegExp(`^${REPORT_DIR.replace('.', '\\.')}/$`, 'm'));
  assert.notEqual(REPORT_DIR, '.harness-reports');
  assert.match(ignore, /^\.harness-reports\/$/m, 'the scratch directory must stay ignored too');
});

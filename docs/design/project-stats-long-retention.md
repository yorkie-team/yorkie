---
title: project-stats-long-retention
target-version: 0.7.18
---

# Project Stats Long-Retention Windows

## Problem

[Project Stats Warehouse MV](project-stats-warehouse-mv.md) put the six
warehouse-backed metrics — active users, documents, clients, channels, sessions,
and peak sessions per channel — on synchronous HLL materialized views
(`mv_*_hll_daily`). A synchronous view is a rollup index physically part of its
base table: it shares the base partitions and the base lifetime. StarRocks
rewrites the `DATE(timestamp)` queries onto it at read time, so nothing in Go
reads the view directly.

That design left event retention as an explicit Non-Goal, and its Risks section
flagged what happens when retention arrives. The event tables carry no
`PARTITION BY` and no TTL today, so nothing is purged and every metric window is
served from the full history. The dashboard renders windows up to 12 months.

Retaining raw events for 12 months is expensive — the largest event table is
already past a billion rows — while the daily HLL summary is orders of magnitude
smaller (a billion `session_events` rows roll up to a few million daily sketch
rows, most tables to a few thousand). The moment event retention is added
(partition the base tables by day, drop old partitions), a synchronous rollup
loses those days with its base, and any window longer than the base retention —
the 3- and 12-month views — breaks.

**The daily summary has to outlive the base table.**

### Goals

- Serve windows up to 12 months after raw-event TTL is enabled, with latency
  driven by the number of days in the window, not the number of events.
- Keep the numbers identical to what the MV path returns today.
- Bound raw-event storage to a short retention while retaining daily summaries
  for the full product window.

### Non-Goals

- Exact distinct counts. HLL error (~0.2–1.7%) was accepted in v0.7.15.
- Changing the metric set, the API, or the `MetricPoint` shape.
- Per-project or viewer-chosen local-day boundaries. Days stay UTC, as in the
  MV design; the reserved ingest-time-local-date path there still applies.

## What doesn't work: an asynchronous MV

The obvious idea is a StarRocks asynchronous materialized view — a separate table
with its own partitioning and TTL and automatic query rewrite. Tested on
StarRocks 3.3.9:

- Auto query-rewrite works well, even rewriting raw-timestamp predicates onto
  the MV.
- Retention does **not** decouple. A partitioned async MV tracks its base
  partitions: when a base partition is dropped, the next refresh (manual `SYNC`
  or triggered by ingest) drops the corresponding MV partition too. The async MV
  cannot keep a day whose base partition was purged.
- Minimal repro: partitioned base + partitioned async MV with
  `partition_ttl_number`; drop an old base partition; `REFRESH ... WITH SYNC
  MODE`; the MV loses that partition.

The TTL knobs also point the wrong way. `partition_ttl` / `partition_ttl_number`
retain only the *most recent* N partitions, and StarRocks documents that outdated
MV partitions "will not be involved in the query plan, and the query will be
executed on the base tables to guarantee the consistency of data"
([partitioned MV docs][smv]). That is the opposite of what long retention needs —
the MV holding *fewer* days than the base and deferring the rest to a base that,
once purged, has nothing left to give back. An async MV is structurally a
hot-data optimization, not a long-retention store.

So the summary cannot be anything StarRocks maintains as a dependent of the base
table. It has to be a plain table the base cannot reach.

## Design: decoupled daily summary + dual read

Keep the synchronous MVs for the fresh path. Add an independent per-metric
summary table with its own long TTL, fill it with a scheduled idempotent job,
and split every read against the summary's coverage: the days it holds from the
summary, the days outside that range from the MV.

### Summary tables

One `AGGREGATE KEY` table per event table, mirroring the five MVs, each holding a
day-grained `HLL_UNION` sketch:

```sql
CREATE TABLE sum_user_hll_daily (
    project_id VARCHAR(64),
    dt         DATE,
    user_hll   HLL HLL_UNION
) ENGINE = OLAP
AGGREGATE KEY(project_id, dt)
PARTITION BY date_trunc('day', dt)
DISTRIBUTED BY HASH(project_id)
PROPERTIES (
    "replication_num"       = "1",
    "partition_live_number" = "465"   -- ~15 months
);
```

`sum_document_hll_daily` and `sum_channel_hll_daily` follow the same shape.
`sum_session_hll_daily_ch` adds `channel_key` to the key, which is the grain the
per-channel peak is computed from. `sum_client_hll_daily` adds `event_type`,
matching the MV that carries it. A sixth table, `sum_session_peak_daily`, holds
the finished daily peak as a plain integer; it is the one summary with no sketch
in it, for the reasons below.

#### The session summary carries a coarse rollup

`channel_key` in the key is what the per-channel peak is derived from, and it is
also what makes the plain sessions total and series expensive: they union every
channel-day sketch of a project just to count distinct sessions. On a project
with high channel cardinality that is millions of sketches per read, which alone
overruns the dashboard's per-query budget.

The table therefore declares a rollup keyed by `(project_id, dt)`:

```sql
CREATE TABLE sum_session_hll_daily_ch (
    project_id  VARCHAR(64),
    dt          DATE,
    channel_key VARCHAR(128),
    session_hll HLL HLL_UNION
) ENGINE = OLAP
AGGREGATE KEY(project_id, dt, channel_key)
PARTITION BY date_trunc('day', dt)
DISTRIBUTED BY HASH(project_id)
ROLLUP (rl_session_daily (project_id, dt, session_hll))
PROPERTIES ("replication_num" = "1", "partition_live_number" = "465");
```

`(project_id, dt)` is a key prefix, so StarRocks can answer any read that does
not mention `channel_key` — the sessions total and series — from
`rl_session_daily`, one row per day, and keeps the base index for whatever does.
The only remaining channel-grained reader is the refresh job that computes the
daily peak; the peak read path does not touch this table at all (next section).

The sessions reads name the rollup rather than leave it to the optimizer:
`FROM rl_session_daily [_SYNC_MV_]`. Planned alone, the summary branch picks the
rollup on its own, and inside the dual read it does on StarRocks 3.3.9. On
3.3.22 it does not: whenever the fresh branch of the same `UNION ALL` rewrites
onto `mv_session_hll_daily_ch`, the summary branch is planned on the channel-day
base index. On the largest production project that was ~390k sketches and
~1.2 GB per 3-month query, enough to miss the dashboard's 3 s deadline. A
`GROUP BY dt` in the branch, reordering the branches, a CTE, and
`enable_sync_materialized_view_rewrite` do not change that; the hint plans the
summary on the rollup and the fresh branch on its MV on both versions, with the
same results. `[_SYNC_MV_]` is documented for synchronous materialized views,
but a rollup index answers to it as well: on 3.3.22 both the inline
`ROLLUP (...)` clause above and the `ALTER TABLE ... ADD ROLLUP` below produce
an index that `FROM <name> [_SYNC_MV_]` resolves, planning as
`TABLE: sum_session_hll_daily_ch / rollup: rl_session_daily`.

Naming the index gives up the optimizer's own fallback: a cluster without the
rollup answers the hinted read with `Unknown table` instead of planning on the
base index, and `GetProjectStats` runs its warehouse reads in one `errgroup`,
so left alone that would be the whole stats response. Each sessions read
therefore runs again on `sum_session_hll_daily_ch` — the plan it had before the
hint — when StarRocks answers it with `Unknown table`, and the server logs a
warning. Only that message counts: StarRocks reports every analysis error as
5502, and a timeout or a lost BE also arrives as a server error; those are the
read's own answer and are returned as before. Deciding per read keeps the
answer tied to the query it is about: nothing is cached, so the next read picks
up a rollup that has finished building, or one that was dropped.

This is the one exception to the loud error the *Fallback* section prefers, and
the per-query fallback reserved there, limited to the rollup: it is an index of
a table that exists, so the fallback reads the same summary rows and returns
the same numbers, more slowly. A missing summary *table* has nothing
correct to fall back to inside the summary, and stays a loud error.

Both provisioning scripts add the rollup after the routine loads, unless it is
queryable, listed, or still being built, then wait up to two minutes on the
hinted read, which resolves when the build reaches `FINISHED`; `desc <table>
all` is not the same wait, since it lists the index while the build is still
running. Like the views, the rollup is an optimization once the reads fall
back without it, so nothing in that step fails the run: a failed `ALTER` or a
build still running is logged, and failing would only fail the analytics
release and rerun the whole script under the Job's `backoffLimit`.

The coverage probe still reads `sum_session_hll_daily_ch`; the rollup is written
in the same load, so the two hold the same days.
`TestE2EDualReadStaysOnTheRollups` checks the plan, and the local stack pins
3.3.22 so that it checks the engine production runs.

A rollup rather than a second summary table: StarRocks maintains it on insert, so
the refresh job, the read path, and the retention property all stay as they are —
no second table to backfill, schedule, and keep in sync. A cluster whose summary
table predates this rollup adds it in place, which is one scan of the summary:

```sql
ALTER TABLE sum_session_hll_daily_ch
    ADD ROLLUP rl_session_daily (project_id, dt, session_hll);
```

This is the pattern StarRocks recommends directly: for HLL distinct counts, "when
the data volume is large, it is better to create a corresponding rollup table for
high frequency HLL queries" ([HLL docs][hll]). The summary table is that rollup,
kept independent so it can also outlive the base.

Two properties do the work:

- **A plain table, not a base-tracking view.** Nothing links it to the base
  partitions, so a base partition drop cannot touch it. This is the whole point
  the async MV could not deliver.
- **`AGGREGATE KEY` + `HLL_UNION` makes inserts idempotent.** Re-inserting a day
  merges its sketch into the existing one instead of duplicating it, so the
  ingest job can reprocess a day safely.

Retention is 15 months — the 12-month product window plus a buffer — via
`partition_live_number` on the daily partitions.

#### Peak sessions gets a precomputed integer summary

Peak sessions per channel is the only metric whose summary is keyed by channel,
so it is the only one whose read cost scales with channels x days; every other
metric scales with days alone. Measured on production StarRocks 3.3.9 over a
3-month window on a project with ~4,900 channels — about 280k rows in
`sum_session_hll_daily_ch` — the peak series took ~2.24s while every other
metric came in under 0.7s. The dashboard's admin RPC deadline is a fixed 3s, and
the 3-month view intermittently blew through it.

`rl_session_daily` cannot help here. The rollup pre-merges the sketches to
`(project_id, dt)`, which is exactly the breakdown peak needs to keep: the peak
is the maximum *across* channels of each channel's distinct sessions, so the
per-channel cardinality has to be computed before it can be maximised. A rollup
aggregates with the column's own aggregate function — it can `HLL_UNION`, it
cannot `MAX` over a sketch.

So the daily peak is precomputed and stored as a number. It is independent per
day — the peak of a window is the maximum of its daily peaks — so nothing about
it needs to stay mergeable as a sketch:

```sql
CREATE TABLE IF NOT EXISTS sum_session_peak_daily (
    project_id    VARCHAR(64),
    dt            DATE,
    peak_sessions BIGINT MAX
) ENGINE = OLAP
AGGREGATE KEY(project_id, dt)
PARTITION BY date_trunc('day', dt)
DISTRIBUTED BY HASH(project_id)
PROPERTIES ("replication_num" = "1", "partition_live_number" = "465");
```

`BIGINT MAX` plays the role `HLL_UNION` plays for the sketch tables: re-inserting
a day merges into the existing row — taking the larger of the two values —
instead of appending a second one, so the refresh job can reprocess a day
safely. Partitioning and retention are identical to the other five.

A 3-month read now touches ~91 rows instead of ~280k, and, more to the point,
stops depending on how many channels the project has. It adds no approximation
of its own: the stored integer is a maximum of per-day HLL estimates, and the
window value is a maximum of those, with no sketch and no cross-day union
anywhere in the path.

### Daily ingest job

A scheduled, idempotent insert per metric, reprocessing a 7-day lookback so late
ingestion and retries are covered:

```sql
INSERT INTO sum_user_hll_daily
SELECT project_id, DATE(timestamp) AS dt, HLL_UNION(HLL_HASH(user_id))
FROM user_events
WHERE DATE(timestamp) >= <today-7> AND DATE(timestamp) < <today>
GROUP BY project_id, DATE(timestamp);
```

The `GROUP BY` needs `HLL_UNION` around `HLL_HASH` — a bare `HLL_HASH` under a
`GROUP BY` is rejected as "must be an aggregate expression", the same shape the
`mv_*_hll_daily` DDL uses. `HLL_UNION` on the target column then merges the
re-inserted days, so the 7-day window is safe to repeat every run. A one-time
backfill over the full base history seeds the table before the job takes over.

**Peak is derived from the session summary, not from the base.** Its statement
reads the rows the session insert has just written, over the same 7-day window:

```sql
INSERT INTO sum_session_peak_daily
SELECT project_id, dt, MAX(session_count) FROM (
    SELECT project_id, dt, channel_key, HLL_UNION_AGG(session_hll) AS session_count
    FROM sum_session_hll_daily_ch
    WHERE dt >= <today-7> AND dt < <today>
    GROUP BY project_id, dt, channel_key
) c
GROUP BY project_id, dt;
```

Two reasons, and the backfill uses the same shape for both. First, cost: the
session summary is orders of magnitude smaller than `session_events`, so this is
a scan of the summary rather than a second full scan of a billion-row base.
Second, and the one that actually decides it: the number stored this way is
*exactly* the maximum of the per-day HLL estimates the summary already holds —
the same quantity, off the same sketches, that the read path itself computed for
those days before the table existed. Precomputed history and freshly computed
days therefore agree by construction, instead of being two estimates of the same
thing derived from two different scans and expected to coincide.

The price is an ordering constraint: the peak statement must run after the
session-summary insert in the same script, in both the backfill and the daily
refresh, or it maximises over a day the summary does not hold yet. It is written
last in both scripts rather than directly after the session insert, which
satisfies the constraint and one more: these scripts are piped to `mysql`, which
stops at the first failing statement, and the wrappers only log that the
summaries could not be written. A newly added statement placed mid-script can
therefore skip the ones below it silently — a summary left empty reads as
covering nothing, which is correct but puts that metric back on whole-history
base scans, and after raw TTL loses the history outright. The same reasoning
puts the `CREATE TABLE` last in the DDL script. The statements are commented to
that effect where they live.

The job runs as a **Kubernetes CronJob** — a `starrocks/fe-ubuntu` container
running the idempotent SQL through the MySQL client, the same image and access
path the MV migration Jobs already use — not a StarRocks native `SUBMIT TASK`.
The reasons: retries, run history, alerting, and deployment ownership are native
to a CronJob and to the existing analytics ops tooling, whereas a native task
fails silently inside the cluster. The manifests live beside the MV migration in
the analytics deployment (`build/charts/yorkie-analytics/.../starrocks/`), with
`concurrencyPolicy: Forbid` and history limits.

### Read path (dual read)

Cut the requested window against the days the summary actually holds. Coverage
is a range, `[MIN(dt), MAX(dt) + 1)` clamped to today, and the window cuts into
three half-open ranges on it:

- `pre = [from, floor)` — below the summary's first row, served by the base.
- `hist = [floor, boundary)` — the covered days, served by the summary.
- `fresh = [boundary, to)` — above the summary's last row, served by the base.

Any of the three may be empty. They are disjoint by day and their union is
exactly `[from, to)`, which is what keeps a subject counted once and every day
counted at all. In the steady state — a backfilled summary, a window inside the
product window — `pre` is empty and the read is the two-branch dual read it has
always been, byte for byte.

**The ends of the coverage are the summary's own, not today.** Splitting at a
fixed today assumes the summary is complete through yesterday, but it is only
complete through the days the refresh job has processed. With a once-daily job
the summary sits at `today - 2` for most of the day, and the day in between —
yesterday — lands in neither half: not in the summary, which has no row for it,
and not in the base half, which starts at today. It reads as zero, a V-shaped
dip in the series, and drags every total that includes it down with it.

So the upper end is `MAX(dt) + 1` per summary table, clamped to today:

- `MAX(dt) + 1` is the first day the summary does not hold, whatever the refresh
  cadence, and it self-corrects after a missed or failed run.
- Clamping to today keeps a backfill that included the running day from serving
  a partial sketch for today.
- An empty summary covers nothing, so the whole window is read from the base.

**And the lower end is `MIN(dt)`, because `MAX(dt)` alone is a watermark, not a
coverage set.** A day *below* `MAX(dt)` that the summary does not hold would
otherwise be read from the summary, return nothing, and draw as zero with
nothing logged. That is not hypothetical for a summary table introduced onto a
cluster where `SummaryEnabled` is already on — `sum_session_peak_daily` is the
first such table: if the refresh CronJob's 7-day window writes before the
one-time backfill runs, `MAX(dt)` jumps to yesterday over a table holding one
week, and a 3-month window draws ~83 days as zero. Probing `MIN(dt)` alongside
`MAX(dt)` routes those days to the base instead.

**What the floor does not fix is a hole *inside* the range.** The probe is
global rather than per project — one `MIN` and one `MAX` per table across every
project — so a day missing for one project only still sits between the two ends,
is still read from the summary, and still comes back as zero. Contiguity there
remains something the writers provide: the backfill covers full history and the
CronJob reprocesses a 7-day lookback, so an interior hole heals within a week.
The floor fixes a summary that *starts* later than the window; it does not turn
`MAX(dt)` into a coverage set.

The cost is honest to state too. A window reaching back before any summary data
now runs an extra base branch that returns nothing, and after raw TTL the days
it covers are simply not available anywhere — the read reports them as absent
rather than as zeroes, which is the difference that matters.

Both ends are read per summary table, since a partly-failed refresh can leave
them at different days, but in one round trip for all six and cached for a
minute: `GetProjectStats` fans out eleven metric queries at once, and the values
move at most once per refresh run. A stale-by-a-minute coverage only means a day
is read from the base that the summary could already have served — slower for
one query, never wrong.

**Series** metrics (`GetActiveUsers`, …) are per-day and independent, so no
cross-day work is needed. Read the covered days from the summary and the rest
from the base, then concatenate:

```sql
-- the covered days, from the summary
SELECT dt, HLL_UNION_AGG(user_hll) AS v
FROM sum_user_hll_daily
WHERE project_id = '%s' AND dt >= '%s' AND dt < '%s'   -- [floor, boundary)
GROUP BY dt ORDER BY dt;
-- the days below the floor and the days above the boundary, from the base
-- (MV rewrite path), one branch each
```

`HLL_UNION_AGG` already returns the merged cardinality (a bigint), so it is not
wrapped in `HLL_CARDINALITY` — doing so reads the count back as an HLL and yields
zero. Use `HLL_UNION_AGG(col)` to count, or `HLL_RAW_AGG(col)` / `HLL_UNION(col)`
when a merged sketch is needed.

**Totals** (`GetActiveUsersCount`, …) are a distinct over the whole window, so
the base days and the covered days must be **unioned, never summed** — a subject
active in more than one range must count once. The union happens in the engine,
over a `UNION ALL` of the summary sketches and the base ranges' own, with
cardinality taken exactly once:

```sql
SELECT HLL_UNION_AGG(sketch) FROM (
    SELECT HLL_UNION(HLL_HASH(user_id)) AS sketch FROM user_events
     WHERE project_id = '%s'
       AND DATE(timestamp) >= '%s' AND DATE(timestamp) < '%s'      -- [from, floor)
     GROUP BY DATE(timestamp)                                      -- omitted when the summary reaches the window
    UNION ALL
    SELECT user_hll AS sketch FROM sum_user_hll_daily
     WHERE project_id = '%s' AND dt >= '%s' AND dt < '%s'          -- [floor, boundary)
    UNION ALL
    SELECT HLL_UNION(HLL_HASH(user_id)) AS sketch FROM user_events
     WHERE project_id = '%s'
       AND DATE(timestamp) >= '%s' AND DATE(timestamp) < '%s'      -- [boundary, to)
     GROUP BY DATE(timestamp)                                      -- one sketch per day: the MV's own shape
) t;
```

`HLL_UNION_AGG` accepts both a stored `HLL` column and a merged `HLL_UNION(...)`
sketch, so the ranges compose losslessly. Adding two cardinalities across a
split would over-count; this design never does. The two base branches are the
same shape with different bounds, and each is emitted only when its range is
non-empty — in the steady state only the `[boundary, to)` one is.

### Keeping the fresh half on the rollup

The fresh half is only cheap while StarRocks serves it from the sync MV, and two
things decide whether it does. Both were measured with `EXPLAIN` on 3.3
(single-partition bases, as deployed):

- **Reference `timestamp` only through `DATE(timestamp)`.** `mv_*_hll_daily`
  carries `mv_dt = DATE(timestamp)` and no raw `timestamp` column, so a query
  that mentions raw `timestamp` drops out of the rollup's candidate set:
  `rollup: client_events` instead of `rollup: mv_client_hll_daily`. Raw bounds do
  prune partitions on a date-partitioned base (`partitions=1/7` vs `7/7`), but
  that is a false economy — the MV holds one row per (project, day), so all of
  its partitions together are far cheaper than one raw partition of the base.
- **Aggregate inside each `UNION ALL` branch.** A branch that projects one
  `HLL_HASH(id)` per row leaves the `HLL_UNION_AGG` above the union, and
  StarRocks cannot push that into the rollup — the branch full-scans the base
  even with a DATE-only predicate. `HLL_UNION(HLL_HASH(id)) GROUP BY
  DATE(timestamp)` matches the MV's own shape and rewrites. (`HLL_RAW_AGG` does
  not.) HLL union is associative, so merging one sketch per day instead of one
  per row is the same distinct count.

The series and peak builders already aggregate in-branch, so for them the
DATE-only predicate is enough; the totals need both. Both rules apply to the
`[from, floor)` branch exactly as they do to `[boundary, to)` — the two are the
same SQL with different bounds, emitted from one helper per builder precisely so
a future edit cannot fix one and forget the other.

**Peak sessions** needs no cross-range union: it is `MAX` over independent
`(day, channel)` distinct counts, so each day stands alone. Its summary half and
its base halves have different shapes on purpose. The summary half reads the
finished peak straight out of `sum_session_peak_daily`, one plain integer per
`(project, day)` — written as `MAX(peak_sessions) ... GROUP BY dt` rather than as
a bare column read, so the result does not depend on the aggregate table having
merged its duplicate keys at read time. A base half has no precomputed row to
read, so it is unchanged: the base rollup, `APPROX_COUNT_DISTINCT` per
`(day, channel)`, and the daily `MAX` taken in-branch.

Peak therefore carries its own metric descriptor, whose summary table is
`sum_session_peak_daily`, and that descriptor joins the list the coverage probe
walks. The peak table is written after the session summary and can lag it, so the
two have genuinely different coverage; a read has to split on the coverage of the
table it actually touches, and the way to guarantee that is for the descriptor
that names the table and the descriptor the caller probes to be the same value.

**The window peak is reduced from its own series, not queried again.** The series
and the total scanned the same per-`(day, channel)` buckets and reduced them with
the same `MAX`, which made the total exactly the `MAX` of the series the sibling
goroutine was already computing — measured at ~2.19s against the series' ~2.24s
on the same 3-month window, identical values, the two scans contending for the
same data. So `GetProjectStats` takes the maximum over the series after its
errgroup joins, and the peak-total query is gone from the warehouse interface,
the dummy, and the StarRocks implementation.

This reduction is exact for peak, and only for peak. `MAX` over independent
buckets is associative, so the maximum of the daily maxima is the window maximum.
The other five metrics are distinct counts whose window total is an HLL union
across days — neither the maximum nor the sum of their daily values — which is
why each of them keeps a total query of its own.

**Fallback.** The fallback is the `SummaryEnabled` flag, which gates the whole
dual read and defaults off. A cluster that has not created the summaries leaves
it off and runs the base-scan path unchanged — byte-identical to today. The flag
is turned on per environment only after the summary tables exist and are
validated (see Deployment sequencing). Unlike the MV design's rewrite — which
falls back to a base scan per query automatically — this dual read names the
summary table directly, so a misconfiguration (flag on, table missing) surfaces
as a loud read error rather than a silent slow path; that is deliberate, since
the flag is only ever enabled behind the validation gate. What that loud error
is not is *local*: the coverage probe names every summary table in one statement,
so one missing table fails the split for all metrics at once (see Deployment
sequencing). An automatic per-query fallback (catch a missing-table error, retry
the retained base query) is a reserved hardening if a cluster ever needs the flag
on before every summary exists. The one exception is `rl_session_daily`, an
index of a summary table rather than a table: while it does not resolve, the
sessions reads run again on that table's channel-day index, correct and
slower, and the server logs a warning on each (see *The session summary carries
a coarse rollup*).

**The flag-off path is only a lossless default before raw TTL.** It is
byte-identical and complete only while the base still holds the full history —
i.e. before step 6 enables the 90-day TTL. Once the base is trimmed to 90 days,
turning `SummaryEnabled` off no longer reproduces the long windows: a 3-/12-month
read then silently returns the last 90 days without erroring. So disabling the
flag is a valid rollback only up to the TTL step; after it, rollback means
repairing or backfilling the summaries (or temporarily restoring raw retention),
not just flipping the flag. This is the other reason TTL is sequenced last and
gated on the summary being trusted.

This is the one place the design reverses a decision from
[project-stats-warehouse-mv](project-stats-warehouse-mv.md): that design kept the
warehouse schema out of the Go server and let the rewrite union the sketches.
Automatic rewrite cannot span two tables with different lifetimes, so the
long-retention read has to name the summary table and write the `HLL_UNION_AGG`
by hand. The fallback is what keeps that from hard-coding the schema into every
cluster.

### Base partitioning and TTL

The read path and summary are correct with the base tables exactly as they are
today; partitioning and TTL are what make the summary *necessary* and what
realise the storage saving. They come last.

Existing event tables carry no `PARTITION BY`. StarRocks 3.3 has no in-place
path to add it: `ALTER TABLE ... PARTITION BY date_trunc(...)` on an
unpartitioned table is accepted and its optimize job reaches `FINISHED`, but
the table is left unpartitioned (rehearsed on 3.3.22). So each table is
recreated with expression partitioning and reloaded:

```sql
CREATE TABLE user_events_p ( ... same columns ... ) ENGINE = OLAP
DUPLICATE KEY(project_id, user_id, timestamp)
PARTITION BY date_trunc('day', timestamp)
DISTRIBUTED BY HASH(project_id)
PROPERTIES ("replication_num" = "1", "partition_ttl" = "90 DAY");
```

Fresh installs create this shape directly, minus the TTL: the init DDL in the
chart and the local stack partitions by day but sets no `partition_ttl`. The
partitioning is what makes retention a partition drop rather than a delete, and
it costs a fresh install nothing; the TTL is what shortens retention, and on a
fresh install there is nothing behind it — the summary ingest job ships outside
this chart and `SummaryEnabled` defaults off, so a TTL at install time would
silently truncate windows longer than 90 days. Retention is added last, per
cluster, once its summaries are validated, and how depends on where the cluster
started:

- **A fresh install** already has the partitioned tables, so it only adds the
  property: `ALTER TABLE <t> SET ("partition_ttl" = "90 DAY")`. Rehearsed on
  3.3.9 and 3.3.22: the `ALTER` is accepted on an expression-partitioned table,
  and the next scheduler tick drops the partitions outside the window.
- **An existing cluster** gets the TTL on the replacement table it creates in
  step 1 of the migration below, which runs only after its summaries are
  validated.

`CREATE TABLE IF NOT EXISTS` skips a table that exists, so existing clusters
still need the migration below.

**`partition_ttl`, not `partition_live_number`.** Both work on expression
partitions in 3.3.22. `partition_live_number = 90` keeps the 90 newest
partitions that *exist*, so a project with quiet days retains more than 90
calendar days; `partition_ttl = "90 DAY"` drops by calendar date, which is what
"90-day retention" means everywhere else in this design. Future-dated
partitions are kept by both. `partition_retention_condition` is v3.5+ only.

**TTL drops are immediate and final.** The partition scheduler runs every
`dynamic_partition_check_interval_seconds` (600s by default), and its first
tick after the new table receives data force-drops every partition outside the
window — not recoverable from the recycle bin. The pre-migration table is the
only backup, so it is renamed aside (`<t>_old`) rather than dropped until the
long windows are verified.

**The routine load follows the table id, not its name.** After `ALTER TABLE
<t> SWAP WITH <t>_p` (or a `RENAME` chain), a resumed job keeps writing into
the old table object under its new name. Resuming is therefore the wrong move;
the job is recreated against the new table at the offset where it stopped:

1. Create `<t>_p` and its sync MV. MV names are unique per database, not per
   table, so it takes a temporary name (`<mv>_p`) until the old table is gone.
   Wait for the build to reach `FINISHED` before the copy in step 3. The copy
   creates the day partitions, and a partition created while the build is
   pending conflicts with it: on 3.3.22 the build is `CANCELLED` ("Alter job
   conflicts with partition creation") and the table is left without its MV,
   or the `INSERT` itself fails with "number of partition's index is not equal
   with schema's". `desc <t>_p all` is not the wait, since it lists the index
   while the build is still running. Read the build state instead: in `SHOW
   ALTER MATERIALIZED VIEW`, the latest row whose `TableName` and
   `RollupIndexName` both match. 3.3.22 ignores a `WHERE TableName = ...`
   filter there.
2. `PAUSE ROUTINE LOAD FOR <t>`; record `Progress` — the last *consumed*
   offset per Kafka partition.
3. Copy only what the TTL keeps: `INSERT INTO <t>_p (<cols>) SELECT <cols>
   FROM <t> WHERE timestamp >= <today - 90 days>`. Compare counts one day
   inside that bound, on both tables with the same predicate. `<t>_p` carries
   the TTL from creation, so a scheduler tick can land between the copy and the
   check and drop the boundary day. Older rows need no copy: the TTL would drop
   them, the summaries already hold those days, and `<t>_old` keeps them.
4. `ALTER TABLE <t> SWAP WITH <t>_p`.
5. `STOP ROUTINE LOAD FOR <t>`, then `CREATE ROUTINE LOAD` under the same name
   `ON <t>` with the original properties (`property.group.id` included — `SHOW
   CREATE ROUTINE LOAD` omits it) and `"property.kafka_default_offsets" =
   "<Progress + 1>"`, naming no partitions. Once it has loaded a message past
   the cutover (`Progress` above the recorded value), `PAUSE`, `ALTER ROUTINE
   LOAD ... FROM KAFKA ("property.kafka_default_offsets" =
   "OFFSET_BEGINNING")`, `RESUME` (see below). A table with no traffic since
   the cutover keeps the numeric default until it gets some.
6. Once the long windows are verified, drop the old table, then `DROP
   MATERIALIZED VIEW <mv>_p` and `CREATE MATERIALIZED VIEW <mv>` on `<t>` with
   the chart's DDL, and wait for that build to reach `FINISHED` as in step 1.
   As there, a partition created during the build cancels it, and a quiet table
   may have no partition for today yet, so its first event creates one: check
   `SHOW PARTITIONS` for today's partition first, or pause the table's routine
   load until the build finishes. If the build ends `CANCELLED`, the table has
   no `<mv>` and the `CREATE` can simply run again. Do not `RENAME ROLLUP
   <mv>_p <mv>` instead (see below). Until the new build finishes, queries on
   `<t>` scan the base table, which holds only the 90-day window by now. The
   analytics chart's hook runs `CREATE MATERIALIZED VIEW <mv>` on every upgrade
   and fails only while some table still holds `<mv>`; an upgrade that lands
   after the old table is dropped builds `<mv>` on `<t>` itself, so the
   `CREATE` here then fails with "already exists" and only `<mv>_p` is left to
   drop.

**A sync MV keeps the SQL it was created with.** `SHOW MATERIALIZED VIEWS`
shows it as `text`, and `SWAP` and `RENAME ROLLUP` change neither the table
nor the MV name in it, so `<mv>_p` still reads `... FROM <t>_p` after step 4.
The FE builds the rewrite plan for a sync MV from that text. The plan built
at `CREATE` time lives in memory and survives the `SWAP` and a rename, so
`EXPLAIN` right after the migration reads the MV. The next FE restart plans
the text again against `<t>_p`, which by then is the old table or gone, and
from then on every query on `<t>` scans the base table: `TRACE LOGS MV
<query>` reports `[REWRITE <mv>] invalid query plan`. Results stay correct,
so nothing fails. On the public cluster this went unnoticed from the first FE
restart after the migration until 2026-12-20; there, four of the five MVs
still read `FROM <t>_p`, and only `mv_document_hll_daily`, whose text named
`document_events`, kept rewriting. Recreating the four on `<t>` restored the
rewrite. To check a migrated table, read the MV's `text` for `FROM <t>`
rather than trusting `EXPLAIN`, or run `EXPLAIN` again after an FE restart.

Rehearsed on 3.3.22 with a producer writing through the cutover: every message
landed once, none twice. Anything that resumes paused jobs automatically has
to be held off for the duration, or it resumes the old job into the old table.
On large tables this runs in a low-ingest window with replica status watched —
`replication_num = 1` has a tablet-quorum-stall history.

**Why the offset goes through `kafka_default_offsets`.** The original jobs name
no partitions, so they pick up partitions added to the topic later. The
per-partition `kafka_offsets` requires an explicit `kafka_partitions`, and on
3.3 an explicit list pins the job to it (`property.kafka_partition_discovery`
is not in 3.3). The event topics have one partition each, so a numeric default
offset resumes exactly where the old job stopped and keeps discovery. It would
also apply to a partition added later, though — rehearsed on 3.3.22, the new
empty partition was read from that offset, failed with "Offset out of range",
and paused the whole job. Switching the default to `OFFSET_BEGINNING` once the
job is past it keeps the consumed progress (nothing is re-read) and reads a
later partition from its start: rehearsed with a partition added after the
switch, every message on both partitions landed once.

"Past it" means a loaded message, not a `Progress` value. A new job shows
`Progress` = the numeric offset − 1 as soon as it is created, before it has
read anything, and on 3.3.22 that value is not durable until a load commits.
Rehearsed with nothing produced after the cutover: switched right after
`CREATE`, the job re-read the topic from offset 0; switched after a minute of
idle scheduling it did not, but a restart of the FE then made it re-read from
offset 0 as well. Left numeric, a lost progress can only resolve back to the
cutover offset, so the numeric default is the safe state until a load has
committed.

A topic with more than one partition cannot take this path; it needs the
explicit list and is pinned.

**Partition pruning under `DATE()`.** The MV design warned that wrapping
`timestamp` in `DATE()` can lose partition pruning once the base is partitioned,
and it does: measured on 3.3, a `DATE(timestamp)` range reads every partition.
Carrying raw `timestamp` bounds alongside it to recover the pruning is not the
answer — it takes the query off the MV entirely, which costs far more than the
pruning saves (see *Keeping the fresh half on the rollup*). Measured on a
day-partitioned copy of `client_events`:

```
raw + DATE : rollup: client_events_p        partitions=1/7   -- pruned, base scan
DATE only  : rollup: mv_client_p_hll_daily  partitions=7/7   -- unpruned, one row per day
```

So the fresh half stays DATE-only after partitioning too. What `EXPLAIN` must
confirm on the deployed version is that it reads `mv_*_hll_daily`, not how many
partitions it touches.

That same absence of pruning makes the bucket count a per-partition cost. A
sync MV on a partitioned base reads every partition's tablets (3.3.22: a
one-day read at 91 partitions × 10 buckets opened 910 tablets, against 10 on
the unpartitioned table). So the partitioned tables leave `BUCKETS` out and
let StarRocks size each partition, as the summary tables already do, instead
of carrying the fixed 16 over.

### Deployment sequencing

Each step is lossless and reversible. The base scan is a correct fallback for
every summary the server does not name; for `rl_session_daily`, which it names,
the sessions reads fall back to the summary's channel-day index. Per
environment:

1. Create the summary tables (empty, partitioned, 15-month TTL),
   `sum_session_peak_daily` among them. A cluster whose
   tables predate `rl_session_daily` also needs `ALTER TABLE
   sum_session_hll_daily_ch ADD ROLLUP …` — `CREATE TABLE IF NOT EXISTS` carries
   the clause but skips it on an existing table. The rollup builds
   asynchronously. The init scripts add it and wait up to two minutes for it,
   logging rather than failing when it is not done; a finished Job therefore
   does not mean a finished build. Until the
   build finishes, a server with the flag on reads the sessions summary on the
   slower channel-day index and logs a warning, so reach step 5 once `SELECT 1
   FROM rl_session_daily [_SYNC_MV_] LIMIT 1` returns. The chart's Job is a
   post-install/post-upgrade hook of the analytics release, while the server
   is a separate release, so hook order does not hold the server back.
2. Backfill from the base — staged per table, `session_events` last and in a
   low-ingest window, as with the MV builds. Idempotent, and it stops before the
   running UTC day so the summary never holds a partial day for the read path to
   trust as complete. `sum_session_peak_daily` is filled from
   `sum_session_hll_daily_ch` and so must come after it, not from the base.
3. **Validate**: while the base still holds full history, the dual-read result
   must equal the MV-only result for a set of projects and windows. Equality
   here is the proof the union math is right, because the two paths overlap
   completely before TTL.
4. Enable the daily ingest CronJob; observe a few days of runs.
5. Deploy the server and turn on `SummaryEnabled` (the flag defaults off, so the
   deploy itself changes nothing until it is flipped, and only after step 3/4).
6. Only now recreate the base tables partitioned and enable the 90-day TTL,
   per-table, TTL last.

Steps 1–5 change nothing a user sees; step 6 is the one that shortens raw
retention, and by then the summary has been serving and validated.

**A summary table the server names but the cluster lacks takes down every
metric, not one.** The coverage probe reads `MIN(dt)` and `MAX(dt)` from every
summary table in a single `UNION ALL` round trip, so a server whose descriptor
list mentions
`sum_session_peak_daily` against a cluster that has not created it fails the probe
for *all* metrics: the dashboard goes blank rather than losing one chart. This is
the same "loud error rather than silent slow path" the fallback section argues
for on purpose, but the blast radius is wider than the metric at fault, and that
is worth stating outright. The consequence for ordering is firm: the table must
exist and be backfilled before the server version that names it rolls out —
steps 1 and 2 for the new table, then step 5. On the public test cluster the
manifest that creates and refreshes it is `k8s/cluster/analytics-summary.yaml` in
the devops repo, mirrored there by hand because the ArgoCD application is still
pinned at chart 0.6.0; the table, its backfill statement, and its refresh
statement all have to be added there. The chart's init ConfigMap carries create
DDL only, so it gets the `CREATE TABLE` and nothing else.

### Verification

- Dual-read total equals the MV-only total for windows inside current retention
  (step 3), including a window that reaches back before the summary's first row
  while the base still holds those days — the case the coverage floor exists
  for.
- The peak stored in `sum_session_peak_daily` for a day equals the `MAX` over
  channels of that day's `HLL_UNION_AGG(session_hll)` in
  `sum_session_hll_daily_ch` — the two are supposed to agree by construction, so
  a mismatch means the refresh ordering broke.
- The window peak the server returns equals the maximum of the peak series it
  returns for the same window, now that the total is reduced in Go rather than
  queried.
- `ScanRows` in the FE audit log stays small for the six metrics.
- After TTL: a 12-month window still returns a full series, and its values match
  the summary rather than collapsing to the 90-day base.

## Risks and Mitigation

| Risk | Mitigation |
|------|------------|
| Adding cardinalities across the split over-counts a subject active in more than one range | Union sketches with `HLL_UNION_AGG`, take cardinality once. The three ranges split on the day and are disjoint by construction — their union is exactly the window — so there is no overlap to double count. Asserted directly, day by day, over a table of windows against coverage ranges. |
| `DATE(timestamp)` loses partition pruning once the base is partitioned, so the fresh-day scan reads every partition | Accepted: the fresh half reads the MV, which holds one row per (project, day), so every partition of it is cheaper than one raw partition of the base. Raw `timestamp` bounds would prune but would also drop the query off the MV. |
| Repartitioning a live billion-row table (session) risks stalled ingest and quorum loss under `replication_num = 1` | New table + `INSERT SELECT` + `SWAP` under `PAUSE ROUTINE LOAD`, in a low-ingest window, watching `ADMIN SHOW REPLICA STATUS`. |
| The swap strands new events in the old table: the routine load follows the table id | Recreate the job on the new table at `Progress + 1` instead of resuming it, and hold off anything that auto-resumes paused jobs (see *Base partitioning and TTL*). |
| `MAX(dt)` is a watermark, not a coverage set: a day missing *below* it is still served from a summary that has no row for it, and reads as zero | Half fixed, half accepted, and worth reading as both. Fixed: the probe reads `MIN(dt)` as well, so coverage is the range `[MIN(dt), MAX(dt) + 1)` and a window reaching below the summary's first row reads those days from the base, in a third branch shaped exactly like the fresh one. That closes the case that actually bites — a summary added to a cluster where the flag is *already on*, as `sum_session_peak_daily` is: if the CronJob's 7-day window writes before the one-time backfill has run, `MAX(dt)` jumps to yesterday over a table holding one week, and ~83 days of a 3-month window would read as zero with nothing logged. Accepted: a hole *inside* the range is still invisible, because the probe is global rather than per project and cannot see a day missing for one project only. Contiguity there is still the writers' job — full-history backfill plus a 7-day reprocess lookback, so an interior hole heals within a week. Verified the remaining failure mode by hand: with the summary holding `[D-6, D-2]` and `D`, the missing `D-1` reads as zero. |
| A window reaching back before any summary data runs an extra base branch that returns nothing | Accepted. The branch is the honest answer, not a regression: before raw TTL the base still holds those days and the branch returns them correctly; after raw TTL they are unavailable anywhere, and reporting them as absent beats serving them as zeroes out of a summary with no rows for them. In the steady state — a backfilled summary — the branch is not emitted at all and the SQL is unchanged. |
| A partial day in the summary would be trusted as complete, since the split trusts every day at or below `MAX(dt)` | Both writers stop before the running UTC day: the CronJob's window is `[today-7, today)` and the backfill carries the same `< DATE(UTC_TIMESTAMP())` guard. The read path's clamp to today is the second line of defense. |
| The ingest job misses a day or late events land after it runs | 7-day lookback reprocess every run; `HLL_UNION` makes repeats idempotent. CronJob history and alerting surface a failed run. The read path splits at the summary's actual coverage, so a day the job has not written yet — at either end of the range — is read from the base rather than reported as zero. |
| Summary drifts from the base over time | Periodic reconciliation comparing an overlap day's summary against a base recount; the 7-day lookback self-heals recent drift. |
| Backfill full-scans the billion-row tables | Staged per table, `session_events` in a low-ingest window; cost is the one-time base scan (~80ns/row), as measured for the MV builds. |
| Enabling raw TTL before the summary is trusted would lose history irrecoverably | TTL is step 6, gated on steps 1–5; validation in step 3 runs while both paths overlap. |
| Expression partitioning, `partition_ttl`, and the HLL functions need a recent StarRocks | Verify the engine clears the version floor per environment before creating the tables (deployed clusters run 3.3.x). |
| A server that names `rl_session_daily` reaches a cluster where it is missing or still building | Each sessions read gets `Unknown table`, runs again on the summary's channel-day index, and warns; numbers stay correct but a large project can miss the 3 s deadline. Only `Unknown table` triggers it, matched on the message, so re-run the `TestE2E*` rehearsal with the rollup dropped when the StarRocks version moves. Mitigated by the init Job, which adds the rollup and logs when it is not queryable yet, and by the order in step 1. |
| A server that names `sum_session_peak_daily` reaches a cluster without it, and the single-round-trip coverage probe fails for *every* metric | Sequencing: the analytics manifest that creates and backfills the table lands and runs before the server version rolls out (steps 1–2 before step 5). The failure is loud and immediate rather than a silent wrong number, but it blanks the whole dashboard, so it is a release-order hazard, not a runtime one. |
| `sum_session_peak_daily` lags `sum_session_hll_daily_ch`, since it is written from it | Peak has its own descriptor and its own entry in the coverage probe, so its reads split against *its* table's coverage; the days between the two tables' ranges are served from the base, exactly as for any other lagging summary. |
| `BIGINT MAX` can only ever revise a day's peak upward, so an over-counted day cannot be corrected by re-running the refresh | Accepted, and identical in kind to `HLL_UNION`'s monotone merge on the other five tables. The input is itself monotone — a day's true peak only grows as late events land — so a re-run overwriting upward is the correct direction. A genuine over-count is repaired the same way a corrupt sketch is: drop the day's partition and rewrite it. |
| The peak refresh maximises over a day the session summary does not hold yet, if the statements are reordered | The peak statement runs after the session-summary insert in the same script, in both the backfill and the refresh, with the dependency stated in a comment at both sites. The 7-day lookback also re-derives the day on the next run, so a one-off inversion heals. |
| Raw-TTL enforcement may not drop partitions as expected on 3.3.x | `partition_live_number` has had drop bugs ([#39341][p39341]). Rehearsed on 3.3.22: `partition_ttl = "90 DAY"` on an expression-partitioned table drops by calendar date on the scheduler tick. The drop is forced and unrecoverable, so the pre-migration table is kept until the long windows are verified. |

## Design Decisions

| Decision | Reason |
|----------|--------|
| An independent aggregate-key table, not an async MV | Only a table with no link to the base survives base partition drops; the async MV provably re-tracks and drops the same partition. |
| Kubernetes CronJob, not StarRocks `SUBMIT TASK` | Retries, run history, alerting, and ownership are native to the CronJob and the existing analytics ops tooling; a native task fails silently. |
| Hand-written `HLL_UNION_AGG` in the Go read path | Reverses the MV design's "no schema in the server", but automatic rewrite cannot union two tables with different lifetimes. The base-scan fallback keeps clusters without the summary correct. |
| 90-day raw retention, 15-month summary | 90 days keeps the quarter view answerable from the base fallback; 15 months is the 12-month product window plus buffer. |
| Split against the summary's probed `[MIN(dt), MAX(dt) + 1)`, not at today | The days the refresh job has not reached stay exact from the base instead of falling into a gap between the halves, and both ends self-correct as the writers fill in. `MIN(dt)` is what keeps `MAX(dt)` from being read as a coverage set on a table whose history is not backfilled yet — the state a newly added summary is in on a cluster where the flag is already on. It does not detect a hole *inside* the range: the probe is global, not per project. |
| Precompute the daily peak into its own integer table | Peak is the only metric keyed by channel, so it is the only one whose cost scales with channel cardinality (~2.24s on a 3-month, ~4,900-channel window against under 0.7s for every other metric, on a 3s deadline). The daily peak is independent per day, so it needs no sketch — a plain number is enough, and it makes the read cost days rather than channels x days. |
| Derive the peak row from `sum_session_hll_daily_ch`, not from `session_events` | Avoids a second full scan of a billion-row base, and makes the stored integer exactly the maximum of the per-day HLL estimates the session summary already holds — the value the read path derived itself before the table existed — so precomputed history and freshly computed days agree by construction instead of by two scans coinciding. |
| `BIGINT MAX` as the aggregate on the peak column | It is the idempotence mechanism `HLL_UNION` is for the sketch tables: a re-inserted day merges instead of duplicating, so the 7-day lookback stays safe to repeat. |
| Reduce the window peak in Go from the peak series, dropping the second query | The two queries scanned the same buckets and applied the same `MAX` (~2.19s vs ~2.24s, identical values), so the total was recomputing the series. `MAX` is associative over independent buckets, which makes the reduction exact — for peak alone; the distinct-count metrics need an HLL union across days and keep their own total query. |
| Peak carries its own descriptor in the coverage probe | Its summary lives in a different table from sessions' and can lag it; the split a read takes must follow the coverage of the table that read actually touches. |
| 7-day ingest lookback | Covers late ingestion and retries without a reconciliation job; `HLL_UNION` makes the repeat free of side effects. |
| UTC day buckets | Unchanged from the MV design; a local-day boundary is still the reserved ingest-time-date path there. |

## Alternatives Considered

| Alternative | Why not |
|-------------|---------|
| Asynchronous MV with its own TTL | Retention does not decouple — a dropped base partition drops the MV partition on the next refresh (measured on 3.3.9), and its `partition_ttl` retains the *most recent* N partitions while routing older queries back to the base, the opposite of long retention. |
| Archive raw events to an external store (S3/Parquet + a lakehouse table), as Grab does for Spark observability | Works for raw retention but adds an external store and a cross-system read on the historical path. The HLL summary is orders of magnitude smaller than raw, so long retention fits inside StarRocks with no external tier and no join across systems. |
| Retain raw events for 12 months, no summary | Storage on a billion-row table for a full year is the cost this design exists to avoid. |
| Summary table but keep automatic rewrite from `APPROX_COUNT_DISTINCT` | Rewrite targets the base's own rollup, which dies with the base. Serving a separate-lifetime table requires naming it and unioning by hand. |
| StarRocks native `SUBMIT TASK ... SCHEDULE` for ingest | Runs inside the cluster with no run history or alerting; a silent failure stops the summary without a signal. |
| Union the sketches in Go instead of SQL | HLL sketches cannot be merged outside the engine; the union must be a `HLL_UNION_AGG` in the query. |
| Cache the 12-month totals in MongoDB, as `stats_clients_count` does | A second staleness budget for a value that is not a small scalar and that the summary already produces cheaply. |
| A second rollup on `sum_session_hll_daily_ch`, pre-maximised to `(project_id, dt)` | A rollup aggregates with the column's own aggregate function, and the sketch column's is `HLL_UNION`. Peak is a maximum *across* channels of each channel's cardinality, so the cardinality has to be computed before it can be maximised — which a rollup cannot do. |
| Keep deriving peak per (day, channel) on every read | The cost this removes: ~280k summary rows and ~2.24s on a 3-month, ~4,900-channel window, against a fixed 3s RPC deadline, and growing with the project's channel count. |
| Keep the separate peak-total query | It scanned the same buckets and reduced them with the same `MAX` as the series, so it recomputed a value the sibling goroutine already had, and the two contended on the same scan. The maximum of the series is exact for peak. |
| Write the peak row from `session_events` in the refresh | A second full scan of a billion-row base, and two independently derived estimates of the same quantity — the stored history and the freshly computed days could disagree at the split boundary for no reason a reader could act on. |
| Longer raw retention instead of a summary | Directly defeats the storage goal; the summary is what lets raw retention be short. |

## Tasks

Track execution plans in `docs/tasks/active/` as separate task documents.

## References

- [Use HLL for approximate count distinct][hll] — the `HLL_UNION` column,
  `HLL_HASH` on insert, `HLL_UNION_AGG` on read, and the rollup-table
  recommendation this design follows.
- [Create a partitioned materialized view][smv] — async MV `partition_ttl`
  semantics and base-table fallback for outdated partitions.
- [Building a Spark observability product with StarRocks][grab] — a production
  short-hot-retention + external long-history precedent, contrasted above.
- StarRocks [#39341][p39341] — `partition_live_number` drop bug.

[hll]: https://docs.starrocks.io/docs/using_starrocks/distinct_values/Using_HLL/
[smv]: https://docs.starrocks.io/docs/using_starrocks/async_mv/use_cases/create_partitioned_materialized_view/
[grab]: https://engineering.grab.com/building-a-spark-observability
[p39341]: https://github.com/StarRocks/starrocks/issues/39341

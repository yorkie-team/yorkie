# Collection changes where a later insert lands

**Created**: 2026-09-12

Permanent replica divergence, and separately hard apply failures, caused by
garbage collection. Pre-existing on `main`; not introduced by the containment
release (`f2533292`). Present in **all three** RGA-shaped structures — `Array`,
`Text` and `Tree`.

Four attempts were made. Attempt 2 **shipped as a partial fix** (`ba82ed91`) —
it closes the stopping-point half in all three structures and leaves the anchor
half open. Attempts 1 and 3 were refuted by measurement, and this filing records
what they established so a fourth attempt does not repeat them.

**Update 2026-12-10.** The anchor half is reachable in production (#2443).
[Attempt 4](#attempt-4--producer-rule) stops constraining collection and
changes the invariant instead: once every replica has seen a removal, no
replica names that node again. It is a proposal: a prototype closes the anchor
half for `Array` in fuzz without a wire change or extra retention, and it lands
once the implementation task and the "Still open" table below are done. Undo
and redo anchors (the history producer) and `Text` and `Tree` undo remain
open.

**Update 2026-12-15.** [Attempt 6](#attempt-6--k2-and-the-history-producer)
closes K2 and the `Array` history producer in Go, and narrows `Text` undo, with
no wire change. Stored documents need no migration. `Text` undo still diverges
at about a quarter of today's rate, and `Array` keeps diverging, less often,
while older producers are connected ([What remains](#what-remains-measured)).

## Problem

RGA decides where an insert lands by walking forward from its anchor, skipping
nodes whose positioning ticket is newer than the incoming operation. The walk
reads the nodes **currently linked into the list, tombstones included**:

    pkg/document/crdt/rga_tree_list.go:526   node.next.PositionedAt().After(executedAt)   (Array)
    pkg/document/crdt/rga_tree_split.go:437  node.next.createdAt().After(updatedAt)       (Text)
    pkg/document/crdt/tree.go:2998           !next.id.CreatedAt.After(editedAt)           (Tree)

Collection unlinks exactly those nodes (`RGATreeList.release`, and the
equivalents). So **collection mutates the input to the insertion rule**, and the
insertion point stops being a function of state the replicas agree on — which is
what RGA convergence requires.

Two replicas that differ *only* in whether collection has run therefore order the
same later insert differently, and nothing reconverges them.

The general statement: **tombstones are load-bearing for the forward skip.** A
position slot abandoned by `MoveAfter` is simply another species of tombstone
that inherits this; the defect is not move-specific and a plain `Delete`
reproduces it.

## Measurements

A fuzz harness with a push/pull model faithful to `pushpull.go` — each client's
row stored from its request's version vector at push time, own changes filtered
out of the pull, `minVV` the element-wise minimum over rows, and collection run
only by `Document.ApplyChangePack` with the vector that pull delivered. No
`helper.MaxVersionVector` anywhere.

On `main`:

| workload | result |
|---|---|
| 300 seeds, all operations, collection **on** | 43 diverged or errored |
| 300 seeds, all operations, collection **off** | 0 — converges |
| 1000 seeds, insert + delete only | 4 diverged, 75 `ErrChildNotFound` |
| 1000 seeds, all operations | 109 diverged, 26 `ErrChildNotFound` |

The collection-off control is the load-bearing one: the same seeds converge when
nothing is collected, so collection is the sole cause.

Note the second failure mode. Beyond divergence, the walk can be handed an
anchor that collection removed, and the operation then fails to apply —
`ErrChildNotFound` in the array, "offset should be less than or equal to length"
in text. An operation that cannot apply is worse than one that applies
differently: the server rebuilds documents and snapshots by replaying the change
log, so a stored change that fails to apply makes the document unloadable.

## Attempt 1 — refuted

Barrier on the node being purged: an element a move rehomed may not be purged on
its `removedAt` alone. Guarded the `gcElementPairMap` loop in
`Root.GarbageCollect` and left the `gcNodePairMap` loop, on the argument that a
move's gate (the move ticket) is always causally after its barrier (the
element's original insert ticket).

**True only for the first move.** `MoveAfter` abandons the node the *first* move
created, so a second move's dead slot has barrier `m1` and gate `m2`. Concurrent
moves by different actors leave those unordered, and a legitimate `minVV` can
cover `m2` while `m1` is in flight. Refuted independently by two reviewers with
the same counterexample.

## Attempt 2 — ships here, as a partial fix

Reframed the barrier as a property of the **successor**, not of the node being
purged:

> A purge may unlink a node only if the node that would become the forward
> skip's new stopping point is itself causally stable.

This is the better framing — it needs no case analysis about what a particular
slot's barrier is, which is exactly what made attempt 1 wrong, and one rule
covers both purge loops and all three structures.

Measured against `main` on the same fuzz:

| | main | attempt 2 |
|---|---|---|
| 300 seeds, collection on | 43 | **33** |
| 1000 seeds, insert+delete: diverged | 4 | **0** |
| 1000 seeds, insert+delete: `ErrChildNotFound` | 75 | **40** |
| 1000 seeds, all ops: diverged | 109 | **84** |
| 1000 seeds, all ops: `ErrChildNotFound` | 26 | **18** |

Better in every category, and it eliminates insert/delete divergence entirely.

### The cost, corrected

An earlier revision of this file claimed the retention was byte-identical to
`main` on ordinary workloads and that no workload had been found where it costs
more. **That was wrong, and the integration suite found the counterexample.**
The fixtures behind the claim were single-document array `MoveFront` sequences,
which never engage the barrier at all: they retain the same nodes on both
branches, so "no difference" measured nothing.

What the barrier actually costs is **one sync round of delay in ordinary
multi-client text editing**, which is the common case rather than an exotic one.
Seven assertions across four of the version-vector GC contract tests in
`test/integration/gc_test.go` expected zero garbage at a point where the barrier
still holds one tombstone, because purging it would move the stopping point of a
forward skip a concurrent insert still depends on.

It is a delay and not a leak, which is the distinction that disqualified framings
C and D, and it is pinned rather than argued:
`TestGarbageCollectionBarrierDrainsWithinOneRound` replays the same sequence and
keeps syncing with no further edits — retention goes to zero on the next round,
stays there, and the replicas agree on the expected document.

The cost is charged to `DocSize.Total`, so `MaxSizeLimit` accounts for it, and it
is bounded by how far the collection vector lags rather than by the size of the
structure. `pkg/document/gc_rga_barrier_cost_test.go` pins that shape, including
the drag-reorder that refused framing D's 8th of 19 moves under a byte limit and
is unaffected here.

The general lesson, which is the same one framing D's cost fixture taught: a cost
fixture that does not engage the mechanism reports a number about nothing.

**It does not close the bug, and it is not presented as closing it.** Purging a
tombstone destroys two things and the successor barrier addresses one:

1. the skip's stopping point — closed by attempt 2;
2. the **anchor** that an operation concurrent with the removal still
   references — untouched, because the successor can be perfectly stable while
   an in-flight operation points at the node being removed.


## Attempt 3 — four framings, all reached the bar, none shippable

Four framings were built and measured against the same fuzz. **All four reached
0 of 300.** None closed the defect, and the reason matters more than the
framings: **the acceptance criterion above was the wrong bar.** It is array-only,
string-elements-only, no-undo, and client-side-collection-only, and every framing
fails outside that box.

| | framing | fuzz | why it is excluded |
|---|---|---|---|
| A | anchor barrier (attempt 2 + three gates) | 0/300 | 48 B per moved element retained in `DocSize.GC` indefinitely; Text and Tree anchor half open by the author's own admission; its load-bearing argument about server append ordering was refuted |
| B | origin-carrying insertion rule (YATA shape) | 0/300 | two new proto fields and a flag day; array-only, and **not** a superset of attempt 2 — attempt 2's Text and Tree tests fail under it; legacy snapshots permanently sticky |
| C | retain the position node, collect only content | 0/300 | author reported `viable: false`. `docSize = base + 48·edits` with no asymptote, 111× snapshot at 10k edits, and it **refuses assignment 5 of 30** under `MaxSizeLimit` |
| D | reference discipline (fix the anchor producers) | 0/300 | refuted twice independently, on correctness and on cost |

D was the right candidate on paper — 323 production lines, no schema change, zero
upstream tests modified — and it is the one most thoroughly destroyed.

### The measured ceilings — this is the real result

Every number from the same faithful `advServer` harness, with paired attribution
where the control is dirty: run each seed twice, differing only in the vector
handed to `GarbageCollect`, and count only seeds where the control **passes** and
collection-on **fails**. `onlyControlFails` was 0 in every cell.

**Array, no undo, string elements — solved.** A, B and D all reach 0, and D was
then attacked with 8,000 nested-container runs and 12,000 server-replay runs it
was never tuned against — both of which fail on `main` at 155-402 and 143-277 per
1000 — with **zero** failures.

**Array + undo/redo — open.** 2000 seeds per cell:

| clients | main | framing D |
|---|---|---|
| 2 | 295 (childNotFound 214, diverged 81) | 66 |
| 3 | 440 (320 / 120) | 107 |
| 4 | 751 (558 / 193) | 198 |
| 5 | 979 (723 / 256) | 327 |

D cuts it about 70% and removes the silent-divergence class entirely, but does
not reach 0. Four failing call sites, all `child not found`: `MoveAfter`,
`insertAfter`, `FindPrevCreatedAt`, `DeleteByCreatedAt`. The anchors the history
stack captures when a forward op is issued, and executes arbitrarily later, are
a producer site no framing enumerated.

**Text — open, one mechanism.** 2000 seeds per cell, 2/3/4 clients: main
269/291/300 → D 235/233/243. Every failure is `the node of the given id should
be found`.

**Tree — open, one mechanism.** main 207/252/297 → D 177/199/240. Every failure
is `node not found`.

So attempt 2's successor barrier — the only thing A and D do for Text and Tree —
buys 15-20% there and nothing more. The anchor half in those two structures is
now **measured** rather than admitted, and it is one mechanism each, the same one.

### What killed D on cost, measured here

D's own retention fixture re-moves a handful of elements by index and retains
exactly 7 slots at every array size, so its reported cost is independent of the
array. On a **drag-reorder** — each element moved once, the canonical move
workload — retention is n−1:

| n=200, collect after each move | main | framing D |
|---|---|---|
| `garbageLen` | 0 | 199 |
| `DocSize` total | 6472 | 16024 (+148%) |
| `DocSize.GC` meta | 0 | 9552 — twice the live metadata |

`DocSize.Total` feeds `MaxSizeLimit`, so this is enforced and user-visible: a
20-element array under a 1000-byte limit accepts all 19 drags on `main` and is
**refused at move 8** under D. Idle `GarbageCollect` also regresses about
5,200× at n=1000, which no existing test covers.

### Framings now closed by evidence

- **Constrain collection with a better predicate** (attempts 1, 2, 3A) — the
  predicate is not one ticket. It is at least three structural facts, and each
  one found adds retention. A reaches the array bar and pays 48 B per moved
  element forever.
- **Change the insertion rule** (3B) — costs a wire change and a flag day, and
  did not even generalise to Text and Tree, which is where the cheap win was
  supposed to be.
- **Retain the structure** (3C) — unbounded by measurement, and its own author
  declared it unshippable.

What is left is the anchor half in `Text` and `Tree`, plus the history stack's
captured anchors — and the only framing that removes the dependency rather than
constraining collection needs a wire change. **That places this defect with the
identity-preserving revive work rather than as a standalone fix**, which is where
this filing now recommends it goes.

### Artifacts

Four diffs, none proposed for merge. `wip/rga-successor-barrier` carries attempt
2. Attempt 3's four diffs were produced in session worktrees; D is the smallest
and the best documented, and a fourth attempt should start from the ceilings
table above rather than from any of the diffs.

## Attempt 4 — producer rule

### Production occurrence (#2443)

A production document failed every admin `GetDocuments` (`includeRoot`) call
for weeks. A late-attached client appended after a tail tombstone. Its own
version vector already covered the removal, but it had not collected the
tombstone yet: the attach request carried an empty vector, so the attach reply's
`minVV` covered nothing. The server's cached build had collected the tombstone,
so `insertAfter` failed with `child not found` on every build from that cache
until the entry was evicted. The stored log replays cleanly from scratch.

This answers the open task below: the anchor half is reachable through the real
push/pull path.

### Seen is not collected

`minVV` covering a removal certifies that every replica has **seen** it. Since
the first GC design, Yorkie has treated that as if every replica had
**collected** it, i.e. as if nobody could reference the node any more. The tail
case breaks that: a replica that has seen a removal but not collected it still
anchors on the tombstone.

"Seen implies collected" cannot be made true. Some replica collects first, so
"collect only after everyone collected" is circular. Delaying the collection
vector by k rounds (an acknowledged-vector variant) only narrows the window: a
deterministic two-client tail test still fails at k = 1..4.

What can be made true is **"seen implies never referenced again"**: once a
replica sees a node dead, it never names that node in an operation it produces,
including operations replayed from the history stack. Under that rule the
existing `minVV` condition is sound. It is the condition RGA purging in the
literature (Roh et al.) and Fluid's minimum sequence number rely on.

It holds when all of these hold:

| | Condition | On `main` |
|---|---|---|
| I1 | A replica that applied removal `r` sees the node dead or no longer holds it | Broken for a `MoveAfter` LWW loser slot, which records its own ticket as `removedAt` |
| I2 | A replica never names a node it has seen dead, history included | Broken by tail append, `MoveLast`, `ArraySet` on a moved element, by-ID APIs and the history stack |
| I3 | An op created before its producer saw the removal reaches the log before that producer's row covers the removal | Broken on pull: `pullPack` reads changes in `preparePack` before `UpdateMinVersionVector` computes `minVV` |
| I4 | Every replica that can produce ops is in `minVV` | Broken by `DisableGC` attachments and clients whose row housekeeping deleted |
| I5 | A replica applies pulled changes before it collects | Holds since #2096 / #2195 |

### Mechanism

Four parts. Removing any one of them reintroduces failures.

1. Append and `MoveLast` anchor on the last live slot, not the last node.
2. A set on a moved element emits `Add` after its current slot plus `Remove`,
   instead of `ArraySet`, which resolves through the element's first slot.
   Landed in phase 3 and dropped before merge (2026-12-10). Attempt 6 sends
   the same pair but keeps the local operation an `ArraySet`.
3. A `MoveAfter` LWW loser slot records `removedAt = entry.posMovedAt`, the
   winning move, instead of its own ticket.
4. A local collection moves an undo or redo anchor only off a slot it purges,
   to the nearest slot that is live or re-added earlier in the same entry. At
   execution each op is resolved after the ones before it in the entry have
   run, and an op whose target or anchor is dead is dropped. The prototype
   had this part; phase 3 does not land it (the history producer, phase 5).

It is framing D without its barrier, plus parts 2 and 4. D's cost refutation
came from the barrier, so retention stays at `main`'s level: the drag-reorder
and `MaxSizeLimit` cost fixtures pass unchanged.

The maintainer accepted the order change this rule causes (2026-12-10). An
append that a removal left next to a concurrent insert now lands before that
insert: `["a","e","y"]` where `main` gives `["a","y","e"]`. Replicas still
converge. The GC-off control is therefore a convergence oracle, not a content
oracle, and framing B's wire change is no longer needed for correctness.

### Measurements

Paired attribution on the `advServer` model. Op mix: insert, delete, move, set.

| Cell | `main` | Producer rule |
|---|---|---|
| 3 clients, no undo, 20 rounds, 2000 seeds | 396 (319 diverged, 77 not found) | 0 |
| 5 clients, no undo, 20 rounds, 2000 seeds | 549 (515 diverged, 34 not found) | 0 |
| Wider mix, 3 clients, no undo, 4000 seeds | 2263 | 0 |
| Wider mix, 5 clients, no undo, 4000 seeds | 2572 | 0 |
| Wider mix, 3 clients, undo 25%, 4000 seeds | 1624 | 0 |
| Wider mix, 5 clients, undo 25%, 4000 seeds | 1723 | 0 |

The wider mix appends at any length, uses `MoveFront`, `MoveLast` and
`MoveBefore`, attaches clients late, and edits between a request and its reply.
About 12-17% of undo seeds fail with collection off as well (the sibling undo
filing). Paired attribution excludes them, so undo coverage is the remaining
seeds.

Ablation at 3 clients, undo 20%, 2000 seeds: without part 2, 100 diverged;
without part 3, 16 not found; without part 1, 10 not found; without part 4, 30
per 1000.

`Text` and `Tree` do not reproduce without undo on v0.7.30. With undo 20% they
fail on `main` (Text 31/22/21/16, Tree 94/85/81/69 per 2000 seeds at 2-5
clients), and the prototype does not touch them.

### Still open

The I3, Go by-ID and stored-log rows are closed by phases 1-3 below
(`fix/gc-anchor-producer-rule`). The rest stay open.

| Gap | Evidence | Fix |
|---|---|---|
| I3: `pullPack` reads changes before computing `minVV` | Deterministic test on `advServer` | Closed in phase 1: the vector is still read after `preparePack`, and `pullLaterChanges` then appends the changes stored after the reply's checkpoint |
| `ArraySet` on a moved element names the element's dead first slot | `TestAdvSetOnMovedElementGap` (`rgafuzz`); the paired fuzz with and without set ops (phase 3 gate) | Closed in Go by attempt 6 (K2) |
| By-ID anchor APIs (`MoveLast(ticket)`; JS `insertAfter`, `moveAfter`) | Deterministic test | Re-resolve a dead anchor ID to its nearest live neighbour at call time. `deleteByID` keeps its target: a dead target stays a no-op or an error |
| Undo and redo anchors (history producer), flat and nested arrays | Prototype rebase: nested 85 / 73 per 4000 seeds (`main` 1262 / 1340). The phase 3 rebase was dropped before merge, see phase 5 | Rebase anchors off purged slots without changing the order `main` replays entries in; look up within the array, and drop ops whose parent was collected |
| `DisableGC` producers (I4) | Deterministic test | Decision K3 |
| Old SDKs keep naming tombstones | By construction | Decision K4, before the server collects its cached document |
| Stored logs and snapshots that already hold such anchors | #2443 | Server builds stop collecting the cached document and rebuild from seq 0 on an apply error |
| Clients returning after housekeeping removed their row | Not tested | Decision K5 |
| `Text` reverse-edit positions, `Tree` reverse-op positions | Measured above | Text likely the same history producer fix (unverified); Tree needs a rule (K7). #2347 takes another route for both |

### Decisions

- [x] **K1** Accept the order change above — accepted 2026-12-10
- [x] **K2** What a set on a moved element means — decided 2026-12-16: the
      value lands where the producer saw the element, sent as `Add` +
      `Remove`, while a received `ArraySet` keeps the first slot
      ([attempt 6](#attempt-6--k2-and-the-history-producer)). What led there: `ArraySet` names the
      element's first slot, which is dead once it moved: a peer that collected
      that slot diverges, and without collection the value lands at the first
      slot, not where the element is. Part 2 ("replace at the current
      position": `Add` after the current slot plus `Remove`) was adopted and
      then dropped on 2026-12-10. Its undo re-adds the old value after the live
      element ahead (`FindPrevCreatedAt`), not on the element's own slot, so
      when a later undo moves that element back the value stays behind: a
      wrong order with no collection (226 undo and 26 redo runs worse than
      `main` like-for-like, 450,000 single-replica runs) and "child not found"
      after a local collection (519 runs). Narrowing it to sets whose first
      slot died in an earlier change did not remove either. Options: replace at
      the current slot together with the history producer (phase 5), or keep
      `ArraySet` and keep the first slot from being collected while an element
      that moved off it is live.
      K1 also moves where such a set lands on one replica with no collection:
      after `MoveFront(2), MoveLast(1), SetInteger(0, 9)` on `[1, 2]`, `main`
      gives `[9, 1]` and this branch `[1, 9]`, because appends and `MoveLast`
      now sit in front of the trailing dead first slot. Against a plain-list
      model over 4000 seeds, sets are misplaced in 1756 runs on `main` and
      1890 with K1 (worse in 158, better in 24). K2 decides both.
- [ ] **K3** `DisableGC` contract: reject position ops from such attachments,
      or count them in `minVV`
- [ ] **K4** Old SDKs: a server fence that holds back vectors while an old SDK
      is attached, keeping tail tombstones, or a minimum SDK version. Narrowed
      2026-12-16: it no longer gates the release, because nothing the new code
      sends or reads depends on the peer's version. It is a precondition for
      letting the server collect its cached document again. Until an old SDK
      upgrades, its own sets on a moved element can still diverge on a peer
      that collected the first slot, as they do today
- [ ] **K5** Pending ops of a client whose row housekeeping deleted: reject or
      regenerate them
- [ ] **K6** `insertAfter`'s fallback to `elementMapByCreatedAt` turns some
      failures into silent divergence: keep it or make it an error
- [ ] **K7** `Tree` reverse-op position rebase across split and merge

## Attempt 6 — K2 and the history producer

Six designs ran in parallel worktrees (2026-12-15), each judged on the paired
fuzz (`TestAdvArrayPaired`, collection on against off) and a new single-replica
undo oracle (`gc_history_oracle_test.go`, `rgafuzz`). Three were combined:

- **K2, pin the set to a seen slot.** The producer inserts the value after the
  newest slot of the element it holds, a move earlier in the same change not
  counting. It saw that slot live, so no peer collects it first (I2). When
  that is not the element's first slot, the buffered change carries `Add`
  after it plus `Remove` of the element at the set's ticket
  (`operations.ArraySet.Lower`, `lowerArraySets`). Locally and in the undo
  stacks the set stays an `ArraySet`, which is what the first try of this pair
  (2026-12-10) lacked. A received or stored `ArraySet` keeps the first slot. An
  earlier form of this attempt had every receiver derive the slot from the
  change's version vector instead; it was replaced on 2026-12-16 because it
  gave stored sets a new meaning and left old SDKs behind (below).
- **History producer, resolved lazily.** A replayed `Add`, `Move` or `ArraySet`
  keeps its anchor and resolves it at execution, after `main`'s renames. It is
  rewritten only when a peer may have collected it: the slot was purged
  locally, or the sent pack vector covers its removal. A dead anchor resolves
  to the nearest live slot in front; a purged one to the slot recorded at
  purge time. Placement records keep LIFO order when several replays name the
  same dead anchor, and replays whose target or parent is dead are not run or
  sent but still push their reverse, as on `main`. Replicas can record
  different moves as the death of one slot, so deciding what a peer may have
  collected needs the slot's element (`owner`, `deadSlots`). Snapshots do not
  carry it, so `LinkDeadSlots` rebuilds it from the `removedAt` chain on load.
- **`Text` undo.** A restore that recreates a purged piece skips nodes the
  restoring change's vector has not seen, cuts the span where the issuer's
  chain is not contiguous, and the issuer sends the nearest node before the
  piece that no peer can have purged, as both `from` and `to`: a live one, or a
  dead one whose removal it has not reported. Pieces of one insertion keep their
  order whatever sits between them. Stacked reverses keep
  head-relative positions, and a remote restore does not shift them.

Results, Go only:

| Measure | `main` | Attempt 6 |
|---|---|---|
| Paired `Array`, failures only with collection, seeds 20000-23999, 3 / 5 clients | 1681 / 1993 | 0 / 0 |
| Single-replica undo errors with collection | 983 | 0 |
| Single-replica undo runs worse than `main` (4 configs) | - | 0 |
| Paired `Text` undo, failures only with collection, 4000 seeds, 40 / 80 steps | 35 / 158 | 6 / 35 |
| GC-off golden replay of `main`'s ops that diverges | - | 0 |

Rejected: resolving a set by origin (`k2-resolve`, nondeterministic on stored
logs), eager rebase (`history-eager`, inverted redo order with no collection,
as in attempt 5) and origin-carrying ops (`origins`, redo lost after
collection, needs a version bit). Review found and fixed a swapped order when
two replays name slots of one dead run, a redo that inherited the issuer's
`Text` anchors, quadratic snapshot load in `LinkDeadSlots` and unbounded
forwarding records.

The JS port found three more in the `Text` part, fixed on 2026-12-16:

- The issuer sent the dead node right before the piece as `from` and the live
  one as `to`. JS SDKs up to 0.7.33 resolve both positions of every remote
  edit and throw when a node is gone, so one such change stopped a client that
  had purged it, on every redelivery; iOS does the same (read, not run).
  Passive readers on JS `5f4b81897`, whose document code is v0.7.33's, fed the
  pulls and the collections of 8000 three-client runs (60 steps) got stuck in
  583 runs. With the live node in both they got stuck in none. A receiver
  still reads `from`, then `to`.
- The live node says less about where the piece was, which costs placements:
  paired failures went from 26 to 42 over 4 x 4000 seeds, and from 169 to 248
  over 4 x 20000. Not stopping released clients comes first. Part of it came
  back later the same day: the issuer also names a dead node whose removal it
  has not reported yet, which no peer can have purged.
- A remote restore shifted stacked entries when its `from` resolved to another
  piece of a partly purged insertion, and the walks that place a recreated
  piece cost 3.55 s for one undo of 4000 typed characters before 4000 dead
  nodes. Restores now report no range, and an insertion with no earlier piece
  is not searched for.

### Mixed versions

Stored documents need **no migration**, compaction or epoch bump. The log of a
document holds `ArraySet`s from older producers, and every version resolves
them to the first slot, so a rebuild from seq 0, a snapshot at any point and
the next release all give the state their producers saw. New producers only add
`Add`, `Remove` and first-slot `ArraySet`s to it, which is also why a rollback
is safe. The first form of this attempt failed here: it replayed stored sets by
the new rule, and v0.7.33 peers placed new sets by the old one (`[a,b,c]`, move
`a` last, `set(2, 7)` was `[7,b,c]` there and `[b,c,7]` here).

Changes dumped from 2000 seeds each of flat and nested `Array` edits, 20
rounds, undo 25%, late attach and in-flight edits, through protobuf, replayed
on another version. "Collecting" is a passive reader using the `minVV` it was
sent; "seq 0" applies the log without collecting, as a server build does.
Diverged replays:

| Producer -> reader | 3 clients, collecting / seq 0 | 5 clients, collecting / seq 0 |
|---|---|---|
| First form -> v0.7.33 Go | 627 / 922 of 4000 | 1067 / 1277 of 4000 |
| First form -> JS main (`5f4b81897`) | 339 / 489 of 2000 | not run |
| v0.7.33 -> first form | - / 932 of 3996 | - / 1282 of 3998 |
| Lowered -> v0.7.33 Go | 0 / 0 of 4000 | 0 / 0 of 4000 |
| Lowered -> JS main (`5f4b81897`) | 0 / 0 of 4000 | 0 / 0 of 4000 |
| Lowered -> this branch | 0 / 0 of 4000 | 0 / 0 of 4000 |
| v0.7.33 -> this branch | - / 0 of 3999 | - / 0 of 3996 |

This table covers one thing: `Array` logs written by one version and replayed
by a passive reader of another. In those, and in uncollected builds, the
versions agree. It does not say that any mix of live editors agrees. An old
producer still names slots a peer may have collected, whatever version that
peer runs; see [What remains](#what-remains-measured).

Android, iOS and Rust resolve an insert anchor by slot first as well; that was
read, not run. Both recordings are committed
(`pkg/document/testdata/array_set_*.txt`) and replayed by the client and the
server build tests.

Sending changes through protobuf in `advServer` also exposed two defects of
history replay, both older than this attempt and fixed with it:

- A value restored by an undo or redo of a set kept the `removedAt` of the
  element it was copied from when a peer had removed that element. The wire
  drops it, so only the undoing replica held the value removed (seed 162 at 5
  clients, also on v0.7.33). The copy now starts without `movedAt` and
  `removedAt`.
- A replayed `Remove` looked its target up by identity in the whole document
  and could find the member of a restored copy of a removed array, then name
  the removed original, which a peer had collected ("not applicable datatype",
  seed 21526). It now asks its own container, array or object, and the check
  for a removed ancestor walks up from the element found there. With an object
  the same mistake also put another copy's removed member into the reverse, so
  undoing the removal brought it back on every peer but not on the issuer.

The `Text` receiver rules are not lowered. Server builds agree in both
directions, 0 of about 2000 logs each. A reader that had collected the piece
diverges in 12 of 1992 (new producer, v0.7.33 reader) and 1 of 1963 (the
reverse; v0.7.33 with itself is also 1), while the editors of those runs
diverge less often than on v0.7.33 (8 against 37 of 2000). No gate. These were
measured while `from` was still the dead node, and not repeated since.

### What remains, measured

Live editors of both SDKs in one document, exchanging wire bytes, with a Go
server build that recodes every push. 3 clients, 60 steps, undo, 4000 seeds per
row, measured on the final code of both PRs. Runs in which the replicas ended up different or one could
not apply a change:

| Editors | `Text` | `Text` with styles | `Array` |
|---|---|---|---|
| All v0.7.33 | 320 | 484 | 1650 |
| All new, Go and JS together | 87 | 298 | 0 |
| One new Go, one new JS, one released JS | 157 | - | 532 |
| One new JS, two released JS | 264 | - | 1244 |

- **`Text` with undo is not closed.** A fleet of new SDKs only still diverges
  at about a quarter of today's rate. With undo off or collection off it is 0.
  Styles add runs in which a peer cannot apply a change (121 of the 298, 136 of
  the 484): the undo of a style still sends positions a peer may have lost.
- **`Array` in a mixed window improves but is not clean** until the old
  producers are gone.
- **No stored data is affected.** In every run, the server build equals a
  replay of the log from seq 0, on v0.7.33 and on the new code alike. What
  diverges is a client's view, until it loads the document from the server
  again.

Known limits of undo, older than this attempt and left as they are:

- A container nested two or more levels deep in a restored one shares its
  identities with the removed original. With `arr -> inner -> innermost`, one
  client removing and restoring `inner` while another edits `innermost` leaves
  that edit in the original on one side and in the copy on the other. Needs a
  decision on identities.
- Undoing the removal of a `Text` restores it empty on every peer: the
  operation that carries an element carries no `Text` content.
- Undo of object members. The fuzz mixes above hold arrays only. A separate mix
  of objects in an array, 4000 seeds of 40 steps with 3 clients and collection
  off, diverges in 357 runs on v0.7.33 and 349 here. In the run traced, an undo
  restored a member under its old `createdAt` while a peer removed it. With
  collection on, 1 run in 4000 also panics in `GarbageCollect` (`child not
  found`), on both.

### Still open after attempt 6

- **JS port** of all three parts: yorkie-team/yorkie-js-sdk#1606. Convergence
  does not depend on releasing it together; until it ships, a JS set after a
  move keeps its K2 behaviour and its place at the first slot.
- `Text`: live nodes between two pieces of one restore, and dead neighbours
  whose removal was already reported. A prototype that gives every restored span
  its own anchor took the paired failures from 6 / 35 to 3 / 9 (40 / 80 steps),
  but needs several operations per undo. `Tree` undo (K7).
- Undo of one change that removed thousands of elements can take quadratic time
  when a peer has removed the elements in front of them and the last one was
  removed out of order. Measured in JS: 2000 elements took 641 ms, against 15 ms
  before. The restored order is right.
- Undo order when anchors are collected in separate passes. If the later one is
  collected first, restored elements can come back in another order than on a
  replica that never collected. Every replica agrees on the result.
- K3 and K5 are unchanged. The server keeps not collecting its cached
  document until these and K4 close.

## Plan

Each step is one PR unless noted. Phases 1 and 2 can run in parallel. Phase 3
needs phase 2's harness, and the Go and JS parts of phase 3 ship in one
release.

### Phase 1 — server, independent of SDKs

- [x] **Builds survive stored anchors.** `BuildInternalDocForServerSeq` stops
      collecting the document it caches. On an apply error from a cached or
      snapshot base, it evicts the entry and rebuilds from seq 0, and
      `storeSnapshot` gets the same fallback. Only apply errors evict; a
      database error or a cancelled context does not. Covers stored logs
      such as #2443 and old SDK producers on the server side. Measure cache
      memory before and after. Done: the #2443 doc caches about 22 KB
      uncollected against 4.9 KB collected (226 tombstones); snapshot
      responses and `BuildDocForCheckpoint` copies are still collected. The
      rebuild reads stored changes with the normal range query and accepts
      server_seq gaps, since presence-only changes are not stored (#2443:
      server_seq 407, 83 stored). Side effect: `DocSize.GC` in admin and
      cluster document summaries now includes the tombstones the cache keeps;
      `DocSize.Live` is unchanged
- [x] **I3: no attached pull reply's vector covers a change the reply
      omits.** Detach and remove replies skip the catch-up: the client stops
      editing the document, so their vector is never used to collect. Planned as
      "read `minVV` before the changes", but moving `UpdateMinVersionVector`
      above `preparePack` broke the GC integration tests. `pullPack` keeps
      `main`'s order: `preparePack` reads the changes, then
      `UpdateMinVersionVector` reads the vector, and for an attached client
      whose reply carries changes `pullLaterChanges` appends the changes
      stored after the reply's checkpoint (other clients' pushes since this
      request's push) before the vector is attached. `pullSnapshot` reads its
      vector, then catches up to the latest seq before collecting. Tests:
      `gc_pull_order_test.go`, `server/packs/pull_vector_test.go`

### Phase 2 — harness first

- [x] Promote the prototype's paired-attribution fuzz into `rgafuzz`: append
      at any length, `MoveFront`/`MoveLast`/`MoveBefore`, late attach, edits
      between a request and its reply, nested arrays, undo. Add the
      deterministic tests for I3, `DisableGC` producers and stale by-ID
      anchors. It is expected to fail on `main`; `go vet -tags rgafuzz` keeps
      it compiling. Done: `TestAdvArrayPaired` in `gc_producer_fuzz_test.go`;
      the deterministic tests in `gc_seen_dead_test.go` are untagged because
      phase 3 turns them green. `TestAdvDisableGCProducer` stays tagged (K3)
- [ ] Measure idle `GarbageCollect` time, the remaining cost item of the
      acceptance bar

### Phase 3 — producer rule for `Array` (Go and JS, one release)

- [x] **LWW loser slot.** `removedAt = entry.posMovedAt`, with a snapshot
      round-trip test
- [x] **Anchors.** Append and `MoveLast` use the last live slot. By-ID anchor
      APIs re-resolve a dead anchor to its nearest live neighbour;
      `deleteByID` keeps its target. Go has no op-producing by-ID
      `InsertAfter`, `MoveAfter` or `DeleteByID`: `MoveBefore`, `MoveFront`
      and `MoveLast` with a target seen removed are no-ops, and a dead `next`
      resolves to its nearest live predecessor
- [x] **Set on a moved element** (K2). `Add` + `Remove` landed and was
      dropped (2026-12-10, see K2), then landed again in attempt 6 as the wire
      form of a set that stays an `ArraySet` locally. Go only so far
- [ ] **History.** Moved to phase 5 as the history producer follow-up
- [x] JS: the same two parts (anchors in `json/array.ts`, the loser slot in
      `RGATreeList`) with matching tests — yorkie-team/yorkie-js-sdk#1580.
      JS also makes `deleteByID` of a seen-removed element produce nothing,
      a JS-only by-ID producer that Go does not have
- [ ] Gate: the phase 2 fuzz at 0 paired failures for `Array` without undo, and
      the existing barrier and cost fixtures unchanged. Phase 3 alone met it
      only without set ops; attempt 6 meets it with them, in Go. 2000 seeds, 20 rounds, 3 and 5 clients, `onlyGCFails`
      `main` -> branch: flat 890 -> 454, 968 -> 715; with late attach and
      in-flight edits 1130 -> 641, 1274 -> 924; the same two mixes with
      `ADV_NOSET=1` 432-724 -> 0. With undo 25% (history producer open):
      flat 1177 -> 661, 1357 -> 948; nested 1051 -> 419, 1096 -> 429. The
      single-replica undo and redo differential (450,000 runs) is not yet at
      `main`: 632 runs worse (128 like-for-like, 28 of them without set ops),
      against 1,619 (999) with part 2; the JS half still needs its own run

### Phase 4 — decisions, then policy

- [ ] K3 `DisableGC` producers, K4 old SDKs, K5 returning clients, K6
      `insertAfter` fallback. Each decision becomes a server or SDK change.
      K4 decides whether phase 3 needs a server fence while old SDKs remain
      attached

### Phase 5 — history producer, `Text` and `Tree` undo

- [ ] **History producer (undo and redo anchors).** Rebase `Array` undo and redo
      anchors off the slots a local collection purges, so no replayed op names a
      node its replica has seen dead. Until then undo and redo behave as on
      `main`, including "child not found" when an undo names a slot a local
      collection purged. A rebase was written on `fix/gc-anchor-producer-rule`
      and dropped before merge (2026-12-10). Review found three regressions
      against `main`: entries replayed across a local collection came back in
      inverted order (undo of two removals gave `["a","y","x"]`), a redone
      `Move` was dropped after set, move, undo, undo, redo, redo, and undo of
      1000 removals in one update took 266 ms against `main`'s 1.4 ms because
      each op rebuilt the parent map. A fix must keep the order of `main`'s
      `ReconcileCreatedAt` renames across entries, keep `ArraySet` reverses as
      `ArraySet`, and not rebuild a document-wide index per op. Repro cases to
      carry over: undo after a peer removed the anchor and the replica collected
      it; undo inside an array a peer removed (delete, set, move); undo under a
      seen-removed ancestor
- [x] ~~Attempt 5 (2026-12-11): two more designs, gated on "no run worse than
      this PR"~~ — neither passes. Both carry the repros above as passing tests
      and cut errors with collection on, but each makes some runs worse.
      Measured with a single- and two-replica undo/redo differential (4000
      seeds x 8 configs) against this branch:
      - **Lazy resolution** (`wip/history-lazy`, local): resolve anchors at
        execution after `main`'s renames, nearest live slot for a dead anchor,
        a purge-time record for a collected one. Single-replica errors with
        collection 2981 -> 0, two replicas 2573 -> 69. But undo restores a
        different state than the model in 96 / 93 single-replica runs **with
        no collection at all**, and with sets two-replica silent divergence
        rises 49 -> 101.
      - **Local retention** (`wip/history-retain`, local): a replica does not
        collect slots its own stacks name, and replay re-anchors dead ones.
        Errors 2981 -> 1067 and 2573 -> 776, 0 divergence without sets. But
        the pins keep dead first slots of moved elements that peers collect,
        so `ArraySet` (K2) divergence grows (49 -> 126) and four no-undo fuzz
        cells get worse (flat c3 454 -> 542).
      Five attempts now show the history producer and K2 cannot be fixed inside
      the current operations without a regression somewhere. Both belong with
      the wire-format work (origin-carrying ops, framing B), as attempt 3
      concluded for the anchor half before attempt 4 narrowed it
- [ ] Prototype the history rebase for `Text` reverse-edit positions and
      measure with undo in the mix
- [ ] Design the `Tree` reverse-op rebase across split and merge (K7)

### Close

- [ ] Close #2443 when phases 1 and 3 are released
- [x] Update `docs/design/garbage-collection.md` so its premise reads "seen
      implies never referenced again", and list I1-I5 there

## Tasks

- [x] ~~Decide whether attempt 2 ships on its own~~ — **yes, it ships here.**
      This reverses an earlier decision in this file, and the earlier reasoning
      was wrong in a way worth recording: it argued that three framings beat
      attempt 2 on the array bar and none of them is shippable, therefore
      "shipping the weakest of them buys nothing". If every alternative is
      unshippable then the comparison against them carries no information, and
      attempt 2 has to be judged on its own record. That record is every fuzz
      category improved with none regressed, one class of silent divergence
      eliminated outright, and a cost that no workload has been found to
      distinguish from `main` — including the drag-reorder that disqualified
      framing D. "Not a complete fix" is not "not worth shipping"
- [x] ~~**Carry the anchor half into the wire-format work.**~~ — superseded by
      attempt 4. Correctness needs no wire change; framing B would only
      preserve the intent that K1 gave up
- [x] ~~Establish whether the anchor mechanism is reachable through the real
      push/pull path~~ — yes, in production (#2443)
- [ ] Close the anchor mechanism with the producer rule (attempt 4), following
      the [plan](#plan) above
- [x] ~~Decide about `findNextBeforeExecutedAt` itself~~ — built in attempt 3
      (framing B). Two new proto fields, a flag day, legacy snapshots
      permanently sticky, and it did not generalise to Text or Tree. It remains
      the only direction that removes the dependency, which is why the
      conclusion is to take it inside the wire-format work rather than alone
- [ ] Whatever is chosen, the JS SDK needs the identical decision — the same
      three skips exist there
- [ ] **Replace the acceptance criterion.** The array/no-undo/strings fuzz is
      met by three independent framings and is therefore no longer
      discriminating. A real bar needs undo/redo in the op mix, `Text` and
      `Tree` harnesses, and paired attribution so a dirty control does not hide
      the signal — all three exist in the attempt 3 transcripts

## Reproduction and artifacts

`pkg/document/gc_rga_fuzz_test.go` holds the harness, behind the `rgafuzz` build
tag because it is expected to fail — that is the point of it. It still fails with
attempt 2 applied, at 33 of 300 rather than 43, and the remaining failures are
the anchor half.

CI runs `go vet -tags rgafuzz ./...`, which type-checks the tagged files without
executing them, so a refactor cannot rot the harness and CI never runs the
failures. Reproduce them deliberately with:

    go test -tags rgafuzz ./pkg/document/ -run TestAdvArray -v

Attempt 2 ships here: the successor-barrier change plus four targeted regression
tests — array remove+move, concurrent moves with a server-computed `minVV`, the
same defect in `Text`, the same defect in `Tree` — each verified red on `main`
and green with the fix. `gc_rga_barrier_cost_test.go` pins the cost shape rather
than a golden number, because a misleading cost fixture is exactly what let
framing D look affordable.

A fourth attempt should start from the ceilings table above, not from any of the
attempt 3 diffs. Those are preserved, none proposed for merge:
`wip/rga-anchor-barrier` (framing A, and its commit message records the three
structural gates it had to discover), `wip/rga-origin-insertion` (framing B, the
only direction that removes the dependency rather than constraining collection),
`wip/rga-reference-discipline` (framing D).

## See Also

- `docs/tasks/active/20260912-undo-discards-concurrent-peer-edit-todo.md` — the
  other divergence found in the same investigation, on the content side
- #2443 — the production occurrence of the anchor half
- #2347 — right origins and skeleton GC for `Text` and `Tree`, which keeps a
  collected node resolvable instead of forbidding references to it

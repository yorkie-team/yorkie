# Harden FlatTree (Tree v3) after local review — lessons

**Created**: 2026-12-07

- A count on the wire is an allocation request. `FlatTreeTokens.ghost`
  is a `uint32`, and the decoder made that many tokens before looking at
  anything else: 2^25 ghosts took 3 GB. Count what a message would make
  before allocating any of it, against one budget for the whole message, not
  per run.
- A recursive parser on the server's decode path needs a depth bound. In Go a
  stack overflow is fatal and no `recover` catches it (8M nested parentheses
  ended the process); in JS the same input is a catchable `RangeError`, which
  hid how bad it was. Bound the length in the same unit in both SDKs (UTF-8
  bytes), or the shared vectors disagree at the edge.
- Check, then mutate. The first atomic `refill` cleared ghost characters
  before it found one it could not fill, and the test caught the half-written
  run (`ac` where `bc` was due). An operation over several nodes validates
  every node first (`ValidateRestore`) and only then changes any.
- The undo of a write that fans out to many objects cannot restore one value
  everywhere: each object had its own. Record what each one held, and for
  objects that did not exist when the write ran (a split made later by a
  replica that knew it), the register's ticket tells whether they still hold
  the write. The first fix wrote the recorded values only, and broke a
  conformance case where the copy a later split made had to be undone too.
- When an undo must become several operations, expand it where tickets are
  issued (`executeUndoRedo`), not in `ExecutionResult`: the reverse stays one
  entry, the encoding does not change, and each write gets its own ticket.
- Events that apply one after another have to be located one after another.
  The JS events took every path from the view before the operation and turned
  the error for a position that view did not have into `[]`, so a wrong path
  looked like an empty one.
- Two replicas whose snapshots differ are not necessarily apart. The ghost
  ledger join records different tickets until the cancels are pruned, but no
  change can tell them apart; a test that runs the case through undo, redo,
  concurrent edits and GC pins that instead of a fix.
- The test space builds fill the Go build cache (156 GB here) until a build
  fails with "no space left on device"; clear old cache entries before a long
  run.
- A budget meant to bound a message has to be shared by everything the
  message decodes. The first bound was per tree, so many small trees in one
  change still decoded into gigabytes; thread one budget from the entry
  point (a pack, a snapshot) down to every run.
- Undoing a write that reaches objects created concurrently has to reach
  them the same way. Plain per-object writes fixed the values of the objects
  that existed but lost the reach of the range: a copy split off
  concurrently with the undo kept the style. A range write per piece, up to
  the next piece, keeps both, needs no new encoding, and its reverse expands
  the same way.
- A value carried along a walk ("the previous value of the last changed
  marker before this one") is safer than one taken from the start: a walk
  that stopped when the start had nothing to give left every later piece
  undone.
- A sentinel that means "nothing changed" must only come from the place
  where nothing has changed. Wrapping it on failures inside the loop made
  the caller drop what the loop had already done. Keep refusals in the
  check, and give failures past it an error of their own.
- Bound what is free to send, not what is paid for. Counting every token
  against one budget per message refused a pull pack of honest pastes;
  only ghost counts cost no bytes, so only they need the shared budget.
- Subtract in a signed type and compare there. A budget left at -1 was
  cast to uint64 for the comparison and let any run through; clamp what
  comes in from outside (what a pack spent) to the range it can have.
- Process: the repository's self-review is at most three rounds, the rest
  going to the pull request as known limitations. This branch went to five
  rounds of local review because the user asked explicitly to iterate until
  no blocking finding was left; non-blocking ones are collected in the
  todo's "Known limitations for the PR body".
- A check whose answer depends on what a replica's GC has done splits the
  replicas on the same change. Refusing a span only where its run is a
  ghost let a replica that kept the tombstone apply it, and failed every
  rebuild on the ghosted ones. Check what every replica can see the same
  (the kinds of the tokens, which a ghost keeps), and make a refusal of a
  stored change a no-op, not an error that stops the replay.
- A path that rebuilds what was purged must not run where nothing is
  purged. Recreating what no piece covers is how `Text` revives an unlinked
  piece; a FlatTree never unlinks one, so the same path only made up the
  tokens a forged span named. Where a structure keeps everything, refuse
  what it does not hold.

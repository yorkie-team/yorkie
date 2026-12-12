# Lessons: record server_seq and epoch on revisions

**Created**: 2026-12-12

- The auto revision is built in `storeSnapshot`, not from `docInfo` alone:
  the snapshot is replayed up to `docInfo.ServerSeq`, and both the normal
  path and the rebuild-from-scratch fallback end with
  `doc.Checkpoint().ServerSeq == docInfo.ServerSeq`. Recording the
  checkpoint keeps the anchor tied to the snapshot actually stored and
  matches the existing `snapshot-<seq>` label, which the test now checks.
- The mongo backend inserts revisions from an explicit `bson.M`, not the
  struct, so a new field must be added there too. Dropping `server_seq`
  from that map makes `RunRevisionInfoTest` fail on MongoDB, so the
  testcase does guard it.
- The memory backend test file has no build tag; the mongo one needs
  `-tags integration` and a MongoDB. The worktree tests ran against a
  throwaway `mongo:8` on 127.0.0.1:27019 via a scratch copy of the tree.
- Review: every epoch assertion ran at epoch 0, so passing a literal 0 for
  the epoch would have passed. A test now compacts the document to epoch 1
  before taking a revision, and fails with the epoch hard-coded to 0.
- A revision from before this change reads (0, 0). On a never-compacted
  document that pair is a valid anchor for "the whole history", so the
  proto comment says a server_seq of 0 means "no anchor".

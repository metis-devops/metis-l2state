# Migration architecture

`internal/migration` owns OVM migration and original-state dumping. `statefile` is an independently
importable stream codec and verifier. The root module uses geth v1.17.11. The
separate integration module uses pinned l2geth and never imports the root module.

1. Open source through the strict read-only LevelDB adapter. Validate LastBlock,
   canonical hash, number mapping and exact header RLP. Validate optional audit
   identities using only selected hot canonical/header records.
2. Concurrently traverse/recompute source state and collect source preimages,
   allowance relationships and Transfer-from eligibility from the validated RPC JSON.
   Require JSON progress to match canonical LastBlock and genesis exactly. During
   the validation-only walk, capture accountHash-to-account and per-account
   storageKeyHash-to-nonzero-value B+ trees. Code IDs are reserved in account order.
   Bounded code loaders validate concurrently with storage, including code later
   removed by alloc. Account completion waits for its shared code result without
   holding a worker permit. The ordered consumer bulk-builds the trees from sorted records.
3. Join every validation/index task. Only successful full validation installs the
   memory state and source/head-bound validation evidence. Failed or canceled
   preparation never enables memory reads. Validate retain entries, classify OVM
   slots and holders, then enforce supply/audit accounting before mutation.
   Account and fixed-slot queries use tree searches. Source native balances must
   still be zero. Conversion directly sets holder balances, creates missing
   accounts, deletes converted ERC20 slots and updates OVM_ETH backing/supply/code.
   It creates no account/storage conversion patches. Recompute the changed OVM_ETH
   storage root before freezing; original header/root identity stays separate.
   State transitions are ready -> converting -> frozen -> draining -> consumed;
   errors leave failed state that production output rejects. Failed operations discard memory, not roll back
   source writes: the source is never modified. No output runs during mutation.
4. Exclusively consume account and storage trees in hash order, merging only
   sorted alloc patches, including absent converted accounts. Reuse validated
   unchanged storage roots and the recomputed OVM_ETH root; alloc changes build
   their own accumulators. Preserve pre-alloc roots/counts. With an empty alloc
   map, converted/final account accumulators are shared. Nonempty alloc maps
   retain separate results, including explicit zero fields and no-op objects.
   Alloc does not overwrite converted values. Consumers receive owned scalars.
   Each output is one-shot; concurrent/repeated output on the same state is rejected. The original streaming
   traversal and patch-based conversion remain test-only comparison oracles;
   dump continues its original streaming traversal.
5. Resolve converted/final code references through stable indexes. In memory
   mode, source bytecode comes from the immutable arena; none mode rereads final
   referenced code from the still-open source. Runtime/alloc bytes are input-owned.
   Count inventories separately using validated lengths, without rereading code
   used only before alloc. Emit source codes in first-reference order, then new
   runtime code, then new alloc code ordered by keccak(address). Writer independently validates the
   stream, code and final roots. Sync and close output, close source, check
   cancellation, then atomically publish without replacement and sync the parent.

## Original-state dump

`Dump` has separate options containing only source/output and resource settings.
It opens the same read-only legacy database, captures LastBlock/header and the
hot canonical genesis hash. It creates no
OVM balance-slot, allowance or membership maps, and does not seed the OVM_ETH
address or read event/audit/alloc/runtime inputs.

A single raw-source walk validates accounts, storage, code and addresses while
emitting original state into an unpublished temporary file. The goroutine that
reads an account leaf performs exactly one source Get for
`secure-key- || accountHash` before it queues the leaf, requires a 20-byte
address and verifies its Keccak hash against the account trie key. Missing,
empty, wrong-length or mismatched preimages and database read errors fail
closed. No namespace scan, address map, external fallback or validation proof is
used. Unreferenced preimages (including malformed records) are not inspected.
The address travels with its leaf: it lives only in the leaf walk's bounded
buffers, the active account and its bounded output queue. Resolved addresses
waiting for admission are therefore bounded: the 1,025 leaves of the initial
probe, then at most `2 * workers * 512 + 64` leaves (the range queues and the
batch being admitted). The point reads of a range share the worker permit of
its reader, which is released before sending or waiting on queues; no account
takes a worker for its lookup alone. A failing lookup stops the whole walk at
once, also while admission waits for the window. Dump reuses one LevelDB
Snapshot per source handle for these address queries, avoiding per-query
acquisition/release of the global snapshot reference. A snapshot pins only a read
sequence; it does not copy state or retain addresses. Every snapshot is released
after workers join and before its database closes, including failure/cancellation
paths. Trie and code reads retain their ordinary DB path. Migration does not
acquire these snapshots.

Native balances are accepted. The walk reconstructs source storage/account roots,
while Writer independently reconstructs output roots. No conversion or alloc
patches are applied, and the ordered bounded queues are unchanged. Code is resolved
from the source without overrides and deduplicated. Large storage still uses its
bounded threshold probe before range traversal, and code is hash-checked during
traversal and, in the default `--code-cache=none` mode, read again for output.
`--code-cache=memory` retains deduplicated bytecode for output. Single-pass therefore does not mean reading
every database key exactly once. Errors discovered after writing begins discard
the temporary file; only a fully validated artifact can be published. Migration
retains its address/event indexes, snapshot preparation and zero-native-balance
restriction.

Writer enforces dump semantics (`IndexVersion=0`): no event provenance, identical
source/converted/final roots and inventories, and zero conversion statistics.
The source header RLP and hashed storage keys remain unchanged. Sync, close,
source close, cancellation and atomic no-replace
publication follow the same sequence and error contract as migration. Neither
pipeline rereads its output. Tests independently verify artifacts and rebuild
state using the separately pinned legacy module.

## Concurrency and memory

During source traversal, `workers` below refers to the trie and index permit
count reported as `source_workers`. A single reader with the LevelDB block
cache uses at most four such permits. Cache hits update a shared LRU, so
excess parallel lookups contend on the same lock. The account and storage
tries and migration preimage scan share this pool. The one-time genesis
check runs separately before the preimage scan. With multiple readers or
the block cache disabled the pool uses the requested worker limit.

When at least two requested slots remain outside the pool, the source walk
reserves up to four of them for dedicated bytecode workers. These workers
share two database permits. Each worker releases its permit before hashing,
so another worker can start a lookup while the hash is computed. Both
lookups can stall without occupying any trie or index permits.

With fewer than two spare slots, bytecode workers share the trie pool.
They hold at most half its permits across both lookup and hashing. Progress
reports `dedicated_code_workers=0` in this mode. Both policies stay within
the requested worker limit. Once validation and indexing have joined,
migration uses the full requested limit for conversion and output.

The account trie and every storage trie are walked the same way. One permit
covers a sequential probe of the first 1025 leaves; a trie that ends inside the
probe starts no goroutine. Otherwise the probed leaves are visited as they are
and the walk continues behind the last probed key as consecutive key ranges.
At most `2 * workers` ranges are admitted at a time, in key order, and the
consumer drains them in that order. Each range owns one goroutine-exclusive
iterator and one queue of at most 512 leaves, delivered in batches of 64, so
ranges behind the one being drained are read meanwhile. Ranges are sized for
384 leaves from the leaf density consumed so far (the denser of the overall and
the most recent range; consecutive empty ranges double the width). Sizing
decides only how much of a range fits its queue: a range holding more than 512
leaves parks its producer, without a permit, until the consumer reaches it, and
the visited leaves and their order never depend on it. Leaves are decoded by
the reading goroutine: storage words into fixed-size hashes, accounts into
owned values (account RLP is at most 110 bytes). The first failure of the
account walk's range readers is recorded for the whole run when it happens,
not when the consumer next returns.

The shared worker limiter covers opening and advancing iterators, decoding and
index work, and is released before sending or waiting. A visitor that cancels
the walk is not called again, for probed or for buffered leaves. An ordered account admission window
permits at most `2 * workers` in-flight accounts. The earliest account is
always admitted before later accounts.

Each account output queue has at most 64 fixed-size events. An event is a
two-word interface holding a boundary record, a batch of at most 8 consecutive
storage words, or the account's completion or drain barrier. Queued records
omit the public code/footer fields, and a full storage batch is no larger than
one public record, so the payload bound of 64 public records per queue and the
`2 * workers` admission window are unchanged. Any other event first flushes the
pending storage words, which preserves record order. An account with no
storage to read, patch or drain can place its events in a three-event queue
on the admitting goroutine even if its code is still loading. The ordered
consumer waits for the load at account completion, before capturing the
account or updating the accumulator. Neither side holds a permit during
this wait. Code records never enter these queues.
Migration retains full storage in the snapshot; the queues and the probe remain
bounded. Dump retains no full-state snapshot.

The preimage namespace is read by 16 shards split on the first nibble of the
hashed key. Each shard owns one iterator, verifies every record's Keccak hash
while holding a permit and passes accepted addresses, in bounded batches, to
the single goroutine that owns the identity maps. A key too short to carry a
nibble belongs to the first shard, so it is still inspected exactly once.
Sequential scans do not fill the block cache.

A source can be opened as several independent read-only handles (`--readers`).
goleveldb serializes part of every read on per-handle locks. Work stays
on one handle by range index, account hash, code hash or shard.

Each handle uses `leveldb.Open` with read-only storage backed by the same
`os.Root`. It opens the existing `LOCK` for reading and takes a nonblocking
shared lock before reading metadata. A missing lock or competing writer stops
the open. The adapter reads the manifest named by `CURRENT` directly, without
repair or backup selection. It lists journals and opens manifests, journals,
and tables (`.ldb` or `.sst`) relative to the root, including cache misses after
the directory is renamed. It rejects all storage mutations and emits no
database log. Reader and lock close errors propagate through database close
before publication. The source closes the root after the last handle closes.

A run pins its source directory before it sizes or opens a handle, whatever
their number: the operator's path is resolved once and the directory is held
open, so its file identity cannot be reused. The table count that sizes the handles is read from
that open directory, a count that fails stops the run, and every handle is
opened on it. The path must still name the pinned directory after every open,
and every further handle must read the first handle's canonical head and
header. The output guard takes the pinned directory too: an output whose
parent directories include it, compared by file identity, is refused before
anything is created, even when the operator's path names another directory by
then. The output's parent is opened once as well. On Linux and macOS the
check climbs from that open directory through each directory's own parent
entry, so no name is resolved on the way, and the partial file is created,
renamed and removed, and the directory synced, through that handle: the
directory that was checked is the one every later step works in. Windows
creates and removes the partial file through the handle, but walks the
directory's name for the check and renames by name; other platforms have no
no-replace rename and cannot publish. Paths are resolved the way the
operating system opens them: on Linux and macOS `..` after a symlink is the
parent of the directory the symlink leads to. The check follows the directory tree,
so it does not recognize a directory below the source that is mounted at
another path, and it cannot hold against a process that moves directories
inside the source while it runs; such a process can write into the source by
itself.

Every handle has its own table cache. The automatic allowance covers every
table when the descriptor limit, less a fixed reserve and divided between the
handles, permits; fewer than 16 open files per handle is rejected. Only a
limit the platform cannot report leaves the allowance to the table count. The block
cache budget is a total, divided between the handles in whole mebibytes. With
`--block-cache=false` an open table pins its index and filter blocks instead of
sharing the block cache LRU, which requires the open-file allowance to cover
every table and to fit the descriptor budget, and is rejected otherwise. All
of these are read-only open options; output bytes never depend on them.

Fixed record encoding/decoding reuses per-reader/writer scratch. Returned records
still own their contents, including short code and balances. Storage trie RLP is
encoded into a local 33-byte buffer; geth's StackTrie copies the value during
Update. Compact scalar records omit integer padding and default hashes; the reader
restores full values before validation. Nonempty storage roots remain explicit.
Canonical variable-length record headers are included verbatim in the checksum.

Migration uses Writer's default encoder ownership, with no readback scratch
handoff. Writer reuses one buffer for raw and one for compressed block bytes;
Reader reuses one each for the stored, decoded and recompressed bytes of the
block it is consuming. A code record is framed as its hash followed by its
bytes without joining them first. Close/abort clear codec references and block
buffers. Compression options and semantic validation are unchanged. There is
no global cache or forced GC.

Migration uses an account B+ tree and one storage B+ tree per account. Leaves
store inline hash/value entries (account values are pointers to owned accounts);
branches hold at most 32 children and their upper bounds. Leaf capacity grows
from one entry to at most 128, avoiding a full leaf allocation for tiny storage.
Once sorted capture has appended 8192 entries to a tree, its further leaves are
allocated at full capacity: one leaf of slack is then under two percent.
Sorted capture appends along the right spine and fills completed nodes; it never
materializes the complete key set. Conversion supports lookup, replacement,
insertion/splitting and deletion. Empty nodes are pruned and single-child roots
collapse; sparse nonempty nodes are not rebalanced, so space after deletions can
reflect historical occupancy. Leaves remain at one depth. There are no tombstones,
copy-on-write versions, per-slot objects or node pools. Source roots are cached,
and only OVM_ETH's changed storage root is recomputed before output.

An account owns nonce and optional nonzero balance, immutable code-hash reference,
nonempty root and storage tree. Nil defaults preserve empty fields; no-code
accounts may still own storage. Readers return owned scalar values. After source
validation/accounting and conversion join, output acquires exclusive ownership.
The account scheduler drains leaves and passes each account directly to its worker;
workers never query the account tree concurrently with its destruction. Admission
remains bounded to `2 * workers` accounts, each with a queue of at most 64 events.
A stage without a patch shares the previous stage's account value; only a
patched stage owns a copy, and the source account is never written. Holder
classification reads code references directly from the snapshot in bounded
chunks, before any mutation.

Storage is drained in leaves of at most 128 entries. After processing each leaf,
the worker queues a barrier behind all emitted records and waits without holding
a worker permit. The ordered consumer acknowledges the barrier after successful
Writer calls; only then is the leaf cleared and detached. Even an alloc deleting
all entries must acknowledge each batch. Account-leaf barriers wait for the last
ordered account stream, including AccountEnd, both root/count accumulators, code
references and worker completion. This bounds retained completed account batches.
No output path repeatedly calls DeleteMin or rebalances a tree being consumed.

Writer acceptance is not fsync: encoded bytes may remain in compression buffers.
Later failures discard the unpublished artifact; consumed state is never retried.
Cancellation wakes barrier waits, propagates the first error, joins workers and
drops remaining state. Output checks cancellation before admission and uses
`TryLock` to acquire exclusive snapshot ownership. Concurrent output is rejected
immediately, even while the active Writer is blocked; already-canceled calls
return their context error. Rejected calls neither consume state nor interrupt
the owner. Later calls are rejected as consumed/failed. Shared code remains available for
the later code section. Releasing references makes nodes GC-eligible, not an
immediate RSS reduction. No forced GC or unbounded node freelist is used. Full
validation/conversion still needs the entire state, with no hard RSS bound.

The immutable code directory still uses fixed blocks of 48-byte records and code
bytes occupy 1 MiB blocks. A code-hash lookup map deduplicates code and supplies
stable IDs; IDs never enter file bytes. Code readers return owned copies,
including code spanning block boundaries. Capture synchronizes directory lookup
with loaders. Conversion replaces only the OVM_ETH code reference, never shared
source code. Output code order is independent of account tree layout.
The code directory uses blocks of 1,024 records. The fixed code reader pool
consumes a queue of at most `2 * workers` tasks. The account admission window
bounds outstanding loads. Repeated hashes share one in-flight result. Each
dedicated goroutine runs one database read and hash at a time. Shared readers
release the permit before storing the result or waiting for the next task.
Bytecode completion order can change arena offsets, never stable IDs or file bytes.
Memory caching defaults on for migrate and off for dump. None mode retains the
same validated directory but allocates no bytecode arena. For a final
uncached reread, Writer checks length and Keccak before emitting the record.
The earlier source walk still validates all codes, including those replaced
or discarded by conversion and alloc. Transient code buffers
are bounded by admitted accounts and the 128 MiB per-code limit.

Additional migration maps hold address/slot ownership, eligibility, temporary
balance analysis jobs and sparse alloc patches. Both commands retain source-validation code deduplication; dump has no
address index. Each output walk merges converted/final reference flags through
a codeHash-to-index map and fixed blocks of 1,024 reference records. Collection
is average O(1) per reference; this code index uses no B-tree or code-hash sort.
Writer retains its independent reference-validation map, rejecting duplicate
(including nonadjacent), missing or orphan code. There is no scratch database.
geth's transitive module graph may include database libraries; their presence in
go.sum does not imply opening or creating those databases.

Cancellation preserves the original error, cancels siblings and joins every job
before closing the source. Migration allocation/RSS depend on the complete
snapshot as well as index and patch sizes; bounded queues are not a process-memory bound. There is no automatic
spill, fallback or hard memory budget. Source, converted and final full-state
copies are never held together; OVM conversion mutates the single memory state,
then alloc is merged while emitting final records.

## Validation boundaries

The original state root, every source storage root and all source code are checked
before any policy changes, even when alloc would replace them. Migration's
memory output reuses unchanged storage checks and the recomputed OVM_ETH root.
Original source identity is retained separately under the stopped-source requirement.
Dump validates during its single streaming walk. Writer still independently hashes
all final storage/account records and validates code, roots and inventories while
writing. Migration does not
reopen the file; independent verification is performed by tests and benchmark
acceptance outside measured migration time. Consumers can use the public Reader
or Verify to check final contents without the source. A validated checksum proves
byte integrity, not the authenticity of an external audit or node event history;
the reader cannot independently replay OVM policy from provenance alone.

Inputs and their digests are captured during initial parsing, with no final
path-based reread. JSON is decoded with bounded tokens and hashed once; its
relationship sequences use the v1 length-framed IndexDigest encoding in saved
array order. The digest excludes JSON formatting but binds record order. Preparation
binds event evidence to source genesis and canonical head/header without reading
retired node index markers. After successful capture, migration does not reread
source account/storage state. Memory mode also avoids source code rereads;
none mode revalidates each final source code during output and propagates read
errors. Source close errors are still propagated before publication. These checks do not replace the stopped
database or consistent-snapshot requirement.

`internal/ovmevents` owns strict checkpoint parsing, event selection, RPC polling
and atomic checkpoint replacement. Checkpoints contain chain identity, progress
and relationships; protocol constants stay in code and allowance trie keys are
derived from owner/spender. Members are a unique address sequence without per-member
positions; each still originates from a validated nonzero Transfer log. The
set's canonical boundary is the checkpoint genesis and progress. One loop owns
its relationship maps and slices. The loop asks for the chain head only when
the last reported head no longer covers a full batch; the head merely bounds a
batch, whose boundary headers are still verified. If the RPC serves no block
at the endpoint of a batch bounded by a remembered head, the head is asked for
once more and a lower head shrinks the batch, which then runs all of its
checks again; every other failure, a reorg above all, stops the batch as
before. The checkpoint is confirmed at the start of every batch, before a due
flush can save it, and again after the logs. Every head request is preceded by
a confirmation, so are polls that find nothing to fetch, and completion
confirms once more before the final flush. After a range limit the reduced
batch size is kept; it doubles after every eight accepted batches until the
configured size returns. Logs are ordered by block number and log index;
batch-local maps deduplicate and slices retain first occurrences. Only after full
batch validation and the reorg check are those slices appended to the checkpoint
and progress advanced. Network retries preserve that prefix, while
reorgs fail closed. The checkpoint writer streams records in saved order and uses an
exclusive output lock. Migration never invokes RPC or starts synchronization.
Readers reject duplicates using maps; the absence of per-record event positions
means first-occurrence order is a synchronizer guarantee, not a reader check.

The frozen file corpus checks the current compact v1 encoding. Code-hash sorting
was removed in place: the format stays at v1 without backward compatibility. Legacy
integration compares RPC-derived relationships with node-generated indexes,
removes the fixture node indexes, checks migration without ancient,
then reconstructs the output with l2geth trie/state APIs. Synthetic receipts test
index interoperability; separate wrappedEther execution/continuation tests cover
the converted runtime. Neither is production-chain execution evidence.

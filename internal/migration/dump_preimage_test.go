package migration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/metis-devops/metis-l2state/statefile"
	"github.com/syndtr/goleveldb/leveldb"
)

// Trap namespace scans and count exact point reads. Account workers share this
// wrapper, so the instrumentation itself must be race-safe.
type dumpPreimageDB struct {
	ethdb.Database
	mu     sync.Mutex
	reads  map[common.Hash]int
	fault  error
	cancel context.CancelFunc
	// permits, when set, is the worker limiter: every point read must happen
	// while at least one permit is held, and on a goroutine that is reading a
	// trie leaf inside its own permit.
	permits   limiter
	unlimited int
	strays    int
	// hold, when set, runs before a point read, on the reading goroutine.
	hold func(common.Hash)
}

// insideLeafReader reports whether the caller runs below nextLeaf within
// limiter.run: the address lookup of a leaf, made by the goroutine that read
// the leaf while it holds its permit. A lookup made by an account worker, by
// admission or outside a permit has no such stack.
func insideLeafReader() bool {
	var pcs [64]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	reader, permit := false, false
	for {
		frame, more := frames.Next()
		switch {
		case strings.Contains(frame.Function, "/migration.nextLeaf"):
			reader = true
		case strings.HasSuffix(frame.Function, "/migration.limiter.run"):
			// run is entered before the leaf is read, so it is the outer frame.
			permit = reader
		}
		if !more {
			return reader && permit
		}
	}
}

func (db *dumpPreimageDB) Get(key []byte) ([]byte, error) {
	if !bytes.HasPrefix(key, []byte(preimageKeyPrefix)) {
		return db.Database.Get(key)
	}
	if len(key) != len(preimageKeyPrefix)+common.HashLength {
		return nil, errors.New("invalid preimage point-read key")
	}
	if db.hold != nil {
		db.hold(common.BytesToHash(key[len(preimageKeyPrefix):]))
	}
	db.mu.Lock()
	db.reads[common.BytesToHash(key[len(preimageKeyPrefix):])]++
	if db.permits != nil {
		if len(db.permits) == 0 {
			db.unlimited++
		}
		if !insideLeafReader() {
			db.strays++
		}
	}
	db.mu.Unlock()
	if db.cancel != nil {
		db.cancel()
	}
	if db.fault != nil {
		return nil, db.fault
	}
	return db.Database.Get(key)
}

func (*dumpPreimageDB) NewIterator([]byte, []byte) ethdb.Iterator {
	panic("dump scanned a database namespace")
}

// Four accounts fit the single-reader probe; 3,004 accounts continue into
// concurrent range readers. Either way every account costs one lookup, made by
// the reader of its leaf.
func TestDumpReadsEachAccountPreimageOnce(t *testing.T) {
	for _, c := range []struct{ workers, extra int }{{2, 0}, {16, 0}, {2, 3000}, {16, 3000}} {
		workers := c.workers
		t.Run(fmt.Sprintf("%d-%d", c.workers, c.extra), func(t *testing.T) {
			f, accounts := newWideDumpFixture(t, 1025, c.extra)
			if c.extra != 0 && len(accounts) <= 2*storageThreshold {
				t.Fatal("fixture does not reach the range readers")
			}
			s, err := openSource(f.source, 16, 16)
			must(t, err)
			defer func() { must(t, s.close()) }()
			l := make(limiter, workers)
			db := &dumpPreimageDB{Database: s.db, reads: make(map[common.Hash]int), permits: l}
			s.db = db
			var out bytes.Buffer
			w, err := statefile.NewWriter(t.Context(), &out, s.header, statefile.Metadata{ToolVersion: "test", Genesis: f.genesis.Hash()}, "none")
			must(t, err)
			defer w.Abort()
			walk, err := s.walkWithPolicy(t.Context(), workers, l, nil, nil, nil, w.WriteRecord, rawSource)
			must(t, err)
			must(t, s.writeCodes(t.Context(), nil, &walk, w))
			must(t, w.Close(statefile.Summary{
				SourceRoot: s.head.StateRoot, ConvertedStateRoot: walk.convertedRoot, FinalStateRoot: walk.finalRoot,
				Counts: walk.counts, ConvertedCounts: walk.convertedCounts,
				Conversion: statefile.Conversion{OriginalSupply: "0", BalanceSum: "0", MigratedNative: "0", RemainingSupply: "0", SelfBalance: "0"},
			}))
			_, err = statefile.Verify(t.Context(), bytes.NewReader(out.Bytes()))
			must(t, err)
			if len(db.reads) != len(accounts) || s.memory != nil || len(l) != 0 {
				t.Fatal("unexpected address retention, reads or worker permits")
			}
			if db.unlimited != 0 || db.strays != 0 {
				t.Fatalf("address lookups outside the worker limiter: %d, outside a leaf reader: %d", db.unlimited, db.strays)
			}
			for address := range accounts {
				if db.reads[crypto.Keccak256Hash(address[:])] != 1 {
					t.Fatal("account preimage not fetched exactly once")
				}
			}
		})
	}
}

func TestDumpIgnoresUnreferencedPreimages(t *testing.T) {
	for _, slots := range []int{-1, 1025} {
		t.Run(fmt.Sprint(slots), func(t *testing.T) {
			f, _ := newDumpFixture(t, slots)
			first := dumpOptions(f, filepath.Join(t.TempDir(), "before"))
			_, err := Dump(t.Context(), first)
			must(t, err)
			mutate(t, f, func(db *leveldb.DB) {
				// Neither malformed namespace keys nor unrelated corrupt values
				// can affect exporting the selected account trie.
				must(t, db.Put([]byte(preimageKeyPrefix+"short"), []byte{1}, nil))
				for n := range 1000 {
					h := crypto.Keccak256Hash(fmt.Appendf(nil, "unused-%d", n))
					must(t, db.Put(append([]byte(preimageKeyPrefix), h[:]...), []byte("corrupt unrelated preimage"), nil))
				}
			})
			before := filesDigest(t, f.source)
			second := dumpOptions(f, filepath.Join(t.TempDir(), "after"))
			_, err = Dump(t.Context(), second)
			must(t, err)
			if filesDigest(t, f.source) != before {
				t.Fatal("dump changed source")
			}
			a, err := os.ReadFile(first.Output)
			must(t, err)
			b, err := os.ReadFile(second.Output)
			must(t, err)
			if !bytes.Equal(a, b) {
				t.Fatal("unreferenced preimages changed dump bytes")
			}
			readArtifact(t, second.Output)
		})
	}
}

func TestDumpPreimageReadFailureAndCancellation(t *testing.T) {
	f, _ := newDumpFixture(t, 1025)
	for _, mode := range []string{"error", "cancel-before", "cancel-during"} {
		t.Run(mode, func(t *testing.T) {
			s, err := openSource(f.source, 16, 16)
			must(t, err)
			defer func() { must(t, s.close()) }()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			db := &dumpPreimageDB{Database: s.db, reads: make(map[common.Hash]int)}
			s.db = db
			want := context.Canceled
			switch mode {
			case "error":
				want = errors.New("preimage read failed")
				db.fault = want
			case "cancel-before":
				cancel()
			case "cancel-during":
				db.cancel = cancel
			}
			l := make(limiter, 2)
			_, err = s.walkWithPolicy(ctx, 2, l, nil, nil, nil, func(statefile.Record) error { return ctx.Err() }, rawSource)
			if !errors.Is(err, want) || len(l) != 0 {
				t.Fatalf("lost preimage failure or leaked workers: %v", err)
			}
			if mode == "cancel-before" && len(db.reads) != 0 {
				t.Fatal("canceled dump read preimages")
			}
		})
	}
}

// Production dump reads addresses through the pinned handle, while trie/code
// reads still use the ordinary DB. A failing ordinary preimage Get detects a
// fallback or second lookup. Release must precede closing the owning DB.
func TestDumpSnapshotReadPathAndLifetime(t *testing.T) {
	for _, mode := range []string{"success", "released", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := newDumpFixture(t, 1025)
			before := filesDigest(t, f.source)
			s, err := openSource(f.source, 16, 16)
			must(t, err)
			closed := false
			defer func() {
				if !closed {
					must(t, s.close())
				}
			}()
			s.preimages, err = s.kv.Snapshot()
			must(t, err)
			snapshot := s.preimages
			db := &dumpPreimageDB{Database: s.db, reads: make(map[common.Hash]int), fault: errors.New("unexpected ordinary preimage lookup")}
			s.db = db
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var want error
			switch mode {
			case "released":
				snapshot.Release()
				want = leveldb.ErrSnapshotReleased
			case "cancel":
				cancel()
				want = context.Canceled
			}
			l := make(limiter, 16)
			_, err = s.walkWithPolicy(ctx, 16, l, nil, nil, nil, func(statefile.Record) error { return nil }, rawSource)
			if !errors.Is(err, want) || len(l) != 0 || len(db.reads) != 0 {
				t.Fatalf("snapshot read failed or leaked workers: %v, permits=%d, fallback reads=%d", err, len(l), len(db.reads))
			}
			must(t, s.close())
			closed = true
			if s.preimages != nil {
				t.Fatal("source retained snapshot")
			}
			if _, err := snapshot.Get([]byte("key")); !errors.Is(err, leveldb.ErrSnapshotReleased) {
				t.Fatalf("snapshot not released before source close: %v", err)
			}
			if filesDigest(t, f.source) != before {
				t.Fatal("snapshot path changed source")
			}
		})
	}
}

// A raw export resolves an address with its leaf, so an account that has no
// storage and no code needs no worker: its three events and its result are
// ready before its stream is queued. An account with storage gets a worker and
// a full queue. An account that only shares code runs either way, depending on
// whether that code is still loading.
func TestDumpAccountsWithoutStorageNeedNoWorker(t *testing.T) {
	f, accounts := newWideDumpFixture(t, 1025, 64)
	byHash := make(map[common.Hash]*types.StateAccount, len(accounts))
	for a, account := range accounts {
		byHash[crypto.Keccak256Hash(a[:])] = account
	}
	s, err := openSource(f.source, 16, 16)
	must(t, err)
	defer func() { must(t, s.close()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	l := make(limiter, 2)
	window := make(chan struct{}, len(accounts)+1)
	queue := make(chan accountStream, len(accounts)+1)
	producer := make(chan error, 1)
	failure := &runFailure{cancel: cancel}
	var jobs, drained sync.WaitGroup
	results := make(chan error, len(accounts))
	go s.produceAccounts(ctx, failure, l, nil, nil, nil, walkPlan{mode: convertState, policy: rawSource}, window, queue, producer, &jobs)
	inline, workers := 0, 0
	for stream := range queue {
		account := byHash[stream.hash]
		if account == nil {
			t.Errorf("unknown account %s", stream.hash)
			continue
		}
		stored := account.Root != types.EmptyRootHash
		plain := !stored && common.BytesToHash(account.CodeHash) == types.EmptyCodeHash
		if cap(stream.events) != inlineEvents {
			workers++
			if plain {
				t.Errorf("account %s without code or storage was given a worker", stream.hash)
			}
			drained.Go(func() {
				for range stream.events {
				}
				results <- <-stream.result
			})
			continue
		}
		inline++
		if stored {
			t.Errorf("account %s with storage ran on the admitting goroutine", stream.hash)
		}
		// The producer finished this account before queueing it.
		if len(stream.events) != inlineEvents || len(stream.result) != 1 {
			t.Errorf("inline account %s queued with %d events and %d results", stream.hash, len(stream.events), len(stream.result))
			continue
		}
		results <- <-stream.result
		var kinds []statefile.Kind
		done := 0
		for e := range stream.events {
			switch e := e.(type) {
			case *accountRecord:
				kinds = append(kinds, e.Kind)
				if e.Kind == statefile.AccountStart && crypto.Keccak256Hash(e.Account.Address[:]) != stream.hash {
					t.Errorf("inline account %s carries another account's address", stream.hash)
				}
			case *accountDone:
				done++
			default:
				t.Errorf("unexpected inline event %T", e)
			}
		}
		if !slices.Equal(kinds, []statefile.Kind{statefile.AccountStart, statefile.AccountEnd}) || done != 1 {
			t.Errorf("inline account %s events %v, completions %d", stream.hash, kinds, done)
		}
	}
	must(t, <-producer)
	jobs.Wait()
	drained.Wait()
	close(results)
	finished := 0
	for err := range results {
		must(t, err)
		finished++
	}
	// 64 plain accounts and the two of the base fixture run inline; the
	// contract with storage never does.
	if inline < 66 || workers == 0 || inline+workers != len(accounts) || finished != len(accounts) || len(l) != 0 {
		t.Fatalf("inline=%d workers=%d finished=%d accounts=%d permits=%d", inline, workers, finished, len(accounts), len(l))
	}
}

// A damaged preimage behind the probe is found by a range reader. It names its
// account, nothing is published and the source is untouched.
func TestDumpRejectsDamagedPreimageBeyondProbe(t *testing.T) {
	for _, damage := range []string{"missing", "hash", "length", "empty"} {
		t.Run(damage, func(t *testing.T) {
			f, accounts := newWideDumpFixture(t, 3, 3000)
			// The greatest account key is read last, by the final range.
			var last common.Hash
			var address, other common.Address
			for a := range accounts {
				if h := crypto.Keccak256Hash(a[:]); bytes.Compare(h[:], last[:]) > 0 {
					last, address = h, a
				}
			}
			for a := range accounts {
				if a != address {
					other = a
					break
				}
			}
			mutate(t, f, func(db *leveldb.DB) {
				key := append([]byte(preimageKeyPrefix), last[:]...)
				switch damage {
				case "missing":
					must(t, db.Delete(key, nil))
				case "hash":
					must(t, db.Put(key, other[:], nil))
				case "length":
					must(t, db.Put(key, address[:19], nil))
				case "empty":
					must(t, db.Put(key, nil, nil))
				}
			})
			before := filesDigest(t, f.source)
			for _, workers := range []int{2, 16} {
				dir := t.TempDir()
				o := dumpOptions(f, filepath.Join(dir, "dump"))
				o.Workers = workers
				_, err := Dump(t.Context(), o)
				if err == nil || !strings.Contains(err.Error(), "preimage") || !strings.Contains(err.Error(), "account "+last.String()) {
					t.Fatalf("workers=%d: damaged preimage of %s: %v", workers, last, err)
				}
				assertEmptyDirectory(t, dir)
			}
			if filesDigest(t, f.source) != before {
				t.Fatal("failed dump changed source")
			}
		})
	}
}

// A range reader that fails reports at once, also while the consumer waits in
// its visitor as admission does on a full window. The walk then returns that
// same failure, not one caused by the wait.
func TestAccountWalkReportsRangeFailureAtOnce(t *testing.T) {
	f, accounts := newWideDumpFixture(t, -1, 3000)
	damaged := func(h common.Hash) bool { return h[0] >= 0xc0 }
	mutate(t, f, func(db *leveldb.DB) {
		// Every account in the upper quarter of the key space answers with
		// another account's address: whichever range gets there fails.
		var wrong common.Address
		for a := range accounts {
			if !damaged(crypto.Keccak256Hash(a[:])) {
				wrong = a
				break
			}
		}
		count := 0
		for a := range accounts {
			if h := crypto.Keccak256Hash(a[:]); damaged(h) {
				must(t, db.Put(append([]byte(preimageKeyPrefix), h[:]...), wrong[:], nil))
				count++
			}
		}
		if count < 500 {
			t.Fatalf("damaged only %d preimages", count)
		}
	})
	s, err := openSource(f.source, 16, 16)
	must(t, err)
	defer func() { must(t, s.close()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	// No damaged preimage is read before the visitor waits: the failure can
	// only happen while the consumer is parked.
	entered := make(chan struct{})
	s.db = &dumpPreimageDB{Database: s.db, reads: make(map[common.Hash]int), hold: func(h common.Hash) {
		if damaged(h) {
			select {
			case <-entered:
			case <-ctx.Done():
			}
		}
	}}
	// The held readers keep their permits; 16 leave room for the others.
	l := make(limiter, 16)
	reported := make(chan error, 1)
	var seen error
	visits, late := 0, false
	err = s.eachAccount(ctx, l, walkPlan{mode: convertState, policy: rawSource}, func(err error) { reported <- err }, func(accountLeaf) error {
		// The probe hands over storageThreshold+1 leaves, all below the
		// damaged keys, before any range reader starts. Wait in the first
		// leaf that comes from a range.
		if visits++; visits != storageThreshold+2 {
			return nil
		}
		close(entered)
		select {
		case seen = <-reported:
			return nil
		case <-ctx.Done():
			late = true
			return ctx.Err()
		}
	})
	if late || seen == nil {
		t.Fatalf("no range failure was reported while the visitor waited: late=%v visits=%d err=%v", late, visits, err)
	}
	// The walk returns the very failure it reported.
	if !errors.Is(err, seen) || !strings.Contains(err.Error(), "preimage hash mismatch") || !strings.Contains(err.Error(), "during "+convertState.String()) {
		t.Fatalf("returned %v, reported %v", err, seen)
	}
	if visits > len(accounts) || len(l) != 0 {
		t.Fatalf("visits=%d permits=%d", visits, len(l))
	}
}

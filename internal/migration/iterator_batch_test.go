package migration

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// leafFixture replaces OVM_ETH storage with count slots. Clustered keys share
// one 24-byte prefix, so every range behind the probe sees the same narrow key
// interval; spread keys are hashes, like real state.
func leafFixture(t *testing.T, count int, spread bool) (*source, *trie.ID, []common.Hash) {
	t.Helper()
	keys := make([]common.Hash, count)
	f := newFixtureWithStorage(t, 0, 0, func(storage map[common.Hash]common.Hash) {
		clear(storage)
		for n := range count {
			var key common.Hash
			key[0] = 0x30
			binary.BigEndian.PutUint64(key[24:], uint64(n))
			if spread {
				key = crypto.Keccak256Hash(key[:])
			}
			keys[n] = key
			var value common.Hash
			binary.BigEndian.PutUint64(value[24:], uint64(n+1))
			storage[key] = value
		}
	})
	s, err := openSource(f.source, 16, 16)
	must(t, err)
	t.Cleanup(func() { must(t, s.close()) })
	r := accountReader{s: s}
	a, err := r.get(ovmHash)
	must(t, err)
	return s, trie.StorageTrieID(s.head.StateRoot, ovmHash, a.Root), keys
}

func partitionFixture(t *testing.T, count int) (*source, *trie.ID) {
	t.Helper()
	s, id, _ := leafFixture(t, count, false)
	return s, id
}

func leafValue(n int) common.Hash {
	var value common.Hash
	binary.BigEndian.PutUint64(value[24:], uint64(n+1))
	return value
}

// The probe ends at storageThreshold+1 leaves; ranges then deliver batches of
// rangeBatch through queues of rangeAhead leaves. Cover every edge of both.
func TestLeafWalkBoundaries(t *testing.T) {
	counts := []int{0, 1, rangeBatch - 1, rangeBatch, rangeBatch + 1, storageThreshold, storageThreshold + 1, storageThreshold + 2,
		storageThreshold + 1 + rangeBatch, storageThreshold + 1 + rangeAhead, storageThreshold + 2 + rangeAhead, 4 * storageThreshold}
	for _, spread := range []bool{false, true} {
		for _, count := range counts {
			t.Run(fmt.Sprintf("spread=%v/%d", spread, count), func(t *testing.T) {
				s, id, keys := leafFixture(t, count, spread)
				want := make(map[common.Hash]common.Hash, count)
				for n, key := range keys {
					want[key] = leafValue(n)
				}
				order := sortedHashes(want)
				l := make(limiter, 2)
				got := 0
				must(t, walkLeaves(t.Context(), s, id, 0, l, decodeStorageLeaf, func(v storageLeaf) error {
					if got == len(order) || v.key != order[got] {
						return errors.New("walk reordered, repeated or invented storage")
					}
					if v.value != want[v.key] {
						return errors.New("walk aliased or corrupted a storage value")
					}
					got++
					return nil
				}))
				if got != count || len(l) != 0 {
					t.Fatalf("count=%d permits=%d", got, len(l))
				}
			})
		}
	}
}

// A range holding more leaves than its queue must park its producer without a
// permit and without reading further ahead.
func TestRangeProducerBlockedQueueReleasesPermits(t *testing.T) {
	s, id := partitionFixture(t, 4*rangeAhead)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	l := make(limiter, 2)
	out := newRangeQueue[storageLeaf]()
	var decoded atomic.Int64
	decode := func(key common.Hash, value []byte) (storageLeaf, error) {
		decoded.Add(1)
		return decodeStorageLeaf(key, value)
	}
	done := make(chan struct{})
	var produceErr error
	go func() {
		defer close(done)
		_, produceErr = produceRange(ctx, s.view(0), id, l, nil, nil, decode, out)
	}()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	// The producer reads the fixture: join it before the fixture is cleaned up.
	fail := func(format string, args ...any) {
		t.Helper()
		cancel()
		<-done
		t.Fatalf(format, args...)
	}
	// The producer parks with a full queue and one more batch in hand.
	for decoded.Load() != rangeAhead || len(out) != cap(out) || len(l) != 0 {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			fail("blocked range read %d leaves or retained worker permits", decoded.Load())
		}
	}
	// All permits remain independently available while the full queue blocks.
	for range cap(l) {
		select {
		case l <- struct{}{}:
		case <-ctx.Done():
			fail("permit unavailable")
		}
	}
	for range cap(l) {
		<-l
	}
	select {
	case <-done:
		t.Fatalf("producer read past its bounded queue: %v", produceErr)
	case <-time.After(20 * time.Millisecond):
	}
	// The producer holds one more batch than the queue and reads nothing else.
	if got := decoded.Load(); got != rangeAhead {
		fail("range read %d leaves ahead of its consumer, want %d", got, rangeAhead)
	}
	cancel()
	<-done
	if !errors.Is(produceErr, context.Canceled) {
		t.Fatal(produceErr)
	}
	if len(l) != 0 {
		t.Fatal("leaked worker permit")
	}
}

// The first visitor failure stops visiting at once, in the probe and in ranges.
func TestLeafWalkConsumerFailure(t *testing.T) {
	for _, failAt := range []int{1, storageThreshold + 2, storageThreshold + 1 + rangeAhead} {
		for _, cancelled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/cancel=%v", failAt, cancelled), func(t *testing.T) {
				s, id, _ := leafFixture(t, 3*storageThreshold, true)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				l := make(limiter, 2)
				sentinel := errors.New("consumer failed")
				calls := 0
				err := walkLeaves(ctx, s, id, 0, l, decodeStorageLeaf, func(storageLeaf) error {
					calls++
					if calls < failAt {
						return nil
					}
					if cancelled {
						cancel()
						return ctx.Err()
					}
					return sentinel
				})
				want := sentinel
				if cancelled {
					want = context.Canceled
				}
				if !errors.Is(err, want) || calls != failAt || len(l) != 0 {
					t.Fatalf("err=%v calls=%d permits=%d", err, calls, len(l))
				}
			})
		}
	}
}

// A visitor may cancel the walk and return nil. The walk then visits nothing
// further, in the probe or in buffered ranges, and reports the cancellation.
func TestLeafWalkStopsAfterSilentCancellation(t *testing.T) {
	for _, cancelAt := range []int{1, storageThreshold + 1, storageThreshold + 2, storageThreshold + 1 + rangeBatch + 1} {
		t.Run(fmt.Sprint(cancelAt), func(t *testing.T) {
			count := 3 * storageThreshold
			if cancelAt == 1 {
				count = 1 // the trie ends inside the probe
			}
			s, id, _ := leafFixture(t, count, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			l := make(limiter, 2)
			calls := 0
			err := walkLeaves(ctx, s, id, 0, l, decodeStorageLeaf, func(storageLeaf) error {
				if calls++; calls == cancelAt {
					cancel()
				}
				return nil
			})
			if !errors.Is(err, context.Canceled) || calls != cancelAt || len(l) != 0 {
				t.Fatalf("err=%v calls=%d permits=%d", err, calls, len(l))
			}
		})
	}
}

// Ranges must tile the key space behind the probe exactly, whatever density
// the consumer reports back. Each model is a finite trie: a range never holds
// more leaves than keys, and the leaves eventually run out.
func TestRangePlanTilesKeySpace(t *testing.T) {
	feedback := map[string]func(int) uint64{
		"empty":   func(int) uint64 { return 0 },
		"target":  func(int) uint64 { return rangeTarget },
		"dense":   func(int) uint64 { return 1 << 40 },
		"bursts":  func(n int) uint64 { return uint64(n%7) * 1000 },
		"singles": func(n int) uint64 { return uint64(n % 2) },
	}
	probes := []struct {
		last   common.Hash
		leaves uint64
	}{
		{common.Hash{}, 1},
		{common.Hash{30: 4}, storageThreshold + 1}, // keys 0..1024, all present
		{common.Hash{0: 0x30, 31: 7}, storageThreshold + 1},
		{common.Hash{0: 0xff, 1: 0xff}, storageThreshold + 1},
	}
	for name, leaves := range feedback {
		for _, probe := range probes {
			t.Run(fmt.Sprintf("%s/%x", name, probe.last[:2]), func(t *testing.T) {
				plan, more := newRangePlan(probe.last, probe.leaves)
				if !more {
					t.Fatal("no key space behind probe")
				}
				want := new(uint256.Int).SetBytes32(probe.last[:])
				want.AddUint64(want, 1)
				remaining := uint64(1 << 22)
				for n := 0; ; n++ {
					if n == 1<<20 {
						t.Fatal("plan does not terminate")
					}
					start, end, ok := plan.next()
					if !ok {
						t.Fatal("plan ended before the open range")
					}
					if got := new(uint256.Int).SetBytes32(start); !got.Eq(want) {
						t.Fatalf("range %d starts at %x, want %x", n, got, want)
					}
					if end == nil {
						break
					}
					want.SetBytes32(end)
					if !new(uint256.Int).SetBytes32(start).Lt(want) {
						t.Fatalf("range %d is empty or reversed", n)
					}
					found := min(leaves(n), remaining)
					if plan.width.IsUint64() {
						found = min(found, plan.width.Uint64())
					}
					remaining -= found
					plan.consumed(plan.cursor, false, plan.width, found)
				}
				if _, _, ok := plan.next(); ok {
					t.Fatal("plan continued behind the open range")
				}
			})
		}
	}
	top := common.MaxHash
	if _, more := newRangePlan(top, 1); more {
		t.Fatal("planned a range behind the last key")
	}
}

func TestIndexBatchCancellationAndVisitorFailure(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		s, _ := partitionFixture(t, 0)
		ctx, cancel := context.WithCancel(t.Context())
		l := make(limiter, 2)
		sentinel := errors.New("index consumer failed")
		calls := 0
		err := scanRecords(ctx, s, l, []byte(preimageKeyPrefix), inspectPreimage, func(addressEvidence) error {
			calls++
			if cancelled {
				cancel()
				return nil
			}
			return sentinel
		})
		cancel()
		want := sentinel
		if cancelled {
			want = context.Canceled
		}
		if !errors.Is(err, want) || calls != 1 || len(l) != 0 {
			t.Fatalf("err=%v calls=%d permits=%d", err, calls, len(l))
		}
	}
}

// Every record is inspected exactly once across shards, including keys that
// are too short to carry a shard nibble, and a shard failure is reported.
func TestIndexShardsCoverNamespace(t *testing.T) {
	f := newFixture(t, 0, 0)
	db, err := leveldb.OpenFile(f.source, nil)
	must(t, err)
	want := map[string]int{string(preimageKeyPrefix): 0}
	must(t, db.Put([]byte(preimageKeyPrefix), []byte("short"), nil))
	for n := range 4096 {
		value := binary.BigEndian.AppendUint64(nil, uint64(n))
		h := crypto.Keccak256Hash(value)
		key := append([]byte(preimageKeyPrefix), h[:]...)
		must(t, db.Put(key, value, nil))
		want[string(key)] = 0
	}
	it := db.NewIterator(util.BytesPrefix([]byte(preimageKeyPrefix)), nil)
	for it.Next() {
		want[string(it.Key())] = 0
	}
	it.Release()
	must(t, db.Close())
	s, err := openSourceWith(f.source, sourceOptions{cacheMB: 16, handles: 16, readers: 3})
	must(t, err)
	defer func() { must(t, s.close()) }()
	l := make(limiter, 4)
	var mu sync.Mutex
	collected := 0
	// Spare capacity behind the prefix must not be shared between shards.
	prefix := append(make([]byte, 0, len(preimageKeyPrefix)+8), preimageKeyPrefix...)
	must(t, scanRecords(t.Context(), s, l, prefix, func(k, _ []byte) (string, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		want[string(k)]++
		return string(k), true, nil
	}, func(string) error {
		collected++
		return nil
	}))
	for key, seen := range want {
		if seen != 1 {
			t.Fatalf("record %x inspected %d times", key, seen)
		}
	}
	if collected != len(want) || len(l) != 0 {
		t.Fatalf("collected=%d want=%d permits=%d", collected, len(want), len(l))
	}
	// The short key fails closed in production, whichever shard reads it.
	err = scanRecords(t.Context(), s, l, prefix, inspectPreimage, func(addressEvidence) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "invalid preimage key") || len(l) != 0 {
		t.Fatalf("malformed preimage key accepted: %v", err)
	}
}

type countingIterators struct {
	ethdb.Database
	opened atomic.Int64
}

func (db *countingIterators) NewIterator(prefix, start []byte) ethdb.Iterator {
	db.opened.Add(1)
	return db.Database.NewIterator(prefix, start)
}

// Opening an iterator is source work: no shard opens one before it holds a
// permit, and a scan canceled while waiting opens none at all.
func TestIndexShardsOpenIteratorsUnderPermits(t *testing.T) {
	s, _ := partitionFixture(t, 0)
	db := &countingIterators{Database: s.db}
	s.db = db
	l := make(limiter, 2)
	for range cap(l) {
		l <- struct{}{}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- scanRecords(ctx, s, l, []byte(preimageKeyPrefix), inspectPreimage, func(addressEvidence) error { return nil })
	}()
	select {
	case err := <-done:
		t.Fatalf("scan finished without a permit: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if opened := db.opened.Load(); opened != 0 {
		t.Fatalf("%d iterators opened without a permit", opened)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || db.opened.Load() != 0 {
		t.Fatalf("err=%v opened=%d", err, db.opened.Load())
	}
	for range cap(l) {
		<-l
	}
	must(t, scanRecords(t.Context(), s, l, []byte(preimageKeyPrefix), inspectPreimage, func(addressEvidence) error { return nil }))
	if opened := db.opened.Load(); opened != recordShards || len(l) != 0 {
		t.Fatalf("opened=%d permits=%d", opened, len(l))
	}
}

// A leaf that fails to decode in a later range stops the walk with that
// error: the consumer visits no leaf at or behind it, and every producer and
// permit is released.
func TestLeafWalkProducerFailure(t *testing.T) {
	s, id, keys := leafFixture(t, 4*storageThreshold, true)
	order := slices.Clone(keys)
	slices.SortFunc(order, func(a, b common.Hash) int { return bytes.Compare(a[:], b[:]) })
	failing := order[storageThreshold+1+3*rangeTarget]
	sentinel := errors.New("corrupt leaf")
	l := make(limiter, 2)
	visited := 0
	err := walkLeaves(t.Context(), s, id, 0, l, func(key common.Hash, value []byte) (storageLeaf, error) {
		if key == failing {
			return storageLeaf{}, sentinel
		}
		return decodeStorageLeaf(key, value)
	}, func(v storageLeaf) error {
		if bytes.Compare(v.key[:], failing[:]) >= 0 {
			return errors.New("visited a leaf at or behind the failed one")
		}
		visited++
		return nil
	})
	if !errors.Is(err, sentinel) || visited == 0 || len(l) != 0 {
		t.Fatalf("err=%v visited=%d permits=%d", err, visited, len(l))
	}
}

// While the consumer is held at one leaf, producers read ahead by at most the
// range window times one range queue, whatever the size of the trie.
func TestLeafWalkLookaheadIsBounded(t *testing.T) {
	const workers = 2
	s, id, _ := leafFixture(t, 16*storageThreshold, true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	l := make(limiter, workers)
	var decoded atomic.Int64
	decode := func(key common.Hash, value []byte) (storageLeaf, error) {
		decoded.Add(1)
		return decodeStorageLeaf(key, value)
	}
	held, release := make(chan struct{}), make(chan struct{})
	visited := 0
	done := make(chan struct{})
	var walkErr error
	go func() {
		defer close(done)
		walkErr = walkLeaves(ctx, s, id, 0, l, decode, func(storageLeaf) error {
			// Hold the consumer at the first leaf behind the probe.
			if visited++; visited == storageThreshold+2 {
				close(held)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})
	}()
	// The walk reads the fixture: join it before the fixture is cleaned up.
	fail := func(format string, args ...any) {
		t.Helper()
		cancel()
		<-done
		t.Fatalf(format, args...)
	}
	select {
	case <-held:
	case <-done:
		t.Fatalf("walk ended before the consumer was held: %v", walkErr)
	}
	// The probe, then the batch the consumer holds, then every admitted range.
	// The bound holds at every instant while the consumer is held, so the wait
	// below only gives producers the time to exceed it: until nothing has been
	// decoded for many scheduler quanta.
	limit := int64(storageThreshold + 1 + rangeBatch + 2*workers*rangeAhead)
	for last, quiet := int64(-1), 0; quiet < 20; {
		select {
		case <-ctx.Done():
			fail("producers did not settle: %d leaves read", decoded.Load())
		case <-time.After(5 * time.Millisecond):
		}
		now := decoded.Load()
		if now > limit {
			fail("read %d leaves with the consumer held, limit %d", now, limit)
		}
		if now == last {
			quiet++
		} else {
			last, quiet = now, 0
		}
	}
	close(release)
	<-done
	if walkErr != nil || visited != 16*storageThreshold || decoded.Load() != int64(visited) || len(l) != 0 {
		t.Fatalf("err=%v visited=%d decoded=%d permits=%d", walkErr, visited, decoded.Load(), len(l))
	}
}

// A collector that stops taking batches parks every shard without a permit.
func TestIndexShardsReleasePermitsWhileCollectorBlocks(t *testing.T) {
	f := newFixture(t, 0, 0)
	db, err := leveldb.OpenFile(f.source, nil)
	must(t, err)
	for n := range 4096 {
		value := binary.BigEndian.AppendUint32(make([]byte, 16), uint32(n))
		h := crypto.Keccak256Hash(value)
		must(t, db.Put(append([]byte(preimageKeyPrefix), h[:]...), value, nil))
	}
	must(t, db.Close())
	s, err := openSource(f.source, 16, 16)
	must(t, err)
	defer func() { must(t, s.close()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	l := make(limiter, 2)
	var inspected atomic.Int64
	entered, release := make(chan struct{}), make(chan struct{})
	collected := 0
	done := make(chan struct{})
	var scanErr error
	go func() {
		defer close(done)
		scanErr = scanRecords(ctx, s, l, []byte(preimageKeyPrefix), func(k, v []byte) (addressEvidence, bool, error) {
			inspected.Add(1)
			return inspectPreimage(k, v)
		}, func(addressEvidence) error {
			if collected++; collected == 1 {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		})
	}()
	fail := func(format string, args ...any) {
		t.Helper()
		cancel()
		<-done
		t.Fatalf(format, args...)
	}
	select {
	case <-entered:
	case <-done:
		t.Fatalf("scan ended before the collector was held: %v", scanErr)
	}
	// Shards fill the bounded queue and then stop reading. More than the held
	// collector and the full queue can take must be inspected before that
	// counts: only then is at least one shard parked on its send. A slow read
	// merely extends the wait, up to the deadline.
	blocked := int64((recordShards + 1) * iteratorReadBatch)
	limit := int64((recordShards + recordShards + 1) * iteratorReadBatch)
	for last, quiet := int64(-1), 0; quiet < 20; {
		select {
		case <-ctx.Done():
			fail("shards did not park on the collector: %d records inspected", inspected.Load())
		case <-time.After(5 * time.Millisecond):
		}
		now := inspected.Load()
		if now > limit {
			fail("inspected %d records with the collector held, limit %d", now, limit)
		}
		if now == last && now > blocked {
			quiet++
		} else {
			last, quiet = now, 0
		}
	}
	// Every permit can be taken while the shards wait for the collector.
	for range cap(l) {
		select {
		case l <- struct{}{}:
		case <-ctx.Done():
			fail("worker permit retained by a blocked shard")
		}
	}
	for range cap(l) {
		<-l
	}
	close(release)
	<-done
	if scanErr != nil || collected == 0 || len(l) != 0 {
		t.Fatalf("err=%v collected=%d permits=%d", scanErr, collected, len(l))
	}
}

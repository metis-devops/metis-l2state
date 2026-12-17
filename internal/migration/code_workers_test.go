package migration

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestDedicatedCodeReaders(t *testing.T) {
	t.Run("out of order", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { testDedicatedCodeReaders(t, false) })
	})
	t.Run("cancel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { testDedicatedCodeReaders(t, true) })
	})
}

func testDedicatedCodeReaders(t *testing.T, cancelRun bool) {
	const readers = 4
	db := rawdb.NewMemoryDatabase()
	defer func() { must(t, db.Close()) }()
	ctx, cancel := context.WithCancel(t.Context())
	var jobs sync.WaitGroup
	defer jobs.Wait()
	defer cancel()

	// Each wrapper holds one distinct hash until its read is released.
	s := &source{db: db, dedicatedCodeWorkers: readers}
	var gates [readers]*observedCodeDB
	var hashes [readers]common.Hash
	for i := range gates {
		code := []byte{byte(i + 1)}
		hashes[i] = crypto.Keccak256Hash(code)
		must(t, db.Put(hashes[i][:], code))
		gates[i] = &observedCodeDB{Database: s.db, ctx: ctx, blocked: hashes[i],
			entered: make(chan struct{}), release: make(chan struct{})}
		s.db = gates[i]
	}

	triePermits := make(limiter, 4)
	store := newCodeStore(true)
	failure := &runFailure{cancel: cancel}
	var loads [readers]*codeLoad
	func() {
		loader := newCodeLoader(ctx, s, store, triePermits, failure, &jobs)
		defer close(loader.queue)
		for i, h := range hashes {
			var err error
			loads[i], err = loader.submit(ctx, h)
			must(t, err)
			// Let each worker reach the DB or its permit wait. The first
			// two reads remain blocked while two more jobs are admitted.
			synctest.Wait()
			started := false
			select {
			case <-gates[i].entered:
				started = true
			default:
			}
			if started != (i < 2) {
				t.Fatalf("code %d started=%t with two database permits", i, started)
			}
		}
		duplicate, err := loader.submit(ctx, hashes[0])
		must(t, err)
		if duplicate != loads[0] {
			t.Fatal("duplicate code did not share the pending read")
		}
	}()

	// The trie can still use its full budget.
	if n := len(triePermits); n != 0 {
		t.Fatalf("code reads borrowed %d trie permits", n)
	}
	if cancelRun {
		cancel()
	} else {
		// Keep the first job stalled until every later job finishes.
		for i := 1; i < readers; i++ {
			close(gates[i].release)
		}
		for _, load := range loads[1:] {
			must(t, load.wait(ctx))
		}
		close(gates[0].release)
		must(t, loads[0].wait(ctx))
	}
	jobs.Wait()
	if cancelRun {
		if !errors.Is(failure.err, context.Canceled) {
			t.Fatalf("cancellation lost: %v", failure.err)
		}
		for i, load := range loads {
			select {
			case <-load.done:
				if !errors.Is(load.err, context.Canceled) {
					t.Fatalf("code %d returned %v after cancellation", i, load.err)
				}
			default:
				t.Fatalf("code %d still pending after readers joined", i)
			}
		}
		return
	}
	must(t, failure.err)
	for i, h := range hashes {
		got, err := store.code(h)
		must(t, err)
		if store.codes.at(uint64(i)).hash != h || !bytes.Equal(got, []byte{byte(i + 1)}) {
			t.Fatalf("completion changed code %d or its discovery order", i)
		}
	}
}

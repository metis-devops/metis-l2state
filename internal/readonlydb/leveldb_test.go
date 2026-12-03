package readonlydb

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	gethleveldb "github.com/ethereum/go-ethereum/ethdb/leveldb"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestBorrowRetainsOwnershipAndRejectsMutation(t *testing.T) {
	owner, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := owner.Close(); err != nil {
			t.Error(err)
		}
	}()
	view := Borrow(owner)
	if err := view.Put([]byte("key"), []byte("value")); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("borrowed view writable: %v", err)
	}
	if err := view.Delete([]byte("key")); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("borrowed view deleted data: %v", err)
	}
	if err := view.Close(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Put([]byte("key"), []byte("value"), nil); err != nil {
		t.Fatalf("view closed owner: %v", err)
	}
	got, err := view.Get([]byte("key"))
	if err != nil || string(got) != "value" {
		t.Fatalf("borrowed read: %s %v", got, err)
	}
}

func TestStrictReadOnlyAdapter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chaindata")
	writable, err := gethleveldb.New(path, 16, 16, "readonly-fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := writable.Put([]byte("key"), []byte("value")); err != nil {
		t.Fatal(err)
	}
	if err := writable.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path, 16, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("close read-only database: %v", err)
		}
	}()
	value, err := db.Get([]byte("key"))
	if err != nil || string(value) != "value" {
		t.Fatalf("read value %q: %v", value, err)
	}
	if err := db.Put([]byte("other"), []byte("value")); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("write returned %v", err)
	}
	if err := db.Compact(nil, nil); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("compact returned %v", err)
	}
}

func TestSnapshotSequenceAndLifetime(t *testing.T) {
	owner, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := owner.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := owner.Put([]byte("key"), []byte("old"), nil); err != nil {
		t.Fatal(err)
	}
	view := Borrow(owner)
	snapshot, err := view.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Release()
	if err := owner.Put([]byte("key"), []byte("new"), nil); err != nil {
		t.Fatal(err)
	}
	if err := owner.Put([]byte("later"), []byte("value"), nil); err != nil {
		t.Fatal(err)
	}
	t.Run("concurrent-read", func(t *testing.T) {
		// Concurrent readers share the same immutable sequence handle.
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				got, err := snapshot.Get([]byte("key"))
				if err != nil || string(got) != "old" {
					t.Errorf("snapshot changed: %q %v", got, err)
				}
			})
		}
		wg.Wait()
	})
	if has, err := snapshot.Has([]byte("later")); err != nil || has {
		t.Fatalf("later key visible: %v %v", has, err)
	}
	if _, err := snapshot.Get([]byte("missing")); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	snapshot.Release()
	if _, err := snapshot.Get([]byte("key")); !errors.Is(err, leveldb.ErrSnapshotReleased) {
		t.Fatalf("released snapshot: %v", err)
	}
	if _, err := view.Get([]byte("key")); err != nil {
		t.Fatalf("release closed owner: %v", err)
	}
}

func TestSnapshotOnClosedDatabaseFails(t *testing.T) {
	owner, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Borrow(owner).Snapshot(); !errors.Is(err, leveldb.ErrClosed) {
		t.Fatalf("closed snapshot: %v", err)
	}
}

// Read-only handles share the directory lock, so several of them, with or
// without a block cache, read one stopped database side by side.
func TestIndependentReadOnlyHandles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chaindata")
	writable, err := gethleveldb.New(path, 16, 16, "readonly-fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	for n := range 2000 {
		if err := writable.Put([]byte{'k', byte(n >> 8), byte(n)}, []byte{byte(n)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writable.Compact(nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := writable.Close(); err != nil {
		t.Fatal(err)
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	// The count belongs to the open directory and can be taken again.
	tables, err := CountTables(dir)
	if again, againErr := CountTables(dir); err != nil || againErr != nil || tables == 0 || again != tables {
		t.Fatalf("tables=%d then %d: %v, %v", tables, again, err, againErr)
	}
	if err := dir.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := CountTables(dir); err == nil {
		t.Fatal("counted tables of a closed directory")
	}
	if _, err := OpenWith(path, Options{Handles: 16}); err == nil {
		t.Fatal("opened a block cache without a budget")
	}
	var handles []*Database
	for _, o := range []Options{{CacheMB: 16, Handles: 16}, {Handles: tables + 16, DisableBlockCache: true}, {CacheMB: 1, Handles: 16}} {
		db, err := OpenWith(path, o)
		if err != nil {
			t.Fatal(err)
		}
		handles = append(handles, db)
	}
	var wg sync.WaitGroup
	for _, db := range handles {
		wg.Go(func() {
			for n := range 2000 {
				got, err := db.Get([]byte{'k', byte(n >> 8), byte(n)})
				if err != nil || len(got) != 1 || got[0] != byte(n) {
					t.Errorf("read %d: %v %v", n, got, err)
					return
				}
			}
			it := db.NewIterator([]byte{'k'}, nil)
			defer it.Release()
			count := 0
			for it.Next() {
				count++
			}
			if count != 2000 || it.Error() != nil {
				t.Errorf("iterated %d records: %v", count, it.Error())
			}
			usage, err := db.Usage()
			if err != nil || usage.ReadBytes == 0 || usage.OpenTables == 0 {
				t.Errorf("usage %+v: %v", usage, err)
			}
		})
	}
	wg.Wait()
	for _, db := range handles {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Concurrent iterators over one prefix each start at their own key and leave
// the caller's prefix alone, even when it has spare capacity to append into.
func TestIteratorStartDoesNotAliasPrefix(t *testing.T) {
	owner, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := owner.Close(); err != nil {
			t.Error(err)
		}
	}()
	for n := range 256 {
		if err := owner.Put([]byte{'p', byte(n)}, []byte{byte(n)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	view := Borrow(owner)
	backing := []byte{'p', 0xee, 0xee, 0xee}
	prefix := backing[:1]
	var wg sync.WaitGroup
	for n := range 256 {
		wg.Go(func() {
			it := view.NewIterator(prefix, []byte{byte(n)})
			defer it.Release()
			if !it.Next() || len(it.Key()) != 2 || it.Key()[1] != byte(n) {
				t.Errorf("iterator %d started at %x", n, it.Key())
			}
		})
	}
	wg.Wait()
	if backing[1] != 0xee || backing[2] != 0xee {
		t.Fatalf("iterator wrote into the caller's prefix: %x", backing)
	}
}

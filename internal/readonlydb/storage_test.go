package readonlydb

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

func TestSourceLockExcludesWriterUntilLastReaderCloses(t *testing.T) {
	path := t.TempDir()
	writer, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if db, err := Open(path, 1, 16); err == nil {
		t.Fatal("read through active writer", db.Close())
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	first, err := Open(path, 1, 16)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Open(path, 1, 16)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err := leveldb.OpenFile(path, nil); err == nil {
		t.Fatal("writer opened while second reader held LOCK", db.Close())
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	writer, err = leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatalf("reader leaked LOCK: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSourceRequiresCurrentManifestWithoutRepair(t *testing.T) {
	path := t.TempDir()
	db, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(path, "CURRENT")
	if err := os.Rename(current, current+".bak"); err != nil {
		t.Fatal(err)
	}
	if db, err := Open(path, 1, 16); err == nil {
		t.Fatal("used backup with missing CURRENT", db.Close())
	}
	if _, err := os.Stat(current); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restored missing CURRENT: %v", err)
	}
	const invalid = "MANIFEST-000000\nMANIFEST-000001\n"
	if err := os.WriteFile(current, []byte(invalid), 0600); err != nil {
		t.Fatal(err)
	}
	if db, err := Open(path, 1, 16); err == nil {
		t.Fatal("accepted ambiguous CURRENT", db.Close())
	}
	if got, err := os.ReadFile(current); err != nil || string(got) != invalid {
		t.Fatalf("changed CURRENT: %q, %v", got, err)
	}
}

func TestSourceStorageReadsOldTableAndRefusesWrites(t *testing.T) {
	path := t.TempDir()
	if err := os.WriteFile(filepath.Join(path, "000012.sst"), []byte("table"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	s := &fileStorage{root: root}
	fd := storage.FileDesc{Type: storage.TypeTable, Num: 12}
	_, createErr := s.Create(fd)
	for _, err := range []error{createErr, s.SetMeta(fd), s.Remove(fd), s.Rename(fd, storage.FileDesc{Type: storage.TypeTable, Num: 13})} {
		if !errors.Is(err, ErrReadOnly) {
			t.Fatalf("storage mutation: %v", err)
		}
	}
	r, err := s.Open(fd)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil || string(b) != "table" {
		t.Fatalf("read old table: %q %v", b, err)
	}
	if err := errors.Join(r.Close(), s.Close(), root.Close()); err != nil {
		t.Fatal(err)
	}
}

type failingReaderClose struct {
	storage.Reader
	err error
}

func (r failingReaderClose) Close() error { return r.err }

func TestDatabaseReportsReaderCloseFailure(t *testing.T) {
	path := t.TempDir()
	db, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	view, err := Open(path, 1, 16)
	if err != nil {
		t.Fatal(err)
	}
	want := errors.New("evicted table close failed")
	r := sourceReader{Reader: failingReaderClose{err: want}, store: view.store}
	if err := r.Close(); !errors.Is(err, want) {
		t.Fatalf("reader close: %v", err)
	}
	if err := view.Close(); !errors.Is(err, want) {
		t.Fatalf("database close: %v", err)
	}
}

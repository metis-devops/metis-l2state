package migration

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandsRequireExistingSourceLock(t *testing.T) {
	for _, command := range []string{"migrate", "dump"} {
		t.Run(command, func(t *testing.T) {
			f := newFixture(t, 3, 0)
			must(t, os.Remove(filepath.Join(f.source, "LOCK")))
			before := filesDigest(t, f.source)
			dir := t.TempDir()
			out := filepath.Join(dir, "state")
			var err error
			if command == "dump" {
				_, err = Dump(t.Context(), dumpOptions(f, out))
			} else {
				_, err = Migrate(t.Context(), f.options(out))
			}
			if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "LOCK") {
				t.Errorf("missing source LOCK: %v", err)
			}
			if filesDigest(t, f.source) != before {
				t.Error("opening without LOCK changed the source")
			}
			if names := directoryNames(t, dir); len(names) != 0 {
				t.Errorf("unexpected output files: %v", names)
			}
		})
	}
}

func secondReaderError(t *testing.T, path string, change func()) error {
	t.Helper()
	dir := pinnedDir(t, path)
	o := sourceOptions{readers: 2, cacheMB: 16, handles: 16}
	s, err := openSourceViews(dir, o, func(opened int) {
		if opened == 1 {
			change()
		}
	})
	if err == nil {
		must(t, s.close())
	}
	return err
}

func TestAdditionalReaderRequiresExistingSourceLock(t *testing.T) {
	f := newFixture(t, 3, 0)
	var before [32]byte
	err := secondReaderError(t, f.source, func() {
		must(t, os.Remove(filepath.Join(f.source, "LOCK")))
		before = filesDigest(t, f.source)
	})
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "LOCK") {
		t.Errorf("missing source LOCK for second reader: %v", err)
	}
	if filesDigest(t, f.source) != before {
		t.Error("opening another reader without LOCK changed the source")
	}
}

func TestReaderFailureLeavesReplacedDirectoryUntouched(t *testing.T) {
	f := newFixture(t, 3, 0)
	before := filesDigest(t, f.source)
	kept := f.source + ".original"
	err := secondReaderError(t, f.source, func() {
		must(t, os.Rename(f.source, kept))
		must(t, os.Mkdir(f.source, 0700))
	})
	if err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Errorf("source replaced between reader opens: %v", err)
	}
	if got := directoryNames(t, f.source); len(got) != 0 {
		t.Errorf("new files in the replacement: %v", got)
	}
	if filesDigest(t, kept) != before {
		t.Error("failed reader open changed the original source")
	}
}

func TestTableReopenStaysOnPinnedSource(t *testing.T) {
	f := newFixture(t, 512, 0)
	splitTables(t, f.source)
	// Walk every table twice with room for only one open table. Both readers
	// must reopen evicted files after the resolved path names an empty directory.
	s, err := openSourceWith(f.source, sourceOptions{readers: 2, cacheMB: 1, handles: 1})
	must(t, err)
	defer func() { must(t, s.close()) }()
	n, err := s.dir.tables()
	must(t, err)
	if n < 2 {
		t.Fatalf("need multiple tables to force eviction, got %d", n)
	}
	scan := func(reader uint64) int {
		t.Helper()
		it := s.view(reader).kv.NewIterator(nil, nil)
		defer it.Release()
		count := 0
		for it.Next() {
			count++
		}
		must(t, it.Error())
		return count
	}
	want := []int{scan(0), scan(1)}
	must(t, os.Rename(f.source, f.source+".original"))
	must(t, os.Mkdir(f.source, 0700))
	for reader, count := range want {
		if got := scan(uint64(reader)); got == 0 || got != count {
			t.Fatalf("reader %d scanned %d keys after replacement, want %d", reader, got, count)
		}
	}
}

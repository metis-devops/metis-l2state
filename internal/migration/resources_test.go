package migration

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func tableDirectory(t *testing.T, tables int) string {
	t.Helper()
	dir := t.TempDir()
	for n := range tables {
		suffix := ".ldb"
		if n%2 == 1 {
			suffix = ".sst"
		}
		must(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("%06d%s", n, suffix)), nil, 0600))
	}
	must(t, os.WriteFile(filepath.Join(dir, "MANIFEST-000001"), nil, 0600))
	return dir
}

func limitDescriptors(t *testing.T, limit int) {
	t.Helper()
	previous := descriptorLimit
	descriptorLimit = func() (int, error) {
		if limit < 0 {
			return 0, errors.New("descriptor limit unavailable")
		}
		return limit, nil
	}
	t.Cleanup(func() { descriptorLimit = previous })
}

// The automatic allowance covers every table within the descriptor budget; an
// explicit one is kept as given, with a warning when it is too small and an
// error when the pinned index mode depends on it.
func TestSourceResources(t *testing.T) {
	limitDescriptors(t, 4096)
	var progress bytes.Buffer
	log := slog.New(slog.NewTextHandler(&progress, nil))
	dir := tableDirectory(t, 300)
	o, err := normalizeOptions(Options{Source: dir})
	must(t, err)
	r, err := sourceResources(o, log)
	must(t, err)
	if r.handles != 300+tableSlack || r.readers != 1 || r.cacheMB != 512 || r.disableBlockCache {
		t.Fatalf("automatic resources: %+v", r)
	}
	if !strings.Contains(progress.String(), "tables=300") || strings.Contains(progress.String(), "level=WARN") {
		t.Fatalf("automatic allowance logged: %s", progress.String())
	}

	progress.Reset()
	o.Handles, o.Readers = 64, 4
	r, err = sourceResources(o, log)
	must(t, err)
	if r.handles != 64 || r.readers != 4 || r.cacheMB != 128 {
		t.Fatalf("explicit resources: %+v", r)
	}
	if !strings.Contains(progress.String(), "level=WARN") {
		t.Fatal("uncovered tables not reported")
	}

	o.DisableBlockCache = true
	if _, err := sourceResources(o, log); err == nil || !strings.Contains(err.Error(), "300 source tables") {
		t.Fatalf("pinned index mode accepted an uncovered table set: %v", err)
	}
	o.Handles = 0
	r, err = sourceResources(o, log)
	must(t, err)
	if r.handles != 300+tableSlack || !r.disableBlockCache || r.cacheMB != 0 {
		t.Fatalf("pinned index resources: %+v", r)
	}

	small, err := normalizeOptions(Options{Source: tableDirectory(t, 0)})
	must(t, err)
	r, err = sourceResources(small, log)
	must(t, err)
	if r.handles != minHandles {
		t.Fatalf("allowance below minimum: %+v", r)
	}
	for _, readers := range []int{-1, 17} {
		if _, err := normalizeOptions(Options{Readers: readers}); err == nil {
			t.Fatalf("accepted %d readers", readers)
		}
	}
}

// All readers together stay inside the descriptor limit less its reserve, in
// every mode, and the block cache budget is a total.
func TestSourceResourcesRespectProcessLimits(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	dir := tableDirectory(t, 300)
	base, err := normalizeOptions(Options{Source: dir})
	must(t, err)

	limitDescriptors(t, 1024)
	o := base
	o.Readers = 4
	r, err := sourceResources(o, log)
	must(t, err)
	if want := (1024 - reservedDescriptors) / 4; r.handles != want || r.handles*r.readers+reservedDescriptors > 1024 {
		t.Fatalf("automatic allowance %d, want %d", r.handles, want)
	}
	// The capped allowance no longer covers the tables, so pinning is refused.
	o.DisableBlockCache = true
	if _, err := sourceResources(o, log); err == nil {
		t.Fatal("pinned index mode accepted a capped allowance")
	}
	// An explicit allowance beyond the budget is refused when pinned and
	// reported otherwise.
	o.Handles = 400
	if _, err := sourceResources(o, log); err == nil || !strings.Contains(err.Error(), "descriptor budget") {
		t.Fatalf("pinned explicit allowance beyond the limit: %v", err)
	}
	var progress bytes.Buffer
	o.DisableBlockCache = false
	r, err = sourceResources(o, slog.New(slog.NewTextHandler(&progress, nil)))
	must(t, err)
	if r.handles != 400 || !strings.Contains(progress.String(), "exceeds the descriptor budget") {
		t.Fatalf("explicit allowance %d: %s", r.handles, progress.String())
	}

	// Sixteen readers cannot each have the minimum under a limit of 256.
	limitDescriptors(t, 256)
	o = base
	o.Readers = 16
	if _, err := sourceResources(o, log); err == nil || !strings.Contains(err.Error(), "descriptor limit 256") {
		t.Fatalf("infeasible reader count accepted: %v", err)
	}

	// A reported limit binds even when it is zero; only a failed query leaves
	// the allowance to the table count.
	limitDescriptors(t, 0)
	if _, err := sourceResources(base, log); err == nil || !strings.Contains(err.Error(), "descriptor limit 0") {
		t.Fatalf("zero descriptor limit accepted: %v", err)
	}
	limitDescriptors(t, -1)
	o = base
	o.Readers = 16
	r, err = sourceResources(o, log)
	must(t, err)
	if r.handles != 300+tableSlack {
		t.Fatalf("allowance with an unknown limit: %+v", r)
	}

	limitDescriptors(t, 4096)
	o = base
	o.Readers, o.CacheMB = 16, 15
	if _, err := sourceResources(o, log); err == nil || !strings.Contains(err.Error(), "cache-mb") {
		t.Fatalf("block cache budget below one mebibyte per reader: %v", err)
	}
	o.CacheMB = 16
	r, err = sourceResources(o, log)
	must(t, err)
	if r.cacheMB != 1 || r.cacheMB*r.readers > o.CacheMB {
		t.Fatalf("cache split %d", r.cacheMB)
	}
	// Without a block cache the budget is unused and unconstrained.
	o.Readers, o.CacheMB, o.DisableBlockCache = 4, 1, true
	r, err = sourceResources(o, log)
	must(t, err)
	if r.cacheMB != 0 || r.handles != 300+tableSlack {
		t.Fatalf("pinned resources: %+v", r)
	}
}

// Several readers stay on the directory the path named when the first one
// opened it, and a directory replaced in between is refused.
func TestReadersPinOneSourceDirectory(t *testing.T) {
	a, b := newFixture(t, 3, 0), newFixture(t, 4, 0)
	o := sourceOptions{cacheMB: 16, handles: 16, readers: 3}
	dir := t.TempDir()

	link := filepath.Join(dir, "current")
	must(t, os.Symlink(a.source, link))
	moved := false
	s, err := openSourceViews(link, o, func() {
		if !moved {
			moved = true
			must(t, os.Remove(link))
			must(t, os.Symlink(b.source, link))
		}
	})
	must(t, err)
	if !moved || s.head.BlockHash != a.header.Hash() || len(s.extra) != 2 {
		t.Fatal("readers followed a moved symlink")
	}
	must(t, s.close())

	// Same contents, different directory: only its identity can tell.
	path := filepath.Join(dir, "source")
	must(t, os.CopyFS(path, os.DirFS(a.source)))
	replaced := false
	_, err = openSourceViews(path, o, func() {
		if !replaced {
			replaced = true
			must(t, os.Rename(path, path+".old"))
			must(t, os.CopyFS(path, os.DirFS(a.source)))
		}
	})
	if err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("replaced source directory accepted: %v", err)
	}

	// A directory that is put back does not hide a reader opened in between:
	// the identity is checked after every open.
	path = filepath.Join(dir, "swapped")
	must(t, os.CopyFS(path, os.DirFS(a.source)))
	step := 0
	_, err = openSourceViews(path, o, func() {
		switch step++; step {
		case 1:
			must(t, os.Rename(path, path+".kept"))
			must(t, os.CopyFS(path, os.DirFS(a.source)))
		case 2:
			must(t, os.RemoveAll(path))
			must(t, os.Rename(path+".kept", path))
		}
	})
	if err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("reader opened on a temporarily replaced directory accepted: %v", err)
	}

	// Different contents inside the same directory are refused by their head.
	path = filepath.Join(dir, "other")
	must(t, os.CopyFS(path, os.DirFS(a.source)))
	replaced = false
	_, err = openSourceViews(path, o, func() {
		if !replaced {
			replaced = true
			entries, err := os.ReadDir(path)
			must(t, err)
			for _, entry := range entries {
				must(t, os.Remove(filepath.Join(path, entry.Name())))
			}
			must(t, os.CopyFS(path, os.DirFS(b.source)))
		}
	})
	if err == nil || !strings.Contains(err.Error(), "disagree") {
		t.Fatalf("readers on different sources accepted: %v", err)
	}
}

// Spread the fixture over several tables, so handles and readers have
// something to share.
func splitTables(t *testing.T, path string) {
	t.Helper()
	db, err := leveldb.OpenFile(path, &opt.Options{CompactionTableSize: 4 << 10, WriteBuffer: 16 << 10})
	must(t, err)
	must(t, db.CompactRange(util.Range{}))
	must(t, db.Close())
}

// Handle count, table allowance and cache mode are performance settings: the
// published bytes of both commands are the same for every combination.
func TestReaderSettingsDoNotChangeOutput(t *testing.T) {
	f := newFixture(t, 6000, 0)
	splitTables(t, f.source)
	dir := t.TempDir()
	settings := []struct {
		name          string
		workers       int
		handles       int
		readers       int
		disableBlocks bool
	}{
		{"default", 2, 16, 1, false},
		{"automatic", 8, 0, 1, false},
		{"readers", 8, 0, 4, false},
		{"pinned", 8, 0, 1, true},
		{"readers-pinned", 16, 0, 5, true},
	}
	var migrated, dumped []byte
	for _, setting := range settings {
		t.Run(setting.name, func(t *testing.T) {
			o := f.options(filepath.Join(dir, "migrate-"+setting.name))
			o.Workers, o.Handles, o.Readers, o.DisableBlockCache = setting.workers, setting.handles, setting.readers, setting.disableBlocks
			_, err := Migrate(t.Context(), o)
			must(t, err)
			got, err := os.ReadFile(o.Output)
			must(t, err)
			if migrated == nil {
				migrated = got
			}
			if !bytes.Equal(got, migrated) {
				t.Fatal("reader settings changed migration bytes")
			}
			d := dumpOptions(f, filepath.Join(dir, "dump-"+setting.name))
			d.Workers, d.Handles, d.Readers, d.DisableBlockCache = setting.workers, setting.handles, setting.readers, setting.disableBlocks
			_, err = Dump(t.Context(), d)
			must(t, err)
			got, err = os.ReadFile(d.Output)
			must(t, err)
			if dumped == nil {
				dumped = got
			}
			if !bytes.Equal(got, dumped) {
				t.Fatal("reader settings changed dump bytes")
			}
		})
	}
}

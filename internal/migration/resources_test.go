package migration

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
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

func TestSourceWorkers(t *testing.T) {
	for _, tc := range []struct {
		workers, readers int
		pinned           bool
		trie, dedicated  int
	}{
		{2, 1, false, 2, 0},
		{4, 1, false, 4, 0},
		{5, 1, false, 4, 0},
		{6, 1, false, 4, 2},
		{7, 1, false, 4, 3},
		{8, 1, false, 4, 4},
		{16, 1, false, 4, 4},
		{8, 1, true, 8, 0},
		{8, 2, false, 8, 0},
		{16, 4, true, 16, 0},
	} {
		o := Options{Workers: tc.workers, Readers: tc.readers, DisableBlockCache: tc.pinned}
		trie, code := o.sourceWorkers(), o.dedicatedCodeWorkers()
		if trie != tc.trie || code != tc.dedicated {
			t.Errorf("workers=%d readers=%d pinned=%t: trie/dedicated code workers %d/%d, want %d/%d", tc.workers, tc.readers, tc.pinned, trie, code, tc.trie, tc.dedicated)
		}
	}
}

// The automatic allowance covers every table within the descriptor budget; an
// explicit one is kept as given, with a warning when it is too small and an
// error when the pinned index mode depends on it.
func TestSourceResources(t *testing.T) {
	limitDescriptors(t, 4096)
	var progress bytes.Buffer
	log := slog.New(slog.NewTextHandler(&progress, nil))
	tables := pinnedDir(t, tableDirectory(t, 300))
	o, err := normalizeOptions(Options{})
	must(t, err)
	r, err := sourceResources(o, tables, log)
	must(t, err)
	if r.handles != 300+tableSlack || r.readers != 1 || r.cacheMB != 512 || r.disableBlockCache {
		t.Fatalf("automatic resources: %+v", r)
	}
	if !strings.Contains(progress.String(), "tables=300") || strings.Contains(progress.String(), "level=WARN") {
		t.Fatalf("automatic allowance logged: %s", progress.String())
	}

	progress.Reset()
	o.Handles, o.Readers = 64, 4
	r, err = sourceResources(o, tables, log)
	must(t, err)
	if r.handles != 64 || r.readers != 4 || r.cacheMB != 128 {
		t.Fatalf("explicit resources: %+v", r)
	}
	if !strings.Contains(progress.String(), "level=WARN") {
		t.Fatal("uncovered tables not reported")
	}

	o.DisableBlockCache = true
	if _, err := sourceResources(o, tables, log); err == nil || !strings.Contains(err.Error(), "300 source tables") {
		t.Fatalf("pinned index mode accepted an uncovered table set: %v", err)
	}
	o.Handles = 0
	r, err = sourceResources(o, tables, log)
	must(t, err)
	if r.handles != 300+tableSlack || !r.disableBlockCache || r.cacheMB != 0 {
		t.Fatalf("pinned index resources: %+v", r)
	}

	small, err := normalizeOptions(Options{})
	must(t, err)
	r, err = sourceResources(small, pinnedDir(t, tableDirectory(t, 0)), log)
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
	tables := pinnedDir(t, tableDirectory(t, 300))
	base, err := normalizeOptions(Options{})
	must(t, err)

	limitDescriptors(t, 1024)
	o := base
	o.Readers = 4
	r, err := sourceResources(o, tables, log)
	must(t, err)
	if want := (1024 - reservedDescriptors) / 4; r.handles != want || r.handles*r.readers+reservedDescriptors > 1024 {
		t.Fatalf("automatic allowance %d, want %d", r.handles, want)
	}
	// The capped allowance no longer covers the tables, so pinning is refused.
	o.DisableBlockCache = true
	if _, err := sourceResources(o, tables, log); err == nil {
		t.Fatal("pinned index mode accepted a capped allowance")
	}
	// An explicit allowance beyond the budget is refused when pinned and
	// reported otherwise.
	o.Handles = 400
	if _, err := sourceResources(o, tables, log); err == nil || !strings.Contains(err.Error(), "descriptor budget") {
		t.Fatalf("pinned explicit allowance beyond the limit: %v", err)
	}
	var progress bytes.Buffer
	o.DisableBlockCache = false
	r, err = sourceResources(o, tables, slog.New(slog.NewTextHandler(&progress, nil)))
	must(t, err)
	if r.handles != 400 || !strings.Contains(progress.String(), "exceeds the descriptor budget") {
		t.Fatalf("explicit allowance %d: %s", r.handles, progress.String())
	}

	// Sixteen readers cannot each have the minimum under a limit of 256.
	limitDescriptors(t, 256)
	o = base
	o.Readers = 16
	if _, err := sourceResources(o, tables, log); err == nil || !strings.Contains(err.Error(), "descriptor limit 256") {
		t.Fatalf("infeasible reader count accepted: %v", err)
	}

	// A reported limit binds even when it is zero; only a failed query leaves
	// the allowance to the table count.
	limitDescriptors(t, 0)
	if _, err := sourceResources(base, tables, log); err == nil || !strings.Contains(err.Error(), "descriptor limit 0") {
		t.Fatalf("zero descriptor limit accepted: %v", err)
	}
	limitDescriptors(t, -1)
	o = base
	o.Readers = 16
	r, err = sourceResources(o, tables, log)
	must(t, err)
	if r.handles != 300+tableSlack {
		t.Fatalf("allowance with an unknown limit: %+v", r)
	}

	limitDescriptors(t, 4096)
	o = base
	o.Readers, o.CacheMB = 16, 15
	if _, err := sourceResources(o, tables, log); err == nil || !strings.Contains(err.Error(), "cache-mb") {
		t.Fatalf("block cache budget below one mebibyte per reader: %v", err)
	}
	o.CacheMB = 16
	r, err = sourceResources(o, tables, log)
	must(t, err)
	if r.cacheMB != 1 || r.cacheMB*r.readers > o.CacheMB {
		t.Fatalf("cache split %d", r.cacheMB)
	}
	// Without a block cache the budget is unused and unconstrained.
	o.Readers, o.CacheMB, o.DisableBlockCache = 4, 1, true
	r, err = sourceResources(o, tables, log)
	must(t, err)
	if r.cacheMB != 0 || r.handles != 300+tableSlack {
		t.Fatalf("pinned resources: %+v", r)
	}
}

func directoryNames(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(path)
	must(t, err)
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	return names
}

// The table count that sizes the readers is taken from the pinned directory
// itself, not from a path, and a count that fails is an error instead of an
// empty directory.
func TestSourceSizingCountsThePinnedDirectory(t *testing.T) {
	limitDescriptors(t, 4096)
	log := slog.New(slog.DiscardHandler)
	o, err := normalizeOptions(Options{DisableBlockCache: true})
	must(t, err)
	small, large := tableDirectory(t, 3), tableDirectory(t, 300)
	link := filepath.Join(t.TempDir(), "current")
	must(t, os.Symlink(small, link))
	dir, err := pinSourceDir(link)
	must(t, err)
	sized := func(when string) {
		t.Helper()
		r, err := sourceResources(o, dir, log)
		if tables, countErr := dir.tables(); err != nil || countErr != nil || tables != 3 || r.handles != 3+tableSlack {
			t.Fatalf("%s: sized for %d tables with %d handles: %v, %v", when, tables, r.handles, err, countErr)
		}
	}
	sized("pinned")
	// The operator's path moves to another snapshot.
	must(t, os.Remove(link))
	must(t, os.Symlink(large, link))
	sized("symlink moved")
	// Another directory takes over the resolved path as well.
	must(t, os.Rename(small, small+".kept"))
	must(t, os.Rename(large, small))
	sized("directory replaced")

	must(t, dir.close())
	if _, err := sourceResources(o, dir, log); err == nil || !strings.Contains(err.Error(), "count source tables") {
		t.Fatalf("a failed table count sized the readers: %v", err)
	}
}

// Every handle stays on the directory the path named when the run pinned it,
// the output guard refers to that directory, and a directory replaced while
// the handles open is refused, for one handle as for several.
func TestReadersPinOneSourceDirectory(t *testing.T) {
	a, b := newFixture(t, 3, 0), newFixture(t, 4, 0)
	o := sourceOptions{cacheMB: 16, handles: 16}
	dir := t.TempDir()
	// at runs once, before the open that follows the given number of handles.
	open := func(path string, readers, at int, change func()) (*source, error) {
		pinned, err := pinSourceDir(path)
		must(t, err)
		o.readers = readers
		s, err := openSourceViews(pinned, o, func(opened int) {
			if opened == at {
				change()
			}
		})
		if err != nil {
			must(t, pinned.close())
		}
		return s, err
	}
	copyOf := func(name string) string {
		path := filepath.Join(dir, name)
		must(t, os.CopyFS(path, os.DirFS(a.source)))
		return path
	}

	// The path moves to B after it was pinned, before any handle is open.
	for _, readers := range []int{1, 3} {
		link := filepath.Join(dir, fmt.Sprintf("current-%d", readers))
		must(t, os.Symlink(a.source, link))
		s, err := open(link, readers, 0, func() {
			must(t, os.Remove(link))
			must(t, os.Symlink(b.source, link))
		})
		must(t, err)
		if s.head.BlockHash != a.header.Hash() || len(s.extra) != readers-1 {
			t.Fatalf("%d readers followed a moved symlink", readers)
		}
		// The path names B now. An output inside A is still inside the source
		// and is refused before anything is created there.
		alias := filepath.Join(dir, fmt.Sprintf("alias-%d", readers))
		must(t, os.Symlink(a.source, alias))
		before := directoryNames(t, a.source)
		for _, output := range []string{filepath.Join(a.source, "out"), filepath.Join(alias, "out")} {
			if _, err := newPublication(s.dir, output); err == nil || !strings.Contains(err.Error(), "outside source") {
				t.Fatalf("%d readers: output %s inside the opened source: %v", readers, output, err)
			}
		}
		if after := directoryNames(t, a.source); !slices.Equal(before, after) {
			t.Fatalf("%d readers: source directory changed from %v to %v", readers, before, after)
		}
		must(t, s.close())
	}

	// Same contents, different directory: only its identity can tell. The
	// first handle is checked like every further one.
	for _, c := range []struct{ readers, at int }{{1, 0}, {3, 0}, {3, 1}, {3, 2}} {
		path := copyOf(fmt.Sprintf("source-%d-%d", c.readers, c.at))
		_, err := open(path, c.readers, c.at, func() {
			must(t, os.Rename(path, path+".old"))
			must(t, os.CopyFS(path, os.DirFS(a.source)))
		})
		if err == nil || !strings.Contains(err.Error(), "replaced") {
			t.Fatalf("%d readers, directory replaced before open %d: %v", c.readers, c.at, err)
		}
	}

	// A directory that is put back does not hide a reader opened in between:
	// the identity is checked after every open.
	path := copyOf("swapped")
	pinned, err := pinSourceDir(path)
	must(t, err)
	o.readers = 3
	_, err = openSourceViews(pinned, o, func(opened int) {
		switch opened {
		case 1:
			must(t, os.Rename(path, path+".kept"))
			must(t, os.CopyFS(path, os.DirFS(a.source)))
		case 2:
			must(t, os.RemoveAll(path))
			must(t, os.Rename(path+".kept", path))
		}
	})
	must(t, pinned.close())
	if err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("reader opened on a temporarily replaced directory accepted: %v", err)
	}

	// Different contents inside the same directory are refused by their head.
	path = copyOf("other")
	_, err = open(path, 3, 1, func() {
		entries, err := os.ReadDir(path)
		must(t, err)
		for _, entry := range entries {
			must(t, os.Remove(filepath.Join(path, entry.Name())))
		}
		must(t, os.CopyFS(path, os.DirFS(b.source)))
	})
	if err == nil || !strings.Contains(err.Error(), "disagree") {
		t.Fatalf("readers on different sources accepted: %v", err)
	}
}

// A source path that moves to another snapshot while a command runs changes
// neither what the command reads nor what its output guard protects.
func TestCommandsKeepTheirSourceWhenThePathMoves(t *testing.T) {
	a, b := newFixture(t, 3, 0), newFixture(t, 4, 0)
	for _, readers := range []int{1, 2} {
		for _, command := range []string{"migrate", "dump"} {
			dir := t.TempDir()
			link := filepath.Join(dir, "current")
			run := func(out string) (Result, error) {
				_ = os.Remove(link)
				must(t, os.Symlink(a.source, link))
				// The source is pinned by the time its sizing is reported.
				moved := false
				progress := progressHook(func(p []byte) {
					if !moved && bytes.Contains(p, []byte("Opening source")) {
						moved = true
						must(t, os.Remove(link))
						must(t, os.Symlink(b.source, link))
					}
				})
				defer func() {
					if !moved {
						t.Errorf("%s: the path never moved", command)
					}
				}()
				if command == "dump" {
					return Dump(t.Context(), DumpOptions{Source: link, Output: out, Workers: 2, CacheMB: 16, Handles: 16, Readers: readers, Progress: progress})
				}
				o := a.options(out)
				o.Source, o.Readers, o.Progress = link, readers, progress
				return Migrate(t.Context(), o)
			}
			before := directoryNames(t, a.source)
			if _, err := run(filepath.Join(a.source, "out")); err == nil || !strings.Contains(err.Error(), "outside source") {
				t.Fatalf("%s, %d readers: output inside the source it reads: %v", command, readers, err)
			}
			if after := directoryNames(t, a.source); !slices.Equal(before, after) {
				t.Fatalf("%s, %d readers: source directory changed from %v to %v", command, readers, before, after)
			}
			result, err := run(filepath.Join(dir, "out"))
			must(t, err)
			if _, _, summary := readArtifact(t, result.Artifact); summary.SourceRoot != a.header.Root || a.header.Root == b.header.Root {
				t.Fatalf("%s, %d readers: exported root %s, want the pinned source's %s", command, readers, summary.SourceRoot, a.header.Root)
			}
		}
	}
}

// Both commands refuse an output inside the directory they read, however the
// source and the output are named, and leave that directory as it was.
func TestCommandsRefuseOutputInsideSource(t *testing.T) {
	f := newFixture(t, 3, 0)
	link := filepath.Join(t.TempDir(), "current")
	must(t, os.Symlink(f.source, link))
	before := directoryNames(t, f.source)
	for _, source := range []string{f.source, link} {
		for _, out := range []string{filepath.Join(f.source, "out"), filepath.Join(link, "out")} {
			o := f.options(out)
			o.Source = source
			if _, err := Migrate(t.Context(), o); err == nil || !strings.Contains(err.Error(), "outside source") {
				t.Fatalf("migrate %s to %s: %v", source, out, err)
			}
			if _, err := Dump(t.Context(), DumpOptions{Source: source, Output: out, Workers: 2, CacheMB: 16, Handles: 16}); err == nil || !strings.Contains(err.Error(), "outside source") {
				t.Fatalf("dump %s to %s: %v", source, out, err)
			}
		}
	}
	if after := directoryNames(t, f.source); !slices.Equal(before, after) {
		t.Fatalf("source directory changed from %v to %v", before, after)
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

// Each read fetches 1.5 MiB plus a small amount of table metadata. Subtract
// the byte counters before rounding, including reads from secondary handles.
func TestPhaseClockReportsDeltaAndTotal(t *testing.T) {
	f := newFixture(t, 3, 0)
	db, err := leveldb.OpenFile(f.source, &opt.Options{Compression: opt.NoCompression})
	must(t, err)
	key := []byte{0} // A separate block before the keys read for the head.
	must(t, db.Put(key, make([]byte, 1536<<10), nil))
	must(t, db.CompactRange(util.Range{}))
	must(t, db.Close())

	s, err := openConfiguredSource(Options{Source: f.source, CacheMB: 16, Readers: 2}, slog.New(slog.DiscardHandler))
	must(t, err)
	t.Cleanup(func() { must(t, s.close()) })
	_, err = s.kv.Get(key)
	must(t, err)
	var progress bytes.Buffer
	clock := newPhaseClock(slog.New(slog.NewTextHandler(&progress, nil)), s)
	_, err = s.extra[0].kv.Get(key)
	must(t, err)
	check := func(phase, delta string) {
		t.Helper()
		progress.Reset()
		clock.completed(phase)
		fields := strings.Fields(progress.String())
		if !slices.Contains(fields, "phase_read_mb="+delta) || !slices.Contains(fields, "total_read_mb=3") {
			t.Fatalf("unexpected read counts: %s", progress.String())
		}
	}
	check("validate_source", "1")
	check("convert_ovm", "0")
}

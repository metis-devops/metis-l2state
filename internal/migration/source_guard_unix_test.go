//go:build linux || darwin

package migration

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The guard climbs from the open directory itself. Names play no part: a
// symlink on the way in, or a source that is renamed and replaced under its
// old name, does not hide that the directory lies inside the source.
func TestPublicationGuardClimbsFromTheOpenDirectory(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "source")
	below := filepath.Join(path, "a", "b")
	must(t, os.MkdirAll(below, 0700))
	source := pinnedDir(t, path)
	open := func(path string) *os.File {
		t.Helper()
		dir, err := os.Open(path)
		must(t, err)
		t.Cleanup(func() { _ = dir.Close() })
		return dir
	}
	link := filepath.Join(root, "link")
	must(t, os.Symlink(below, link))
	inside := map[string]*os.File{"the source": open(path), "a directory below": open(below), "a symlink into it": open(link)}
	outside := map[string]*os.File{"the parent": open(root), "another directory": open(t.TempDir()), "the root": open(string(filepath.Separator))}
	check := func(when string) {
		t.Helper()
		for name, dir := range inside {
			if held, err := source.holds(dir); err != nil || !held {
				t.Fatalf("%s: %s is outside the source: %v", when, name, err)
			}
		}
		for name, dir := range outside {
			if held, err := source.holds(dir); err != nil || held {
				t.Fatalf("%s: %s is inside the source: %v", when, name, err)
			}
		}
	}
	check("as opened")
	// The names move on; the directories stay where they are in the tree.
	must(t, os.Rename(path, path+".moved"))
	must(t, os.MkdirAll(below, 0700))
	must(t, os.Remove(link))
	check("source renamed and replaced")
	if held, err := source.holds(open(below)); err != nil || held {
		t.Fatalf("a directory below the replacement is inside the source: %v", err)
	}
	// A directory that moves deeper below the same parent is not mistaken for
	// one that reached the root: the climb ends at the root directory only.
	moved := filepath.Join(path+".moved", "a")
	must(t, os.MkdirAll(filepath.Join(moved, "c", "d"), 0700))
	must(t, os.Rename(filepath.Join(moved, "b"), filepath.Join(moved, "c", "d", "b")))
	check("directory moved deeper")
}

// ".." is the parent of the directory a symlink leads to, not of the symlink:
// link/../x is the sibling of the link only by name. Source and output are
// resolved the way the operating system opens them.
func TestPathsResolveDotDotAfterSymlinks(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	source := pinnedDir(t, t.TempDir())
	physical := filepath.Join(root, "work", "x")
	must(t, os.MkdirAll(physical, 0700))
	must(t, os.Mkdir(filepath.Join(root, "x"), 0700))
	link := filepath.Join(root, "link")
	must(t, os.Symlink(physical, link))
	t.Chdir(link)
	// Not filepath.Join: it would drop ".." by name before the test starts.
	separator := string(filepath.Separator)
	for _, path := range []string{".." + separator + "x", link + separator + ".." + separator + "x"} {
		if dir := pinnedDir(t, path); dir.path != physical {
			t.Fatalf("source %s resolved to %s, want %s", path, dir.path, physical)
		}
		p, err := newPublication(source, path+separator+"out")
		must(t, err)
		if p.parent != physical {
			t.Fatalf("output parent %s resolved to %s, want %s", path, p.parent, physical)
		}
		must(t, p.abort())
	}
	for _, path := range []string{physical, filepath.Join(root, "x")} {
		if got := directoryNames(t, path); len(got) != 0 {
			t.Fatalf("%s holds %v", path, got)
		}
	}
}

// Every step of a publication works in the directory that was checked. When
// its path comes to name a directory inside the source, the partial file is
// still renamed, synced and removed where it was created.
func TestPublicationStaysInTheCheckedDirectory(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "source")
	must(t, os.Mkdir(path, 0700))
	source := pinnedDir(t, path)
	for _, publish := range []bool{true, false} {
		parent := filepath.Join(t.TempDir(), "parent")
		must(t, os.Mkdir(parent, 0700))
		move := func() {
			must(t, os.Rename(parent, parent+".moved"))
			must(t, os.Symlink(path, parent))
		}
		p, err := checkOutput(source, filepath.Join(parent, "out"))
		must(t, err)
		if !publish {
			// The path moves between the check and the creation.
			move()
		}
		must(t, p.create())
		if got := directoryNames(t, path); len(got) != 0 {
			t.Fatalf("publish=%v: partial file created in the source: %v", publish, got)
		}
		_, err = p.file.Write([]byte("state"))
		must(t, err)
		must(t, p.close())
		want := []string{}
		if publish {
			want = []string{"out"}
			var synced os.FileInfo
			// The path moves between the identity check and the rename.
			must(t, p.publish(func(dir *os.File, from, to string) error {
				move()
				return renameNoReplace(dir, from, to)
			}, func(dir *os.File) error {
				synced, err = dir.Stat()
				return errors.Join(err, syncDir(dir))
			}))
			if !os.SameFile(synced, p.parentInfo) {
				t.Fatal("synced another directory than the one that was checked")
			}
			if p.dir != nil || p.root != nil {
				t.Fatal("publish kept the directory handles open")
			}
		}
		must(t, p.abort())
		must(t, p.abort())
		if got := directoryNames(t, parent+".moved"); !slices.Equal(got, want) {
			t.Fatalf("publish=%v: the checked directory holds %v, want %v", publish, got, want)
		}
		if got := directoryNames(t, path); len(got) != 0 {
			t.Fatalf("publish=%v: the source holds %v", publish, got)
		}
	}
}

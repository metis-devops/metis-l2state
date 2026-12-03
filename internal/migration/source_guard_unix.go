//go:build linux || darwin

package migration

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// holds reports whether an open directory is the pinned directory or lies
// inside it. It climbs from the open descriptor through each directory's own
// parent entry and compares file identities until it meets the pinned
// directory or the root directory. No name is resolved on the way, so a
// symlink, or an ancestor that is renamed or replaced meanwhile, cannot hide
// the pinned directory, and no ancestor has to be readable.
//
// Two limits remain. The climb follows the directory tree, so it does not see
// a directory below the source that is mounted at another path. And its steps
// are separate lookups: a process that moves directories inside the source
// while they run can mislead it, but such a process can write into the source
// by itself.
func (d *sourceDir) holds(dir *os.File) (bool, error) {
	pinned, ok := d.info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, errors.New("source directory has no file identity")
	}
	var root unix.Stat_t
	if err := unix.Stat(string(filepath.Separator), &root); err != nil {
		return false, &os.PathError{Op: "stat", Path: string(filepath.Separator), Err: err}
	}
	defer runtime.KeepAlive(dir)
	fd := int(dir.Fd())
	// "." is the directory itself, "../." its parent, and so on.
	for path := "."; len(path) < unix.PathMax; path = "../" + path {
		var st unix.Stat_t
		if err := unix.Fstatat(fd, path, &st, 0); err != nil {
			return false, &os.PathError{Op: "fstatat", Path: dir.Name() + "/" + path, Err: err}
		}
		if uint64(st.Dev) == uint64(pinned.Dev) && uint64(st.Ino) == uint64(pinned.Ino) { //nolint:unconvert // field widths differ by platform
			return true, nil
		}
		if st.Dev == root.Dev && st.Ino == root.Ino {
			return false, nil
		}
	}
	return false, fmt.Errorf("output directory %s is %d or more levels deep or outside the root directory: it cannot be checked against the source", dir.Name(), (unix.PathMax+1)/3)
}

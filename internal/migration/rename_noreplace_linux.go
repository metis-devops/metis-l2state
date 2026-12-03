//go:build linux

package migration

import (
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// renameNoReplace renames oldName to newName inside the open directory dir.
// Both names are resolved from its descriptor, so the file stays in that
// directory.
func renameNoReplace(dir *os.File, oldName, newName string) error {
	defer runtime.KeepAlive(dir)
	fd := int(dir.Fd())
	return unix.Renameat2(fd, oldName, fd, newName, unix.RENAME_NOREPLACE)
}

//go:build windows

package migration

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// renameNoReplace renames oldName to newName inside dir, by the name dir was
// opened with: this platform has no descriptor-relative rename here.
func renameNoReplace(dir *os.File, oldName, newName string) error {
	oldPointer, err := windows.UTF16PtrFromString(filepath.Join(dir.Name(), oldName))
	if err != nil {
		return err
	}
	newPointer, err := windows.UTF16PtrFromString(filepath.Join(dir.Name(), newName))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(oldPointer, newPointer, windows.MOVEFILE_WRITE_THROUGH)
}

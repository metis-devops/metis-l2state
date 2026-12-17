//go:build !linux && !darwin

package migration

import (
	"errors"
	"os"
	"path/filepath"
)

// holds reports whether an open directory is the pinned directory or lies
// inside it, comparing file identities. This platform has no way here to
// climb from an open directory, so the name it was opened with is walked: it
// must be absolute and free of symlinks and must still name the directory.
func (d *sourceDir) holds(dir *os.File) (bool, error) {
	opened, err := dir.Stat()
	if err != nil {
		return false, err
	}
	for path := dir.Name(); ; {
		info, err := os.Lstat(path)
		if err != nil {
			return false, err
		}
		if !info.IsDir() || (path == dir.Name() && !os.SameFile(opened, info)) {
			return false, errors.New("output directory changed while it was checked")
		}
		if os.SameFile(d.info, info) {
			return true, nil
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false, nil
		}
		path = parent
	}
}

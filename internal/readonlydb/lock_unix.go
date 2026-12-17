//go:build unix

package readonlydb

import (
	"os"

	"golang.org/x/sys/unix"
)

func sharedLock(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
}

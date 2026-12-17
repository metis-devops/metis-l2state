package readonlydb

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/syndtr/goleveldb/leveldb/storage"
)

// fileStorage borrows one pinned directory. Even read-only storage.OpenFile
// can create a missing LOCK and resolves table names from the original path.
type fileStorage struct {
	root *os.Root

	mu       sync.Mutex
	lock     *os.File
	closed   bool
	closeErr error
}

// Lock is called once per LevelDB session, before any manifest or journal I/O.
func (s *fileStorage) Lock() (storage.Locker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, storage.ErrClosed
	}
	if s.lock != nil {
		return nil, storage.ErrLocked
	}
	f, err := s.root.Open("LOCK")
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("expected a regular file")
	}
	if err == nil {
		err = sharedLock(f)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("shared source LOCK: %w", err), f.Close())
	}
	s.lock = f
	return s, nil
}

func (s *fileStorage) Unlock() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseLock()
}

// Closing the descriptor releases its shared lock. storage.Locker.Unlock
// cannot return errors, so keep them for the owner of the database.
func (s *fileStorage) releaseLock() {
	if s.lock != nil {
		s.closeErr = errors.Join(s.closeErr, s.lock.Close())
		s.lock = nil
	}
}

func (s *fileStorage) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.releaseLock()
	return s.closeErr
}

func (*fileStorage) Log(string)                                      {}
func (*fileStorage) Create(storage.FileDesc) (storage.Writer, error) { return nil, ErrReadOnly }
func (*fileStorage) SetMeta(storage.FileDesc) error                  { return ErrReadOnly }
func (*fileStorage) Remove(storage.FileDesc) error                   { return ErrReadOnly }
func (*fileStorage) Rename(storage.FileDesc, storage.FileDesc) error { return ErrReadOnly }

// A stopped source must have an intact CURRENT. Do not try to recover the
// manifest from a backup or a pending rename.
func (s *fileStorage) GetMeta() (storage.FileDesc, error) {
	f, err := s.root.Open("CURRENT")
	if err != nil {
		return storage.FileDesc{}, err
	}
	// MANIFEST-, at most 19 decimal digits, newline and one overflow byte.
	b, err := io.ReadAll(io.LimitReader(f, 30))
	if err = errors.Join(err, f.Close()); err != nil {
		return storage.FileDesc{}, err
	}
	name, newline := strings.CutSuffix(string(b), "\n")
	fd, ok := parseFile(name)
	if !newline || !ok || fd.Type != storage.TypeManifest || fd.String() != name {
		return storage.FileDesc{}, &storage.ErrCorrupted{Err: errors.New("invalid LevelDB CURRENT manifest name")}
	}
	return fd, nil
}

func directoryNames(root *os.Root) ([]string, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	return names, errors.Join(err, f.Close())
}

func parseFile(name string) (storage.FileDesc, bool) {
	typ := storage.TypeManifest
	digits, manifest := strings.CutPrefix(name, "MANIFEST-")
	if !manifest {
		var ext string
		digits, ext, _ = strings.Cut(name, ".")
		switch ext {
		case "log":
			typ = storage.TypeJournal
		case "ldb", "sst":
			typ = storage.TypeTable
		case "tmp":
			typ = storage.TypeTemp
		default:
			return storage.FileDesc{}, false
		}
	}
	n, err := strconv.ParseUint(digits, 10, 63)
	return storage.FileDesc{Type: typ, Num: int64(n)}, err == nil
}

func (s *fileStorage) List(types storage.FileType) ([]storage.FileDesc, error) {
	names, err := directoryNames(s.root)
	if err != nil {
		return nil, err
	}
	var files []storage.FileDesc
	for _, name := range names {
		if fd, ok := parseFile(name); ok && fd.Type&types != 0 {
			files = append(files, fd)
		}
	}
	return files, nil
}

func (s *fileStorage) Open(fd storage.FileDesc) (storage.Reader, error) {
	if !storage.FileDescOk(fd) {
		return nil, storage.ErrInvalidFile
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, storage.ErrClosed
	}
	f, err := s.root.Open(fd.String())
	if fd.Type == storage.TypeTable && errors.Is(err, os.ErrNotExist) {
		f, err = s.root.Open(fmt.Sprintf("%06d.sst", fd.Num))
	}
	if err != nil {
		return nil, err
	}
	return &sourceReader{Reader: f, store: s}, nil
}

// goleveldb ignores reader close failures during journal replay and cache
// eviction. Surface them at database close, before the output is published.
type sourceReader struct {
	storage.Reader
	store *fileStorage
}

func (r *sourceReader) Close() error {
	err := r.Reader.Close()
	if err != nil {
		r.store.mu.Lock()
		r.store.closeErr = errors.Join(r.store.closeErr, err)
		r.store.mu.Unlock()
	}
	return err
}

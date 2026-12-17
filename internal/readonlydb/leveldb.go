package readonlydb

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ethereum/go-ethereum/ethdb"
	leveldb "github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/filter"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// ErrReadOnly is returned by every attempted mutation through the adapter.
var ErrReadOnly = errors.New("legacy source database is strictly read-only")

// Database is a deliberately small ethdb.KeyValueStore adapter around
// goleveldb's true read-only mode. It never invokes RecoverFile, compaction or
// any write path when opening a legacy l2geth database.
type Database struct {
	db        *leveldb.DB
	store     *fileStorage
	ownedRoot *os.Root
}

// Borrow exposes a strictly read-only view without taking ownership of db.
// The caller must keep db open for the lifetime of the view.
func Borrow(db *leveldb.DB) *Database { return &Database{db: db} }

// Options selects the resources of one read-only handle.
type Options struct {
	// CacheMB is the block cache budget. It is unused without a block cache.
	CacheMB int
	// Handles is the number of sorted tables this handle keeps open.
	Handles int
	// DisableBlockCache makes every open table pin its own index and filter
	// blocks instead of sharing one LRU. Without the shared LRU, a table that
	// leaves the open-table set must reload both blocks, so Handles should
	// cover every table.
	DisableBlockCache bool
}

// Open opens a legacy LevelDB in strict read-only mode without recovery.
func Open(path string, cacheMB, handles int) (*Database, error) {
	return OpenWith(path, Options{CacheMB: cacheMB, Handles: handles})
}

// OpenWith opens a legacy LevelDB in strict read-only mode without recovery.
// Read-only handles take a shared lock, so one stopped database can back
// several independent handles.
func OpenWith(path string, o Options) (*Database, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	db, err := OpenRoot(root, o)
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	db.ownedRoot = root
	return db, nil
}

// OpenRoot borrows the pinned directory until the returned database is closed.
// Each database acquires its own shared lock on the existing LOCK file.
func OpenRoot(root *os.Root, o Options) (*Database, error) {
	if o.CacheMB <= 0 && !o.DisableBlockCache {
		return nil, errors.New("LevelDB cache must be positive")
	}
	if o.Handles <= 0 {
		return nil, errors.New("LevelDB handles must be positive")
	}
	store := &fileStorage{root: root}
	db, err := leveldb.Open(store, &opt.Options{
		ReadOnly:               true,
		OpenFilesCacheCapacity: o.Handles,
		BlockCacheCapacity:     o.CacheMB * opt.MiB,
		DisableBlockCache:      o.DisableBlockCache,
		Filter:                 filter.NewBloomFilter(10),
		DisableSeeksCompaction: true,
		Strict:                 opt.StrictAll,
	})
	if err != nil {
		return nil, fmt.Errorf("open legacy LevelDB read-only (automatic recovery disabled): %w", errors.Join(err, store.Close()))
	}
	return &Database{db: db, store: store}, nil
}

// CountTables reports how many sorted-table files an open database directory
// holds. It lists the open root, not a path, so the count is of the directory
// the caller holds open, whatever a path names by now. Files a stale manifest
// no longer references are counted too, which can only overestimate.
func CountTables(dir *os.Root) (int, error) {
	names, err := directoryNames(dir)
	if err != nil {
		return 0, err
	}
	tables := 0
	for _, name := range names {
		if strings.HasSuffix(name, ".ldb") || strings.HasSuffix(name, ".sst") {
			tables++
		}
	}
	return tables, nil
}

// Has reports whether key exists in the legacy database.
func (db *Database) Has(key []byte) (bool, error) {
	return db.db.Has(key, nil)
}

// Get returns the value for key from the legacy database.
func (db *Database) Get(key []byte) ([]byte, error) {
	return db.db.Get(key, nil)
}

// Put rejects a write to the legacy database.
func (db *Database) Put([]byte, []byte) error {
	return ErrReadOnly
}

// Delete rejects a deletion from the legacy database.
func (db *Database) Delete([]byte) error {
	return ErrReadOnly
}

// DeleteRange rejects a range deletion from the legacy database.
func (db *Database) DeleteRange([]byte, []byte) error {
	return ErrReadOnly
}

// NewBatch returns a batch that rejects every mutation.
func (db *Database) NewBatch() ethdb.Batch {
	return readOnlyBatch{}
}

// NewBatchWithSize returns a batch that rejects every mutation.
func (db *Database) NewBatchWithSize(int) ethdb.Batch {
	return readOnlyBatch{}
}

// NewIterator returns a read-only iterator over the requested key range. A
// sequential scan reads each block once, so it does not displace the blocks
// that concurrent point reads keep in the shared cache.
func (db *Database) NewIterator(prefix, start []byte) ethdb.Iterator {
	rangeSpec := util.BytesPrefix(prefix)
	// BytesPrefix aliases prefix. Build the start key in its own array, so
	// concurrent iterators over one prefix never write into the caller's slice.
	from := make([]byte, 0, len(prefix)+len(start))
	rangeSpec.Start = append(append(from, prefix...), start...)
	return db.db.NewIterator(rangeSpec, &opt.ReadOptions{DontFillCache: true})
}

// Stat returns the underlying LevelDB statistics.
func (db *Database) Stat() (string, error) {
	return db.db.GetProperty("leveldb.stats")
}

// Usage is the read activity of one handle since it was opened.
type Usage struct {
	// ReadBytes counts bytes read by LevelDB, including manifests and journals.
	ReadBytes uint64
	// OpenTables counts tables the handle currently keeps open.
	OpenTables int
}

// Usage returns the handle's read statistics.
func (db *Database) Usage() (Usage, error) {
	var stats leveldb.DBStats
	if err := db.db.Stats(&stats); err != nil {
		return Usage{}, err
	}
	return Usage{ReadBytes: stats.IORead, OpenTables: stats.OpenedTablesCount}, nil
}

// SyncKeyValue is a no-op because the database is read-only.
func (db *Database) SyncKeyValue() error {
	return nil
}

// Compact rejects a compaction request against the legacy database.
func (db *Database) Compact([]byte, []byte) error {
	return ErrReadOnly
}

// Close releases the underlying read-only LevelDB handle.
func (db *Database) Close() error {
	if db.store == nil {
		return nil
	}
	err := errors.Join(db.db.Close(), db.store.Close())
	if db.ownedRoot != nil {
		err = errors.Join(err, db.ownedRoot.Close())
	}
	return err
}

type readOnlyBatch struct{}

func (readOnlyBatch) Put([]byte, []byte) error          { return ErrReadOnly }
func (readOnlyBatch) Delete([]byte) error               { return ErrReadOnly }
func (readOnlyBatch) DeleteRange([]byte, []byte) error  { return ErrReadOnly }
func (readOnlyBatch) ValueSize() int                    { return 0 }
func (readOnlyBatch) Write() error                      { return ErrReadOnly }
func (readOnlyBatch) Reset()                            {}
func (readOnlyBatch) Replay(ethdb.KeyValueWriter) error { return ErrReadOnly }
func (readOnlyBatch) Close()                            {}

var _ ethdb.KeyValueStore = (*Database)(nil)

// Snapshot is a fixed read sequence, not a copy of the database contents.
type Snapshot struct{ snapshot *leveldb.Snapshot }

// Snapshot pins a read sequence until Release; it never creates a scratch DB.
func (db *Database) Snapshot() (*Snapshot, error) {
	s, err := db.db.GetSnapshot()
	if err != nil {
		return nil, err
	}
	return &Snapshot{snapshot: s}, nil
}

// Get returns the value at the pinned sequence.
func (s *Snapshot) Get(key []byte) ([]byte, error) { return s.snapshot.Get(key, nil) }

// Has reports whether the pinned sequence contains key.
func (s *Snapshot) Has(key []byte) (bool, error) { return s.snapshot.Has(key, nil) }

// Release drops the read reference before the owning database is closed.
func (s *Snapshot) Release() { s.snapshot.Release() }

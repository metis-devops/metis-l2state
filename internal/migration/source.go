package migration

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"
	"github.com/metis-devops/metis-l2state/internal/readonlydb"
	"github.com/metis-devops/metis-l2state/statefile"
	"github.com/syndtr/goleveldb/leveldb"
)

type head struct {
	BlockNumber uint64
	BlockHash   common.Hash
	StateRoot   common.Hash
}
type source struct {
	memory    *stateSnapshot
	codes     *codeStore
	codeCache string
	// Zero means the code loader shares the trie permit pool.
	dedicatedCodeWorkers int
	kv                   *readonlydb.Database
	preimages            *readonlydb.Snapshot
	db                   ethdb.Database
	nodes                *triedb.Database
	// extra holds further read-only handles on the same stopped database.
	// goleveldb serializes part of every read on per-handle locks, so reads
	// spread across handles scale where one handle does not.
	extra []*sourceView
	// dir is the pinned directory all handles were opened on.
	dir    *sourceDir
	head   head
	header []byte
}

// sourceDir is the directory one run reads. The operator's path is resolved
// once. The open root keeps the directory's file identity from being reused,
// so the table count, every reader and the output guard refer to this
// directory, whatever the operator's path names later.
type sourceDir struct {
	path string // resolved and absolute
	root *os.Root
	info os.FileInfo
}

// resolveDir returns the absolute name of a directory without symlinks, the
// directory the operating system opens for path. A relative path starts at the
// working directory, which can itself be named through a symlink. Where ".."
// is a directory entry, it is resolved after the symlinks before it, so the
// path is not cleaned first: cleaning drops ".." by name.
func resolveDir(path string) (string, error) {
	if runtime.GOOS == "windows" {
		// Windows drops ".." by name itself, before it follows any link.
		absolute, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(absolute)
	}
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = wd + string(filepath.Separator) + path
	}
	return filepath.EvalSymlinks(path)
}

func pinSourceDir(path string) (*sourceDir, error) {
	resolved, err := resolveDir(path)
	if err != nil {
		return nil, fmt.Errorf("resolve source: %w", err)
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(".")
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	return &sourceDir{path: resolved, root: root, info: info}, nil
}

// unchanged reports whether the resolved path still names the pinned directory.
func (d *sourceDir) unchanged() error {
	now, err := os.Stat(d.path)
	if err != nil || !os.SameFile(d.info, now) {
		return errors.Join(errors.New("source directory was replaced while its readers were opening"), err)
	}
	return nil
}

// tables counts the sorted tables of the pinned directory itself.
func (d *sourceDir) tables() (int, error) { return readonlydb.CountTables(d.root) }

func (d *sourceDir) close() error { return d.root.Close() }

// sourceOptions sizes every handle of one source: cacheMB and handles apply
// per handle, not to their sum.
type sourceOptions struct {
	cacheMB, handles, readers int
	disableBlockCache         bool
}

// sourceView is one handle with its own table cache and trie node reader.
type sourceView struct {
	kv        *readonlydb.Database
	db        ethdb.Database
	nodes     *triedb.Database
	preimages *readonlydb.Snapshot
}

func openView(root *os.Root, o sourceOptions) (*sourceView, error) {
	kv, err := readonlydb.OpenRoot(root, readonlydb.Options{CacheMB: o.cacheMB, Handles: o.handles, DisableBlockCache: o.disableBlockCache})
	if err != nil {
		return nil, err
	}
	db := rawdb.NewDatabase(kv)
	return &sourceView{kv: kv, db: db, nodes: triedb.NewDatabase(db, triedb.HashDefaults)}, nil
}

func (v *sourceView) close() error {
	if v.preimages != nil {
		v.preimages.Release()
		v.preimages = nil
	}
	return errors.Join(v.nodes.Close(), v.db.Close())
}

// openConfiguredSource pins the operator's source directory, sizes the handles
// from the tables that directory holds and opens them on it.
func openConfiguredSource(o Options, log *slog.Logger) (_ *source, err error) {
	dir, err := pinSourceDir(o.Source)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, dir.close())
		}
	}()
	resources, err := sourceResources(o, dir, log)
	if err != nil {
		return nil, err
	}
	s, err := openSourceViews(dir, resources, nil)
	if err != nil {
		return nil, err
	}
	s.codeCache = o.CodeCache
	s.dedicatedCodeWorkers = o.dedicatedCodeWorkers()
	return s, nil
}

// openSourceViews opens every handle on the pinned directory. The returned
// source owns the directory; on failure it stays with the caller. Readers must
// not end up on different databases: the path must still name the pinned
// directory after every open, and every further handle must read the first
// handle's canonical head. before runs ahead of every open with the number of
// handles opened so far; tests use it to move the path.
//
// Later table opens use the same root even if the resolved path is replaced.
func openSourceViews(dir *sourceDir, o sourceOptions, before func(opened int)) (*source, error) {
	if o.readers < 1 {
		return nil, errors.New("source requires at least one reader")
	}
	if before != nil {
		before(0)
	}
	first, err := openView(dir.root, o)
	if err != nil {
		return nil, err
	}
	h, raw, err := readHead(first.db)
	if err != nil {
		return nil, errors.Join(err, first.close())
	}
	s := &source{kv: first.kv, db: first.db, nodes: first.nodes, head: h, header: raw}
	if err := dir.unchanged(); err != nil {
		return nil, errors.Join(err, s.close())
	}
	for range o.readers - 1 {
		if before != nil {
			before(len(s.extra) + 1)
		}
		v, err := openView(dir.root, o)
		if err != nil {
			return nil, errors.Join(err, s.close())
		}
		s.extra = append(s.extra, v)
		if err := dir.unchanged(); err != nil {
			return nil, errors.Join(err, s.close())
		}
		if h, raw, err := readHead(v.db); err != nil || h != s.head || !bytes.Equal(raw, s.header) {
			return nil, errors.Join(errors.New("source readers disagree on the canonical head"), err, s.close())
		}
	}
	s.dir = dir
	return s, nil
}

// view selects the handle for one unit of work. Callers derive n from the
// work's identity, so a range, account or code hash stays on one handle. The
// first view reads the source's own fields, which tests replace to inject
// faults.
func (s *source) view(n uint64) sourceView {
	if i := n % uint64(len(s.extra)+1); i != 0 {
		return *s.extra[i-1]
	}
	return sourceView{kv: s.kv, db: s.db, nodes: s.nodes, preimages: s.preimages}
}

// viewSeed spreads hash-identified work across handles.
func viewSeed(h common.Hash) uint64 { return binary.BigEndian.Uint64(h[24:]) }

// pinPreimages gives every handle one read sequence for address lookups.
func (s *source) pinPreimages() error {
	var err error
	if s.preimages, err = s.kv.Snapshot(); err != nil {
		return err
	}
	for _, v := range s.extra {
		if v.preimages, err = v.kv.Snapshot(); err != nil {
			return err
		}
	}
	return nil
}

func (s *source) close() error {
	// Dump owns only LevelDB sequence handles here. All walk workers have
	// joined before close; migration never creates these handles.
	if s.preimages != nil {
		s.preimages.Release()
		s.preimages = nil
	}
	err := errors.Join(s.nodes.Close(), s.db.Close())
	for _, v := range s.extra {
		err = errors.Join(err, v.close())
	}
	s.extra = nil
	if s.dir != nil {
		err = errors.Join(err, s.dir.close())
		s.dir = nil
	}
	return err
}
func optional(db ethdb.KeyValueReader, key []byte) ([]byte, error) {
	v, err := db.Get(key)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(v) == 0 {
		return nil, fmt.Errorf("empty source record %x", key)
	}
	return v, nil
}
func required(db ethdb.KeyValueReader, key []byte) ([]byte, error) {
	v, err := optional(db, key)
	if err == nil && v == nil {
		err = fmt.Errorf("missing hot source record %x", key)
	}
	return v, err
}
func numberKey(n uint64, suffix []byte) []byte {
	k := make([]byte, 9, len(suffix)+9)
	k[0] = 'h'
	binary.BigEndian.PutUint64(k[1:], n)
	return append(k, suffix...)
}
func readHeader(db ethdb.KeyValueReader, n uint64) (*types.Header, []byte, error) {
	h, err := required(db, numberKey(n, []byte{'n'}))
	if err != nil {
		return nil, nil, err
	}
	if len(h) != 32 {
		return nil, nil, errors.New("invalid canonical hash")
	}
	raw, err := required(db, numberKey(n, h))
	if err != nil {
		return nil, nil, err
	}
	var header types.Header
	if err := rlp.DecodeBytes(raw, &header); err != nil {
		return nil, nil, err
	}
	if header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != n || crypto.Keccak256Hash(raw) != common.Hash(h) || header.Root == (common.Hash{}) {
		return nil, nil, errors.New("invalid canonical header")
	}
	return &header, raw, nil
}
func readHead(db ethdb.KeyValueReader) (head, []byte, error) {
	hash, err := required(db, []byte("LastBlock"))
	if err != nil {
		return head{}, nil, err
	}
	if len(hash) != 32 {
		return head{}, nil, errors.New("invalid LastBlock")
	}
	n, err := required(db, append([]byte{'H'}, hash...))
	if err != nil {
		return head{}, nil, err
	}
	if len(n) != 8 {
		return head{}, nil, errors.New("invalid header number mapping")
	}
	header, raw, err := readHeader(db, binary.BigEndian.Uint64(n))
	if err != nil {
		return head{}, nil, err
	}
	if crypto.Keccak256Hash(raw) != common.Hash(hash) {
		return head{}, nil, errors.New("LastBlock is not canonical")
	}
	return head{header.Number.Uint64(), common.Hash(hash), header.Root}, raw, nil
}

// A shared permit covers the whole job. Dedicated code workers are already
// bounded independently, so only their database access needs a permit.
func (s *source) readCode(ctx context.Context, permits limiter, hash common.Hash) ([]byte, error) {
	var code []byte
	err := permits.run(ctx, func() (err error) {
		code, err = required(s.view(viewSeed(hash)).db, hash[:])
		if err != nil || s.dedicatedCodeWorkers != 0 {
			return err
		}
		return verifyCode(hash, code)
	})
	if err == nil && s.dedicatedCodeWorkers != 0 {
		err = verifyCode(hash, code)
	}
	if err != nil {
		return nil, fmt.Errorf("source code %s: %w", hash, err)
	}
	return code, nil
}

func verifyCode(hash common.Hash, code []byte) error {
	if len(code) > statefile.MaxCodeSize {
		return errors.New("source code exceeds maximum size")
	}
	if crypto.Keccak256Hash(code) != hash {
		return errors.New("source code hash mismatch")
	}
	return nil
}
func decodeAccount(b []byte) (*types.StateAccount, error) {
	var a types.StateAccount
	if err := rlp.DecodeBytes(b, &a); err != nil {
		return nil, err
	}
	var zeroHash common.Hash
	if a.Balance == nil || len(a.CodeHash) != 32 || a.Root == (common.Hash{}) || bytes.Equal(a.CodeHash, zeroHash[:]) {
		return nil, errors.New("invalid source account")
	}
	return &a, nil
}
func emptyAccount() *types.StateAccount {
	return &types.StateAccount{Balance: new(uint256.Int), Root: types.EmptyRootHash, CodeHash: types.EmptyCodeHash.Bytes()}
}
func copyAccount(a *types.StateAccount) *types.StateAccount {
	return &types.StateAccount{Nonce: a.Nonce, Balance: new(uint256.Int).Set(a.Balance), Root: a.Root, CodeHash: bytes.Clone(a.CodeHash)}
}
func decodeSlot(b []byte) (common.Hash, error) {
	kind, p, rest, err := rlp.Split(b)
	if err != nil {
		return common.Hash{}, err
	}
	if (kind != rlp.Byte && kind != rlp.String) || len(rest) != 0 || len(p) == 0 || len(p) > 32 || p[0] == 0 {
		return common.Hash{}, errors.New("noncanonical source storage value")
	}
	return common.BytesToHash(p), nil
}

// accountReader is exclusively owned by a job/worker. Discard decoded trie
// paths every 32 reads to retain locality without an operation-wide trie cache.
type accountReader struct {
	s     *source
	t     *trie.Trie
	reads int
}

func (r *accountReader) get(hash common.Hash) (*types.StateAccount, error) {
	if r.s.memory != nil {
		return r.s.memory.get(hash), nil
	}
	if r.t == nil {
		var err error
		r.t, err = trie.New(trie.StateTrieID(r.s.head.StateRoot), r.s.nodes)
		if err != nil {
			return nil, err
		}
	}
	b, err := r.t.Get(hash[:])
	r.reads++
	if r.reads == 32 || err != nil {
		r.t = nil
		r.reads = 0
	}
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return emptyAccount(), nil
	}
	return decodeAccount(b)
}

// iterator walks the leaves in [start, end). A nil bound is open.
func (v sourceView) iterator(id *trie.ID, start, end []byte) (*trie.Iterator, error) {
	t, err := trie.New(id, v.nodes)
	if err != nil {
		return nil, err
	}
	it, err := t.NodeIteratorWithRange(start, end)
	if err != nil {
		return nil, err
	}
	return trie.NewIterator(it), nil
}
func (s *source) storageValue(owner, root, slot common.Hash) (common.Hash, error) {
	if s.memory != nil {
		return s.memory.storageValue(owner, root, crypto.Keccak256Hash(slot[:]))
	}
	t, err := trie.New(trie.StorageTrieID(s.head.StateRoot, owner, root), s.nodes)
	if err != nil {
		return common.Hash{}, err
	}
	key := crypto.Keccak256Hash(slot[:])
	b, err := t.Get(key[:])
	if err != nil {
		return common.Hash{}, err
	}
	if len(b) == 0 {
		return common.Hash{}, nil
	}
	return decodeSlot(b)
}

func (s *source) genesisIdentity() (common.Hash, error) {
	raw, err := required(s.db, numberKey(0, []byte{'n'}))
	if err != nil {
		return common.Hash{}, err
	}
	if len(raw) != 32 || common.BytesToHash(raw) == (common.Hash{}) {
		return common.Hash{}, errors.New("invalid source genesis")
	}
	return common.BytesToHash(raw), nil
}

func (s *source) confirmGenesis(want common.Hash) error {
	genesis, err := s.genesisIdentity()
	if err != nil {
		return err
	}
	if genesis != want {
		return errors.New("source genesis identity mismatch")
	}
	return nil
}

package migration

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/metis-devops/metis-l2state/internal/version"
	"github.com/metis-devops/metis-l2state/statefile"
)

// DumpOptions configures an unmodified export of a stopped legacy source.
// OVM evidence, conversion inputs and state overlays are intentionally absent.
type DumpOptions struct {
	Source, Output            string
	Compression               string
	CodeCache                 string
	Workers, CacheMB, Handles int
	// Readers and DisableBlockCache have the meaning documented on Options.
	Readers           int
	DisableBlockCache bool
	Progress          io.Writer
}

// Dump validates and exports the canonical LastBlock state without OVM policy.
func Dump(ctx context.Context, options DumpOptions) (result Result, retErr error) {
	if ctx == nil {
		return result, errors.New("nil context")
	}
	if options.Source == "" || options.Output == "" {
		return result, errors.New("source and output are required")
	}
	if options.CodeCache == "" {
		options.CodeCache = CodeCacheNone
	}
	o, err := normalizeOptions(Options{CodeCache: options.CodeCache, Source: options.Source, Output: options.Output, Compression: options.Compression, Workers: options.Workers, CacheMB: options.CacheMB, Handles: options.Handles, Readers: options.Readers, DisableBlockCache: options.DisableBlockCache, Progress: options.Progress})
	if err != nil {
		return result, err
	}
	log, stop := startProgress(ctx, o.Progress)
	defer stop()
	log.Info("Dump started", "phase", "prepare", "workers", o.Workers, "code_cache", o.CodeCache)
	resources, err := sourceResources(o, log)
	if err != nil {
		return result, err
	}
	s, err := openSourceWith(o.Source, resources)
	if err != nil {
		return result, err
	}
	clock := newPhaseClock(log)
	s.codeCache = o.CodeCache
	session := exportSession{source: s}
	defer func() { retErr = errors.Join(retErr, session.abort()) }()
	// Reuse one read sequence for point lookups, without retaining addresses.
	// Source close releases it on success and every subsequent error path.
	if err := s.pinPreimages(); err != nil {
		return result, err
	}
	genesis, err := s.genesisIdentity()
	if err != nil {
		return result, err
	}
	p, err := newPublication(o.Source, o.Output)
	if err != nil {
		return result, err
	}
	session.publication = p
	l := make(limiter, o.Workers)
	metadata := statefile.Metadata{ToolVersion: version.ToolVersion, Genesis: genesis}
	w, err := statefile.NewWriter(ctx, p.file, s.header, metadata, o.Compression)
	if err != nil {
		return result, err
	}
	session.writer = w
	log.Info("Validating and streaming original state", "phase", "write_state")
	walk, err := s.writeDump(ctx, o.Workers, l, w.WriteRecord)
	if err != nil {
		return result, err
	}
	if err := s.writeCodes(ctx, nil, &walk, w); err != nil {
		return result, err
	}
	clock.completed(s, "write_state", "accounts", walk.counts.Accounts, "storage_slots", walk.counts.StorageSlots)
	summary := statefile.Summary{
		SourceRoot: s.head.StateRoot, ConvertedStateRoot: walk.convertedRoot, FinalStateRoot: walk.finalRoot,
		Counts: walk.counts, ConvertedCounts: walk.convertedCounts,
		Conversion: statefile.Conversion{OriginalSupply: "0", BalanceSum: "0", MigratedNative: "0", RemainingSupply: "0", SelfBalance: "0"},
	}
	if err := session.finish(ctx, summary); err != nil {
		return result, err
	}

	log.Info("Dump completed", "phase", "complete", "root", summary.FinalStateRoot, "accounts", summary.Counts.Accounts)
	return Result{Artifact: o.Output, Summary: summary}, nil
}

// rawAccountLeaf decodes an account leaf of a raw export and resolves its
// address with one point read. Both happen on the goroutine that read the
// leaf, inside its permit, so the reads of one range share a permit instead of
// each account taking a worker for a single lookup. The address then travels
// with its leaf: no index iterator or operation-wide address map is needed.
func (s *source) rawAccountLeaf(mode walkMode) leafDecoder[accountLeaf] {
	return func(key common.Hash, value []byte) (accountLeaf, error) {
		leaf, err := decodeAccountLeaf(key, value)
		if err != nil {
			return leaf, err
		}
		if leaf.address, err = s.accountAddress(key); err != nil {
			return leaf, fmt.Errorf("account %s during %s: %w", key, mode, err)
		}
		return leaf, nil
	}
}

// accountAddress reads and verifies the address preimage of one account key.
// The caller holds a worker permit.
func (s *source) accountAddress(hash common.Hash) (common.Address, error) {
	var key [len(preimageKeyPrefix) + common.HashLength]byte
	copy(key[:], preimageKeyPrefix)
	copy(key[len(preimageKeyPrefix):], hash[:])
	v := s.view(viewSeed(hash))
	reader := ethdb.KeyValueReader(v.db)
	if v.preimages != nil {
		reader = v.preimages
	}
	value, err := optional(reader, key[:])
	if err != nil {
		return common.Address{}, fmt.Errorf("account address preimage %s: %w", hash, err)
	}
	if len(value) != common.AddressLength {
		return common.Address{}, fmt.Errorf("missing or invalid account address preimage %s: length %d", hash, len(value))
	}
	if crypto.Keccak256Hash(value) != hash {
		return common.Address{}, fmt.Errorf("account address preimage hash mismatch %s", hash)
	}
	return common.Address(value), nil
}

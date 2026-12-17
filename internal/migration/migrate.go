package migration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/metis-devops/metis-l2state/internal/version"
	"github.com/metis-devops/metis-l2state/statefile"
)

const (
	// CodeCacheMemory retains source bytecode in memory.
	CodeCacheMemory = "memory"
	// CodeCacheNone rereads referenced bytecode from the source.
	CodeCacheNone = "none"
)

// Options configures OVM conversion to a state file.
type Options struct {
	Source, Output                                    string
	WrappedEtherCode, RetainList, Alloc, AuditSummary string
	OVMEvents                                         string
	Compression                                       string
	CodeCache                                         string
	Workers, CacheMB, Handles                         int
	// Readers is the number of independent read-only source handles. CacheMB
	// is shared between them; Handles applies to each. Zero Handles covers
	// every source table within the process descriptor limit.
	Readers int
	// DisableBlockCache pins index and filter blocks in every open table
	// instead of sharing the block cache. It requires Handles to cover every
	// source table.
	DisableBlockCache bool
	Progress          io.Writer
}

// Result reports the Writer-validated, synced and published file.
type Result struct {
	Artifact string            `json:"artifact"`
	Summary  statefile.Summary `json:"summary"`
}

// Migrate converts a stopped OVM source and atomically publishes a state file.
func Migrate(ctx context.Context, o Options) (result Result, retErr error) {
	if ctx == nil {
		return result, errors.New("nil context")
	}
	if o.Source == "" || o.Output == "" || o.WrappedEtherCode == "" || o.OVMEvents == "" {
		return result, errors.New("source, output, wrapped-ether-code and ovm-events are required")
	}
	var err error
	o, err = normalizeOptions(o)
	if err != nil {
		return result, err
	}
	log, stop := startProgress(ctx, o.Progress)
	defer stop()
	log.Info("Migration started", "phase", "prepare", "workers", o.Workers, "code_cache", o.CodeCache)
	in, err := loadInputs(ctx, o)
	if err != nil {
		return result, err
	}
	s, err := openConfiguredSource(o, log)
	if err != nil {
		return result, err
	}
	clock := newPhaseClock(log, s)
	session := exportSession{source: s}
	defer func() { retErr = errors.Join(retErr, session.abort()) }()
	if err := s.validateAudit(in.audit); err != nil {
		return result, err
	}
	p, err := newPublication(s.dir, o.Output)
	if err != nil {
		return result, err
	}
	session.publication = p
	workers := o.sourceWorkers()
	log.Info("Validating source and loading RPC event indexes", "phase", "validate_source", "source_workers", workers, "dedicated_code_workers", s.dedicatedCodeWorkers)
	x, err := s.prepareSnapshot(ctx, workers, make(limiter, workers), in.events)
	if err != nil {
		return result, err
	}
	in.events = nil
	clock.completed("validate_source", "accounts", s.memory.accounts.Len())
	x.metadata.ToolVersion = version.ToolVersion
	x.metadata.Inputs = in.digests()
	log.Info("Converting OVM balances", "phase", "convert_ovm")
	l := make(limiter, o.Workers)
	evidence, err := s.convert(ctx, x, in, o.Workers, l)
	if err != nil {
		return result, err
	}
	clock.completed("convert_ovm")
	w, err := statefile.NewWriter(ctx, p.file, s.header, x.metadata, o.Compression)
	if err != nil {
		return result, err
	}
	session.writer = w
	log.Info("Streaming transformed state", "phase", "write_state")
	walk, err := s.writeMigration(ctx, o.Workers, l, x, in.alloc, w.WriteRecord)
	if err != nil {
		return result, err
	}
	if err := s.writeCodes(ctx, in, &walk, w); err != nil {
		return result, err
	}
	clock.completed("write_state", "accounts", walk.counts.Accounts, "storage_slots", walk.counts.StorageSlots)
	summary := statefile.Summary{SourceRoot: s.head.StateRoot, ConvertedStateRoot: walk.convertedRoot, FinalStateRoot: walk.finalRoot, Counts: walk.counts, ConvertedCounts: walk.convertedCounts, Conversion: evidence}
	if err := session.finish(ctx, summary); err != nil {
		return result, err
	}

	log.Info("Migration completed", "phase", "complete", "root", summary.FinalStateRoot, "accounts", summary.Counts.Accounts)
	return Result{Artifact: o.Output, Summary: summary}, nil
}
func codeOverrides(in *inputs) map[common.Hash][]byte {
	m := make(map[common.Hash][]byte)
	if in == nil {
		return m
	}
	m[crypto.Keccak256Hash(in.runtime)] = in.runtime
	for _, p := range in.alloc {
		if p.Code != nil && len(*p.Code) > 0 {
			m[crypto.Keccak256Hash(*p.Code)] = *p.Code
		}
	}
	return m
}

// Source code keeps account-discovery order. Runtime follows, then new alloc
// code in ascending account-key order. Stage membership never changes these IDs.
func (s *source) writeCodes(ctx context.Context, in *inputs, walk *walkResult, w *statefile.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	overrides := codeOverrides(in)
	emit := func(h common.Hash) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		id, ok := walk.codes.ids[h]
		if !ok {
			return nil
		}
		r := walk.codes.items.ptr(id)
		if r.use&emittedCode != 0 {
			return nil
		}
		if err := s.writeCode(h, r.use, overrides, walk, w); err != nil {
			return err
		}
		r.use |= emittedCode
		return nil
	}
	if s.codes != nil {
		for i := uint64(0); i < s.codes.codes.length; i++ {
			if err := emit(s.codes.codes.at(i).hash); err != nil {
				return err
			}
		}
	}
	if in != nil {
		if err := emit(crypto.Keccak256Hash(in.runtime)); err != nil {
			return err
		}
		for _, h := range sortedHashes(in.alloc) {
			p := in.alloc[h]
			if p.Code != nil && len(*p.Code) != 0 {
				if err := emit(crypto.Keccak256Hash(*p.Code)); err != nil {
					return err
				}
			}
		}
	}
	return walk.codes.Visit(func(_ common.Hash, use codeUse) error {
		if use&emittedCode == 0 {
			return errors.New("unregistered output code")
		}
		return nil
	})
}

func (s *source) writeCode(h common.Hash, use codeUse, overrides map[common.Hash][]byte, walk *walkResult, w *statefile.Writer) error {
	code, supplied := overrides[h]
	var length uint64
	if supplied {
		length = uint64(len(code))
	} else {
		if s.codes == nil {
			return errors.New("missing source code directory")
		}
		id, ok := s.codes.codeIDs[h]
		if !ok {
			return errors.New("missing source code reference")
		}
		length = s.codes.codes.at(id - 1).length
		if length == 0 {
			return errors.New("unvalidated source code")
		}
	}
	if use&finalCode != 0 {
		if !supplied {
			var err error
			if s.codes.cache {
				code, err = s.codes.code(h)
			} else {
				// The source walk verified every code, including discarded ones.
				// Writer checks this reread's length and Keccak before emitting it.
				code, err = required(s.view(viewSeed(h)).db, h[:])
			}
			if err != nil {
				return fmt.Errorf("source code %s: %w", h, err)
			}
		}
		if err := w.WriteRecord(statefile.Record{Kind: statefile.CodeEntry, CodeHash: h, Code: code}); err != nil {
			return fmt.Errorf("write code %s: %w", h, err)
		}
		walk.counts.Codes++
		walk.counts.CodeBytes += uint64(len(code))
	}
	if use&convertedCode != 0 {
		walk.convertedCounts.Codes++
		walk.convertedCounts.CodeBytes += length
	}
	return nil
}
func startProgress(ctx context.Context, out io.Writer) (*slog.Logger, func()) {
	if out == nil {
		// Nothing reads the resource samples; skip their stop-the-world reads.
		return slog.New(slog.DiscardHandler), func() {}
	}
	logger := slog.New(slog.NewTextHandler(out, nil))
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				logger.Info("Export resources", "heap_bytes", m.HeapAlloc, "system_bytes", m.Sys, "goroutines", runtime.NumGoroutine())
			}
		}
	})
	return logger, func() { close(done); wg.Wait() }
}

func normalizeOptions(o Options) (Options, error) {
	if o.Workers == 0 {
		o.Workers = 2
	}
	if o.Workers < 2 || o.Workers > 16 {
		return o, errors.New("workers must be between 2 and 16")
	}
	if o.CacheMB == 0 {
		o.CacheMB = 512
	}
	if o.Readers == 0 {
		o.Readers = 1
	}
	// Zero handles selects an automatic allowance once the source is known.
	if o.CacheMB < 1 || o.Handles < 0 {
		return o, errors.New("cache must be positive and handles must not be negative")
	}
	if o.Readers < 1 || o.Readers > 16 {
		return o, errors.New("readers must be between 1 and 16")
	}
	if o.Compression == "" {
		o.Compression = statefile.CompressionZstd
	}
	if o.Compression != statefile.CompressionZstd && o.Compression != statefile.CompressionNone {
		return o, errors.New("compression must be zstd or none")
	}
	if o.CodeCache == "" {
		o.CodeCache = CodeCacheMemory
	}
	if o.CodeCache != CodeCacheMemory && o.CodeCache != CodeCacheNone {
		return o, errors.New("code-cache must be memory or none")
	}
	return o, nil
}

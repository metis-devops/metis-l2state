package migration

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/common/fdlimit"
	"github.com/metis-devops/metis-l2state/internal/readonlydb"
)

const (
	// reservedDescriptors stays free for the output, standard streams, the
	// runtime and every handle's lock, manifest and journal files.
	reservedDescriptors = 64
	// tableSlack absorbs tables the directory listing cannot see.
	tableSlack = 16
	minHandles = 16
)

// descriptorLimit reports the process descriptor limit, or an error when the
// platform does not expose one.
var descriptorLimit = fdlimit.Current

// sourceWorkers sizes the trie and index permit pool and its range windows.
// With one cached handle even index and filter hits update the same LRU.
// Keep enough reads in flight to overlap I/O without flooding that lock.
func (o Options) sourceWorkers() int {
	if o.Readers == 1 && !o.DisableBlockCache {
		return min(o.Workers, 4)
	}
	return o.Workers
}

// dedicatedCodeWorkers uses only the budget left by the single-reader cap.
// Keep the shared pool if splitting would leave fewer than two code readers.
// Additional workers can hash completed reads while both readers are busy.
func (o Options) dedicatedCodeWorkers() int {
	spare := o.Workers - o.sourceWorkers()
	if spare < 2 {
		return 0
	}
	return min(spare, 4)
}

// sourceResources turns operator options into per-handle resources. An
// automatic handle allowance covers every sorted table when the descriptor
// limit permits: a table outside the allowance is reopened, and its index
// reread, on every access that evicted it. The allowances of all readers
// together never exceed the descriptor limit less a fixed reserve.
//
// The tables are counted in dir, the pinned directory the readers open. A
// count that fails is an error: no tables would pass every allowance as
// covering.
func sourceResources(o Options, dir *sourceDir, log *slog.Logger) (sourceOptions, error) {
	r := sourceOptions{handles: o.Handles, readers: o.Readers, disableBlockCache: o.DisableBlockCache}
	tables, err := dir.tables()
	if err != nil {
		return r, fmt.Errorf("count source tables: %w", err)
	}
	if !r.disableBlockCache {
		// The budget is the total of all readers; each needs a whole mebibyte.
		if o.CacheMB < r.readers {
			return r, fmt.Errorf("cache-mb %d cannot be divided between %d readers", o.CacheMB, r.readers)
		}
		r.cacheMB = o.CacheMB / r.readers
	}
	// Only a failed query leaves the limit unknown; a reported limit binds,
	// however small.
	limit, err := descriptorLimit()
	limited := err == nil
	budget := 0 // per reader
	if limited {
		budget = (limit - reservedDescriptors) / r.readers
		if budget < minHandles {
			return r, fmt.Errorf("descriptor limit %d leaves %d open files per reader for %d readers, below the minimum %d: raise the limit or use fewer readers", limit, max(budget, 0), r.readers, minHandles)
		}
	} else {
		limit = 0
	}
	switch {
	case r.handles == 0:
		r.handles = max(tables+tableSlack, minHandles)
		if limited {
			r.handles = min(r.handles, budget)
		}
	case limited && r.handles > budget:
		if r.disableBlockCache {
			return r, fmt.Errorf("handles %d per reader exceed the descriptor budget %d of %d readers under limit %d", r.handles, budget, r.readers, limit)
		}
		log.Warn("Open-file allowance exceeds the descriptor budget; reads fail if the limit is reached", "phase", "prepare", "handles", r.handles, "readers", r.readers, "descriptor_limit", limit)
	}
	log.Info("Opening source", "phase", "prepare", "tables", tables, "handles", r.handles, "readers", r.readers, "block_cache", !r.disableBlockCache, "descriptor_limit", limit)
	if r.handles >= tables {
		return r, nil
	}
	if r.disableBlockCache {
		return r, fmt.Errorf("disabling the block cache requires an open-file allowance covering all %d source tables, have %d per reader: raise the descriptor limit or --handles, or use fewer readers", tables, r.handles)
	}
	log.Warn("Open-file allowance does not cover every source table; evicted tables are reopened on demand", "phase", "prepare", "tables", tables, "handles", r.handles, "readers", r.readers, "descriptor_limit", limit)
	return r, nil
}

// phaseClock reports how long each completed phase took. Completion uses its
// own attribute: a phase attribute announces only the start of a phase.
type phaseClock struct {
	log            *slog.Logger
	source         *source
	start          time.Time
	startBytes     uint64
	haveStartBytes bool
}

func newPhaseClock(log *slog.Logger, s *source) *phaseClock {
	// Reading the canonical head during open contributes to the total only.
	usage, err := s.usage()
	return &phaseClock{log: log, source: s, start: time.Now(), startBytes: usage.ReadBytes, haveStartBytes: err == nil}
}

func (c *phaseClock) completed(phase string, attrs ...any) {
	now := time.Now()
	elapsed := now.Sub(c.start)
	c.start = now
	args := []any{"completed", phase, "elapsed", elapsed.Round(time.Millisecond)}
	usage, err := c.source.usage()
	if err == nil {
		if c.haveStartBytes {
			args = append(args, "phase_read_mb", (usage.ReadBytes-c.startBytes)>>20)
		}
		args = append(args, "total_read_mb", usage.ReadBytes>>20, "open_tables", usage.OpenTables)
	}
	// A missed sample also leaves the next phase without a starting point.
	c.startBytes, c.haveStartBytes = usage.ReadBytes, err == nil
	c.log.Info("Phase completed", append(args, attrs...)...)
}

// usage sums the read statistics of every handle.
func (s *source) usage() (readonlydb.Usage, error) {
	if s.kv == nil {
		return readonlydb.Usage{}, errors.New("source has no database handle")
	}
	total, err := s.kv.Usage()
	if err != nil {
		return total, err
	}
	for _, v := range s.extra {
		u, err := v.kv.Usage()
		if err != nil {
			return total, err
		}
		total.ReadBytes += u.ReadBytes
		total.OpenTables += u.OpenTables
	}
	return total, nil
}

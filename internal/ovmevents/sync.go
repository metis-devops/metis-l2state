package ovmevents

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

// Options configures one sequential, resumable RPC synchronizer.
type Options struct {
	RPCURL, Output                          string
	ToBlock                                 *uint64
	BatchSize                               uint64
	PollInterval, FlushInterval, RPCTimeout time.Duration
	Progress                                io.Writer
}

// Result identifies the last durably saved complete prefix.
type Result struct {
	Output     string   `json:"output"`
	Progress   Position `json:"progress"`
	Allowances int      `json:"allowances"`
	Members    int      `json:"members"`
}

func (o Options) validate() error {
	if o.RPCURL == "" || o.Output == "" {
		return errors.New("rpc-url and out are required")
	}
	if o.BatchSize == 0 || o.BatchSize > 10000 {
		return errors.New("batch-size must be between 1 and 10000")
	}
	if o.PollInterval <= 0 || o.FlushInterval <= 0 || o.RPCTimeout <= 0 {
		return errors.New("intervals and rpc-timeout must be positive")
	}
	return nil
}

// Sync holds an exclusive checkpoint lock throughout synchronization.
func Sync(ctx context.Context, o Options) (result Result, retErr error) {
	if ctx == nil {
		return result, errors.New("nil context")
	}
	if err := o.validate(); err != nil {
		return result, err
	}
	log := progressLogger(o.Progress)
	target := "follow-head"
	if o.ToBlock != nil {
		target = fmt.Sprint(*o.ToBlock)
	}
	log.Info("Starting OVM event sync", "target", target, "batch_size", o.BatchSize, "rpc_timeout", o.RPCTimeout)
	path, lock, err := lockOutput(o.Output)
	if err != nil {
		return result, err
	}
	defer func() { retErr = errors.Join(retErr, lock.Close()) }()
	o.Output = path
	log.Info("Connecting to RPC")
	dialCtx, cancel := context.WithTimeout(ctx, o.RPCTimeout)
	client, err := rpc.DialContext(dialCtx, o.RPCURL)
	cancel()
	if err != nil {
		return result, err
	}
	defer client.Close()
	return synchronize(ctx, o, &rpcBackend{client: client, timeout: o.RPCTimeout}, Save)
}

func progressLogger(out io.Writer) *slog.Logger {
	if out == nil || out == io.Discard {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(slog.NewTextHandler(out, nil))
}

type synchronizer struct {
	o                   Options
	rpc                 backend
	save                func(string, *Document) error
	log                 *slog.Logger
	doc                 *Document
	haveProgress, dirty bool
	waiting             bool
	lastFlush           time.Time
	allowances          map[common.Hash]Allowance
	members             map[common.Address]struct{}
	// head is the newest height the RPC has reported. It only bounds a batch;
	// each batch still verifies its own boundary headers.
	head     uint64
	haveHead bool
	// span is the batch size the RPC last accepted, zero for the configured
	// size. accepted counts batches since it last changed.
	span, accepted uint64
}

// spanRecovery is the number of accepted batches after which a reduced span
// is tried at twice its size again.
const spanRecovery = 8

func synchronize(ctx context.Context, o Options, b backend, save func(string, *Document) error) (result Result, retErr error) {
	s := &synchronizer{o: o, rpc: b, save: save, log: progressLogger(o.Progress), lastFlush: time.Now(), allowances: make(map[common.Hash]Allowance), members: make(map[common.Address]struct{})}
	if err := s.restore(ctx); err != nil {
		return result, err
	}
	// Cancellation publishes only already validated batches, never partial responses.
	defer func() {
		if ctx.Err() != nil {
			retErr = errors.Join(retErr, s.flush())
		}
	}()
	s.log.Info("Checking RPC chain identity")
	if err := s.retry(ctx, func() error { return s.identify(ctx) }); err != nil {
		return result, err
	}
	s.log.Info("RPC chain identified", "chain_id", s.doc.ChainID, "genesis", s.doc.Genesis)
	if err := s.run(ctx); err != nil {
		return result, err
	}
	return Result{o.Output, s.doc.Progress, len(s.doc.Allowances), len(s.doc.Members)}, nil
}
func (s *synchronizer) restore(ctx context.Context) error {
	s.log.Info("Loading OVM event checkpoint")
	d, _, err := ReadFile(ctx, s.o.Output)
	if errors.Is(err, os.ErrNotExist) {
		s.log.Info("No checkpoint; starting from genesis")
		return nil
	}
	if err != nil {
		return err
	}
	s.doc = d
	s.haveProgress = true
	if s.o.ToBlock != nil && *s.o.ToBlock < d.Progress.BlockNumber {
		return errors.New("target is below checkpoint; use a new output file")
	}
	for _, a := range d.Allowances {
		s.allowances[AllowanceKey(a.Owner, a.Spender)] = a
	}
	for _, m := range d.Members {
		s.members[m] = struct{}{}
	}
	s.log.Info("Loaded OVM event checkpoint", "height", d.Progress.BlockNumber, "allowances", len(s.allowances), "members", len(s.members))
	return nil
}
func (s *synchronizer) identify(ctx context.Context) error {
	id, err := s.rpc.chainID(ctx)
	if err != nil {
		return err
	}
	g, err := s.rpc.header(ctx, "0x0")
	if err != nil {
		return err
	}
	if s.doc == nil {
		s.doc = New(id, g.Hash())
		return nil
	}
	if s.doc.ChainID != id || s.doc.Genesis != g.Hash() {
		return errors.New("RPC chain identity differs from checkpoint")
	}
	return s.confirm(ctx)
}
func (s *synchronizer) confirm(ctx context.Context) error {
	if !s.haveProgress {
		return nil
	}
	h, err := s.rpc.header(ctx, hexutil.EncodeUint64(s.doc.Progress.BlockNumber))
	if err != nil {
		return err
	}
	if h.Hash() != s.doc.Progress.BlockHash {
		return errors.New("canonical checkpoint changed (reorg); rebuild into a new file")
	}
	return nil
}
func (s *synchronizer) retry(ctx context.Context, op func() error) error {
	delay := time.Second
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := op()
		if err == nil {
			return nil
		}
		if !temporary(err) {
			return err
		}
		s.log.Warn("RPC request failed; retrying", "error", err, "delay", delay)
		if err := s.flushDue(); err != nil {
			return err
		}
		if err := pause(ctx, delay); err != nil {
			return err
		}
		delay = min(30*time.Second, delay*2)
	}
}
func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func (s *synchronizer) run(ctx context.Context) error {
	// A due flush follows a confirmation of the checkpoint it saves: a batch
	// confirms before its due flush, a head request is preceded by a
	// confirmation, and completion confirms before the final flush. Retries of
	// a temporary failure and cancellation save the last accepted batch as it
	// is, as they always did.
	for {
		if s.haveProgress && s.o.ToBlock != nil && s.doc.Progress.BlockNumber == *s.o.ToBlock {
			if err := s.retry(ctx, func() error { return s.confirm(ctx) }); err != nil {
				return err
			}
			return s.flush()
		}
		if s.haveProgress && s.doc.Progress.BlockNumber == math.MaxUint64 {
			return errors.New("block height overflow")
		}
		advanced := false
		if err := s.retry(ctx, func() error { var err error; advanced, err = s.advance(ctx); return err }); err != nil {
			return err
		}
		if err := s.flushDue(); err != nil {
			return err
		}
		if !advanced {
			if err := pause(ctx, min(s.o.PollInterval, s.o.FlushInterval)); err != nil {
				return err
			}
		}
	}
}
func (s *synchronizer) advance(ctx context.Context) (bool, error) {
	from := uint64(0)
	if s.haveProgress {
		from = s.doc.Progress.BlockNumber + 1
	}
	span := s.span
	if span == 0 {
		span = s.o.BatchSize
	}
	// The last block a full batch from here would reach.
	want := uint64(math.MaxUint64)
	if from <= math.MaxUint64-(span-1) {
		want = from + span - 1
	}
	if s.o.ToBlock != nil {
		want = min(want, *s.o.ToBlock)
	}
	// While the known head already covers the whole batch, asking again cannot
	// extend it. Near the head every poll confirms the checkpoint and asks.
	remembered := s.haveHead && s.head >= want
	if !remembered {
		if err := s.confirm(ctx); err != nil {
			return false, err
		}
		if err := s.refreshHead(ctx); err != nil {
			return false, err
		}
	}
	to := min(s.head, want)
	if from > to {
		if !s.waiting {
			s.log.Info("Waiting for new RPC blocks", "head", s.head, "next", from, "poll_interval", s.o.PollInterval)
			s.waiting = true
		}
		return false, nil
	}
	s.waiting = false
	for {
		err := s.batch(ctx, from, to)
		if err == nil {
			s.accept()
			return true, nil
		}
		if rangeLimited(err) && from != to {
			to = from + (to-from)/2
			// Keep the reduced size instead of failing every later batch once first.
			s.span, s.accepted = to-from+1, 0
			s.log.Warn("RPC range limit; reducing batch", "from", from, "to", to)
			continue
		}
		// The RPC may now be served by a node behind the remembered head. Only
		// an endpoint that is not served is recoverable: ask for the head once,
		// and let a lower one shrink the batch, whose checks all run again.
		// Every other failure, a reorg above all, stops here.
		if !remembered || !errors.Is(err, errEndpointUnavailable) {
			return false, err
		}
		remembered = false
		// As on every other path, the head request follows a confirmation, and
		// a failure of either is reported as itself so that it can be retried.
		if err := s.confirm(ctx); err != nil {
			return false, err
		}
		if err := s.refreshHead(ctx); err != nil {
			return false, err
		}
		if s.head >= to {
			return false, err
		}
		if from > s.head {
			return false, nil
		}
		to = s.head
		s.log.Warn("RPC head is below the remembered head; reducing batch", "from", from, "to", to)
	}
}

// errEndpointUnavailable marks a batch that failed before reading any log,
// only because the RPC serves no block at its endpoint.
var errEndpointUnavailable = errors.New("batch endpoint is not available")

func (s *synchronizer) refreshHead(ctx context.Context) error {
	head, err := s.rpc.header(ctx, "latest")
	if err != nil {
		return err
	}
	s.head, s.haveHead = head.Number.Uint64(), true
	return nil
}

// accept counts a batch at the current span and periodically probes a larger
// one, because a result limit depends on how dense the events were.
func (s *synchronizer) accept() {
	if s.span == 0 {
		return
	}
	if s.accepted++; s.accepted < spanRecovery {
		return
	}
	s.accepted = 0
	if s.span *= 2; s.span >= s.o.BatchSize {
		s.span = 0
	}
}
func (s *synchronizer) batch(ctx context.Context, from, to uint64) error {
	s.log.Info("Checking canonical batch boundary", "from", from, "to", to)
	// Confirm before a due flush, so a checkpoint that stopped being canonical
	// never replaces the one on disk.
	if err := s.confirm(ctx); err != nil {
		return err
	}
	if err := s.flushDue(); err != nil {
		return err
	}
	end, err := s.rpc.header(ctx, hexutil.EncodeUint64(to))
	if errors.Is(err, errNoBlock) {
		return errors.Join(errEndpointUnavailable, err)
	}
	if err != nil {
		return err
	}
	endHash := end.Hash()
	if to == 0 && endHash != s.doc.Genesis {
		return errors.New("canonical genesis changed (reorg); rebuild into a new file")
	}
	s.log.Info("Fetching OVM event logs", "from", from, "to", to)
	logs, err := s.rpc.logs(ctx, from, to)
	if err != nil {
		return err
	}
	s.log.Info("Validating OVM event logs", "from", from, "to", to, "logs", len(logs))
	a, m, err := s.validateLogs(logs, from, to, s.doc.Genesis, endHash)
	if err != nil {
		return err
	}
	end, err = s.rpc.header(ctx, hexutil.EncodeUint64(to))
	if err != nil {
		return err
	}
	if end.Hash() != endHash {
		return errors.New("canonical batch changed (reorg); rebuild into a new file")
	}
	if err := s.confirm(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, v := range a {
		s.allowances[AllowanceKey(v.Owner, v.Spender)] = v
		s.doc.Allowances = append(s.doc.Allowances, v)
	}
	for _, address := range m {
		s.members[address] = struct{}{}
		s.doc.Members = append(s.doc.Members, address)
	}
	s.doc.Progress = Position{to, endHash}
	s.haveProgress = true
	s.dirty = true
	s.log.Info("Synchronized OVM events", "height", to, "allowances", len(s.allowances), "members", len(s.members))
	return nil
}

// validateLogs stages unique records in first-occurrence order. Maps only
// deduplicate; no checkpoint state changes until the entire batch is accepted.
func (s *synchronizer) validateLogs(logs []types.Log, from, to uint64, genesis, endHash common.Hash) ([]Allowance, []common.Address, error) {
	var a []Allowance
	var m []common.Address
	allowances := make(map[common.Hash]Allowance)
	members := make(map[common.Address]struct{})
	slices.SortFunc(logs, compareLogPosition)
	for i, l := range logs {
		if err := validateLog(l, from, to, genesis, endHash); err != nil {
			return nil, nil, err
		}
		if i > 0 {
			if err := validateLogSequence(logs[i-1], l); err != nil {
				return nil, nil, err
			}
		}
		from, to := common.BytesToAddress(l.Topics[1][12:]), common.BytesToAddress(l.Topics[2][12:])
		if l.Topics[0] == ApprovalTopic {
			added, err := s.addAllowance(allowances, from, to)
			if err != nil {
				return nil, nil, err
			}
			if added {
				a = append(a, Allowance{from, to})
			}
		} else if common.BytesToHash(l.Data) != (common.Hash{}) {
			if _, ok := s.members[from]; ok {
				continue
			}
			if _, ok := members[from]; ok {
				continue
			}
			members[from] = struct{}{}
			m = append(m, from)
		}
	}
	return a, m, nil
}

func compareLogPosition(a, b types.Log) int {
	if order := cmp.Compare(a.BlockNumber, b.BlockNumber); order != 0 {
		return order
	}
	return cmp.Compare(a.Index, b.Index)
}

// validateLogSequence checks adjacent records after sorting by block and log index.
func validateLogSequence(previous, current types.Log) error {
	if previous.BlockNumber != current.BlockNumber {
		return nil
	}
	if previous.BlockHash != current.BlockHash {
		return errors.New("conflicting RPC log block hashes")
	}
	if previous.Index == current.Index {
		return errors.New("duplicate RPC log position")
	}
	return nil
}

func validateLog(l types.Log, from, to uint64, genesis, endHash common.Hash) error {
	if l.BlockNumber < from || l.BlockNumber > to || l.BlockHash == (common.Hash{}) || l.Removed || l.TxHash == (common.Hash{}) {
		return errors.New("invalid RPC log position")
	}
	if (l.BlockNumber == 0 && l.BlockHash != genesis) || (l.BlockNumber == to && l.BlockHash != endHash) {
		return errors.New("invalid RPC log position")
	}
	if l.Address != Contract || len(l.Topics) != 3 || len(l.Data) != 32 {
		return errors.New("malformed OVM event")
	}
	if l.Topics[0] != TransferTopic && l.Topics[0] != ApprovalTopic {
		return errors.New("unexpected OVM event topic")
	}
	if !bytes.Equal(l.Topics[1][:12], make([]byte, 12)) || !bytes.Equal(l.Topics[2][:12], make([]byte, 12)) {
		return errors.New("malformed OVM event address")
	}
	return nil
}
func (s *synchronizer) flushDue() error {
	if time.Since(s.lastFlush) >= s.o.FlushInterval {
		return s.flush()
	}
	return nil
}
func (s *synchronizer) flush() error {
	if !s.dirty {
		return nil
	}
	s.log.Info("Persisting OVM events", "height", s.doc.Progress.BlockNumber)
	if err := s.save(s.o.Output, s.doc); err != nil {
		return fmt.Errorf("save checkpoint: %w", err)
	}
	s.dirty = false
	s.lastFlush = time.Now()
	s.log.Info("Persisted OVM events", "height", s.doc.Progress.BlockNumber)
	return nil
}

func (s *synchronizer) addAllowance(batch map[common.Hash]Allowance, from, to common.Address) (bool, error) {
	v := Allowance{from, to}
	key := AllowanceKey(from, to)
	if old, ok := s.allowances[key]; ok {
		if old != v {
			return false, errors.New("conflicting allowance")
		}
		return false, nil
	}
	if old, ok := batch[key]; ok {
		if old != v {
			return false, errors.New("conflicting batch allowance")
		}
		return false, nil
	}
	batch[key] = v
	return true, nil
}

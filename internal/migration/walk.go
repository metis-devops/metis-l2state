package migration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/metis-devops/metis-l2state/internal/storageword"
	"github.com/metis-devops/metis-l2state/statefile"
)

type accountJob struct {
	hash common.Hash
	// address is resolved with the leaf for a raw export only.
	address          common.Address
	original         *types.StateAccount
	converted, final *accountPatch
	memory           *memoryAccount
}
type accountDone struct {
	job                        accountJob
	converted, final           *types.StateAccount
	convertedSlots, finalSlots uint64
	hasConverted, hasFinal     bool
	ack                        chan error
}

// accountEvent is one element of an account's ordered output queue: a
// boundary record, a batch of storage words, or the account's completion or
// drain barrier. An interface holding a pointer keeps the element at two words.
type accountEvent interface{ queued() }

// accountRecord is an AccountStart or AccountEnd boundary. Queued records omit
// the public storage, code and footer fields.
type accountRecord struct {
	Kind         statefile.Kind
	Account      statefile.Account
	StorageRoot  common.Hash
	StorageCount uint64
}

func (r *accountRecord) fileRecord() statefile.Record {
	return statefile.Record{Kind: r.Kind, Account: r.Account, StorageRoot: r.StorageRoot, StorageCount: r.StorageCount}
}

// storageBatch carries consecutive storage words of one account through one
// queue element. A full batch is no larger than the single public record a
// word used to occupy, so the queue's byte bound is unchanged.
const storageBatchSize = 8

type storageBatch struct {
	count int
	slots [storageBatchSize]statefile.Storage
}

func (*accountRecord) queued() {}
func (*storageBatch) queued()  {}
func (*accountDone) queued()   {}

// accountOutput batches storage words in front of one account's queue. Every
// other event first flushes the pending words, preserving record order.
type accountOutput struct {
	emit  func(accountEvent) error
	batch *storageBatch
}

func (o *accountOutput) slot(k, v common.Hash) error {
	if o.batch == nil {
		o.batch = new(storageBatch)
	}
	b := o.batch
	b.slots[b.count] = statefile.Storage{Key: statefile.StorageKeyHash(k), Value: v}
	b.count++
	if b.count == storageBatchSize {
		return o.flush()
	}
	return nil
}

func (o *accountOutput) flush() error {
	b := o.batch
	if b == nil {
		return nil
	}
	o.batch = nil
	return o.emit(b)
}

func (o *accountOutput) send(e accountEvent) error {
	if err := o.flush(); err != nil {
		return err
	}
	return o.emit(e)
}

type accountStream struct {
	hash   common.Hash
	events chan accountEvent
	result chan error
	ack    chan error
}
type walkResult struct {
	sourceRoot, convertedRoot, finalRoot common.Hash
	convertedCounts, counts              statefile.Counts
	codes                                codeHashIndex
}

// Validation keeps only the source accumulator. Prepared output walks reuse its
// result. Without alloc, converted and final state share an accumulator.
type walkMode uint8

const (
	validateSource walkMode = iota
	convertState
	overlayState
)

// Source policy is independent of validation/output traversal stages.
type sourcePolicy uint8

const (
	ovmSource sourcePolicy = iota
	rawSource
)

// Preparation creates evidence only after a complete source validation walk.
// It belongs to one open, stopped source, selected head and validation policy.
type sourceValidation struct {
	policy sourcePolicy
	source *source
	head   head
}

type walkPlan struct {
	capture     *stateSnapshot
	policy      sourcePolicy
	mode        walkMode
	reuseSource bool
	consume     bool
}

func patchAccount(a *types.StateAccount, p *accountPatch) *types.StateAccount {
	a = copyAccount(a)
	if p == nil {
		return a
	}
	if p.Balance != nil {
		a.Balance.Set(p.Balance)
	}
	if p.Nonce != nil {
		a.Nonce = *p.Nonce
	}
	if p.Code != nil {
		a.CodeHash = crypto.Keccak256(*p.Code)
	}
	return a
}

// captureSource validates the OVM source before installing its snapshot.
func (s *source) captureSource(ctx context.Context, workers int, l limiter, capture *stateSnapshot) (walkResult, error) {
	if capture == nil {
		return walkResult{}, errors.New("missing snapshot capture")
	}
	return s.runWalk(ctx, workers, l, walkRequest{plan: walkPlan{mode: validateSource, policy: ovmSource, capture: capture}})
}

// writeMigration accepts only the prepared snapshot belonging to this source.
func (s *source) writeMigration(ctx context.Context, workers int, l limiter, x *indexes, alloc map[common.Hash]*accountPatch, write func(statefile.Record) error) (walkResult, error) {
	if err := ctx.Err(); err != nil {
		return walkResult{}, err
	}
	if x == nil || x.validation == nil || s.memory == nil {
		return walkResult{}, errors.New("migration output requires validated source snapshot")
	}
	if x.validation.source != s || x.validation.head != s.head || x.validation.policy != ovmSource {
		return walkResult{}, errors.New("source validation belongs to a different source, head or policy")
	}
	if !s.memory.outputMu.TryLock() {
		return walkResult{}, errors.New("migration output already in progress")
	}
	defer s.memory.outputMu.Unlock()
	if s.memory.phase != memoryFrozen {
		return walkResult{}, errors.New("migration output requires frozen converted state")
	}
	mode := convertState
	if len(alloc) != 0 {
		mode = overlayState
	}
	s.memory.phase = memoryDraining
	result, err := s.runWalk(ctx, workers, l, walkRequest{plan: walkPlan{mode: mode, policy: ovmSource, reuseSource: true, consume: true}, indexes: x, alloc: alloc, write: write})
	s.memory.accounts = stateTree[*memoryAccount]{}
	s.memory.phase = memoryConsumed
	if err != nil {
		s.memory.phase = memoryFailed
	}
	return result, err
}

// writeDump streams original state without conversion indexes or overlays.
func (s *source) writeDump(ctx context.Context, workers int, l limiter, write func(statefile.Record) error) (walkResult, error) {
	return s.runWalk(ctx, workers, l, walkRequest{plan: walkPlan{mode: convertState, policy: rawSource}, write: write})
}

type walkRequest struct {
	plan             walkPlan
	indexes          *indexes
	converted, alloc map[common.Hash]*accountPatch
	write            func(statefile.Record) error
}

func (s *source) validateWalk(r walkRequest, workers int, l limiter) error {
	p := r.plan
	if workers < 2 || workers > 16 || cap(l) != workers {
		return errors.New("invalid walk worker limits")
	}
	if err := validateWalkPolicy(p.policy, r.indexes, r.converted, r.alloc); err != nil {
		return err
	}
	if p.mode > overlayState {
		return errors.New("invalid walk mode")
	}
	if p.mode == validateSource {
		if r.write != nil || len(r.converted) != 0 || len(r.alloc) != 0 || p.reuseSource {
			return errors.New("source validation cannot write or apply patches")
		}
	} else if r.write == nil || (p.policy == ovmSource && r.indexes == nil) {
		return errors.New("output walk requires writer and migration indexes")
	}
	if p.mode != overlayState && len(r.alloc) != 0 {
		return errors.New("alloc requires overlay mode")
	}
	if p.capture != nil && (p.mode != validateSource || p.policy != ovmSource) {
		return errors.New("snapshot capture requires OVM source validation")
	}
	if p.policy == rawSource && (p.capture != nil || s.memory != nil) {
		return errors.New("dump requires original streaming source")
	}
	if p.reuseSource {
		if r.indexes == nil || r.indexes.validation == nil {
			return errors.New("missing source validation")
		}
		v := r.indexes.validation
		if v.source != s || v.head != s.head || v.policy != p.policy {
			return errors.New("source validation belongs to a different source, head or policy")
		}
	}
	return s.validateSnapshotUse(p)
}

// validateSnapshotUse checks a plan against the captured snapshot, if any.
func (s *source) validateSnapshotUse(p walkPlan) error {
	if s.memory == nil {
		if p.consume {
			return errors.New("consuming output requires a captured snapshot")
		}
		return nil
	}
	if s.memory.phase >= memoryDraining && !p.consume {
		return errors.New("memory state is being consumed or no longer available")
	}
	if !p.reuseSource {
		return errors.New("snapshot requires source validation")
	}
	return nil
}

// Admission follows source hash order, with at most 2*workers storage queues.
// Production entrypoints and test-only recomputation oracles share this scheduler.
func (s *source) runWalk(ctx context.Context, workers int, l limiter, request walkRequest) (walkResult, error) {
	if err := ctx.Err(); err != nil {
		return walkResult{}, err
	}
	if err := s.validateWalk(request, workers, l); err != nil {
		return walkResult{}, err
	}
	plan, x, converted, alloc, write := request.plan, request.indexes, request.converted, request.alloc, request.write
	capture := plan.capture
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failure := &runFailure{cancel: cancel}
	window := make(chan struct{}, 2*workers)
	queue := make(chan accountStream, 2*workers)
	producer := make(chan error, 1)
	var jobs sync.WaitGroup
	go s.produceAccounts(ctx, failure, l, x, converted, alloc, plan, window, queue, producer, &jobs)
	acc := newAccountAccumulator(plan, s.head.StateRoot)
	var ret error
	for stream := range queue {
		for e := range stream.events {
			if d, ok := e.(*accountDone); ok && d.ack != nil {
				d.ack <- ret
				continue
			}
			if ret != nil {
				continue
			}
			ret = acc.acceptEvent(e, capture, write)
			if ret != nil {
				ret = fmt.Errorf("account %s during %s: %w", stream.hash, plan.mode, ret)
			}
			failure.record(ret)
		}
		if err := <-stream.result; ret == nil && err != nil {
			ret = err
		}
		if stream.ack != nil {
			stream.ack <- ret
		}
		<-window
	}
	if err := <-producer; ret == nil && err != nil {
		ret = err
	}
	cancel()
	jobs.Wait()
	if failure.err != nil {
		return acc.result, failure.err
	}
	if ret != nil {
		return acc.result, ret
	}
	result := acc.finish()
	if result.sourceRoot != s.head.StateRoot {
		return result, fmt.Errorf("source state root mismatch: expected %s, actual %s", s.head.StateRoot, result.sourceRoot)
	}
	return result, nil
}

type accountAccumulator struct {
	mode                     walkMode
	source, converted, final *trie.StackTrie
	result                   walkResult
}

func newAccountAccumulator(plan walkPlan, sourceRoot common.Hash) *accountAccumulator {
	mode := plan.mode
	a := &accountAccumulator{mode: mode}
	if plan.reuseSource {
		a.result.sourceRoot = sourceRoot
	} else {
		a.source = trie.NewStackTrie(nil)
	}
	if mode != validateSource {
		// A dump applies no patch: its converted accounts are the validated
		// source accounts, so one accumulator serves both roots.
		a.converted = a.source
		if plan.policy != rawSource || a.source == nil {
			a.converted = trie.NewStackTrie(nil)
		}
		a.final = a.converted
		if mode == overlayState {
			a.final = trie.NewStackTrie(nil)
		}
	}
	return a
}

func (a *accountAccumulator) finish() walkResult {
	if a.source != nil {
		a.result.sourceRoot = a.source.Hash()
	}
	if a.mode != validateSource {
		a.result.convertedRoot = a.result.sourceRoot
		if a.converted != a.source {
			a.result.convertedRoot = a.converted.Hash()
		}
		a.result.finalRoot = a.result.convertedRoot
		if a.mode == convertState {
			a.result.counts = a.result.convertedCounts
		} else {
			a.result.finalRoot = a.final.Hash()
		}
	}
	return a.result
}

func (a *accountAccumulator) acceptEvent(e accountEvent, capture *stateSnapshot, write func(statefile.Record) error) error {
	switch e := e.(type) {
	case *storageBatch:
		if capture != nil {
			return capture.captureStorage(e)
		}
		for i := range e.count {
			if err := write(statefile.Record{Kind: statefile.StorageEntry, Storage: e.slots[i]}); err != nil {
				return err
			}
		}
		return nil
	case *accountRecord:
		if capture != nil {
			return errors.New("invalid snapshot record")
		}
		return write(e.fileRecord())
	case *accountDone:
		if capture != nil {
			if err := capture.captureAccount(e); err != nil {
				return err
			}
		}
		return a.accept(e)
	default:
		return errors.New("invalid account event")
	}
}

func (a *accountAccumulator) accept(d *accountDone) error {
	if a.source != nil && d.job.original != nil {
		if err := updateAccount(a.source, d.job.hash, d.job.original); err != nil {
			return err
		}
	}
	if a.mode == validateSource {
		return nil
	}
	r := &a.result
	// Overlay accounts can retain the same code in both stages. Register both
	// memberships together, while keeping their account/storage counts separate.
	sharedCode := a.mode == overlayState && d.hasConverted && d.hasFinal && bytes.Equal(d.converted.CodeHash, d.final.CodeHash)
	if d.hasConverted {
		if a.converted != a.source {
			if err := updateAccount(a.converted, d.job.hash, d.converted); err != nil {
				return err
			}
		}
		r.convertedCounts.Accounts++
		r.convertedCounts.StorageSlots += d.convertedSlots
		if !bytes.Equal(d.converted.CodeHash, types.EmptyCodeHash[:]) {
			use := convertedCode
			if a.mode == convertState || sharedCode {
				use |= finalCode
			}
			r.codes.Add(common.BytesToHash(d.converted.CodeHash), use)
		}
	}
	if a.mode == overlayState && d.hasFinal {
		if err := updateAccount(a.final, d.job.hash, d.final); err != nil {
			return err
		}
		r.counts.Accounts++
		r.counts.StorageSlots += d.finalSlots
		if !sharedCode && !bytes.Equal(d.final.CodeHash, types.EmptyCodeHash[:]) {
			r.codes.Add(common.BytesToHash(d.final.CodeHash), finalCode)
		}
	}
	return nil
}
func (s *source) accountJobs(ctx context.Context, l limiter, converted, alloc map[common.Hash]*accountPatch, plan walkPlan, fail func(error), submit func(accountJob) error, ack func() error) error {
	patchKeys := make(map[common.Hash]struct{})
	for h, p := range converted {
		if p.active() {
			patchKeys[h] = struct{}{}
		}
	}
	for h, p := range alloc {
		if p.active() {
			patchKeys[h] = struct{}{}
		}
	}
	keys := sortedHashes(patchKeys)
	offset := 0
	makeJob := func(leaf accountLeaf, owned *memoryAccount) error {
		h := leaf.hash
		return submit(accountJob{hash: h, address: leaf.address, original: leaf.account, converted: converted[h], final: alloc[h], memory: owned})
	}
	visit := func(leaf accountLeaf, owned *memoryAccount) error {
		for offset < len(keys) && bytes.Compare(keys[offset][:], leaf.hash[:]) < 0 {
			h := keys[offset]
			offset++
			if err := makeJob(accountLeaf{hash: h}, nil); err != nil {
				return err
			}
		}
		if offset < len(keys) && keys[offset] == leaf.hash {
			offset++
		}
		return makeJob(leaf, owned)
	}
	var err error
	if plan.consume {
		err = s.memory.accounts.Drain(func(h common.Hash, a *memoryAccount) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return visit(accountLeaf{hash: h, account: s.memory.account(a)}, a)
		}, ack)
	} else {
		err = s.eachAccount(ctx, l, plan, fail, func(leaf accountLeaf) error { return visit(leaf, nil) })
	}
	if err != nil {
		return err
	}
	for offset < len(keys) {
		h := keys[offset]
		offset++
		if err := makeJob(accountLeaf{hash: h}, nil); err != nil {
			return err
		}
	}
	return nil
}
func (s *source) validateAccountStorage(ctx context.Context, job accountJob, l limiter, capture bool, emit func(accountEvent) error) error {
	out := accountOutput{emit: emit}
	// An empty root has no leaf to read or hash.
	if job.original.Root != types.EmptyRootHash {
		stack := trie.NewStackTrie(nil)
		if err := s.storage(ctx, job.hash, job.original.Root, l, func(k, v common.Hash) error {
			if err := storageword.Update(stack, k, v); err != nil {
				return err
			}
			if capture {
				return out.slot(k, v)
			}
			return nil
		}); err != nil {
			return err
		}
		if root := stack.Hash(); root != job.original.Root {
			return fmt.Errorf("source storage root mismatch: expected %s, actual %s", job.original.Root, root)
		}
	}
	return out.send(&accountDone{job: job})
}

func (s *source) processAccount(ctx context.Context, job accountJob, l limiter, x *indexes, plan walkPlan, emit func(accountEvent) error) (retErr error) {
	defer func() {
		if retErr != nil {
			retErr = fmt.Errorf("account %s during %s: %w", job.hash, plan.mode, retErr)
		}
	}()
	mode := plan.mode
	if mode == validateSource {
		return s.validateAccountStorage(ctx, job, l, plan.capture != nil, emit)
	}
	original := job.original
	if original == nil {
		original = emptyAccount()
	}
	converted, final := stageAccounts(original, job, mode)
	d := &accountDone{job: job, converted: converted, final: final, hasConverted: job.original != nil || (job.converted != nil && job.converted.active())}
	d.hasFinal = d.hasConverted || (job.final != nil && job.final.active())
	out := accountOutput{emit: emit}
	if plan.policy == rawSource {
		if err := emitAddressStart(job.address, final, &out); err != nil {
			return err
		}
	} else if err := emitAccountStart(job, x, final, &out); err != nil {
		return err
	}
	var cp, fp map[common.Hash]common.Hash
	if job.converted != nil {
		cp = job.converted.Storage
	}
	if job.final != nil {
		fp = job.final.Storage
	}
	// An empty source root is its own proof: there is nothing to rebuild.
	sourceStack, convertedStack, finalStack := storageStacks(plan.reuseSource || original.Root == types.EmptyRootHash, len(cp) != 0, len(fp) != 0)
	finalMerge := newSlotMerger(fp, func(k, v common.Hash) error {
		if err := updateDistinct(finalStack, convertedStack, k, v); err != nil {
			return err
		}
		d.finalSlots++
		return out.slot(k, v)
	})
	convertedMerge := newSlotMerger(cp, func(k, v common.Hash) error {
		if err := updateDistinct(convertedStack, sourceStack, k, v); err != nil {
			return err
		}
		d.convertedSlots++
		return finalMerge.accept(k, v)
	})
	err := s.accountStorage(ctx, job, original.Root, l, plan, &out, func(k, v common.Hash) error {
		if err := updateDistinct(sourceStack, nil, k, v); err != nil {
			return err
		}
		return convertedMerge.accept(k, v)
	})
	if err != nil {
		return err
	}
	if err := convertedMerge.finish(); err != nil {
		return err
	}
	if err := finalMerge.finish(); err != nil {
		return err
	}
	if sourceStack != nil && sourceStack.Hash() != original.Root {
		return fmt.Errorf("source storage root mismatch: expected %s, actual %s", original.Root, sourceStack.Hash())
	}
	setStageRoots(original, converted, final, convertedStack, finalStack)
	if err := out.send(&accountRecord{Kind: statefile.AccountEnd, StorageRoot: final.Root, StorageCount: d.finalSlots}); err != nil {
		return err
	}
	return out.send(d)
}

// stageAccounts returns the converted and final accounts. A stage without a
// patch shares the previous stage's account: it has the same scalars and, once
// the source root is verified, the same storage root. Only a patched stage
// owns a copy, so the source account is never written.
func stageAccounts(original *types.StateAccount, job accountJob, mode walkMode) (converted, final *types.StateAccount) {
	converted = original
	if job.converted != nil {
		converted = patchAccount(original, job.converted)
	}
	final = converted
	if mode == overlayState && job.final != nil {
		final = patchAccount(converted, job.final)
	}
	return converted, final
}

// setStageRoots stores the storage root of every stage that owns its account.
func setStageRoots(original, converted, final *types.StateAccount, convertedStack, finalStack *trie.StackTrie) {
	if converted != original {
		converted.Root = storageRoot(convertedStack, original.Root)
	}
	if final != converted {
		final.Root = storageRoot(finalStack, converted.Root)
	}
}

// inlineEvents bounds the queue of an account that needs no source read: its
// two boundary records and its completion.
const inlineEvents = 3

// inlineAccount reports whether an account can be processed by the admitting
// goroutine: no pending code and no storage to read, patch or drain. Its
// address is already known, from the index or from its own leaf. Such an
// account never waits on a permit, a queue or a child.
func inlineAccount(job accountJob, loaded *codeLoad) bool {
	if loaded != nil {
		return false
	}
	if job.original != nil && job.original.Root != types.EmptyRootHash {
		return false
	}
	// A validated empty root has no memory storage. Do not rely on it: storage
	// that exists anyway must reach Writer through a worker, not block here.
	if job.memory != nil && job.memory.storage.Len() != 0 {
		return false
	}
	return (job.converted == nil || len(job.converted.Storage) == 0) && (job.final == nil || len(job.final.Storage) == 0)
}

func (s *source) produceAccounts(ctx context.Context, failure *runFailure, l limiter, x *indexes, converted, alloc map[common.Hash]*accountPatch, plan walkPlan, window chan struct{}, queue chan accountStream, producer chan error, jobs *sync.WaitGroup) {
	defer close(queue)
	var loader *codeLoader
	if !plan.reuseSource {
		store := newCodeStore(s.codeCache == CodeCacheMemory)
		if plan.capture != nil {
			store = plan.capture.codeStore
		}
		s.codes = store
		loader = newCodeLoader(ctx, s, store, l, failure, jobs)
		defer close(loader.queue)
	}
	var lastAck <-chan error
	// A failed range reader stops the whole walk at once, also while admission
	// waits for the window.
	err := s.accountJobs(ctx, l, converted, alloc, plan, failure.record, func(job accountJob) error {
		select {
		case window <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		var loaded *codeLoad
		if loader != nil && job.original != nil {
			var err error
			loaded, err = loader.submit(ctx, common.BytesToHash(job.original.CodeHash))
			if err != nil {
				return err
			}
		}
		stream := s.openStream(ctx, failure, l, x, plan, job, loaded, jobs)
		if stream.ack != nil {
			lastAck = stream.ack
		}
		select {
		case queue <- stream:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}, func() error { return waitOutput(ctx, lastAck) })
	failure.record(err)
	producer <- err
}

// openStream creates one account's bounded queue and starts its worker. An
// account that cannot wait runs on the admitting goroutine instead.
func (s *source) openStream(ctx context.Context, failure *runFailure, l limiter, x *indexes, plan walkPlan, job accountJob, loaded *codeLoad, jobs *sync.WaitGroup) accountStream {
	inline := inlineAccount(job, loaded)
	ahead := streamAhead
	if inline {
		ahead = inlineEvents
	}
	stream := accountStream{hash: job.hash, events: make(chan accountEvent, ahead), result: make(chan error, 1)}
	if plan.consume {
		stream.ack = make(chan error, 1)
	}
	process := func() {
		defer close(stream.events)
		err := s.processAccount(ctx, job, l, x, plan, func(e accountEvent) error {
			if _, done := e.(*accountDone); done {
				if err := loaded.wait(ctx); err != nil {
					return err
				}
			}
			select {
			case stream.events <- e:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		failure.record(err)
		stream.result <- err
	}
	if inline {
		process()
	} else {
		jobs.Go(process)
	}
	return stream
}

func emitAccountStart(job accountJob, x *indexes, final *types.StateAccount, out *accountOutput) error {
	a, ok := x.addresses[job.hash]
	if !ok && job.original == nil {
		if job.converted != nil {
			a, ok = job.converted.Address, true
		} else if job.final != nil {
			a, ok = job.final.Address, true
		}
	}
	if !ok {
		return fmt.Errorf("missing account address preimage %s", job.hash)
	}
	return emitAddressStart(a, final, out)
}

func emitAddressStart(address common.Address, final *types.StateAccount, out *accountOutput) error {
	return out.send(&accountRecord{Kind: statefile.AccountStart, Account: statefile.Account{Address: address, CodeHash: common.BytesToHash(final.CodeHash), Balance: final.Balance.ToBig(), Nonce: final.Nonce}})
}

// Nil stacks reuse previously validated roots. Changed stages still compute
// their own roots; Writer independently hashes every final storage record.
func storageStacks(reuseSource, convertedChanged, finalChanged bool) (source, converted, final *trie.StackTrie) {
	if !reuseSource {
		source = trie.NewStackTrie(nil)
	}
	converted = source
	if convertedChanged {
		converted = trie.NewStackTrie(nil)
	}
	final = converted
	if finalChanged {
		final = trie.NewStackTrie(nil)
	}
	return
}
func storageRoot(t *trie.StackTrie, validated common.Hash) common.Hash {
	if t == nil {
		return validated
	}
	return t.Hash()
}
func updateDistinct(t, previous *trie.StackTrie, k, v common.Hash) error {
	if t == nil || t == previous {
		return nil
	}
	return storageword.Update(t, k, v)
}

func validateWalkPolicy(policy sourcePolicy, x *indexes, converted, alloc map[common.Hash]*accountPatch) error {
	if policy != ovmSource && policy != rawSource {
		return errors.New("invalid source policy")
	}
	if policy == rawSource && (len(converted) != 0 || len(alloc) != 0) {
		return errors.New("dump cannot apply patches")
	}
	if x != nil && x.validation != nil && x.validation.policy != policy {
		return errors.New("source validation belongs to a different policy")
	}

	return nil
}

// Frozen snapshots bypass source trie reads and account RLP decoding. The
// original streaming path remains for dump and independent migration oracles.
func (s *source) eachAccount(ctx context.Context, l limiter, plan walkPlan, fail func(error), visit func(accountLeaf) error) error {
	if s.memory != nil {
		if !plan.reuseSource {
			return errors.New("snapshot requires source validation")
		}
		return s.memory.accounts.Visit(func(h common.Hash, a *memoryAccount) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return visit(accountLeaf{hash: h, account: s.memory.account(a)})
		})
	}
	decode := decodeAccountLeaf
	if plan.policy == rawSource {
		decode = s.rawAccountLeaf(plan.mode)
	}
	return walkLeavesReporting(ctx, s, trie.StateTrieID(s.head.StateRoot), 0, l, decode, func(v accountLeaf) error {
		if plan.policy == ovmSource && !v.account.Balance.IsZero() {
			return fmt.Errorf("account %s: OVM conversion requires zero source native balances", v.hash)
		}
		return visit(v)
	}, fail)
}

func (m walkMode) String() string {
	switch m {
	case validateSource:
		return "source validation"
	case convertState:
		return "state output"
	case overlayState:
		return "overlay output"
	default:
		return "invalid stage"
	}
}

// A consuming worker owns its account directly; it never looks up a tree being
// drained by the scheduler. A leaf's barrier follows every resulting output
// record, so a slow or failed Writer cannot release unacknowledged storage.
func (s *source) accountStorage(ctx context.Context, job accountJob, root common.Hash, l limiter, plan walkPlan, out *accountOutput, visit func(common.Hash, common.Hash) error) error {
	if !plan.consume {
		return s.storage(ctx, job.hash, root, l, visit)
	}
	if job.memory == nil {
		return nil
	} // alloc-only account
	if job.memory.storageRoot() != root {
		return errors.New("consumed storage identity mismatch")
	}
	return job.memory.storage.Drain(func(k, v common.Hash) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return visit(k, v)
	}, func() error {
		ack := make(chan error, 1)
		if err := out.send(&accountDone{ack: ack}); err != nil {
			return err
		}
		return waitOutput(ctx, ack)
	})
}
func waitOutput(ctx context.Context, ack <-chan error) error {
	select {
	case err := <-ack:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

package migration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

// A trie of at most storageThreshold leaves is read by one sequential probe.
const storageThreshold = 1024
const streamAhead = 64

// Amortize permit handoffs while keeping producer lookahead fixed. Every
// permit is released before a batch is sent to a bounded queue.
const iteratorReadBatch = 32

// Larger tries continue behind the probe as consecutive key ranges. A producer
// reads rangeBatch leaves per permit and buffers at most rangeAhead of them;
// ranges are sized for rangeTarget leaves, so a typical range is complete
// before the ordered consumer reaches it. The gap between the two absorbs the
// spread of uniformly hashed keys.
const (
	rangeBatch  = 64
	rangeAhead  = 512
	rangeTarget = 384
)

// maxLeafValue bounds an account RLP; storage words are shorter.
const maxLeafValue = 110

type limiter chan struct{}

func (l limiter) run(ctx context.Context, f func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-l }()
	return f()
}

// leafDecoder turns one leaf into an owned value while its reader still holds
// a permit, so decoding runs on the reading goroutines.
type leafDecoder[T any] func(key common.Hash, value []byte) (T, error)

type storageLeaf struct{ key, value common.Hash }

func decodeStorageLeaf(key common.Hash, value []byte) (storageLeaf, error) {
	v, err := decodeSlot(value)
	return storageLeaf{key, v}, err
}

// accountLeaf carries a decoded account. A raw export also resolves its
// address while the leaf's reader still holds a permit.
type accountLeaf struct {
	hash    common.Hash
	account *types.StateAccount
	address common.Address
}

func decodeAccountLeaf(key common.Hash, value []byte) (accountLeaf, error) {
	a, err := decodeAccount(value)
	if err != nil {
		return accountLeaf{}, fmt.Errorf("account %s: decode source: %w", key, err)
	}
	return accountLeaf{hash: key, account: a}, nil
}

func nextLeaf[T any](it *trie.Iterator, decode leafDecoder[T]) (v T, ok bool, err error) {
	if !it.Next() {
		return v, false, it.Err
	}
	if len(it.Key) != common.HashLength || len(it.Value) > maxLeafValue {
		return v, false, errors.New("invalid trie leaf framing")
	}
	v, err = decode(common.Hash(it.Key), it.Value)
	return v, err == nil, err
}

// walkLeaves visits every leaf of one trie in key order. The limiter is NEVER
// held while visiting, sending to a queue or joining producers.
//
// One permit covers the probe of the first storageThreshold+1 leaves. A trie
// that ends inside the probe starts no goroutine. Otherwise the probed leaves
// are visited as they are, and the walk resumes behind the last probed key.
func walkLeaves[T any](ctx context.Context, s *source, id *trie.ID, seed uint64, l limiter, decode leafDecoder[T], visit func(T) error) error {
	return walkLeavesReporting(ctx, s, id, seed, l, decode, visit, nil)
}

// walkLeavesReporting also hands the first failure of the range walk to report
// when it happens. A range can fail while the consumer is inside visit; a
// caller whose visitor waits on other work learns of the failure through
// report instead of after that wait.
func walkLeavesReporting[T any](ctx context.Context, s *source, id *trie.ID, seed uint64, l limiter, decode leafDecoder[T], visit func(T) error, report func(error)) error {
	var head []T
	var last common.Hash
	ended := false
	err := l.run(ctx, func() error {
		it, err := s.view(seed).iterator(id, nil, nil)
		if err != nil {
			return err
		}
		for len(head) <= storageThreshold {
			if err := ctx.Err(); err != nil {
				return err
			}
			v, ok, err := nextLeaf(it, decode)
			if err != nil {
				return err
			}
			if !ok {
				ended = true
				return nil
			}
			head = append(head, v)
			last = common.Hash(it.Key)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := range head {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(head[i]); err != nil {
			return err
		}
	}
	// A visitor may cancel the walk and still return nil.
	if err := ctx.Err(); err != nil || ended {
		return err
	}
	plan, more := newRangePlan(last, uint64(len(head)))
	if !more {
		return nil
	}
	head = nil
	return walkRanges(ctx, s, id, seed, l, plan, decode, visit, report)
}

// newRangeQueue holds every batch of a full range except the one its producer
// has in hand: together at most rangeAhead leaves.
func newRangeQueue[T any]() chan []T { return make(chan []T, rangeAhead/rangeBatch-1) }

// keyRange is one admitted range. Its producer closes out, then reports.
type keyRange[T any] struct {
	end    uint256.Int
	final  bool
	width  uint256.Int
	out    chan []T
	result chan rangeResult
}

type rangeResult struct {
	leaves uint64
	err    error
}

// walkRanges keeps a window of 2*workers consecutive ranges admitted and
// consumes them in key order. Every range owns one producer and one bounded
// queue, so ranges behind the consumed one are read while it is drained. A
// range holding more than rangeAhead leaves blocks its producer, without a
// permit, until the consumer reaches it.
func walkRanges[T any](ctx context.Context, s *source, id *trie.ID, seed uint64, l limiter, plan *rangePlan, decode leafDecoder[T], visit func(T) error, report func(error)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failure := &runFailure{}
	failure.cancel = func() {
		// The winning error is already stored. Report it first, so the caller
		// knows the failure before the local cancellation shows any effect.
		if report != nil {
			report(failure.err)
		}
		cancel()
	}
	var wg sync.WaitGroup
	window := make(chan *keyRange[T], 2*cap(l))
	admitted := uint64(0)
	admit := func() {
		for len(window) < cap(window) {
			start, end, ok := plan.next()
			if !ok {
				return
			}
			r := &keyRange[T]{end: plan.cursor, final: end == nil, width: plan.width, out: newRangeQueue[T](), result: make(chan rangeResult, 1)}
			admitted++
			v := s.view(seed + admitted)
			wg.Go(func() {
				leaves, err := produceRange(ctx, v, id, l, start, end, decode, r.out)
				failure.record(err)
				close(r.out)
				r.result <- rangeResult{leaves, err}
			})
			window <- r
		}
	}
	admit()
	var ret error
	for len(window) != 0 {
		r := <-window
		for batch := range r.out {
			for i := range batch {
				// Buffered leaves are not visited once the walk is canceled.
				if ret == nil {
					if ret = ctx.Err(); ret == nil {
						ret = visit(batch[i])
					}
					failure.record(ret)
				}
			}
		}
		result := <-r.result
		if ret == nil && result.err != nil {
			ret = result.err
		}
		// A canceled walk admits no further range, even behind empty ones.
		if ret == nil {
			ret = ctx.Err()
		}
		if ret == nil {
			plan.consumed(r.end, r.final, r.width, result.leaves)
			admit()
		}
	}
	wg.Wait()
	if failure.err != nil {
		return failure.err
	}
	return ctx.Err()
}

// produceRange reads one key range. The first permit also covers the seek.
func produceRange[T any](ctx context.Context, v sourceView, id *trie.ID, l limiter, start, end []byte, decode leafDecoder[T], out chan<- []T) (uint64, error) {
	var it *trie.Iterator
	leaves := uint64(0)
	for {
		var batch []T
		ended := false
		err := l.run(ctx, func() (err error) {
			if it == nil {
				if it, err = v.iterator(id, start, end); err != nil {
					return err
				}
			}
			batch, ended, err = readLeaves(ctx, it, decode)
			return err
		})
		if err != nil {
			return leaves, err
		}
		if len(batch) != 0 {
			select {
			case out <- batch:
				leaves += uint64(len(batch))
			case <-ctx.Done():
				return leaves, ctx.Err()
			}
		}
		if ended {
			return leaves, nil
		}
	}
}

// readLeaves reads at most rangeBatch leaves; ended reports the range's end.
func readLeaves[T any](ctx context.Context, it *trie.Iterator, decode leafDecoder[T]) (batch []T, ended bool, err error) {
	for len(batch) < rangeBatch {
		if err := ctx.Err(); err != nil {
			return batch, false, err
		}
		leaf, ok, err := nextLeaf(it, decode)
		if err != nil {
			return batch, false, err
		}
		if !ok {
			return batch, true, nil
		}
		if batch == nil {
			batch = make([]T, 0, rangeBatch)
		}
		batch = append(batch, leaf)
	}
	return batch, false, nil
}

// rangePlan sizes consecutive ranges from the leaf density consumed so far.
// Sizing decides only how much of a range fits its queue; it cannot change
// which leaves are visited or their order.
type rangePlan struct {
	cursor uint256.Int // first key no range covers yet
	width  uint256.Int // width of the range most recently planned
	done   bool        // the final, open-ended range has been planned

	boundary   uint256.Int // keys below it are consumed
	leaves     uint64      // leaves consumed below boundary
	lastWidth  uint256.Int // most recently consumed range
	lastLeaves uint64
	empty      uint // consecutive consumed ranges without a leaf
}

// newRangePlan resumes behind the probe, which found leaves keys up to last.
func newRangePlan(last common.Hash, leaves uint64) (*rangePlan, bool) {
	p := &rangePlan{leaves: leaves}
	p.cursor.SetBytes32(last[:])
	if _, overflow := p.cursor.AddOverflow(&p.cursor, uint256.NewInt(1)); overflow {
		return nil, false
	}
	p.boundary = p.cursor
	return p, true
}

// next plans the range starting at the cursor. A nil end is open.
func (p *rangePlan) next() (start, end []byte, ok bool) {
	if p.done {
		return nil, nil, false
	}
	from := p.cursor.Bytes32()
	p.width = p.plannedWidth()
	if _, overflow := p.cursor.AddOverflow(&p.cursor, &p.width); overflow {
		p.done = true
		return from[:], nil, true
	}
	to := p.cursor.Bytes32()
	return from[:], to[:], true
}

// plannedWidth targets rangeTarget leaves at the denser of the overall and
// the most recent density, so a locally dense region narrows the next ranges
// at once. Consecutive empty ranges double it, which crosses empty key space
// in logarithmically many ranges.
func (p *rangePlan) plannedWidth() uint256.Int {
	target := uint256.NewInt(rangeTarget)
	var width uint256.Int
	if _, overflow := width.MulDivOverflow(&p.boundary, target, uint256.NewInt(max(p.leaves, 1))); overflow {
		width.SetAllOne()
	}
	if p.lastLeaves != 0 {
		var recent uint256.Int
		if _, overflow := recent.MulDivOverflow(&p.lastWidth, target, uint256.NewInt(p.lastLeaves)); !overflow && recent.Lt(&width) {
			width = recent
		}
	}
	if shift := min(p.empty, 255); shift != 0 {
		if width.BitLen()+int(shift) > 256 {
			width.SetAllOne()
		} else {
			width.Lsh(&width, shift)
		}
	}
	if width.IsZero() {
		width.SetOne()
	}
	return width
}

func (p *rangePlan) consumed(end uint256.Int, final bool, width uint256.Int, leaves uint64) {
	if final {
		return
	}
	p.boundary = end
	p.leaves += leaves
	p.lastWidth, p.lastLeaves = width, leaves
	if leaves == 0 {
		p.empty++
	} else {
		p.empty = 0
	}
}

func (s *source) storage(ctx context.Context, owner, root common.Hash, l limiter, visit func(common.Hash, common.Hash) error) error {
	if root == types.EmptyRootHash {
		return nil
	}
	if s.memory != nil {
		return s.memory.storage(ctx, owner, root, visit)
	}
	id := trie.StorageTrieID(s.head.StateRoot, owner, root)
	return walkLeaves(ctx, s, id, viewSeed(owner), l, decodeStorageLeaf, func(v storageLeaf) error { return visit(v.key, v.value) })
}

func sortedHashes[V any](m map[common.Hash]V) []common.Hash {
	keys := make([]common.Hash, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b common.Hash) int { return bytes.Compare(a[:], b[:]) })
	return keys
}

// mergeSlots overlays sorted patches without retaining the source storage.
type slotMerger struct {
	keys   []common.Hash
	patch  map[common.Hash]common.Hash
	offset int
	emit   func(common.Hash, common.Hash) error
}

func newSlotMerger(p map[common.Hash]common.Hash, emit func(common.Hash, common.Hash) error) *slotMerger {
	return &slotMerger{keys: sortedHashes(p), patch: p, emit: emit}
}
func (m *slotMerger) put(k, v common.Hash) error {
	if v == (common.Hash{}) {
		return nil
	}
	return m.emit(k, v)
}
func (m *slotMerger) accept(k, v common.Hash) error {
	for m.offset < len(m.keys) && bytes.Compare(m.keys[m.offset][:], k[:]) < 0 {
		key := m.keys[m.offset]
		m.offset++
		if err := m.put(key, m.patch[key]); err != nil {
			return err
		}
	}
	if m.offset < len(m.keys) && m.keys[m.offset] == k {
		v = m.patch[k]
		m.offset++
	}
	return m.put(k, v)
}
func (m *slotMerger) finish() error {
	for m.offset < len(m.keys) {
		k := m.keys[m.offset]
		m.offset++
		if err := m.put(k, m.patch[k]); err != nil {
			return err
		}
	}
	return nil
}
func updateAccount(t *trie.StackTrie, hash common.Hash, a *types.StateAccount) error {
	b, err := rlp.EncodeToBytes(a)
	if err != nil {
		return err
	}
	if err := t.Update(hash[:], b); err != nil {
		return fmt.Errorf("rebuild account: %w", err)
	}
	return nil
}

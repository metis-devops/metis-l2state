package migration

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/metis-devops/metis-l2state/internal/ovmevents"
	"github.com/metis-devops/metis-l2state/statefile"
)

// preimageKeyPrefix is the legacy database namespace for Keccak preimages.
const preimageKeyPrefix = "secure-key-"

var ovmAddress = common.HexToAddress("0xDeadDeAddeAddEAddeadDEaDDEAdDeaDDeAD0000")
var ovmHash = crypto.Keccak256Hash(ovmAddress[:])

type indexes struct {
	// addresses resolves hashed account trie keys to known address preimages.
	addresses map[common.Hash]common.Address
	// balances maps hashed OVM_ETH balance storage keys to their owners, not values.
	balances map[common.Hash]common.Address
	// allowances contains already-hashed storage keys from validated event relationships.
	allowances map[common.Hash]struct{}
	// members contains nonzero Transfer senders; contract members retain ERC20 balances.
	members map[common.Address]struct{}
	// metadata records index provenance and export inputs for the statefile header.
	metadata statefile.Metadata
	// validation binds completed source validation to its source, head and export policy.
	validation *sourceValidation
}

func newIndexes() *indexes {
	return &indexes{addresses: make(map[common.Hash]common.Address), balances: make(map[common.Hash]common.Address), allowances: make(map[common.Hash]struct{}), members: make(map[common.Address]struct{})}
}

// balanceKey is the hashed trie key of balances[a] at mapping slot 0.
func balanceKey(a common.Address) common.Hash {
	var word [64]byte
	copy(word[12:32], a[:])
	slot := crypto.Keccak256Hash(word[:])
	return crypto.Keccak256Hash(slot[:])
}
func allowanceKey(owner, spender common.Address) common.Hash {
	return ovmevents.AllowanceKey(owner, spender)
}
func (x *indexes) addAddress(a common.Address) error {
	return x.addKnownAddress(crypto.Keccak256Hash(a[:]), a)
}

// addressEvidence is one address with its account key and balance slot key.
type addressEvidence struct {
	hash, balance common.Hash
	address       common.Address
}

// h must already be verified as keccak(a).
func (x *indexes) addKnownAddress(h common.Hash, a common.Address) error {
	if old, ok := x.addresses[h]; ok {
		if old != a {
			return errors.New("ambiguous account preimage")
		}
		return nil
	}
	return x.addEvidence(addressEvidence{hash: h, balance: balanceKey(a), address: a})
}

// addEvidence establishes both maps together or neither. Repeated
// relationships are accepted without publishing anything new.
func (x *indexes) addEvidence(e addressEvidence) error {
	if old, ok := x.addresses[e.hash]; ok {
		if old != e.address {
			return errors.New("ambiguous account preimage")
		}
		return nil
	}
	if old, ok := x.balances[e.balance]; ok && old != e.address {
		return errors.New("ambiguous balance ownership")
	}
	x.addresses[e.hash] = e.address
	x.balances[e.balance] = e.address
	return nil
}
func (s *source) loadIndexes(ctx context.Context, l limiter, events *ovmevents.Validated) (*indexes, error) {
	genesis, progress, digest, err := events.Identity()
	if err != nil {
		return nil, err
	}
	if progress.BlockNumber != s.head.BlockNumber || progress.BlockHash != s.head.BlockHash {
		return nil, errors.New("events progress does not match LastBlock")
	}
	x := newIndexes()
	x.metadata = statefile.Metadata{IndexVersion: 1, Genesis: genesis, IndexHeadNumber: s.head.BlockNumber, IndexHeadHash: s.head.BlockHash, IndexDigest: digest}
	if err := s.confirmGenesis(genesis); err != nil {
		return nil, err
	}
	if err := events.Visit(ctx, x.addAllowance, x.addMember); err != nil {
		return nil, err
	}
	if err := scanRecords(ctx, s, l, []byte(preimageKeyPrefix), inspectPreimage, x.addEvidence); err != nil {
		return nil, err
	}
	if err := x.addAddress(ovmAddress); err != nil {
		return nil, err
	}
	return x, nil
}

// recordShards splits a key namespace by the first nibble behind its prefix.
const recordShards = 16

// scanRecords reads every record under prefix. One goroutine per shard
// inspects its records while holding a permit; the caller's goroutine alone
// collects the accepted values, in bounded batches and in no particular order.
// No shard holds a permit while its batch waits for the collector.
func scanRecords[T any](ctx context.Context, s *source, l limiter, prefix []byte, inspect func(key, value []byte) (T, bool, error), collect func(T) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failure := &runFailure{cancel: cancel}
	out := make(chan []T, recordShards)
	var wg sync.WaitGroup
	for shard := range recordShards {
		wg.Go(func() {
			failure.record(scanShard(ctx, s.view(uint64(shard)), l, prefix, byte(shard), inspect, out))
		})
	}
	go func() {
		wg.Wait()
		close(out)
	}()
	stopped := false
	for batch := range out {
		for i := range batch {
			if stopped {
				break
			}
			err := ctx.Err()
			if err == nil {
				err = collect(batch[i])
			}
			if err != nil {
				failure.record(err)
				stopped = true
			}
		}
	}
	err := failure.err
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("node index %q: %w", prefix, err)
	}
	return nil
}

// scanShard owns one iterator. The shard of a key shorter than the prefix plus
// one byte is zero, so a malformed short key is still inspected exactly once.
func scanShard[T any](ctx context.Context, v sourceView, l limiter, prefix []byte, shard byte, inspect func(key, value []byte) (T, bool, error), out chan<- []T) error {
	var start []byte
	if shard != 0 {
		start = []byte{shard << 4}
	}
	// Opening an iterator can open tables, so it waits for the first permit.
	var it ethdb.Iterator
	defer func() {
		if it != nil {
			it.Release()
		}
	}()
	for {
		var batch []T
		more := true
		err := l.run(ctx, func() (err error) {
			if it == nil {
				it = v.db.NewIterator(prefix, start)
			}
			batch, more, err = readRecords(ctx, it, len(prefix), shard, inspect)
			return err
		})
		if err != nil {
			return err
		}
		if len(batch) != 0 {
			select {
			case out <- batch:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if !more {
			return it.Error()
		}
	}
}

// readRecords inspects at most iteratorReadBatch records of one shard; more
// reports whether the shard continues behind them.
func readRecords[T any](ctx context.Context, it ethdb.Iterator, prefix int, shard byte, inspect func(key, value []byte) (T, bool, error)) (batch []T, more bool, err error) {
	for range iteratorReadBatch {
		if err := ctx.Err(); err != nil {
			return batch, false, err
		}
		if !it.Next() {
			return batch, false, it.Error()
		}
		key := it.Key()
		if recordShard(key, prefix) != shard {
			return batch, false, nil
		}
		item, ok, err := inspect(key, it.Value())
		if err != nil {
			return batch, false, err
		}
		if ok {
			batch = append(batch, item)
		}
	}
	return batch, true, nil
}

func recordShard(key []byte, prefix int) byte {
	if len(key) <= prefix {
		return 0
	}
	return key[prefix] >> 4
}

func preimageHash(k, v []byte) (common.Hash, error) {
	if len(k) != len(preimageKeyPrefix)+common.HashLength {
		return common.Hash{}, errors.New("invalid preimage key")
	}
	h := crypto.Keccak256Hash(v)
	if h != common.BytesToHash(k[len(preimageKeyPrefix):]) {
		return common.Hash{}, errors.New("invalid preimage hash")
	}
	return h, nil
}

// inspectPreimage verifies every record and accepts the 20-byte addresses.
func inspectPreimage(k, v []byte) (addressEvidence, bool, error) {
	h, err := preimageHash(k, v)
	if err != nil || len(v) != common.AddressLength {
		return addressEvidence{}, false, err
	}
	a := common.Address(v)
	return addressEvidence{hash: h, balance: balanceKey(a), address: a}, true, nil
}

// addAllowance consumes only records delivered by Validated.Visit.
func (x *indexes) addAllowance(a ovmevents.Allowance) error {
	x.allowances[allowanceKey(a.Owner, a.Spender)] = struct{}{}
	if err := x.addAddress(a.Owner); err != nil {
		return err
	}
	if err := x.addAddress(a.Spender); err != nil {
		return err
	}
	x.metadata.AllowanceCount++
	return nil
}

// addMember consumes only records delivered by Validated.Visit.
func (x *indexes) addMember(address common.Address) error {
	x.members[address] = struct{}{}
	if err := x.addAddress(address); err != nil {
		return err
	}
	x.metadata.MemberCount++
	return nil
}

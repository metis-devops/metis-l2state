package migration

// This pre-map conversion is retained only as a byte-parity test oracle.
import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/metis-devops/metis-l2state/statefile"
	"math/big"
	"testing"
)

func (s *source) convertLegacy(ctx context.Context, x *indexes, in *inputs, workers int, l limiter) (map[common.Hash]*accountPatch, statefile.Conversion, error) {
	patches := make(map[common.Hash]*accountPatch)
	var evidence statefile.Conversion
	r := accountReader{s: s}
	ovm, err := r.get(ovmHash)
	if err != nil {
		return nil, evidence, err
	}
	if bytes.Equal(ovm.CodeHash, types.EmptyCodeHash[:]) {
		return nil, evidence, errors.New("OVM_ETH has no code")
	}
	if err := s.validateRetain(ctx, x, in, &r); err != nil {
		return nil, evidence, err
	}
	metadata, err := s.metadataSlots(ctx, ovm.Root)
	if err != nil {
		return nil, evidence, err
	}
	supplyWord, err := s.storageValue(ovmHash, ovm.Root, common.HexToHash("0x02"))
	if err != nil {
		return nil, evidence, err
	}
	supply := new(uint256.Int).SetBytes(supplyWord[:])
	jobs, err := s.balanceJobs(ctx, x, ovm.Root, metadata, l)
	if err != nil {
		return nil, evidence, err
	}
	keys := sortedHashes(jobs)
	if err := s.classifyBalances(ctx, x, in, jobs, keys, workers, l); err != nil {
		return nil, evidence, err
	}
	total, migrated, remaining, self := new(uint256.Int), new(uint256.Int), new(uint256.Int), new(uint256.Int)
	storage := make(map[common.Hash]common.Hash)
	for _, h := range keys {
		if err := ctx.Err(); err != nil {
			return nil, evidence, err
		}
		j := jobs[h]
		if _, overflow := total.AddOverflow(total, &j.value); overflow {
			return nil, evidence, errors.New("balance sum overflows uint256")
		}
		if j.address == ovmAddress {
			self.Set(&j.value)
			remaining.Add(remaining, &j.value)
			continue
		}
		if j.contract && j.retain {
			remaining.Add(remaining, &j.value)
			evidence.RetainedContracts++
			continue
		}
		if j.contract {
			evidence.ConvertedContracts++
		} else {
			evidence.EOAs++
		}
		migrated.Add(migrated, &j.value)
		patches[h] = &accountPatch{Address: j.address, Balance: new(uint256.Int).Set(&j.value)}
		storage[j.slot] = common.Hash{}
	}
	if in.audit == nil {
		if !total.Eq(supply) {
			return nil, evidence, fmt.Errorf("OVM totalSupply mismatch: balances %s supply %s", total, supply)
		}
	} else {
		if err := in.audit.matchAccounting(s.head.BlockNumber, common.BytesToHash(ovm.CodeHash), uint64(len(jobs)), total, supply); err != nil {
			return nil, evidence, err
		}
		evidence.AuditHeight = in.audit.Identity.To
		evidence.AuditHash = in.audit.Identity.ToHash
	}
	if !new(uint256.Int).Add(migrated, remaining).Eq(total) {
		return nil, evidence, errors.New("conversion conservation mismatch")
	}
	supplySlot := common.HexToHash("0x02")
	storage[crypto.Keccak256Hash(supplySlot[:])] = common.Hash(remaining.Bytes32())
	runtime := in.runtime
	patches[ovmHash] = &accountPatch{Address: ovmAddress, Balance: remaining, Code: &runtime, Storage: storage}
	evidence.OriginalSupply = supply.Dec()
	evidence.BalanceSum = total.Dec()
	evidence.MigratedNative = migrated.Dec()
	evidence.RemainingSupply = remaining.Dec()
	evidence.SelfBalance = self.Dec()
	return patches, evidence, nil
}

// Holder classification covers every holder across chunk and worker
// boundaries, and stops on cancellation without holding a permit.
func TestClassifyMemoryChunksAndCancellation(t *testing.T) {
	const holders = 3*classifyChunk + 17
	m := newStateSnapshot()
	code := common.HexToHash("0xc0de")
	x, in := newIndexes(), &inputs{retain: map[common.Address]struct{}{}}
	jobs := make(map[common.Hash]*balanceJob, holders)
	keys := make([]common.Hash, 0, holders)
	for n := range holders {
		key := treeKey(n)
		address := common.BigToAddress(new(big.Int).SetInt64(int64(n + 1)))
		jobs[key] = &balanceJob{address: address}
		keys = append(keys, key)
		switch n % 4 {
		case 0: // holder without an account
		case 1:
			must(t, m.accounts.Append(key, &memoryAccount{}))
		case 2:
			must(t, m.accounts.Append(key, &memoryAccount{code: &code}))
			x.members[address] = struct{}{}
		case 3:
			must(t, m.accounts.Append(key, &memoryAccount{code: &code}))
			if n%8 == 7 {
				in.retain[address] = struct{}{}
			}
		}
	}
	for _, workers := range []int{2, 3, 16} {
		l := make(limiter, workers)
		for _, j := range jobs {
			j.contract, j.retain = false, false
		}
		must(t, m.classifyMemory(t.Context(), x, in, jobs, keys, workers, l))
		for n, key := range keys {
			j := jobs[key]
			contract := n%4 >= 2
			retain := n%4 == 2 || n%8 == 7
			if j.contract != contract || j.retain != retain {
				t.Fatalf("workers=%d holder %d: contract=%v retain=%v", workers, n, j.contract, j.retain)
			}
		}
		if len(l) != 0 {
			t.Fatal("classification leaked a permit")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	l := make(limiter, 2)
	if err := m.classifyMemory(ctx, x, in, jobs, keys, 2, l); !errors.Is(err, context.Canceled) || len(l) != 0 {
		t.Fatalf("canceled classification: %v", err)
	}
	must(t, m.classifyMemory(t.Context(), x, in, jobs, nil, 2, l))
}

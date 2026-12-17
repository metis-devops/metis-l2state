package ovmevents

import (
	"math/big"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// One durable checkpoint replacement of a long event history: validation,
// encoding, file sync, rename and directory sync on the local file system.
func BenchmarkCheckpointSave(b *testing.B) {
	for _, records := range []int{10000, 1000000} {
		b.Run(big.NewInt(int64(records)).String(), func(b *testing.B) {
			d := sample()
			d.Members, d.Allowances = nil, nil
			for n := range records {
				address := common.BigToAddress(big.NewInt(int64(n + 1)))
				d.Members = append(d.Members, address)
				if n%5 == 0 {
					d.Allowances = append(d.Allowances, Allowance{address, common.BigToAddress(big.NewInt(int64(n + 2)))})
				}
			}
			path := filepath.Join(b.TempDir(), "events.json")
			b.ReportAllocs()
			for b.Loop() {
				if err := Save(path, d); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

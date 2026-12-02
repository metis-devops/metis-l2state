package ovmevents

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
)

// longChain extends the fake chain to headers 0..head.
func longChain(head int) *fakeBackend {
	b := fakeChain()
	for i := len(b.headers); i <= head; i++ {
		b.headers = append(b.headers, &types.Header{Number: big.NewInt(int64(i)), Difficulty: big.NewInt(1), Root: common.HexToHash("0x01"), Time: uint64(i), ParentHash: b.headers[i-1].Hash()})
	}
	b.head = uint64(head)
	return b
}

// A catch-up asks for the head once, then spends exactly the four boundary
// headers of every batch. Completion confirms the final checkpoint once more.
func TestSyncLoopRoundTrips(t *testing.T) {
	b := longChain(6)
	var tags []string
	b.onHeader = func(tag string) error { tags = append(tags, tag); return nil }
	o := syncOptions(t, 6)
	o.FlushInterval = time.Hour
	r, err := synchronize(t.Context(), o, b, Save)
	check(t, err)
	want := []string{
		"0x0",                  // chain identity
		"latest", "0x1", "0x1", // first batch has no checkpoint to confirm
		"0x1", "0x3", "0x3", "0x1", // checkpoint, endpoint twice, checkpoint
		"0x3", "0x5", "0x5", "0x3",
		"0x5", "0x6", "0x6", "0x5",
		"0x6", // completed target
	}
	if !slices.Equal(tags, want) || r.Progress.BlockNumber != 6 {
		t.Fatalf("progress=%d headers=%v", r.Progress.BlockNumber, tags)
	}
	if !slices.Equal(b.requests, [][2]uint64{{0, 1}, {2, 3}, {4, 5}, {6, 6}}) {
		t.Fatal(b.requests)
	}
}

// With nothing to fetch, every poll first confirms the checkpoint and then
// asks for the head, so a reorg of an idle checkpoint stops synchronization.
func TestIdlePollConfirmsCheckpoint(t *testing.T) {
	b := longChain(3)
	b.head = 1
	polls := 0
	b.onHeader = func(tag string) error {
		if tag == "latest" && len(b.requests) != 0 {
			if polls++; polls == 3 {
				b.headers[1].Extra = []byte{1}
			}
		}
		return nil
	}
	o := syncOptions(t, 3)
	o.FlushInterval = time.Hour
	_, err := synchronize(t.Context(), o, b, Save)
	if err == nil || !strings.Contains(err.Error(), "reorg") || polls != 3 {
		t.Fatalf("polls=%d err=%v", polls, err)
	}
	if !slices.Equal(b.requests, [][2]uint64{{0, 1}}) {
		t.Fatal(b.requests)
	}
}

// A range limit is remembered instead of failing every later batch first, and
// the configured size returns once the limit is gone.
func TestRangeLimitIsRememberedAndRecovers(t *testing.T) {
	const head, limit, lifted = 200, 2, 60
	b := longChain(head)
	rejected := 0
	b.onLogs = func(from, to uint64) error {
		if from < lifted && to-from+1 > limit {
			rejected++
			return rpcFault{-32005, "too many results"}
		}
		return nil
	}
	o := syncOptions(t, head)
	o.BatchSize = 8
	o.FlushInterval = time.Hour
	r, err := synchronize(t.Context(), o, b, Save)
	check(t, err)
	if r.Progress.BlockNumber != head {
		t.Fatal(r)
	}
	limited, widest := 0, uint64(0)
	next := uint64(0)
	for _, request := range b.requests {
		span := request[1] - request[0] + 1
		if request[0] < lifted && span <= limit {
			limited++
		}
		if span <= limit || request[0] >= lifted {
			if request[0] != next {
				t.Fatalf("accepted batches skipped or repeated blocks: %v", b.requests)
			}
			next = request[1] + 1
		}
		widest = max(widest, span)
	}
	// Two halvings find the limit; afterwards at most one probe fails per
	// spanRecovery accepted batches.
	if rejected < 2 || rejected > 2+limited/spanRecovery+1 {
		t.Fatalf("rejected=%d accepted under limit=%d", rejected, limited)
	}
	last := b.requests[len(b.requests)-1]
	if widest != o.BatchSize || next != head+1 || last[1] != head {
		t.Fatalf("widest=%d next=%d last=%v", widest, next, last)
	}
}

type countingFile struct {
	*os.File
	writes int
}

func (f *countingFile) Write(p []byte) (int, error) {
	f.writes++
	return f.File.Write(p)
}

// The checkpoint reaches the file in buffer-sized writes, byte for byte what
// the unbuffered encoder produces.
func TestSaveBuffersWithoutChangingBytes(t *testing.T) {
	d := sample()
	for n := range 20000 {
		d.Members = append(d.Members, common.BigToAddress(big.NewInt(int64(n+1000))))
		d.Allowances = append(d.Allowances, Allowance{common.BigToAddress(big.NewInt(int64(n + 1000))), common.BigToAddress(big.NewInt(int64(n + 2000)))})
	}
	var want bytes.Buffer
	check(t, Encode(&want, d))
	path := filepath.Join(t.TempDir(), "events.json")
	ops := diskPersistence()
	var file *countingFile
	ops.create = func(dir string) (checkpointFile, error) {
		f, err := os.CreateTemp(dir, ".partial-")
		file = &countingFile{File: f}
		return file, err
	}
	check(t, ops.save(path, d))
	got, err := os.ReadFile(path)
	check(t, err)
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatal("buffered checkpoint differs from the encoder output")
	}
	if most := want.Len()/checkpointBuffer + 2; file.writes > most {
		t.Fatalf("%d writes for %d bytes", file.writes, want.Len())
	}
	if _, _, err := ReadFile(t.Context(), path); err != nil {
		t.Fatal(err)
	}
}

// The derived key must stay the keccak chain of the Solidity nested mapping.
func TestAllowanceKeyMatchesMappingLayout(t *testing.T) {
	for n := range 64 {
		owner, spender := common.BigToAddress(big.NewInt(int64(n*7919+1))), common.BigToAddress(new(big.Int).Lsh(big.NewInt(int64(n+1)), uint(n*2)))
		base := make([]byte, 32)
		base[31] = 1
		inner := crypto.Keccak256(common.LeftPadBytes(owner[:], 32), base)
		want := crypto.Keccak256Hash(crypto.Keccak256(common.LeftPadBytes(spender[:], 32), inner))
		if got := AllowanceKey(owner, spender); got != want {
			t.Fatal(fmt.Sprint(n, got, want))
		}
	}
}

// A batch confirms the checkpoint before a due flush. Otherwise progress that
// stopped being canonical would replace the last valid checkpoint on disk and
// leave nothing to resume from.
func TestDueFlushNeverPublishesReorgedCheckpoint(t *testing.T) {
	b := longChain(6)
	s := boundarySync(b)
	s.save = Save
	s.o.Output = filepath.Join(t.TempDir(), "events.json")
	check(t, Save(s.o.Output, s.doc))
	saved, err := os.ReadFile(s.o.Output)
	check(t, err)
	check(t, s.batch(t.Context(), 1, 2))
	if !s.dirty || s.doc.Progress.BlockNumber != 2 {
		t.Fatal("batch did not leave unsaved progress")
	}
	// The unsaved endpoint is reorged, and a flush is now overdue.
	b.headers[2].Extra = []byte{1}
	s.lastFlush = time.Now().Add(-2 * time.Hour)
	if err := s.batch(t.Context(), 3, 4); err == nil || !strings.Contains(err.Error(), "reorg") {
		t.Fatalf("reorged checkpoint accepted: %v", err)
	}
	after, err := os.ReadFile(s.o.Output)
	check(t, err)
	if !bytes.Equal(saved, after) {
		t.Fatal("reorged progress replaced the valid checkpoint")
	}
	if !s.dirty || s.doc.Progress.BlockNumber != 2 {
		t.Fatal("failed batch changed progress")
	}
}

// A remembered head can outlive the node that reported it. When the endpoint
// of a batch is no longer served, the head is asked for once and the batch
// shrinks to it instead of stopping a healthy synchronization.
func TestRememberedHeadFallsBackToLaggingBackend(t *testing.T) {
	b := longChain(40)
	served := uint64(40)
	polls := 0
	b.onHeader = func(tag string) error {
		if tag == "latest" {
			if served < 40 {
				if polls++; polls == 4 {
					served = 40
				}
			}
			b.head = served
			return nil
		}
		var n uint64
		if _, err := fmt.Sscanf(tag, "0x%x", &n); err != nil {
			return err
		}
		if n > served {
			return fmt.Errorf("header %s: %w", tag, errNoBlock)
		}
		return nil
	}
	b.onLogs = func(from, _ uint64) error {
		if from == 0 {
			served = 15 // the next requests reach a node that is behind
		}
		return nil
	}
	o := syncOptions(t, 30)
	o.BatchSize = 10
	o.FlushInterval = time.Hour
	r, err := synchronize(t.Context(), o, b, Save)
	check(t, err)
	if r.Progress.BlockNumber != 30 {
		t.Fatal(r)
	}
	if !slices.Equal(b.requests, [][2]uint64{{0, 9}, {10, 15}, {16, 25}, {26, 30}}) {
		t.Fatal(b.requests)
	}
}

// Recovery doubles the accepted span and never skips a size the RPC has not
// accepted yet, including for an odd configured batch size.
func TestSpanRecoveryDoublesWithoutSkipping(t *testing.T) {
	const head, lifted = 60, 8
	b := longChain(head)
	b.onLogs = func(from, to uint64) error {
		if from < lifted && to != from {
			return rpcFault{-32005, "too many results"}
		}
		return nil
	}
	o := syncOptions(t, head)
	o.BatchSize = 3
	o.FlushInterval = time.Hour
	_, err := synchronize(t.Context(), o, b, Save)
	check(t, err)
	var spans []uint64
	for _, request := range b.requests {
		if request[0] >= lifted {
			spans = append(spans, request[1]-request[0]+1)
		}
	}
	// Eight single blocks were accepted below the limit; the span then grows to
	// two for eight batches before the configured three returns.
	if len(spans) < spanRecovery+1 || !slices.Equal(spans[:spanRecovery], slices.Repeat([]uint64{2}, spanRecovery)) || spans[spanRecovery] != 3 {
		t.Fatalf("recovery spans %v", spans)
	}
}

// The first poll after a batch finds nothing to fetch. It still confirms the
// just accepted checkpoint before asking for the head, so a flush that becomes
// due during that poll cannot save progress that has been reorged meanwhile.
func TestIdlePollAfterBatchConfirmsBeforeFlush(t *testing.T) {
	b := longChain(6)
	b.head = 2
	s := boundarySync(b)
	s.save = Save
	s.o.Output = filepath.Join(t.TempDir(), "events.json")
	s.o.BatchSize, s.o.PollInterval = 2, time.Millisecond
	target := uint64(6)
	s.o.ToBlock = &target
	check(t, Save(s.o.Output, s.doc))
	saved, err := os.ReadFile(s.o.Output)
	check(t, err)
	checkpoints, heads := 0, 0
	b.onHeader = func(tag string) error {
		switch tag {
		case "0x0":
			// The third read is the last request of batch 1..2: its endpoint
			// is reorged right after both of its endpoint reads.
			if checkpoints++; checkpoints == 3 {
				b.headers[2].Extra = []byte{1}
			}
		case "latest":
			// The second request is the poll after the batch. A flush is due
			// from here on, but not before.
			if heads++; heads == 2 {
				s.lastFlush = time.Now().Add(-2 * time.Hour)
			}
		}
		return nil
	}
	err = s.run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "reorg") {
		t.Fatalf("reorged checkpoint survived an idle poll: %v", err)
	}
	after, err := os.ReadFile(s.o.Output)
	check(t, err)
	if !bytes.Equal(saved, after) || heads != 1 {
		t.Fatalf("idle poll saved reorged progress or asked for the head first: head requests %d", heads)
	}
}

// A lower head never excuses a failed batch: only an endpoint the RPC does not
// serve shrinks it. A reorg seen inside the batch stops synchronization even
// when the head was remembered and the RPC now reports a lower one.
func TestRememberedHeadDoesNotExcuseReorg(t *testing.T) {
	for _, failure := range []string{"endpoint", "checkpoint", "logs"} {
		t.Run(failure, func(t *testing.T) {
			b := longChain(40)
			s := boundarySync(b)
			s.o.BatchSize = 10
			s.head, s.haveHead = 40, true
			heads := 0
			b.onHeader = func(tag string) error {
				if tag == "latest" {
					heads++
				}
				return nil
			}
			b.onLogs = func(uint64, uint64) error {
				b.head = 5 // whatever the RPC reports as head from now on
				switch failure {
				case "endpoint":
					b.headers[10].Extra = []byte{1}
				case "checkpoint":
					b.headers[0].Extra = []byte{1}
				case "logs":
					return errors.New("malformed logs")
				}
				return nil
			}
			advanced, err := s.advance(t.Context())
			if err == nil || advanced || errors.Is(err, errEndpointUnavailable) {
				t.Fatalf("advanced=%v err=%v", advanced, err)
			}
			if heads != 0 || s.dirty || s.doc.Progress.BlockNumber != 0 || len(b.requests) != 1 {
				t.Fatalf("failed batch was retried against a lower head: head requests %d, log requests %v", heads, b.requests)
			}
		})
	}
}

// The fallback for an endpoint the RPC no longer serves asks for the head as
// well. It confirms the checkpoint first like every other head request, so a
// flush that becomes due meanwhile cannot save reorged progress, and it
// reports a failed head request as itself so that it is retried.
func TestEndpointFallbackConfirmsAndStaysRetryable(t *testing.T) {
	lagging := func(t *testing.T) (*fakeBackend, *synchronizer, []byte) {
		t.Helper()
		b := longChain(40)
		s := boundarySync(b)
		s.save = Save
		s.o.Output = filepath.Join(t.TempDir(), "events.json")
		s.o.BatchSize, s.o.PollInterval = 10, time.Millisecond
		target := uint64(30)
		s.o.ToBlock = &target
		s.head, s.haveHead = 40, true
		check(t, Save(s.o.Output, s.doc))
		saved, err := os.ReadFile(s.o.Output)
		check(t, err)
		return b, s, saved
	}

	t.Run("reorg", func(t *testing.T) {
		b, s, saved := lagging(t)
		heads := 0
		b.onHeader = func(tag string) error {
			switch tag {
			case "0x14":
				// The node now ends at the unsaved checkpoint, which is reorged
				// at this moment, and a flush is due from here on.
				b.head = 10
				b.headers[10].Extra = []byte{1}
				s.lastFlush = time.Now().Add(-2 * time.Hour)
				return fmt.Errorf("header %s: %w", tag, errNoBlock)
			case "latest":
				heads++
			}
			return nil
		}
		err := s.run(t.Context())
		if err == nil || !strings.Contains(err.Error(), "reorg") {
			t.Fatalf("fallback poll accepted a reorged checkpoint: %v", err)
		}
		after, err := os.ReadFile(s.o.Output)
		check(t, err)
		if !bytes.Equal(saved, after) || heads != 0 || s.doc.Progress.BlockNumber != 10 {
			t.Fatalf("fallback saved reorged progress: head requests %d, progress %d", heads, s.doc.Progress.BlockNumber)
		}
	})

	t.Run("transient", func(t *testing.T) {
		b, s, _ := lagging(t)
		b.onHeader = func(tag string) error {
			switch tag {
			case "0xa":
				return fmt.Errorf("header %s: %w", tag, errNoBlock)
			case "latest":
				return rpc.HTTPError{StatusCode: 503}
			}
			return nil
		}
		advanced, err := s.advance(t.Context())
		if advanced || err == nil || !temporary(err) {
			t.Fatalf("failed head request must be retryable: advanced=%v err=%v", advanced, err)
		}
		if s.dirty || s.doc.Progress.BlockNumber != 0 || len(b.requests) != 0 {
			t.Fatal("failed fallback changed progress")
		}
	})
}

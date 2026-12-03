# Geth v1.17.11 regression benchmark

Completed 2026-12-04. The baseline is commit `83dfda8db27630c822637cfbe3166c70895e581f` with geth v1.17.10. The candidate uses geth v1.17.11 and its updated module graph. Both use the same project Go sources, benchmark harnesses and legacy fixture module. The baseline was built from a temporary `git archive` checkout.

## Method

Both builds used Go 1.27.4 with `GOFLAGS=-buildvcs=false`. Timed runs were serial with no cache flushing. Concurrent workloads may have influenced elapsed times. `GOGC`, `GOMEMLIMIT`, `GOMAXPROCS` and `GOEXPERIMENT` were unset. The raw results include the build identities and source manifests.

- **Migration and dump.** 31 synthetic LevelDB workloads and six rounds per workload, with a new CLI process for each sample. Each round runs the baseline with the command default and the candidate with both bytecode cache modes. All six execution orders are used. The CLI measurements cover the complete process, including output sync and publication. External artifact hashing, independent verification and source-file hashing are outside the CLI timing. OS peak RSS and CPU time are recorded for each run. Output disk peaks are sampled every 20 ms.
- **Go allocations.** The fresh-process harness repeats a 10,000-slot workload per CLI configuration with two workers, a 16 MiB cache and zstd. For the ordered code index it also measures three distinct-hash inventories and three reference patterns. Each Go test process executes one timed iteration with allocation reporting.
- **Event sync.** Six alternating pairs for each density through a local HTTP JSON-RPC server without injected latency. Every sample scans 2,000 blocks in two batches of 1,000. Empty returns zero logs, sparse returns 20, and dense returns 4,000. The Go timer includes sync and durable checkpoint saving. After timing, the benchmark compares the result with independently constructed checkpoint bytes and checks it with the strict reader. The separate process resource measurements include setup and verification.

## Migration and dump

Median CLI wall time in milliseconds. The baseline uses `memory` for migration and `none` for dump. The last column compares the candidate in the matching mode with the baseline.

| Workload | v1.17.10 default | v1.17.11 memory | v1.17.11 none | Default mode change |
|---|---:|---:|---:|---:|
| 1k-bytecode-w8-zstd | 1436.4 | 1137.3 | 1283.8 | -20.8% |
| 1k-bytecode-w8-none | 1174.2 | 1138.7 | 1337.4 | -3.0% |
| 10k-w2-zstd | 334.9 | 330.2 | 326.1 | -1.4% |
| 10k-w8-zstd | 139.8 | 148.5 | 137.2 | +6.2% |
| 10k-w8-none | 145.1 | 138.0 | 139.3 | -4.8% |
| 100k-w8-zstd | 1652.1 | 1665.9 | 1694.7 | +0.8% |
| 10k-codes-w8-zstd | 166.9 | 167.3 | 177.9 | +0.2% |
| 10k-codes-w8-none | 163.7 | 163.2 | 180.8 | -0.3% |
| 100k-codes-w8-zstd | 2667.0 | 2665.0 | 3172.1 | -0.1% |
| 100k-codes-w8-none | 1791.1 | 1805.2 | 2111.8 | +0.8% |
| 10k-codes-w8-zstd-alloc | 191.1 | 201.5 | 198.0 | +5.4% |
| 10k-codes-w8-none-alloc | 176.7 | 180.7 | 197.6 | +2.2% |
| 100k-codes-w8-zstd-alloc | 1942.9 | 2008.2 | 2199.8 | +3.4% |
| 100k-codes-w8-none-alloc | 1844.7 | 1879.1 | 2144.5 | +1.9% |
| 32x1025-storage-w8-zstd | 115.6 | 115.7 | 119.1 | +0.1% |
| 1m-storage-w8-zstd | 12944.9 | 13246.1 | 13044.6 | +2.3% |
| 1m-storage-w8-none | 11793.5 | 11909.2 | 11826.6 | +1.0% |
| 1m-storage-w8-zstd-overlay | 12722.3 | 13181.0 | 12832.9 | +3.6% |
| dump-1k-bytecode-w8-zstd | 391.2 | 268.0 | 392.1 | +0.2% |
| dump-1k-bytecode-w8-none | 376.5 | 251.8 | 375.4 | -0.3% |
| dump-10k-w2-zstd | 114.7 | 113.4 | 113.9 | -0.7% |
| dump-10k-w8-zstd | 102.1 | 100.1 | 98.9 | -3.2% |
| dump-10k-w8-none | 99.9 | 98.0 | 97.8 | -2.1% |
| dump-100k-w8-zstd | 1044.6 | 1073.6 | 1069.7 | +2.4% |
| dump-10k-codes-w8-zstd | 142.7 | 123.9 | 138.2 | -3.2% |
| dump-10k-codes-w8-none | 133.9 | 114.4 | 131.4 | -1.9% |
| dump-100k-codes-w8-zstd | 1820.0 | 1537.3 | 1801.5 | -1.0% |
| dump-100k-codes-w8-none | 1757.5 | 1452.7 | 1694.9 | -3.6% |
| dump-32x1025-storage-w8-zstd | 85.1 | 85.2 | 85.4 | +0.4% |
| dump-1m-storage-w8-zstd | 11767.2 | 11788.0 | 12031.5 | +2.2% |
| dump-1m-storage-w8-none | 10543.3 | 10536.2 | 10553.1 | +0.1% |

## Ordered code index

Median Go benchmark time in milliseconds. Both versions use the same ordered index implementation.

| Distinct hashes | Reference pattern | v1.17.10 | v1.17.11 | Change |
|---:|---|---:|---:|---:|
| 10,000 | shared | 0.68 | 0.67 | -0.4% |
| 10,000 | overlap | 0.73 | 0.72 | -1.7% |
| 10,000 | repeated | 2.07 | 2.07 | +0.0% |
| 100,000 | shared | 6.38 | 6.15 | -3.5% |
| 100,000 | overlap | 6.78 | 6.71 | -1.1% |
| 100,000 | repeated | 22.47 | 22.31 | -0.7% |
| 1,000,000 | shared | 106.35 | 101.04 | -5.0% |
| 1,000,000 | overlap | 109.10 | 108.87 | -0.2% |
| 1,000,000 | repeated | 654.44 | 661.71 | +1.1% |

## Event sync

Median Go benchmark time and allocation measurements. Header and log call counts match in both versions.

| Density | v1.17.10 ms | v1.17.11 ms | Change | B/op | Allocs/op | Header / log requests |
|---|---:|---:|---:|---:|---:|---:|
| empty | 11.926 | 11.853 | -0.6% | 658708 → 658240 | 5850 → 5844 | 11 / 2 |
| sparse | 12.609 | 12.053 | -4.4% | 1044952 → 1054224 | 9478 → 9484 | 11 / 2 |
| dense | 77.334 | 77.659 | +0.4% | 59558796 → 59563576 | 645008 → 646950 | 11 / 2 |

## Correctness and evidence

- All 558 timed CLI artifacts had matching SHA-256 values within each workload, including across cache modes. Independent verification agreed with the CLI summaries and state roots. Source directory hashes matched before and after each workload.
- All 60 additional overlay and retention artifacts passed the independent parity harness. It checks exact bytes for each codec, agreement between worker counts and cache modes, and equal summaries across codecs.
- All 36 event-sync samples matched their expected checkpoint bytes. Each density produced one SHA-256 across all samples and both versions.
- Local `make ci`, `make test-race`, the six Python benchmark harness tests and `git diff --check` passed. The local Go checks include the frozen v1 statefile and checkpoint corpora, the legacy interoperability module and restore-tool tests.
- These measurements use synthetic state and localhost RPC. Remote CI, production databases and public RPC performance were outside this run.

## Raw results and reproduction

- [paired.json](paired.json) contains all timed CLI, code-index and event-sync samples, including the slow samples, with the source and binary identities.
- [allocations.txt](allocations.txt) contains every Go benchmark result for migration, dump, the code index and event sync. Machine metadata is omitted.
- [parity.json](parity.json) contains statefile and checkpoint hashes, independent verification evidence, and every overlay and retention observation.

Run from the candidate checkout. The recorded candidate manifest describes the module files before the minimum Go version was raised. The output directories must be new.

```sh
campaign=$(mktemp -d)
baseline_ref=83dfda8db27630c822637cfbe3166c70895e581f
mkdir "$campaign/baseline"
git archive "$baseline_ref" | tar -x -C "$campaign/baseline"

unset GOGC GOMEMLIMIT GOMAXPROCS GOEXPERIMENT GOFLAGS
export PYTHONDONTWRITEBYTECODE=1
(
  cd "$campaign/baseline" || exit 1
  export GOFLAGS=-buildvcs=false
  go build -trimpath -o "$campaign/baseline-l2state" ./cmd/l2state
  go build -trimpath -o "$campaign/baseline-verifyfile" ./testdata/verifyfile
  go test -c -o "$campaign/baseline-migration.test" ./internal/migration
  go test -c -o "$campaign/baseline-ovmevents.test" ./internal/ovmevents
)
GOFLAGS=-buildvcs=false go test -c -o "$campaign/current-ovmevents.test" ./internal/ovmevents

python3 scripts/benchmark_suite.py \
  --baseline-binary "$campaign/baseline-l2state" \
  --baseline-test-binary "$campaign/baseline-migration.test" \
  --baseline-verifier "$campaign/baseline-verifyfile" \
  --baseline-ref "$baseline_ref" --pairs 6 --out "$campaign/migration-dump"

python3 scripts/benchmark_sync.py \
  --baseline "$campaign/baseline-ovmevents.test" \
  --current "$campaign/current-ovmevents.test" \
  --baseline-ref "$baseline_ref" --pairs 6 --out "$campaign/event-sync"
```

Both harnesses accept `--baseline-identity` to embed the archive manifest recorded in `paired.json`.

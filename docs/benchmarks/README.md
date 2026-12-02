# Latest benchmark suite: source read path, account pipeline, dump address lookups and ovm-event-sync

Completed 2026-12-02 (UTC), started 2026-12-02T08:10:38Z, finished 2026-12-02T08:52:00Z. Baseline: `8c4faa6cc955b39f56189df893afdda2f93443da`, the production code before this change. Baseline sources were extracted with `git archive`; for the sync part only the candidate `sync_benchmark_test.go` harness was copied into that temporary checkout, and it is byte-identical to the baseline's own copy. No baseline production code or reference migration repository was modified.

This campaign ran two harnesses back to back on the same machine, baseline and candidate: `scripts/benchmark_suite.py` (migrate and dump) and `scripts/benchmark_sync.py` (ovm-event-sync). Their raw results are kept apart inside the three raw files.

## Environment and method

Linux arm64 container (`Linux-7.0.14-orbstack-00380-ga7e0a2dc9535-aarch64-with-glibc2.41`) on an Apple M5 Max host under OrbStack, 18 vCPU, 16 GiB RAM, `go version go1.27.4 linux/arm64` (image `golang:1.25`, `GOTOOLCHAIN=go1.27.4`). Fixtures, binaries and artifacts were on a container volume. `GOFLAGS=-buildvcs=false`; runtime `GOGC`, `GOMEMLIMIT`, `GOMAXPROCS` and `GOEXPERIMENT` were unset. The raw report retains source manifests and binary hashes.

Migrate and dump: 35 configurations (20 migrate, 15 dump), six rounds each, three programs per round (baseline, current with `--code-cache=memory`, current with `--code-cache=none`): 630 fresh-process CLI samples. Program order is permuted every round. Every program runs with `--workers N --cache-mb 64 --handles 64 --quiet`, so the candidate's automatic open-file allowance is not in effect except where stated. The baseline runs its own default code cache: `memory` for migrate, `none` for dump. The like-for-like column is therefore current `memory` for migrate and current `none` for dump; the other column also changes the code cache mode. Four configurations pass arguments to the current binary only (`--readers=4 --handles=0`, and additionally `--block-cache=false`); their baseline is the unchanged single handle with 64 tables.

Fixtures are built by the separately pinned l2geth module. Configuration names give accounts, distinct codes, workers and compression; `32x1025-storage` has 32 contracts of 1,025 slots and `1m-storage` one contract of 1,000,000 slots. Wall time, CPU time (user plus system) and peak RSS are measured by the OS around the whole process. Allocation samples run `BenchmarkMigrate` and `BenchmarkDump` (one contract with 10,000 storage slots, two workers, 16 MiB cache) once per fresh process, six rounds per configuration phase.

Event sync: three event densities, six rounds each, two implementations: 36 fresh-process samples. Each sample synchronizes 2,000 blocks from genesis in two batches of 1,000 through a localhost HTTP JSON-RPC server without injected delay. The Go timer includes synchronization and durable checkpoint saving; chain setup and output verification are outside it.

Runs were serial, caches were not flushed, and no other job ran in the container during the samples. All samples, including first and slow ones, are retained.

## Results: migrate

| Like-for-like (current `memory`) | Range of median change |
|---|---|
| all migrate configurations at the harness allowance | -34.8% to -3.8% |
| best configuration | `10k-w8-none` (-34.8%) |
| worst configuration | `1k-bytecode-w8-none` (-3.8%) |

| Configuration | Baseline s | Current `memory` s | Change | Current `none` s | Change | Baseline CPU s | Current `memory` CPU s | Baseline RSS MiB | Current `memory` RSS MiB | Current `none` RSS MiB |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 1k-bytecode-w8-zstd | 0.335 | 0.322 | -4.0% | 0.409 | +22.1% | 0.40 | 0.37 | 317 | 229 | 159 |
| 1k-bytecode-w8-none | 0.309 | 0.297 | -3.8% | 0.399 | +29.2% | 0.37 | 0.35 | 291 | 230 | 146 |
| 10k-w2-zstd | 0.184 | 0.141 | -23.2% | 0.147 | -20.3% | 0.19 | 0.16 | 55 | 46 | 46 |
| 10k-w8-zstd | 0.193 | 0.136 | -29.7% | 0.135 | -30.3% | 0.20 | 0.18 | 58 | 48 | 55 |
| 10k-w8-none | 0.190 | 0.124 | -34.8% | 0.129 | -32.2% | 0.20 | 0.17 | 61 | 46 | 47 |
| 100k-w8-zstd | 1.735 | 1.153 | -33.6% | 1.166 | -32.8% | 1.98 | 2.31 | 267 | 249 | 248 |
| 10k-codes-w8-zstd | 0.226 | 0.186 | -17.7% | 0.202 | -10.8% | 0.24 | 0.22 | 70 | 48 | 50 |
| 10k-codes-w8-none | 0.226 | 0.182 | -19.4% | 0.197 | -13.0% | 0.23 | 0.21 | 64 | 54 | 52 |
| 100k-codes-w8-zstd | 2.418 | 2.047 | -15.4% | 2.357 | -2.6% | 2.90 | 3.06 | 303 | 282 | 284 |
| 100k-codes-w8-none | 2.361 | 1.981 | -16.1% | 2.296 | -2.8% | 2.83 | 3.00 | 291 | 272 | 275 |
| 10k-codes-w8-zstd-alloc | 0.230 | 0.190 | -17.1% | 0.209 | -8.9% | 0.23 | 0.22 | 70 | 53 | 51 |
| 10k-codes-w8-none-alloc | 0.228 | 0.184 | -19.3% | 0.204 | -10.4% | 0.23 | 0.22 | 62 | 54 | 50 |
| 100k-codes-w8-zstd-alloc | 2.494 | 2.107 | -15.5% | 2.424 | -2.8% | 2.97 | 3.14 | 304 | 275 | 285 |
| 100k-codes-w8-none-alloc | 2.420 | 2.059 | -14.9% | 2.379 | -1.7% | 2.89 | 3.08 | 298 | 270 | 269 |
| 32x1025-storage-w8-zstd | 0.140 | 0.098 | -29.7% | 0.099 | -29.1% | 0.19 | 0.11 | 35 | 32 | 31 |
| 1m-storage-w8-zstd | 13.325 | 12.285 | -7.8% | 12.420 | -6.8% | 13.99 | 28.20 | 341 | 317 | 314 |
| 1m-storage-w8-none | 12.721 | 11.463 | -9.9% | 11.388 | -10.5% | 13.38 | 26.80 | 314 | 317 | 315 |
| 1m-storage-w8-zstd-overlay | 13.299 | 12.099 | -9.0% | 12.026 | -9.6% | 13.93 | 27.03 | 344 | 317 | 314 |

## Results: dump

| Like-for-like (current `none`) | Range of median change |
|---|---|
| all dump configurations at the harness allowance | -44.4% to -1.5% |
| best configuration | `dump-10k-w2-zstd` (-44.4%) |
| worst configuration | `dump-1k-bytecode-w8-zstd` (-1.5%) |

| Configuration | Baseline s | Current `memory` s | Change | Current `none` s | Change | Baseline CPU s | Current `memory` CPU s | Baseline RSS MiB | Current `memory` RSS MiB | Current `none` RSS MiB |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| dump-1k-bytecode-w8-zstd | 0.431 | 0.319 | -25.9% | 0.425 | -1.5% | 0.50 | 0.37 | 191 | 224 | 140 |
| dump-1k-bytecode-w8-none | 0.418 | 0.305 | -26.9% | 0.400 | -4.2% | 0.48 | 0.36 | 167 | 218 | 153 |
| dump-10k-w2-zstd | 0.169 | 0.101 | -40.2% | 0.094 | -44.4% | 0.15 | 0.12 | 48 | 39 | 38 |
| dump-10k-w8-zstd | 0.167 | 0.104 | -37.3% | 0.100 | -39.8% | 0.16 | 0.14 | 49 | 41 | 39 |
| dump-10k-w8-none | 0.169 | 0.103 | -39.3% | 0.098 | -41.9% | 0.17 | 0.14 | 48 | 40 | 41 |
| dump-100k-w8-zstd | 1.738 | 1.003 | -42.3% | 1.003 | -42.3% | 1.95 | 2.50 | 211 | 215 | 216 |
| dump-10k-codes-w8-zstd | 0.213 | 0.160 | -25.0% | 0.179 | -15.9% | 0.21 | 0.19 | 62 | 60 | 59 |
| dump-10k-codes-w8-none | 0.229 | 0.161 | -29.6% | 0.173 | -24.6% | 0.22 | 0.18 | 45 | 42 | 43 |
| dump-100k-codes-w8-zstd | 2.792 | 1.906 | -31.7% | 2.240 | -19.8% | 3.26 | 3.00 | 260 | 266 | 265 |
| dump-100k-codes-w8-none | 2.649 | 1.861 | -29.8% | 2.157 | -18.6% | 3.09 | 2.95 | 240 | 245 | 241 |
| dump-32x1025-storage-w8-zstd | 0.126 | 0.076 | -39.5% | 0.074 | -41.0% | 0.16 | 0.10 | 42 | 29 | 29 |
| dump-1m-storage-w8-zstd | 12.181 | 10.533 | -13.5% | 10.540 | -13.5% | 12.88 | 26.18 | 213 | 221 | 219 |
| dump-1m-storage-w8-none | 13.281 | 12.217 | -8.0% | 12.243 | -7.8% | 14.04 | 29.22 | 194 | 200 | 199 |

## Results: source read settings

The `1m-storage` fixtures hold more sorted tables than the harness allowance of 64. In the tables above both programs reopen tables on demand there: the candidate's parallel range readers change wall time by -13.5% to -7.8% and use 1.9 to 2.1 times the baseline's CPU time. An explicit allowance below the table count is reported in the progress log for that reason. The rows below let the current binary size its allowance from the table count and read through four handles; the baseline cannot.

| Configuration | Current-only arguments | Baseline s | Current `memory` s | Change | Current `none` s | Change | Baseline CPU s | Current `memory` CPU s | Baseline RSS MiB | Current `memory` RSS MiB |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 1m-storage-w8-zstd-readers4 | `--readers=4 --handles=0` | 13.309 | 5.489 | -58.8% | 5.465 | -58.9% | 13.98 | 22.22 | 345 | 373 |
| 1m-storage-w8-zstd-readers4-pinned | `--readers=4 --handles=0 --block-cache=false` | 13.326 | 5.044 | -62.1% | 5.027 | -62.3% | 14.03 | 20.15 | 347 | 262 |
| dump-1m-storage-w8-zstd-readers4 | `--readers=4 --handles=0` | 12.568 | 4.686 | -62.7% | 4.699 | -62.6% | 13.28 | 21.88 | 214 | 302 |
| dump-1m-storage-w8-zstd-readers4-pinned | `--readers=4 --handles=0 --block-cache=false` | 11.568 | 3.854 | -66.7% | 3.861 | -66.6% | 12.24 | 18.52 | 214 | 166 |

## Results: allocations

Median bytes and allocations per operation against the baseline: `BenchmarkMigrate` -7.2% bytes, -18.1% allocations (current `memory`); `BenchmarkDump` -4.4% bytes, -15.5% allocations (current `none`).

| Benchmark | Implementation | Samples | Median B/op | Min–max B/op | Median allocs/op | Min–max allocs/op |
|---|---|---:|---:|---:|---:|---:|
| BenchmarkDump | baseline | 90 | 38776432 | 38749432–38796024 | 204343 | 204260–204459 |
| BenchmarkDump | current-memory | 90 | 38121592 | 38086680–38147448 | 172732 | 172600–172814 |
| BenchmarkDump | current-none | 90 | 37067044 | 37043752–37088000 | 172706 | 172634–172793 |
| BenchmarkMigrate | baseline | 120 | 44202080 | 43938032–44233960 | 246358 | 238745–246726 |
| BenchmarkMigrate | current-memory | 120 | 41039620 | 40635232–41111608 | 201660 | 190752–203604 |
| BenchmarkMigrate | current-none | 120 | 39976160 | 39679392–40051456 | 201504 | 193238–203328 |

## Results: code index (control)

The code index is not changed by this work; these samples bound the noise of the machine (-5.5% to +1.8%).

| Distinct hashes | Mode | Baseline ms | Current ms | Change |
|---:|---|---:|---:|---:|
| 10000 | overlap | 0.75 | 0.74 | -1.3% |
| 10000 | repeated | 2.81 | 2.84 | +1.1% |
| 10000 | shared | 0.69 | 0.69 | -0.1% |
| 100000 | overlap | 7.85 | 7.61 | -3.0% |
| 100000 | repeated | 38.04 | 38.74 | +1.8% |
| 100000 | shared | 8.90 | 8.41 | -5.5% |
| 1000000 | overlap | 163.91 | 161.72 | -1.3% |
| 1000000 | repeated | 1770.48 | 1776.12 | +0.3% |
| 1000000 | shared | 154.81 | 157.31 | +1.6% |

## Results: ovm-event-sync

| Event density | Baseline median ms | Current median ms | Change | Header calls baseline → current | Log calls | Baseline B/op | Current B/op | Baseline allocs/op | Current allocs/op | Baseline RSS MiB | Current RSS MiB |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| empty | 3.740 | 3.366 | -10.0% | 11 → 9 | 2 | 613732 | 583272 | 5770 | 4964 | 17.03 | 17.03 |
| sparse | 4.411 | 3.884 | -12.0% | 11 → 9 | 2 | 908812 | 802444 | 9285 | 7371 | 17.03 | 17.03 |
| dense | 67.486 | 55.546 | -17.7% | 11 → 9 | 2 | 59504888 | 47603448 | 644800 | 410174 | 31.33 | 29.36 |

Header calls fall from 11 to 9 for two batches: the loop no longer asks for the head and confirms the checkpoint before a batch that confirms it itself. The four boundary header calls of a batch are unchanged. The per-sample times of the short runs, in ms, sorted: empty baseline [2.72, 3.63, 3.7, 3.78, 3.9, 5.17], current [3.02, 3.23, 3.33, 3.4, 3.56, 3.64]; sparse baseline [3.34, 3.63, 3.7, 5.12, 6.67, 7.31], current [3.33, 3.51, 3.8, 3.96, 6.99, 8.26]. These runs last a few milliseconds and include one durable save, so single samples differ by more than the medians do.

## Correctness and limits

In every one of the 35 migrate and dump configurations the artifacts of all 18 samples are byte-identical (baseline, current `memory`, current `none`, including the runs with four readers and without the block cache), every artifact was read back by the verifier of its own implementation after timing and matched the reported summary, and the source database was byte-identical before and after. The overlay and retain parity run (60 observations) passed with matching bytes. All 36 sync samples matched independently constructed checkpoint bytes, and baseline and current checkpoints are identical in every density.

`make ci`, `make test-race` (root module and the pinned l2geth module) and `git diff --check` passed on the measured tree. The tests retain the cancellation, ordering, permit and bound checks of the traversal and add ones for the range window, the sharded preimage scan, descriptor budgets, reader directory identity, the dump address lookups made by the leaf readers and the sync loop.

This is local synthetic evidence. Every fixture fits in the page cache, is at most a few hundred megabytes and was freshly written, so the absolute times, the effect of `--readers` and above all of `--block-cache=false` say nothing about a production chaindata that is larger than memory. No public RPC, remote CI or production validation was performed.

## Raw results and reproduction

- [paired.json](paired.json): `migration_and_dump` holds every CLI sample, summary, binary and source hash and the code index samples; `ovm_event_sync` holds every sync sample with its request counts and environment.
- [allocations.txt](allocations.txt): complete raw output of every allocation, index and sync benchmark process.
- [parity.json](parity.json): `migration_and_dump` is the overlay and retain parity record; `ovm_event_sync` the checkpoint verification record.

Run from the candidate checkout with fresh output directories:

```sh
baseline=$(mktemp -d)
git archive 8c4faa6cc955b39f56189df893afdda2f93443da | tar -x -C "$baseline"
(cd "$baseline" && go build -trimpath -o base-l2state ./cmd/l2state \
  && go test -c -o base-migration.test ./internal/migration \
  && go build -trimpath -o base-verifyfile ./testdata/verifyfile \
  && cp "$OLDPWD/internal/ovmevents/sync_benchmark_test.go" internal/ovmevents/ \
  && go test -c -o base-ovmevents.test ./internal/ovmevents)
go test -c -o /tmp/current-ovmevents.test ./internal/ovmevents
PYTHONDONTWRITEBYTECODE=1 python3 scripts/benchmark_suite.py \
  --baseline-binary "$baseline/base-l2state" --baseline-test-binary "$baseline/base-migration.test" \
  --baseline-verifier "$baseline/base-verifyfile" --baseline-ref 8c4faa6cc955b39f56189df893afdda2f93443da \
  --pairs 6 --out /new/migration-benchmark-suite
PYTHONDONTWRITEBYTECODE=1 python3 scripts/benchmark_sync.py \
  --baseline "$baseline/base-ovmevents.test" --current /tmp/current-ovmevents.test \
  --baseline-ref 8c4faa6cc955b39f56189df893afdda2f93443da --pairs 6 --out /new/sync-benchmark-suite
```

This README and its three raw files replace superseded reports together; only the latest completed campaign is retained, without removing benchmark or test code.

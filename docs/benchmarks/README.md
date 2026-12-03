# Latest benchmark suite: source read path, account pipeline, dump address lookups and ovm-event-sync

Completed 2026-12-02 (UTC), started 2026-12-02T14:47:50Z, finished 2026-12-02T15:31:21Z. Baseline: `83dfda8db27630c822637cfbe3166c70895e581f`, the production code before this change. The candidate is this change merged with that commit; `paired.json` records the SHA-256 of each of its source files. Baseline sources were extracted with `git archive`; for the sync part only the candidate `sync_benchmark_test.go` harness was copied into that temporary checkout, and it is byte-identical to the baseline's own copy. No baseline production code or reference migration repository was modified.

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
| all migrate configurations at the harness allowance | -35.8% to -2.4% |
| best configuration | `32x1025-storage-w8-zstd` (-35.8%) |
| worst configuration | `1k-bytecode-w8-none` (-2.4%) |

| Configuration | Baseline s | Current `memory` s | Change | Current `none` s | Change | Baseline CPU s | Current `memory` CPU s | Baseline RSS MiB | Current `memory` RSS MiB | Current `none` RSS MiB |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 1k-bytecode-w8-zstd | 0.339 | 0.320 | -5.6% | 0.431 | +27.2% | 0.42 | 0.39 | 315 | 225 | 156 |
| 1k-bytecode-w8-none | 0.313 | 0.306 | -2.4% | 0.398 | +27.0% | 0.39 | 0.36 | 281 | 231 | 146 |
| 10k-w2-zstd | 0.192 | 0.141 | -26.7% | 0.142 | -25.8% | 0.20 | 0.16 | 55 | 45 | 46 |
| 10k-w8-zstd | 0.189 | 0.131 | -30.5% | 0.131 | -30.6% | 0.21 | 0.18 | 58 | 51 | 48 |
| 10k-w8-none | 0.198 | 0.138 | -30.3% | 0.142 | -28.2% | 0.21 | 0.19 | 56 | 48 | 47 |
| 100k-w8-zstd | 1.941 | 1.288 | -33.7% | 1.312 | -32.4% | 2.26 | 2.42 | 266 | 248 | 247 |
| 10k-codes-w8-zstd | 0.238 | 0.195 | -17.7% | 0.212 | -11.0% | 0.25 | 0.24 | 69 | 52 | 51 |
| 10k-codes-w8-none | 0.218 | 0.182 | -16.7% | 0.199 | -9.0% | 0.23 | 0.22 | 60 | 54 | 55 |
| 100k-codes-w8-zstd | 2.551 | 2.123 | -16.8% | 2.519 | -1.2% | 3.10 | 3.22 | 305 | 272 | 282 |
| 100k-codes-w8-none | 3.784 | 2.966 | -21.6% | 3.711 | -1.9% | 4.73 | 4.33 | 297 | 271 | 267 |
| 10k-codes-w8-zstd-alloc | 0.226 | 0.186 | -17.6% | 0.213 | -5.8% | 0.24 | 0.23 | 71 | 54 | 53 |
| 10k-codes-w8-none-alloc | 0.239 | 0.190 | -20.5% | 0.213 | -11.0% | 0.26 | 0.22 | 61 | 52 | 46 |
| 100k-codes-w8-zstd-alloc | 2.464 | 2.104 | -14.6% | 2.386 | -3.2% | 2.95 | 3.16 | 306 | 284 | 282 |
| 100k-codes-w8-none-alloc | 2.388 | 2.020 | -15.4% | 2.345 | -1.8% | 2.87 | 3.06 | 306 | 285 | 270 |
| 32x1025-storage-w8-zstd | 0.140 | 0.090 | -35.8% | 0.092 | -34.4% | 0.19 | 0.12 | 36 | 34 | 32 |
| 1m-storage-w8-zstd | 16.162 | 11.412 | -29.4% | 11.820 | -26.9% | 17.21 | 25.85 | 344 | 316 | 316 |
| 1m-storage-w8-none | 14.077 | 13.158 | -6.5% | 13.071 | -7.1% | 14.83 | 28.38 | 317 | 316 | 312 |
| 1m-storage-w8-zstd-overlay | 13.320 | 12.371 | -7.1% | 12.270 | -7.9% | 14.00 | 27.29 | 346 | 318 | 316 |

## Results: dump

| Like-for-like (current `none`) | Range of median change |
|---|---|
| all dump configurations at the harness allowance | -42.5% to -0.2% |
| best configuration | `dump-100k-w8-zstd` (-42.5%) |
| worst configuration | `dump-1k-bytecode-w8-none` (-0.2%) |

| Configuration | Baseline s | Current `memory` s | Change | Current `none` s | Change | Baseline CPU s | Current `memory` CPU s | Baseline RSS MiB | Current `memory` RSS MiB | Current `none` RSS MiB |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| dump-1k-bytecode-w8-zstd | 0.417 | 0.301 | -27.9% | 0.391 | -6.2% | 0.48 | 0.36 | 185 | 221 | 147 |
| dump-1k-bytecode-w8-none | 0.400 | 0.298 | -25.5% | 0.400 | -0.2% | 0.47 | 0.35 | 169 | 220 | 158 |
| dump-10k-w2-zstd | 0.165 | 0.098 | -40.3% | 0.100 | -38.9% | 0.15 | 0.12 | 48 | 39 | 39 |
| dump-10k-w8-zstd | 0.171 | 0.107 | -37.5% | 0.108 | -36.7% | 0.17 | 0.14 | 50 | 40 | 41 |
| dump-10k-w8-none | 0.179 | 0.104 | -41.8% | 0.106 | -40.9% | 0.18 | 0.15 | 44 | 40 | 40 |
| dump-100k-w8-zstd | 1.851 | 1.073 | -42.0% | 1.065 | -42.5% | 2.11 | 2.45 | 209 | 213 | 210 |
| dump-10k-codes-w8-zstd | 0.230 | 0.170 | -26.2% | 0.185 | -19.7% | 0.24 | 0.21 | 66 | 60 | 60 |
| dump-10k-codes-w8-none | 0.239 | 0.173 | -27.5% | 0.183 | -23.2% | 0.25 | 0.20 | 46 | 46 | 47 |
| dump-100k-codes-w8-zstd | 2.794 | 1.912 | -31.6% | 2.283 | -18.3% | 3.26 | 3.03 | 260 | 265 | 266 |
| dump-100k-codes-w8-none | 4.141 | 2.835 | -31.5% | 3.314 | -20.0% | 5.10 | 4.28 | 236 | 242 | 242 |
| dump-32x1025-storage-w8-zstd | 0.134 | 0.083 | -37.9% | 0.085 | -36.4% | 0.19 | 0.11 | 44 | 30 | 29 |
| dump-1m-storage-w8-zstd | 14.330 | 14.037 | -2.0% | 14.021 | -2.2% | 15.22 | 32.39 | 212 | 221 | 220 |
| dump-1m-storage-w8-none | 11.618 | 10.100 | -13.1% | 10.014 | -13.8% | 12.30 | 23.82 | 191 | 199 | 199 |

## Results: source read settings

The `1m-storage` fixtures hold more sorted tables than the harness allowance of 64. In the tables above both programs reopen tables on demand there: the candidate's parallel range readers change wall time by -29.4% to -2.2% and use 1.5 to 2.2 times the baseline's CPU time. An explicit allowance below the table count is reported in the progress log for that reason. The rows below let the current binary size its allowance from the table count and read through four handles; the baseline cannot.

| Configuration | Current-only arguments | Baseline s | Current `memory` s | Change | Current `none` s | Change | Baseline CPU s | Current `memory` CPU s | Baseline RSS MiB | Current `memory` RSS MiB |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 1m-storage-w8-zstd-readers4 | `--readers=4 --handles=0` | 13.095 | 5.326 | -59.3% | 5.349 | -59.2% | 13.75 | 21.84 | 347 | 380 |
| 1m-storage-w8-zstd-readers4-pinned | `--readers=4 --handles=0 --block-cache=false` | 13.074 | 4.836 | -63.0% | 4.867 | -62.8% | 13.72 | 19.47 | 347 | 258 |
| dump-1m-storage-w8-zstd-readers4 | `--readers=4 --handles=0` | 12.773 | 4.778 | -62.6% | 4.750 | -62.8% | 13.50 | 22.14 | 214 | 293 |
| dump-1m-storage-w8-zstd-readers4-pinned | `--readers=4 --handles=0 --block-cache=false` | 11.577 | 3.852 | -66.7% | 3.850 | -66.7% | 12.25 | 18.42 | 212 | 163 |

## Results: allocations

Median bytes and allocations per operation against the baseline: `BenchmarkMigrate` -7.2% bytes, -18.3% allocations (current `memory`); `BenchmarkDump` -4.4% bytes, -15.5% allocations (current `none`).

| Benchmark | Implementation | Samples | Median B/op | Min–max B/op | Median allocs/op | Min–max allocs/op |
|---|---|---:|---:|---:|---:|---:|
| BenchmarkDump | baseline | 90 | 38776276 | 38744520–38802856 | 204356 | 204255–204465 |
| BenchmarkDump | current-memory | 90 | 38120784 | 38092840–38141232 | 172759 | 172636–172836 |
| BenchmarkDump | current-none | 90 | 37070224 | 37048744–37099240 | 172735 | 172651–172839 |
| BenchmarkMigrate | baseline | 120 | 44201876 | 44024736–44233608 | 246342 | 241476–246748 |
| BenchmarkMigrate | current-memory | 120 | 41030568 | 40819408–41101144 | 201357 | 195651–203199 |
| BenchmarkMigrate | current-none | 120 | 39981616 | 39799232–40055680 | 201466 | 196394–203397 |

## Results: code index (control)

The code index is not changed by this work; these samples bound the noise of the machine (-4.0% to +2.4%).

| Distinct hashes | Mode | Baseline ms | Current ms | Change |
|---:|---|---:|---:|---:|
| 10000 | overlap | 0.81 | 0.80 | -1.7% |
| 10000 | repeated | 2.80 | 2.84 | +1.6% |
| 10000 | shared | 0.72 | 0.74 | +2.4% |
| 100000 | overlap | 8.20 | 8.01 | -2.3% |
| 100000 | repeated | 41.13 | 40.31 | -2.0% |
| 100000 | shared | 8.60 | 8.46 | -1.6% |
| 1000000 | overlap | 166.96 | 169.66 | +1.6% |
| 1000000 | repeated | 1830.71 | 1858.43 | +1.5% |
| 1000000 | shared | 167.53 | 160.76 | -4.0% |

## Results: ovm-event-sync

| Event density | Baseline median ms | Current median ms | Change | Header calls baseline → current | Log calls | Baseline B/op | Current B/op | Baseline allocs/op | Current allocs/op | Baseline RSS MiB | Current RSS MiB |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| empty | 4.846 | 3.823 | -21.1% | 11 → 9 | 2 | 669340 | 675184 | 5873 | 5076 | 17.02 | 17.02 |
| sparse | 4.614 | 4.481 | -2.9% | 11 → 9 | 2 | 924740 | 802384 | 9313 | 7339 | 17.02 | 17.02 |
| dense | 65.825 | 55.103 | -16.3% | 11 → 9 | 2 | 59510160 | 47560468 | 644882 | 410140 | 31.71 | 31.56 |

Header calls fall from 11 to 9 for two batches: the loop no longer asks for the head and confirms the checkpoint before a batch that confirms it itself. The four boundary header calls of a batch are unchanged. The per-sample times of the short runs, in ms, sorted: empty baseline [3.59, 3.96, 4.2, 5.49, 5.97, 8.55], current [3.36, 3.38, 3.81, 3.84, 4.91, 6.15]; sparse baseline [2.7, 3.86, 4.59, 4.64, 4.72, 6.07], current [3.59, 3.83, 4.44, 4.52, 6.09, 8.26]. These runs last a few milliseconds and include one durable save, so single samples differ by more than the medians do.

## Correctness and limits

In every one of the 35 migrate and dump configurations the artifacts of all 18 samples are byte-identical (baseline, current `memory`, current `none`, including the runs with four readers and without the block cache), every artifact was read back by the verifier of its own implementation after timing and matched the reported summary, and the source database was byte-identical before and after. The overlay and retain parity run (60 observations) passed with matching bytes. All 36 sync samples matched independently constructed checkpoint bytes, and baseline and current checkpoints are identical in every density.

`make ci`, `make test-race` (root module and the pinned l2geth module) and `git diff --check` passed on the measured tree. The tests retain the cancellation, ordering, permit and bound checks of the traversal and add ones for the range window, the sharded preimage scan, descriptor budgets, the pinned source directory, the output guard, the dump address lookups made by the leaf readers and the sync loop.

This is local synthetic evidence. Every fixture fits in the page cache, is at most a few hundred megabytes and was freshly written, so the absolute times, the effect of `--readers` and above all of `--block-cache=false` say nothing about a production chaindata that is larger than memory. No public RPC, remote CI or production validation was performed.

## Raw results and reproduction

- [paired.json](paired.json): `migration_and_dump` holds every CLI sample, summary, binary and source hash and the code index samples; `ovm_event_sync` holds every sync sample with its request counts and environment.
- [allocations.txt](allocations.txt): complete raw output of every allocation, index and sync benchmark process.
- [parity.json](parity.json): `migration_and_dump` is the overlay and retain parity record; `ovm_event_sync` the checkpoint verification record.

Run from the candidate checkout with fresh output directories:

```sh
baseline=$(mktemp -d)
git archive 83dfda8db27630c822637cfbe3166c70895e581f | tar -x -C "$baseline"
(cd "$baseline" && go build -trimpath -o base-l2state ./cmd/l2state \
  && go test -c -o base-migration.test ./internal/migration \
  && go build -trimpath -o base-verifyfile ./testdata/verifyfile \
  && cp "$OLDPWD/internal/ovmevents/sync_benchmark_test.go" internal/ovmevents/ \
  && go test -c -o base-ovmevents.test ./internal/ovmevents)
go test -c -o /tmp/current-ovmevents.test ./internal/ovmevents
PYTHONDONTWRITEBYTECODE=1 python3 scripts/benchmark_suite.py \
  --baseline-binary "$baseline/base-l2state" --baseline-test-binary "$baseline/base-migration.test" \
  --baseline-verifier "$baseline/base-verifyfile" --baseline-ref 83dfda8db27630c822637cfbe3166c70895e581f \
  --pairs 6 --out /new/migration-benchmark-suite
PYTHONDONTWRITEBYTECODE=1 python3 scripts/benchmark_sync.py \
  --baseline "$baseline/base-ovmevents.test" --current /tmp/current-ovmevents.test \
  --baseline-ref 83dfda8db27630c822637cfbe3166c70895e581f --pairs 6 --out /new/sync-benchmark-suite
```

This README and its three raw files replace superseded reports together; only the latest completed campaign is retained, without removing benchmark or test code.

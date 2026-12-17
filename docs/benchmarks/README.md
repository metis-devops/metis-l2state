# Performance comparison with main

Completed 2026-12-17. The baseline is the unmodified production
code from [main at 888534d](https://github.com/metis-devops/metis-l2state/commit/888534dd3c95e0b6ebcd8361f66825f0f6cd4f14).
The candidate is the perf source manifest recorded in [paired.json](paired.json).
Both used Go 1.27.4 and geth v1.17.11. The independent legacy integration
module retained its own pins. All results come from one local campaign.

## Findings

**The largest remaining cost is CPU time on large storage tries.** On
the restored snapshot perf used 22.0% more CPU time, finished 37.1%
sooner and used 24.2% less peak RSS. Both pairs moved in these directions,
though absolute times varied widely.

Across 62 matched synthetic comparisons, 47 reduced all three medians.
The median changes across cases were −32.9% CPU, −29.3% wall time and
−12.0% peak RSS. The increases were concentrated in a few workloads.

- **CPU.** All ten increases involved one million slots in one contract.
  Migration used 55.4–57.1% more CPU and dump used 66.7–68.9% more.
  Both commands finished 45.0–50.1% sooner. At the default migrate cache
  setting with zstd, CPU time rose from 15.01 to 23.32 seconds while
  wall time fell from 11.81 to 6.25 seconds. This amounts to about
  1.3 versus 3.7 CPU seconds per wall second.
- **Wall time.** The only four increases were the 64 KiB bytecode cases
  with the memory cache. Migration took 0.1–0.7% longer and dump took
  0.4–2.1% longer. The largest difference was about 5 ms. With the
  bytecode cache disabled, all four medians improved.
- **Memory.** Peak RSS was higher in all six rounds for each million-slot
  dump comparison. The median increases were 1.1–2.4%. The remaining
  increase was under 0.05% for uncompressed dump with 100,000 short
  codes and the memory cache.
- **Event sync.** Process CPU and elapsed time fell for all six histories.
  Peak RSS rose for the short sparse (+0.5%) and dense (+3.5%) histories.
  The dense increase was 1.62 MiB and appeared in 90 of 100 pairs.
- **Optional four-reader settings.** Against single-reader main, dump
  used up to 115.0% more CPU and 24.1% more peak RSS with the block cache
  enabled. Pinning table indexes and filters with the block cache off
  reduced the CPU increase to 65.2% for dump. All eight four-reader
  comparisons finished sooner and consumed more CPU than main. Reader
  count, table budgets and build all changed together.
- **Ordered index control.** All nine process elapsed medians rose.
  The largest increase was 6.0% (0.56 ms) for 10,000 shared hashes,
  where CPU rose 8.1% (0.71 ms). Only three of six pairs were higher
  on each measure. The index algorithm was unchanged.

## Restored state at block 23,182,122

| Round | Build | CPU s | Wall s | Peak RSS GiB |
| --- | --- | ---: | ---: | ---: |
| 0 | main | 527.908 | 353.159 | 21.878 |
| 0 | perf | 577.499 | 187.163 | 20.748 |
| 1 | perf | 878.953 | 377.236 | 13.072 |
| 1 | main | 666.014 | 544.277 | 22.727 |
| Median | main | 596.961 | 448.718 | 22.302 |
| Median | perf | 728.226 | 282.199 | 16.910 |
| Change | perf vs main | +22.0% | -37.1% | -24.2% |

Each process migrated the same closed LevelDB with one reader, eight
workers, 8,192 MiB of block cache, 8,192 handles, zstd and in-memory
bytecode. These budgets let both builds cover the restored table set.
The run used the matching event checkpoint, audit summary and repository
test runtime, with no alloc or retain override. The two rounds reversed
execution order. Two pairs cannot establish a general performance bound.

### Timing variation

| Round | Build | Validate and index s | Convert s | Write to completion s | CPU s per wall s |
| --- | --- | ---: | ---: | ---: | ---: |
| 0 | main | 294.803 | 4.311 | 52.138 | 1.49 |
| 0 | perf | 134.826 | 3.779 | 46.017 | 3.09 |
| 1 | perf | 315.521 | 4.852 | 54.251 | 2.33 |
| 1 | main | 486.154 | 4.509 | 50.854 | 1.22 |

The first three durations are differences between the corresponding
progress messages in the four timed CLI logs. These exclude startup
and shutdown. The last column uses whole-process CPU and wall time.
The two perf runs differ by about 181 seconds in validation and indexing
alone. The measurements do not isolate the cause of that variation.

### Input and output validation

The local dump predates the current canonical compression settings.
Both main and perf rejected a noncanonical compressed block. For fixture
preparation only, the unmodified restorer at
[46caeca](https://github.com/metis-devops/metis-l2state/commit/46caecad46eac2c9ccbd7e6ada85d55580c6a2dc)
validated the source dump with its own pinned dependencies. No validation
was disabled. It checked the embedded header RLP, genesis hash, storage
roots and state root before importing 32,649,233 preimages.
The independently pinned legacy reader then traversed 1,862,948
accounts, 30,638,364 slots and 19,882 distinct codes.
Its inventory, head and root matched the restorer.

All four timed artifacts and the untimed profiling output matched byte
for byte (1,234,263,380 bytes). Each passed independent readback.
The input copies and restored database had identical file hashes before
and after timing.

- The source root was `0x3bfc6320e507cc55567c2e0e524a33039af91706a2daefc627827f4992735460`.
- The final root was `0xed5b0350bbb9e4cfa612229ad77c6aefd035511f3427999e219dcfdf6260f2ae`.
- The output SHA-256 was `6a0645295c03eddae7bf9c89904d4f2e7c7a33c48f02afca15a048cfc65350b8`.

This is a state-only reconstruction with a new file layout. It omits
historical blocks and receipts. The migration measures operator-supplied
data locally and does not establish original-node or production performance.

## Synthetic migration and dump

| Comparison | Command | Cases | CPU Δ (higher) | Wall Δ (higher) | Peak RSS Δ (higher) | All lower |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Default code cache | migrate | 18 | -22.2% (3) | -26.5% (2) | -12.9% (0) | 13 |
| Default code cache | dump | 13 | -36.3% (2) | -32.0% (0) | -7.3% (2) | 11 |
| Default code cache | both | 31 | -32.6% (5) | -31.1% (2) | -9.6% (2) | 24 |
| Alternate code cache | migrate | 18 | -28.5% (3) | -28.1% (0) | -12.5% (0) | 15 |
| Alternate code cache | dump | 13 | -36.0% (2) | -24.9% (2) | -7.9% (3) | 8 |
| Alternate code cache | both | 31 | -33.1% (5) | -27.3% (2) | -12.3% (3) | 23 |
| All matched settings | migrate | 36 | -24.5% (6) | -28.1% (2) | -12.5% (0) | 28 |
| All matched settings | dump | 26 | -36.1% (4) | -31.9% (2) | -7.6% (5) | 19 |
| All matched settings | both | 62 | -32.9% (10) | -29.3% (4) | -12.0% (5) | 47 |
| Four readers vs one | migrate | 4 | +76.5% (4) | -66.3% (0) | -15.9% (2) | 0 |
| Four readers vs one | dump | 4 | +89.9% (4) | -71.5% (0) | -10.3% (2) | 0 |
| Four readers vs one | both | 8 | +81.5% (8) | -68.6% (0) | -15.9% (4) | 0 |

Each case compares one command, fixture, compression setting, worker
limit and bytecode cache mode. The default is `memory` for migrate
and `none` for dump. The alternate comparison reverses these two modes
on both builds. The table shows **the median of the per-case percentage
changes**. Parentheses count how many cases had a higher perf median.
Each case has equal weight. The four-reader settings have no matching
mode in main and stay separate.

### Where costs increased

This table lists **every matched increase** and the number of pairs
in which perf cost more. A higher median in one run does not prove a
persistent regression. All ten cases with a median increase
of at least 5% had higher CPU time in each of the six pairs. Smaller changes also appear here, even when the rounded
measurements are nearly identical.

| Metric | Command | Workload | Code cache | Main → perf | Absolute Δ | Higher pairs |
| --- | --- | --- | --- | ---: | ---: | ---: |
| CPU seconds | dump | 1m-storage-w8-none | memory | 13.5954 → 22.9587 (+68.9%) | +9.3633 | 6 / 6 |
| CPU seconds | dump | 1m-storage-w8-none | none | 13.6486 → 22.8752 (+67.6%) | +9.2267 | 6 / 6 |
| CPU seconds | dump | 1m-storage-w8-zstd | memory | 13.5782 → 22.6327 (+66.7%) | +9.0545 | 6 / 6 |
| CPU seconds | dump | 1m-storage-w8-zstd | none | 13.5942 → 22.6565 (+66.7%) | +9.0624 | 6 / 6 |
| CPU seconds | migrate | 1m-storage-w8-zstd-overlay | memory | 15.5832 → 24.4886 (+57.1%) | +8.9053 | 6 / 6 |
| CPU seconds | migrate | 1m-storage-w8-zstd-overlay | none | 15.5801 → 24.4688 (+57.1%) | +8.8887 | 6 / 6 |
| CPU seconds | migrate | 1m-storage-w8-none | none | 14.9582 → 23.3961 (+56.4%) | +8.4379 | 6 / 6 |
| CPU seconds | migrate | 1m-storage-w8-none | memory | 14.9682 → 23.4031 (+56.4%) | +8.4348 | 6 / 6 |
| CPU seconds | migrate | 1m-storage-w8-zstd | none | 15.0336 → 23.4185 (+55.8%) | +8.3849 | 6 / 6 |
| CPU seconds | migrate | 1m-storage-w8-zstd | memory | 15.0100 → 23.3226 (+55.4%) | +8.3126 | 6 / 6 |
| Wall seconds | dump | 1k-bytecode-w8-none | memory | 0.2440 → 0.2491 (+2.1%) | +0.0051 | 5 / 6 |
| Wall seconds | migrate | 1k-bytecode-w8-zstd | memory | 0.2796 → 0.2816 (+0.7%) | +0.0020 | 5 / 6 |
| Wall seconds | dump | 1k-bytecode-w8-zstd | memory | 0.2610 → 0.2621 (+0.4%) | +0.0011 | 4 / 6 |
| Wall seconds | migrate | 1k-bytecode-w8-none | memory | 0.2648 → 0.2651 (+0.1%) | +0.0003 | 5 / 6 |
| Peak RSS MiB | dump | 1m-storage-w8-zstd | memory | 212.46 → 217.62 (+2.4%) | +5.16 | 6 / 6 |
| Peak RSS MiB | dump | 1m-storage-w8-none | memory | 192.14 → 194.95 (+1.5%) | +2.81 | 6 / 6 |
| Peak RSS MiB | dump | 1m-storage-w8-zstd | none | 211.73 → 214.74 (+1.4%) | +3.01 | 6 / 6 |
| Peak RSS MiB | dump | 1m-storage-w8-none | none | 191.16 → 193.34 (+1.1%) | +2.19 | 6 / 6 |
| Peak RSS MiB | dump | 100k-codes-w8-none | memory | 255.67 → 255.80 (<0.05% higher) | +0.12 | 4 / 6 |

### Measurement method

There are 20 migration and 15 dump configurations. Each uses a fresh
LevelDB built by the pinned legacy fixture module. Both CLI binaries
run twice in each of six rounds. The same database serves all 24 fresh
processes for that configuration. The sequence was `AMNB MBNA NMAB ANBM BAMN BNMA`.
B and A are main with its default and alternate cache modes. M and N
are perf with memory and none. Each build and cache combination precedes
each other combination in three of six rounds.

Each CLI measurement covers execution through output sync and publication.
CPU is user plus system seconds per process. Wall time uses a monotonic
clock. Peak RSS measures the highest resident memory observed for a process.
The allocation benchmarks separately measure cumulative bytes allocated.
Independent artifact verification, hashing and fixture preparation run
outside timing. Output disk use is sampled every
20 ms. Caches were not flushed. All timed samples ran serially, including
the slowest synthetic CLI run of 12.020 s
(`1m-storage-w8-zstd-overlay`, `baseline`, pair 5). Machine load and cache state can vary.

Arrows show **main → perf** medians. Changes use unrounded values and
`100 × (perf median / main median − 1)`. The last column counts pairs
with a higher perf value out of six, in **CPU / wall / peak RSS** order.
The 31 matched single-reader workloads use a 64 MiB block cache and
64 handles on each build. The million-slot fixtures each had 79 table files,
exceeding that handle budget. The restored comparison uses larger budgets.

Workload names give the requested workers and compression. The
`1k-bytecode` cases have 1,024 distinct 64 KiB contracts. The `codes`
cases have distinct 10-byte codes. Storage cases use 32 contracts with
1,025 slots each or one with a million slots. The `alloc` cases apply
a no-op account overlay and `overlay` edits storage and code.

### Default bytecode cache

#### Migrate with memory cache

| Workload | CPU s | Wall s | Peak RSS MiB | Higher pairs |
| --- | ---: | ---: | ---: | ---: |
| 1k-bytecode-w8-zstd | 0.4882 → 0.4198 (-14.0%) | 0.2796 → 0.2816 (+0.7%) | 337.3 → 253.4 (-24.9%) | 0 / 5 / 0 |
| 1k-bytecode-w8-none | 0.4807 → 0.4111 (-14.5%) | 0.2648 → 0.2651 (+0.1%) | 313.9 → 255.8 (-18.5%) | 0 / 5 / 0 |
| 10k-w2-zstd | 0.3094 → 0.2191 (-29.2%) | 0.1546 → 0.1224 (-20.8%) | 71.8 → 62.1 (-13.5%) | 0 / 1 / 0 |
| 10k-w8-zstd | 0.3461 → 0.2427 (-29.9%) | 0.1356 → 0.1041 (-23.2%) | 72.1 → 63.2 (-12.3%) | 0 / 1 / 0 |
| 10k-w8-none | 0.3627 → 0.2418 (-33.3%) | 0.1397 → 0.1076 (-22.9%) | 70.9 → 60.5 (-14.6%) | 0 / 1 / 0 |
| 100k-w8-zstd | 3.4209 → 2.8125 (-17.8%) | 1.4253 → 0.8691 (-39.0%) | 277.2 → 260.4 (-6.0%) | 0 / 1 / 0 |
| 10k-codes-w8-zstd | 0.5038 → 0.3069 (-39.1%) | 0.1643 → 0.1338 (-18.5%) | 91.3 → 65.2 (-28.6%) | 0 / 1 / 0 |
| 10k-codes-w8-none | 0.4955 → 0.3111 (-37.2%) | 0.1566 → 0.1280 (-18.3%) | 76.0 → 64.1 (-15.7%) | 0 / 1 / 0 |
| 100k-codes-w8-zstd | 5.0030 → 3.9013 (-22.0%) | 1.7670 → 1.2128 (-31.4%) | 318.1 → 298.7 (-6.1%) | 0 / 1 / 0 |
| 100k-codes-w8-none | 4.9373 → 3.8285 (-22.5%) | 1.6901 → 1.1388 (-32.6%) | 297.7 → 283.3 (-4.9%) | 0 / 0 / 0 |
| 10k-codes-w8-zstd-alloc | 0.4914 → 0.3202 (-34.8%) | 0.1676 → 0.1414 (-15.6%) | 91.4 → 65.7 (-28.2%) | 0 / 1 / 0 |
| 10k-codes-w8-none-alloc | 0.4798 → 0.3071 (-36.0%) | 0.1593 → 0.1334 (-16.3%) | 76.5 → 64.3 (-16.0%) | 0 / 1 / 0 |
| 100k-codes-w8-zstd-alloc | 5.0678 → 3.9848 (-21.4%) | 1.8341 → 1.2875 (-29.8%) | 318.0 → 299.0 (-6.0%) | 0 / 0 / 0 |
| 100k-codes-w8-none-alloc | 4.9964 → 3.9274 (-21.4%) | 1.7738 → 1.2216 (-31.1%) | 325.7 → 281.5 (-13.6%) | 0 / 0 / 0 |
| 32x1025-storage-w8-zstd | 0.4468 → 0.1444 (-67.7%) | 0.1154 → 0.0721 (-37.5%) | 47.2 → 41.3 (-12.4%) | 0 / 1 / 0 |
| 1m-storage-w8-zstd | 15.0100 → 23.3226 (+55.4%) | 11.8115 → 6.2539 (-47.1%) | 351.6 → 328.7 (-6.5%) | 6 / 0 / 0 |
| 1m-storage-w8-none | 14.9682 → 23.4031 (+56.4%) | 11.7777 → 6.2848 (-46.6%) | 331.8 → 327.0 (-1.4%) | 6 / 0 / 0 |
| 1m-storage-w8-zstd-overlay | 15.5832 → 24.4886 (+57.1%) | 11.8960 → 6.5427 (-45.0%) | 352.5 → 327.5 (-7.1%) | 6 / 0 / 0 |

#### Dump with none cache

| Workload | CPU s | Wall s | Peak RSS MiB | Higher pairs |
| --- | ---: | ---: | ---: | ---: |
| 1k-bytecode-w8-zstd | 0.5767 → 0.3886 (-32.6%) | 0.3840 → 0.2615 (-31.9%) | 206.2 → 176.6 (-14.4%) | 0 / 0 / 0 |
| 1k-bytecode-w8-none | 0.5620 → 0.3780 (-32.7%) | 0.3657 → 0.2487 (-32.0%) | 185.6 → 167.8 (-9.6%) | 0 / 0 / 0 |
| 10k-w2-zstd | 0.2230 → 0.1456 (-34.7%) | 0.1100 → 0.0831 (-24.4%) | 67.8 → 57.3 (-15.5%) | 0 / 0 / 0 |
| 10k-w8-zstd | 0.2511 → 0.1599 (-36.3%) | 0.0954 → 0.0778 (-18.4%) | 70.0 → 57.8 (-17.5%) | 0 / 0 / 0 |
| 10k-w8-none | 0.2494 → 0.1571 (-37.0%) | 0.0928 → 0.0752 (-19.0%) | 58.6 → 55.7 (-5.0%) | 0 / 0 / 0 |
| 100k-w8-zstd | 3.5853 → 2.4216 (-32.5%) | 0.9837 → 0.4831 (-50.9%) | 222.2 → 221.9 (-0.2%) | 0 / 0 / 2 |
| 10k-codes-w8-zstd | 0.3984 → 0.2536 (-36.3%) | 0.1317 → 0.1138 (-13.6%) | 83.5 → 77.4 (-7.3%) | 0 / 0 / 0 |
| 10k-codes-w8-none | 0.3935 → 0.2485 (-36.8%) | 0.1235 → 0.1059 (-14.2%) | 66.3 → 60.8 (-8.3%) | 0 / 0 / 0 |
| 100k-codes-w8-zstd | 6.6896 → 4.0357 (-39.7%) | 1.6952 → 1.0673 (-37.0%) | 275.6 → 274.6 (-0.4%) | 0 / 0 / 1 |
| 100k-codes-w8-none | 6.6433 → 4.0262 (-39.4%) | 1.6113 → 1.0093 (-37.4%) | 254.2 → 253.0 (-0.5%) | 0 / 0 / 0 |
| 32x1025-storage-w8-zstd | 0.4037 → 0.1190 (-70.5%) | 0.0844 → 0.0554 (-34.4%) | 49.7 → 39.3 (-20.8%) | 0 / 0 / 0 |
| 1m-storage-w8-zstd | 13.5942 → 22.6565 (+66.7%) | 10.5965 → 5.2871 (-50.1%) | 211.7 → 214.7 (+1.4%) | 6 / 0 / 6 |
| 1m-storage-w8-none | 13.6486 → 22.8752 (+67.6%) | 10.6024 → 5.3607 (-49.4%) | 191.2 → 193.3 (+1.1%) | 6 / 0 / 6 |

### Alternate bytecode cache

#### Migrate with none cache

| Workload | CPU s | Wall s | Peak RSS MiB | Higher pairs |
| --- | ---: | ---: | ---: | ---: |
| 1k-bytecode-w8-zstd | 0.6241 → 0.4176 (-33.1%) | 0.4130 → 0.2796 (-32.3%) | 211.3 → 181.0 (-14.3%) | 0 / 0 / 0 |
| 1k-bytecode-w8-none | 0.6125 → 0.4069 (-33.6%) | 0.4011 → 0.2687 (-33.0%) | 191.6 → 166.8 (-12.9%) | 0 / 0 / 0 |
| 10k-w2-zstd | 0.3041 → 0.2232 (-26.6%) | 0.1542 → 0.1238 (-19.7%) | 71.2 → 62.2 (-12.7%) | 0 / 0 / 0 |
| 10k-w8-zstd | 0.3441 → 0.2394 (-30.4%) | 0.1350 → 0.1049 (-22.3%) | 71.5 → 63.1 (-11.7%) | 0 / 0 / 0 |
| 10k-w8-none | 0.3735 → 0.2490 (-33.3%) | 0.1431 → 0.1061 (-25.9%) | 69.8 → 60.4 (-13.5%) | 0 / 0 / 0 |
| 100k-w8-zstd | 3.3920 → 2.8135 (-17.1%) | 1.4110 → 0.8757 (-37.9%) | 275.9 → 260.4 (-5.6%) | 0 / 0 / 0 |
| 10k-codes-w8-zstd | 0.5205 → 0.3486 (-33.0%) | 0.1804 → 0.1533 (-15.0%) | 91.9 → 69.4 (-24.4%) | 0 / 0 / 0 |
| 10k-codes-w8-none | 0.5225 → 0.3242 (-38.0%) | 0.1741 → 0.1431 (-17.8%) | 74.6 → 63.6 (-14.8%) | 0 / 0 / 0 |
| 100k-codes-w8-zstd | 5.2296 → 4.1125 (-21.4%) | 2.0049 → 1.4267 (-28.8%) | 316.2 → 298.0 (-5.8%) | 0 / 0 / 0 |
| 100k-codes-w8-none | 5.1357 → 4.0314 (-21.5%) | 1.9376 → 1.3611 (-29.8%) | 323.4 → 279.4 (-13.6%) | 0 / 0 / 0 |
| 10k-codes-w8-zstd-alloc | 0.5024 → 0.3265 (-35.0%) | 0.1824 → 0.1530 (-16.1%) | 92.5 → 69.6 (-24.7%) | 0 / 0 / 0 |
| 10k-codes-w8-none-alloc | 0.5048 → 0.3216 (-36.3%) | 0.1759 → 0.1461 (-16.9%) | 74.9 → 63.5 (-15.2%) | 0 / 0 / 0 |
| 100k-codes-w8-zstd-alloc | 5.2718 → 4.2010 (-20.3%) | 2.0787 → 1.5105 (-27.3%) | 316.3 → 298.9 (-5.5%) | 0 / 0 / 0 |
| 100k-codes-w8-none-alloc | 5.1710 → 4.1535 (-19.7%) | 1.9935 → 1.4533 (-27.1%) | 319.1 → 279.8 (-12.3%) | 0 / 0 / 0 |
| 32x1025-storage-w8-zstd | 0.4568 → 0.1480 (-67.6%) | 0.1166 → 0.0725 (-37.8%) | 46.1 → 40.4 (-12.3%) | 0 / 0 / 0 |
| 1m-storage-w8-zstd | 15.0336 → 23.4185 (+55.8%) | 11.8412 → 6.2793 (-47.0%) | 356.1 → 324.5 (-8.9%) | 6 / 0 / 0 |
| 1m-storage-w8-none | 14.9582 → 23.3961 (+56.4%) | 11.7830 → 6.2754 (-46.7%) | 336.1 → 328.2 (-2.3%) | 6 / 0 / 0 |
| 1m-storage-w8-zstd-overlay | 15.5801 → 24.4688 (+57.1%) | 11.8788 → 6.5347 (-45.0%) | 355.0 → 325.0 (-8.5%) | 6 / 0 / 0 |

#### Dump with memory cache

| Workload | CPU s | Wall s | Peak RSS MiB | Higher pairs |
| --- | ---: | ---: | ---: | ---: |
| 1k-bytecode-w8-zstd | 0.4641 → 0.3960 (-14.7%) | 0.2610 → 0.2621 (+0.4%) | 332.5 → 245.9 (-26.0%) | 0 / 4 / 0 |
| 1k-bytecode-w8-none | 0.4459 → 0.3840 (-13.9%) | 0.2440 → 0.2491 (+2.1%) | 309.8 → 255.3 (-17.6%) | 0 / 5 / 0 |
| 10k-w2-zstd | 0.2226 → 0.1452 (-34.8%) | 0.1098 → 0.0824 (-24.9%) | 68.6 → 57.2 (-16.6%) | 0 / 1 / 0 |
| 10k-w8-zstd | 0.2548 → 0.1608 (-36.9%) | 0.0960 → 0.0781 (-18.7%) | 71.4 → 57.8 (-19.0%) | 0 / 1 / 0 |
| 10k-w8-none | 0.2474 → 0.1584 (-36.0%) | 0.0925 → 0.0760 (-17.8%) | 59.5 → 56.1 (-5.6%) | 0 / 1 / 0 |
| 100k-w8-zstd | 3.6328 → 2.4321 (-33.1%) | 0.9948 → 0.4851 (-51.2%) | 224.4 → 223.6 (-0.3%) | 0 / 0 / 1 |
| 10k-codes-w8-zstd | 0.3820 → 0.2423 (-36.6%) | 0.1169 → 0.1005 (-14.0%) | 85.1 → 78.2 (-8.1%) | 0 / 1 / 0 |
| 10k-codes-w8-none | 0.3765 → 0.2351 (-37.6%) | 0.1085 → 0.0924 (-14.8%) | 66.7 → 61.5 (-7.9%) | 0 / 1 / 0 |
| 100k-codes-w8-zstd | 6.4397 → 3.8008 (-41.0%) | 1.4491 → 0.8474 (-41.5%) | 278.3 → 276.6 (-0.6%) | 0 / 0 / 0 |
| 100k-codes-w8-none | 6.3573 → 3.7968 (-40.3%) | 1.3722 → 0.7899 (-42.4%) | 255.7 → 255.8 (<0.05% higher) | 0 / 0 / 4 |
| 32x1025-storage-w8-zstd | 0.3978 → 0.1193 (-70.0%) | 0.0845 → 0.0554 (-34.5%) | 51.0 → 39.4 (-22.7%) | 0 / 1 / 0 |
| 1m-storage-w8-zstd | 13.5782 → 22.6327 (+66.7%) | 10.5770 → 5.2877 (-50.0%) | 212.5 → 217.6 (+2.4%) | 6 / 0 / 6 |
| 1m-storage-w8-none | 13.5954 → 22.9587 (+68.9%) | 10.5642 → 5.3803 (-49.1%) | 192.1 → 195.0 (+1.5%) | 6 / 0 / 6 |

### Four readers compared with one

Only perf used four readers and automatic handle sizing. The pinned rows also disabled its block cache. Main used one reader, a 64 MiB cache and 64 handles. These rows combine resource settings with implementation changes.

#### Migrate

| Workload / cache | CPU s | Wall s | Peak RSS MiB | Higher pairs |
| --- | ---: | ---: | ---: | ---: |
| 1m-storage-w8-zstd-readers4 / memory | 15.0146 → 30.0056 (+99.8%) | 11.8326 → 4.4030 (-62.8%) | 352.4 → 365.3 (+3.7%) | 6 / 0 / 6 |
| 1m-storage-w8-zstd-readers4 / none | 14.9944 → 29.6445 (+97.7%) | 11.7981 → 4.3617 (-63.0%) | 355.6 → 358.8 (+0.9%) | 6 / 0 / 6 |
| 1m-storage-w8-zstd-readers4-pinned / memory | 14.9834 → 23.2554 (+55.2%) | 11.8021 → 3.5864 (-69.6%) | 351.6 → 236.7 (-32.7%) | 6 / 0 / 0 |
| 1m-storage-w8-zstd-readers4-pinned / none | 15.0198 → 23.0563 (+53.5%) | 11.8233 → 3.5556 (-69.9%) | 355.6 → 234.8 (-34.0%) | 6 / 0 / 0 |

#### Dump

| Workload / cache | CPU s | Wall s | Peak RSS MiB | Higher pairs |
| --- | ---: | ---: | ---: | ---: |
| 1m-storage-w8-zstd-readers4 / memory | 13.5818 → 29.1475 (+114.6%) | 10.5797 → 3.4228 (-67.6%) | 212.6 → 263.8 (+24.1%) | 6 / 0 / 6 |
| 1m-storage-w8-zstd-readers4 / none | 13.6572 → 29.3644 (+115.0%) | 10.6390 → 3.4427 (-67.6%) | 212.3 → 263.2 (+24.0%) | 6 / 0 / 6 |
| 1m-storage-w8-zstd-readers4-pinned / memory | 13.5772 → 22.4309 (+65.2%) | 10.5779 → 2.6051 (-75.4%) | 212.2 → 117.6 (-44.6%) | 6 / 0 / 0 |
| 1m-storage-w8-zstd-readers4-pinned / none | 13.6183 → 22.5025 (+65.2%) | 10.6181 → 2.6123 (-75.4%) | 211.9 → 115.2 (-45.6%) | 6 / 0 / 0 |

## Event synchronization

Both builds ran the same candidate benchmark against a local HTTP JSON-RPC
server with no added delay. Each process started at genesis without a
checkpoint and processed 1,000 blocks per batch. The sparse fixture has one
Approval and one Transfer every 200 blocks. The dense fixture has both in
every block. Main ran first in even-numbered pairs and perf ran first in
odd-numbered pairs, starting at zero.

### Higher medians relative to main

| Metric | Cases with higher median | Largest increase | Pairs higher in that case |
|---|---:|---|---:|
| Go time | 0 / 6 | — | — |
| process CPU | 0 / 6 | — | — |
| elapsed time | 0 / 6 | — | — |
| peak RSS | 2 / 6 | 2,000 dense (+3.5%) | 90 / 100 |

### Timings and memory

Arrows show **main → perf**. Percentages use unrounded medians. The Go
timer includes RPC calls, validation and a final durable save. Process
CPU sums user and system time per sample. Process elapsed time, CPU and
peak RSS also cover test startup, chain setup, the in-process server,
checkpoint verification and cleanup. The last column counts pairs with
a higher perf value in the order **Go time / CPU / elapsed time / RSS**.

| Blocks and history | Pairs | Go ms | Process CPU ms | Process elapsed ms | Peak RSS MiB | Higher pairs |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 2,000 empty | 100 | 11.670 → 10.882 (-6.8%) | 13.331 → 12.554 (-5.8%) | 22.636 → 21.674 (-4.2%) | 18.00 → 17.94 (-0.3%) | 17 / 23 / 21 / 33 |
| 2,000 sparse | 100 | 12.125 → 11.505 (-5.1%) | 15.302 → 14.501 (-5.2%) | 23.405 → 22.624 (-3.3%) | 19.30 → 19.40 (+0.5%) | 19 / 16 / 23 / 68 |
| 2,000 dense | 100 | 77.514 → 51.322 (-33.8%) | 107.025 → 74.362 (-30.5%) | 100.658 → 72.634 (-27.8%) | 46.60 → 48.22 (+3.5%) | 0 / 0 / 0 / 90 |
| 20,000 empty | 12 | 26.371 → 19.757 (-25.1%) | 61.066 → 53.669 (-12.1%) | 62.310 → 55.117 (-11.5%) | 36.53 → 34.94 (-4.4%) | 0 / 0 / 0 / 0 |
| 20,000 sparse | 12 | 30.453 → 22.535 (-26.0%) | 72.742 → 57.505 (-20.9%) | 66.064 → 58.433 (-11.6%) | 41.75 → 41.12 (-1.5%) | 0 / 0 / 0 / 2 |
| 20,000 dense | 12 | 627.665 → 383.026 (-39.0%) | 967.399 → 655.201 (-32.3%) | 773.203 → 521.363 (-32.6%) | 111.92 → 108.81 (-2.8%) | 0 / 0 / 0 / 2 |

### Paired timing differences and slow samples

Each difference is perf minus main within a pair. The middle 50% uses
inclusive quartiles. All samples are retained. The slowest timed sync for
each build includes its zero-based pair number.

| Blocks and history | Paired median ms | Middle 50% ms | Faster pairs | Slowest Go ms |
| --- | ---: | ---: | ---: | ---: |
| 2,000 empty | -0.825 | -1.290 to -0.290 | 83 | 14.226 (#81) → 13.332 (#31) |
| 2,000 sparse | -0.615 | -1.176 to -0.142 | 81 | 18.755 (#16) → 13.639 (#66) |
| 2,000 dense | -26.454 | -27.889 to -25.058 | 100 | 84.415 (#76) → 56.096 (#47) |
| 20,000 empty | -6.795 | -7.207 to -5.794 | 12 | 27.577 (#3) → 20.632 (#0) |
| 20,000 sparse | -7.726 | -8.687 to -6.861 | 12 | 33.202 (#9) → 24.284 (#1) |
| 20,000 dense | -242.480 | -247.912 to -236.796 | 12 | 689.937 (#10) → 428.291 (#10) |

### Requests and save time

The head already covers every batch in these fixtures. Main requests
the head every batch. Perf reuses the reported height while it covers the
next batch, retaining the checkpoint and endpoint checks around log reads.
Header and log counts exclude the initial chain ID call. Every sample
matched the counts shown below.

Save includes validation, encoding, file sync, atomic replacement and
parent directory sync. Other sync time subtracts the save from each Go
sample before taking the median, so the phase medians may not sum to the
overall median.

| Blocks and history | Events | Header calls | Log calls | Save ms | Other sync ms |
| --- | ---: | ---: | ---: | ---: | ---: |
| 2,000 empty | 0 | 11 → 9 | 2 → 2 | 9.163 → 8.890 (-3.0%) | 2.495 → 1.943 (-22.1%) |
| 2,000 sparse | 20 | 11 → 9 | 2 → 2 | 8.903 → 8.828 (-0.8%) | 3.206 → 2.630 (-18.0%) |
| 2,000 dense | 4,000 | 11 → 9 | 2 → 2 | 24.490 → 11.538 (-52.9%) | 53.245 → 39.739 (-25.4%) |
| 20,000 empty | 0 | 119 → 81 | 20 → 20 | 8.745 → 8.420 (-3.7%) | 17.029 → 11.343 (-33.4%) |
| 20,000 sparse | 200 | 119 → 81 | 20 → 20 | 9.110 → 8.726 (-4.2%) | 21.225 → 13.719 (-35.4%) |
| 20,000 dense | 40,000 | 119 → 81 | 20 → 20 | 151.820 → 31.281 (-79.4%) | 475.805 → 351.952 (-26.0%) |

### Allocations and checkpoint verification

The Go metrics count allocated bytes and objects during sync, including
the local server. Peak RSS appears in the process table above. All
672 runs matched the expected bytes encoded from independently constructed
records and passed strict checkpoint readback outside the Go timer.
The two builds produced identical SHA-256 hashes for each of the six
histories. Each checkpoint has one allowance and one member per pair of
events. [parity.json](parity.json) records the hashes.

| Blocks and history | B/op | Allocations/op |
| --- | ---: | ---: |
| 2,000 empty | 658,208 → 537,464 (-18.3%) | 5,844 → 3,599 (-38.4%) |
| 2,000 sparse | 1,056,936 → 858,128 (-18.8%) | 9,504.5 → 5,672 (-40.3%) |
| 2,000 dense | 59,564,836 → 46,334,328 (-22.2%) | 646,972 → 319,044 (-50.7%) |
| 20,000 empty | 4,115,160 → 2,467,112 (-40.0%) | 50,844 → 21,899.5 (-56.9%) |
| 20,000 sparse | 6,835,364 → 4,305,292 (-37.0%) | 84,064.5 → 38,595 (-54.1%) |
| 20,000 dense | 585,563,632 → 436,774,324 (-25.4%) | 6,459,907.5 → 3,191,999 (-50.6%) |

## Ordered code index

Both builds use the same ordered index implementation. Each workload ran
in six alternating pairs of fresh processes. The Go timer covers adding
references and traversing the ordered index. Process CPU, elapsed time
and peak RSS also cover generating the hashes, setup and checking the
result. No bytecode or database reads are simulated. These controls show
run-to-run variation even when the index algorithm is unchanged.

The shared case marks each hash for both stages. Overlap adds converted
and final references separately where applicable. Repeated adds each
shared reference ten times. The last column counts pairs with higher
perf values in the order **Go time / CPU / elapsed time / RSS**.

| Metric | Cases with higher median | Largest increase | Pairs higher in that case |
|---|---:|---|---:|
| Go time | 8 / 9 | 10,000 shared (+6.9%) | 4 / 6 |
| process CPU | 8 / 9 | 10,000 shared (+8.1%) | 3 / 6 |
| elapsed time | 9 / 9 | 10,000 shared (+6.0%) | 3 / 6 |
| peak RSS | 4 / 9 | 100,000 shared (+0.2%) | 4 / 6 |

| Hashes and pattern | Go ms | Process CPU ms | Process elapsed ms | Peak RSS MiB | Higher pairs |
| --- | ---: | ---: | ---: | ---: | ---: |
| 10,000 shared | 0.655 → 0.700 (+6.9%) | 8.820 → 9.532 (+8.1%) | 9.360 → 9.924 (+6.0%) | 18.10 → 18.08 (-0.1%) | 4 / 3 / 3 / 3 |
| 10,000 overlap | 0.682 → 0.672 (-1.5%) | 8.102 → 8.105 (<0.05% higher) | 8.279 → 8.315 (+0.4%) | 18.07 → 18.04 (-0.2%) | 1 / 3 / 4 / 1 |
| 10,000 repeated | 2.007 → 2.023 (+0.8%) | 9.408 → 9.511 (+1.1%) | 9.640 → 9.788 (+1.5%) | 18.11 → 18.04 (-0.4%) | 4 / 5 / 5 / 2 |
| 100,000 shared | 6.003 → 6.035 (+0.5%) | 19.648 → 19.817 (+0.9%) | 18.350 → 18.644 (+1.6%) | 30.59 → 30.66 (+0.2%) | 3 / 4 / 4 / 4 |
| 100,000 overlap | 6.432 → 6.442 (+0.2%) | 20.252 → 20.229 (-0.1%) | 19.204 → 19.207 (<0.05% higher) | 30.62 → 30.69 (+0.2%) | 5 / 3 / 4 / 3 |
| 100,000 repeated | 21.544 → 21.641 (+0.5%) | 35.320 → 35.636 (+0.9%) | 34.127 → 34.461 (+1.0%) | 30.64 → 30.48 (-0.5%) | 4 / 4 / 4 / 2 |
| 1,000,000 shared | 92.325 → 92.423 (+0.1%) | 152.296 → 152.601 (+0.2%) | 151.380 → 151.582 (+0.1%) | 217.73 → 217.62 (-0.1%) | 3 / 4 / 4 / 2 |
| 1,000,000 overlap | 98.973 → 99.418 (+0.4%) | 159.156 → 160.273 (+0.7%) | 158.309 → 159.382 (+0.7%) | 217.85 → 218.12 (+0.1%) | 4 / 4 / 4 / 5 |
| 1,000,000 repeated | 557.940 → 558.715 (+0.1%) | 619.173 → 620.014 (+0.1%) | 617.808 → 618.693 (+0.1%) | 217.91 → 217.93 (<0.05% higher) | 3 / 3 / 3 / 3 |

All 108 index runs completed the entry count and checksum checks. The
last column shows the slowest timed iteration and its zero-based pair
number for each build.

| Hashes and pattern | B/op | Allocations/op | Slowest Go ms |
| --- | ---: | ---: | ---: |
| 10,000 shared | 1,978,792 → 1,978,792 (0.0%) | 99 → 99 (0.0%) | 0.860 (#1) → 1.227 (#0) |
| 10,000 overlap | 1,978,792 → 1,978,792 (0.0%) | 99 → 99 (0.0%) | 0.698 (#1) → 0.686 (#1) |
| 10,000 repeated | 1,978,792 → 1,978,792 (0.0%) | 99 → 99 (0.0%) | 2.037 (#4) → 2.048 (#3) |
| 100,000 shared | 16,609,192 → 16,611,980 (<0.05% higher) | 641 → 644.5 (+0.5%) | 6.079 (#1) → 6.203 (#2) |
| 100,000 overlap | 16,609,192 → 16,609,192 (0.0%) | 641 → 641 (0.0%) | 6.467 (#0) → 6.779 (#1) |
| 100,000 repeated | 16,609,192 → 16,609,248 (<0.05% higher) | 641 → 641.5 (+0.1%) | 23.745 (#5) → 21.838 (#3) |
| 1,000,000 shared | 241,123,904 → 241,028,324 (<0.05% lower) | 9,189.5 → 9,190 (<0.05% higher) | 93.618 (#4) → 96.114 (#5) |
| 1,000,000 overlap | 241,077,452 → 241,173,144 (<0.05% higher) | 9,191.5 → 9,193 (<0.05% higher) | 100.033 (#0) → 102.273 (#4) |
| 1,000,000 repeated | 241,123,960 → 241,175,932 (<0.05% higher) | 9,190 → 9,193.5 (<0.05% higher) | 561.771 (#0) → 579.385 (#5) |

## Migration and dump allocation benchmarks

The 630 Go allocation samples are separate from the CLI measurements.
Each configuration repeats the same fixture with 10,000 slots in one
contract, two workers, a 16 MiB cache and zstd. The timer excludes
fixture creation, independent verification and cleanup. Each process
runs one iteration. Medians pool all repetitions of a command and
cache mode. Main uses its default code cache here. Arrows compare main with perf
in the matching mode. The other perf mode has no paired main measurement
in this allocation benchmark.

| Command | Matched cache | Samples per build and mode | Go ms | B/op | Allocations/op | Other perf mode B / allocations |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| migrate | memory | 120 | 40.918 → 35.816 (-12.5%) | 44,143,840 → 40,658,000 (-7.9%) | 244,635.5 → 191,257.5 (-21.8%) | 39,606,896 / 191,243.5 |
| dump | none | 90 | 28.843 → 26.856 (-6.9%) | 38,774,356 → 37,057,496 (-4.4%) | 204,436 → 172,722.5 (-15.5%) | 38,109,900 / 172,758 |

## Overlay and retention checks

All 60 additional artifacts passed independent readback. Each scenario
used the main default and both perf cache modes, each with two and eight
workers. Files were byte-identical across all six runs of each codec.
The summaries and final roots also matched across codecs. Source file
inventories and hashes were unchanged.

| Scenario | Uncompressed bytes | Zstd bytes | Artifacts checked |
| --- | ---: | ---: | ---: |
| empty | 303,374 | 21,867 | 12 |
| noop | 303,374 | 21,867 | 12 |
| split | 303,433 | 21,961 | 12 |
| retain-overlay | 303,556 | 22,118 | 12 |
| retain-only | 303,410 | 21,899 | 12 |

## Evidence and limits

- [paired.json](paired.json) records the four restored migrations, 840
  synthetic CLI processes, 672 event sync processes and 108 ordered-index
  samples with source manifests and binary hashes. Process commands for the
  private inputs are represented by the settings and reproduction steps.
- [allocations.txt](allocations.txt) contains 630 separate one-iteration
  migration and dump allocation samples plus the index and sync output.
- [parity.json](parity.json) records the artifact and checkpoint checks.
  All 840 synthetic CLI outputs passed independent verification. Within
  each configuration the bytes, summaries and final roots agreed across
  all 24 processes. Source file inventories and hashes were unchanged.

Local checks passed with `make ci`, `make test-race`,
`python3 scripts/benchmark_test.py` and `git diff --check`.
Remote CI, public RPC and production execution are outside this campaign.

## Reproduction

Use Bash, Python 3.11 or later and the recorded perf sources. The commands
build main from its Git archive and copy only the sync benchmark test
into that temporary tree to use identical timers and workloads. The
original test is restored before computing the source manifest. Go test
binaries built without `-trimpath` may change hash in a new directory.
The restored and synthetic runs use the same CLI binary hashes.

The restored run additionally needs the six local files with hashes
recorded under `restored.fixtures`. To reproduce only the synthetic
campaign, skip the restore, traversal, profiling and restored timing steps,
and omit `--restored` from the final consolidation. The temporary directory
can be removed after inspection.

```sh
set -eo pipefail
export GOTOOLCHAIN=go1.27.4 GOFLAGS=-buildvcs=false PYTHONDONTWRITEBYTECODE=1
unset GOGC GOMEMLIMIT GOMAXPROCS GOEXPERIMENT
campaign=$(mktemp -d)
main=888534dd3c95e0b6ebcd8361f66825f0f6cd4f14
echo "$main" > "$campaign/main-ref"
mkdir "$campaign/main"
git archive "$main" | tar -x -C "$campaign/main"
(
  cd "$campaign/main"
  go build -trimpath -o "$campaign/main-l2state" ./cmd/l2state
  go build -trimpath -o "$campaign/main-verifyfile" ./testdata/verifyfile
  go test -c -o "$campaign/main-migration.test" ./internal/migration
)
cp internal/ovmevents/sync_benchmark_test.go "$campaign/main/internal/ovmevents/"
(cd "$campaign/main"; go test -trimpath -c -o "$campaign/main-events.test" ./internal/ovmevents)
git show "$(cat "$campaign/main-ref")":internal/ovmevents/sync_benchmark_test.go > "$campaign/main/internal/ovmevents/sync_benchmark_test.go"
go build -trimpath -o "$campaign/perf-l2state" ./cmd/l2state
go build -trimpath -o "$campaign/perf-verifyfile" ./testdata/verifyfile
go test -trimpath -c -o "$campaign/perf-events.test" ./internal/ovmevents
PYTHONPATH=scripts python3 - "$campaign" <<'PY'
from benchmark_suite import source_manifest
from pathlib import Path
import sys,json
camp=Path(sys.argv[1])
identity=dict(commit=(camp/'main-ref').read_text().strip(),
              description='Original main production sources. Both event sync test binaries use the perf sync_benchmark_test.go harness.',
              source_sha256=source_manifest(camp/'main'))
(camp/'main.json').write_text(json.dumps(identity))
(camp/'current.json').write_text(json.dumps(source_manifest()))
PY
python3 - "$campaign" <<'PYTHON'
import json, sys
from pathlib import Path
d = Path(sys.argv[1])
data = json.loads(Path("docs/benchmarks/paired.json").read_text())["migration_dump"]
assert json.loads((d/"main.json").read_text())["source_sha256"] == data["baseline_identity"]["source_sha256"]
assert json.loads((d/"current.json").read_text()) == data["source_sha256"]
PYTHON

mkdir "$campaign/fixture-tools" "$campaign/inputs"
git archive 46caecad46eac2c9ccbd7e6ada85d55580c6a2dc | tar -x -C "$campaign/fixture-tools"
(cd "$campaign/fixture-tools" && go build -trimpath -o "$campaign/restorestate" ./testdata/restorestate)
for file in dump.zstd preimages.rlp.gz genesis-header.json target-block-header.json ovm-events.json ovm-audit-report.json; do
  cp "fixtures/$file" "$campaign/inputs/$file"
done
"$campaign/restorestate" --dump fixtures/dump.zstd --preimages fixtures/preimages.rlp.gz \
  --genesis fixtures/genesis-header.json --target fixtures/target-block-header.json \
  --out "$campaign/restored" > "$campaign/restore.log" 2>&1
(
  cd testdata/legacyintegration
  L2STATE_RESTORED_SOURCE="$campaign/restored" L2STATE_RESTORED_HANDLES=8192 \
    go test -timeout 90m -count=1 -v -run '^TestRestoredLegacyState$'
) > "$campaign/legacy.log" 2>&1 &
legacy=$!
go run ./testdata/dumpprofile --source "$campaign/restored" --out "$campaign/check.state" \
  --command migrate --ovm-events fixtures/ovm-events.json --audit fixtures/ovm-audit-report.json \
  --runtime internal/migration/testdata/wrapped.hex --profiles "$campaign/profile" --mode cpu \
  --workers 8 --cache-mb 8192 --handles 8192 --compression zstd \
  > "$campaign/profile.json" 2>"$campaign/profile.log" || { tail -16 "$campaign/profile.log"; wait "$legacy"; exit 1; }
"$campaign/perf-verifyfile" "$campaign/check.state" > "$campaign/check.json"
wait "$legacy"
tail -5 "$campaign/legacy.log"
python3 - "$campaign" <<'PY'
import json,sys
from pathlib import Path
c=Path(sys.argv[1])
assert json.loads((c/'check.json').read_bytes()) == json.loads((c/'profile.json').read_bytes())['Result']['summary']
print('profile artifact passed independent verification')
PY

python3 scripts/benchmark_mainnet.py \
  --baseline "$campaign/main-l2state" --current "$campaign/perf-l2state" \
  --verifier "$campaign/perf-verifyfile" --source "$campaign/restored" \
  --fixtures "$campaign/inputs" --runtime internal/migration/testdata/wrapped.hex \
  --pairs 2 --workers 8 --cache-mb 8192 --handles 8192 --out "$campaign/real"

main=$(cat "$campaign/main-ref")
python3 scripts/benchmark_sync.py \
  --baseline "$campaign/main-events.test" --current "$campaign/perf-events.test" \
  --baseline-ref "$main" --baseline-identity "$campaign/main.json" \
  --pairs 100 --catchup-pairs 12 --out "$campaign/event-sync"
python3 scripts/benchmark_suite.py \
  --baseline-binary "$campaign/main-l2state" \
  --baseline-test-binary "$campaign/main-migration.test" \
  --baseline-verifier "$campaign/main-verifyfile" \
  --baseline-ref "$main" --baseline-identity "$campaign/main.json" \
  --both-baseline-caches --pairs 6 --out "$campaign/migration-dump"

python3 scripts/benchmark_report.py \
  --migration-dump "$campaign/migration-dump" --event-sync "$campaign/event-sync" \
  --restored "$campaign/real" --out "$campaign/results"
```

# KURA-04 — Measure value-log locality in ordered scans

Keep one positioned read per small external result. Sequential and compacted data offer many contiguous pairs, but consuming those pairs would require looking ahead and retaining a later record before the iterator is asked for it. Shuffled million-key data offers very few pairs.

- Parent `c642a6acbb232db475168796fb69c42a2932ac90`
- Measured diagnostics commit `f720864a7468698ab79a06c3934ddbe171d8e238`

## Remaining scan cost

On the parent, a separate CPU capture of 8,192 verified mixed million-key scans of 1,000 keys sampled 1.74 s in the value-log positioned read path and 0.09 s in index positioned reads. Value-log reads account for 95% of the 1.83 s attributed to the focused scan stack and 40% of the 4.33 s capture, which includes database population. The sample proportions establish the dominant measured stack. The timing table below gives the uninstrumented scan wall times. In the accompanying allocation-space profile, the value log accounted for 2,222 MiB and index page reads for 445 MiB of sampled allocation estimates through the focused scan stack. The value-log allocation is the owned payload described in KURA-03. [Raw diagnostics](kura-04-focused.txt)

The other million-key layouts were profiled in separate processes, also at 8,192 verified 1,000-key scans. The raw diagnostics contain the full focused call stacks.

| Layout | Value-log positioned samples | Index positioned samples | Sampled CPU in full capture |
|---|---:|---:|---:|
| Sequential | 1.74 s | 0.09 s | 4.33 s |
| Shuffled | 2.20 s | 0 s sampled | 13.94 s |
| Overwritten | 2.00 s | 0.13 s | 7.65 s |
| Compacted | 2.03 s | 0 s sampled | 8.37 s |

## Layout and read counts

The diagnostic uses the same 32/512-byte alternating values, four-byte keys, seeded 256 scan starts, and durable batches of up to 4,096 as the million-key workload. The small fixture has 16,384 keys so shuffled insertion spans four batches and stays within the page cache. The overwritten fixture starts sequentially and replaces a seeded quarter of the keys in shuffled order, with equal value lengths and bytes. The compacted fixture rebuilds that same overwritten store. All timed scans use the public iterator and verify every result. Setup and compaction run outside the scan timers. The diagnostic observes value-log offsets from the same immutable root in a separate run.

The model counts forward adjacency in scan order, including across inline entries. Read groups never cross a noncontiguous offset or the scan bound. The pair model allows two adjacent records, and the leaf pair model limits that to one index leaf. The 4 KiB model packs as many adjacent records as fit, up to seven for this fixture. These are best-case positioned request counts under the respective limits, excluding index reads. All full-window models request exactly 26,300 or 263,000 logical value-log bytes per scan, with zero bytes from gaps. First-external bytes model the same-leaf pair path when the caller closes after the first external result. The current iterator requests 526 bytes in that case. File offsets describe contiguity within the log.

| Fixture | Layout | Keys | Adjacent % | Largest run | Pair reads | Same-leaf pair reads | ≤4 KiB reads | First-external B |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| Small | Sequential | 100 | 100.00 | 50 | 25.00 | 25.86 | 8.00 | 1,027.00 |
| Small | Sequential | 1,000 | 100.00 | 500 | 250.00 | 258.60 | 72.00 | 1,038.00 |
| Small | Shuffled | 100 | 25.39 | 6 | 40.11 | 40.27 | 37.56 | 657.50 |
| Small | Shuffled | 1,000 | 24.94 | 7 | 400.70 | 402.60 | 375.50 | 657.50 |
| Small | Overwritten | 100 | 62.14 | 28 | 31.64 | 32.03 | 20.80 | 838.30 |
| Small | Overwritten | 1,000 | 62.31 | 28 | 314.40 | 318.20 | 203.60 | 840.40 |
| Small | Compacted | 100 | 100.00 | 50 | 25.00 | 25.46 | 8.00 | 1,048.00 |
| Small | Compacted | 1,000 | 100.00 | 500 | 250.00 | 250.40 | 72.00 | 1,044.00 |
| Million | Sequential | 100 | 100.00 | 50 | 25.00 | 25.87 | 8.00 | 1,031.00 |
| Million | Sequential | 1,000 | 100.00 | 500 | 250.00 | 258.60 | 72.00 | 1,034.00 |
| Million | Shuffled | 100 | 0.36 | 2 | 49.82 | 49.83 | 49.82 | 526.00 |
| Million | Shuffled | 1,000 | 0.40 | 3 | 498.00 | 498.00 | 498.00 | 530.10 |
| Million | Overwritten | 100 | 56.74 | 32 | 34.08 | 34.37 | 23.53 | 799.30 |
| Million | Overwritten | 1,000 | 56.43 | 33 | 338.90 | 342.10 | 232.80 | 799.30 |
| Million | Compacted | 100 | 100.00 | 50 | 25.00 | 25.44 | 8.00 | 1,044.00 |
| Million | Compacted | 1,000 | 100.00 | 500 | 250.00 | 250.50 | 72.00 | 1,042.00 |

In a million-key 1,000-key scan, ideal same-leaf pairs would save about 241 requests after sequential writes, 158 after partial overwrites, 250 after compaction, and two after shuffled writes. At 16,384 keys, shuffled records still have 25% adjacency because each durable batch lays out its own records in key order. Only about 0.4% of consecutive external references were adjacent after shuffled million-key insertion, which splits the keyspace among many more batches. Compaction restored full adjacency and shrank the overwritten million-key fixture from 1,358,923,544 to 298,500,032 combined index and log bytes. The layout run recorded 1.20 s for that compaction and 58 ms for the small fixture. Those times describe one compaction per fixture.

The following verified times are median [minimum–maximum] over three runs per workload. Each run uses 256 scans. The shuffled million-key ranges are sensitive to fixture cache state. Its first 100-key and 1,000-key observations took 2,009 and 2,316 µs, while the final observations took 34 and 322 µs.

| Fixture | Layout | Keys | µs per scan | B/key | Allocations/key |
|---|---|---:|---:|---:|---:|
| Small | Sequential | 100 | 38.60 [34.26–48.87] | 312.40 | 2.07 |
| Small | Sequential | 1,000 | 251.88 [251.79–269.09] | 308.44 | 2.01 |
| Small | Shuffled | 100 | 29.13 [28.20–32.87] | 312.40 | 2.07 |
| Small | Shuffled | 1,000 | 253.70 [253.52–257.88] | 308.44 | 2.01 |
| Small | Overwritten | 100 | 28.80 [28.04–31.92] | 312.40 | 2.07 |
| Small | Overwritten | 1,000 | 254.72 [253.94–257.28] | 308.44 | 2.01 |
| Small | Compacted | 100 | 27.52 [26.56–30.20] | 311.44 | 2.06 |
| Small | Compacted | 1,000 | 260.30 [258.48–260.60] | 308.35 | 2.01 |
| Million | Sequential | 100 | 30.89 [28.69–40.05] | 312.40 | 2.07 |
| Million | Sequential | 1,000 | 284.75 [280.08–289.12] | 361.18 | 2.08 |
| Million | Shuffled | 100 | 146.21 [33.59–2009.00] | 312.40 | 2.07 |
| Million | Shuffled | 1,000 | 348.91 [322.11–2316.23] | 308.44 | 2.01 |
| Million | Overwritten | 100 | 29.25 [28.28–35.39] | 312.40 | 2.07 |
| Million | Overwritten | 1,000 | 305.15 [300.51–308.84] | 361.19 | 2.08 |
| Million | Compacted | 100 | 26.99 [26.87–30.48] | 312.40 | 2.07 |
| Million | Compacted | 1,000 | 274.71 [273.37–282.65] | 308.44 | 2.01 |

## Bounded batching assessment

A warm file microbenchmark read two contiguous 526-byte records in one call or two. Both arms checked the same payload bytes, used a private 1,052-byte stack buffer, and requested the same 1,052 bytes. The diagnostic isolates positioned I/O and byte comparison. Public iterator traversal, checksum validation, and owned result materialization are outside both arms. Two calls took a median 672.5 ns [661.5–800.8], and one contiguous call took 361.1 ns [359.4–363.6], with zero heap allocations in either arm. Applying the difference to the estimated 241 same-leaf pairs gives a ceiling of about 75 µs per ordered 1,000-key scan out of the 285 µs measured by the verified iterator. The analogous shuffled estimate is below 1 µs. Actual savings would depend on the cost of finding the pair and staging its record.

Closing after the first external result would increase mean requested bytes in the million-key fixture from 526 to 1,034 for sequential, 1,042 for compacted, 799 for overwritten, and 530 for shuffled scans of a declared 1,000-key range. A fully populated seven-record read would request 3,682 bytes for that same one-result consumption. The full-window savings therefore favor ordered scans that callers consume to completion. An unconditional 4 KiB read window would request 7.8 times a single record's bytes even when the next required offset falls outside the window.

A same-leaf pair is the smallest promising candidate. The cursor currently discovers one key on demand. Pairing requires inspecting later keys and the upper bound before reading the current key's value, including an inline key between the two external records in this workload. Peeking and revisiting repeats leaf decoding. Advancing the cursor requires holding pending entries so that the next call still returns keys in order. The second record also needs to remain live across calls, about 526 bytes of raw data in this fixture if kept for deferred validation, or its owned result if validated and allocated early. The full pair requires 1,052 bytes, which exceeds the existing 1 KiB temporary used for a single read. Partial or failed pair reads need the existing single-record path for the current entry so a later record's failure does not suppress a valid result. A later corrupt cell, bad checksum, or key mismatch must surface at its original position. Under this API the caller can stop after any result, and the eager second read would still take place.

The modest estimated benefit for shuffled data, early-stop amplification even within one leaf, and the state needed to preserve lazy validation favor the current path. An explicit request for multiple results would let the caller commit to consuming them. That would entail an API decision beyond this task. The existing snapshot pin, value-log checks, ownership and durable publication continue to serve every scan.

## Original million-key guardrail

Apple M3, macOS 26.5.2, Go 1.27.2 darwin/arm64, local APFS. Each revision was compiled from its Git archive with the original comparison and bbolt v1.5.0. Runs used the same Go caches, temporary volume, deterministic fixtures, batch sizes, durability, and verification. Fresh test processes ran sequentially, three per revision in parent, candidate, candidate, parent, parent, candidate order. The reported medians include the observed minimum and maximum. [Raw million-key observations](kura-04-million.txt)

| Engine | Workload | Metric | Parent | Candidate | Change |
|---|---|---|---:|---:|---:|
| Kura | Read/Point | p50-ns | 1,791 [1,791–1,792] | 1,833 [1,792–1,875] | +2.35% |
| Kura | Read/Point | p99-ns | 4,375 [4,333–4,500] | 4,500 [4,458–4,542] | +2.86% |
| Kura | Read/Scan100 | scans/s | 34,143 [33,895–34,845] | 33,889 [33,852–34,818] | -0.74% |
| Kura | Read/Scan100 | keys/s | 3,414,300 [3,389,512–3,484,494] | 3,388,914 [3,385,161–3,481,809] | -0.74% |
| Kura | Read/Scan1000 | scans/s | 3,493 [3,458–3,513] | 3,425 [3,340–3,471] | -1.95% |
| Kura | Read/Scan1000 | keys/s | 3,493,267 [3,457,590–3,513,091] | 3,425,108 [3,340,151–3,471,151] | -1.95% |
| Kura | SequentialWrite | writes/s | 198,850 [189,613–201,704] | 197,477 [190,921–197,862] | -0.69% |
| Kura | SequentialWrite | total-B | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] | +0.00% |
| Kura | RandomWrite | writes/s | 92,630 [92,241–93,668] | 93,061 [90,105–93,915] | +0.47% |
| Kura | RandomWrite | total-B | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] | +0.00% |
| bbolt | Read/Point | p50-ns | 1,292 [1,292–1,334] | 1,334 [1,333–1,375] | +3.25% |
| bbolt | Read/Point | p99-ns | 2,875 [2,750–3,708] | 2,875 [2,750–3,000] | +0.00% |
| bbolt | Read/Scan100 | scans/s | 121,217 [116,192–122,137] | 119,255 [119,088–121,274] | -1.62% |
| bbolt | Read/Scan100 | keys/s | 12,121,688 [11,619,199–12,213,746] | 11,925,464 [11,908,827–12,127,431] | -1.62% |
| bbolt | Read/Scan1000 | scans/s | 12,000 [11,868–12,171] | 12,226 [11,772–12,598] | +1.88% |
| bbolt | Read/Scan1000 | keys/s | 11,999,836 [11,867,877–12,171,470] | 12,226,087 [11,772,167–12,598,012] | +1.89% |
| bbolt | SequentialWrite | writes/s | 292,491 [290,263–293,083] | 293,354 [284,994–294,559] | +0.30% |
| bbolt | SequentialWrite | total-B | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] | +0.00% |
| bbolt | RandomWrite | writes/s | 51,516 [47,214–51,893] | 51,285 [51,251–51,843] | -0.45% |
| bbolt | RandomWrite | total-B | 496,877,568 [496,877,568–496,877,568] | 496,877,568 [496,877,568–496,877,568] | +0.00% |

| Engine | Workload | Parent B / allocs per unit | Candidate B / allocs per unit |
|---|---|---:|---:|
| Kura | Read/Point | 3,608.97 [3,608.97–3,608.97] / 5.84 [5.84–5.84] | 3,608.97 [3,608.97–3,608.97] / 5.84 [5.84–5.84] |
| Kura | Read/Scan100 | 402.33 [402.33–402.33] / 2.20 [2.20–2.20] | 402.33 [402.33–402.33] / 2.20 [2.20–2.20] |
| Kura | Read/Scan1000 | 367.99 [367.99–367.99] / 2.10 [2.10–2.10] | 367.99 [367.99–367.99] / 2.10 [2.10–2.10] |
| Kura | SequentialWrite | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] |
| Kura | RandomWrite | 25,384.26 [25,384.25–25,384.26] / 5.43 [5.43–5.43] | 25,384.26 [25,384.25–25,384.26] / 5.43 [5.43–5.43] |
| bbolt | Read/Point | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] |
| bbolt | Read/Scan100 | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] |
| bbolt | Read/Scan1000 | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] |
| bbolt | SequentialWrite | 525.35 [525.33–525.41] / 4.25 [4.25–4.25] | 525.41 [525.37–525.43] / 4.25 [4.25–4.25] |
| bbolt | RandomWrite | 7,546.61 [7,546.53–7,547.01] / 8.34 [8.34–8.34] | 7,547.05 [7,546.07–7,547.56] / 8.34 [8.34–8.34] |

Point figures are per Get, scan allocations are per returned key, and write allocations are per mutation. All Kura timing medians moved by less than 3%, and all paired bbolt timing medians moved by less than 4%. The exact footprints and Kura allocation totals at the reported precision match. The candidate diff contains only diagnostic benchmarks. The results show the run-to-run envelope for this source revision.

The full paired process peaked at a median 775.92 MiB [774.77–777.98] for the parent and 776.97 MiB [773.22–820.78] for the candidate. The other two candidate peaks were 773.22 and 776.97 MiB. These process peaks include both engines, setup, and all workload phases. The verified scan retains one caller-owned allocation per result field as before. A live-iterator probe for hypothetical read staging is outside these data.

## Validation and reproduction

- Passed native tests, race tests, vet, bbolt-tagged tests, formatting, and diff checks. Linux arm64 and amd64 test binaries cross-compiled. Native Linux execution, a separate process-kill suite, and hosted CI were unavailable in this checkout.
- Existing tests exercise record bounds, checksums, key matching, partial reads and concurrent append, as well as public result ownership and pinned readers across writes, compaction and close. The added diagnostics verify logical scan results and compare true positioned reads at measured physical layouts.
- The I/O counts are application-level projections. Timed scans run with the OS cache left in place after population. Kernel or device I/O tracing was unavailable. Memory estimates for batching describe the bytes a live iterator would have to hold. The candidate adds diagnostic benchmarks and keeps the production reader identical.

Run the original comparison by building each measured revision with the alternate module and running fresh processes in the recorded order. Run diagnostics and profiling in separate processes.

```sh
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$test_binary"
"$test_binary" -test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$' \
  -test.benchtime=1x -test.benchmem

go test -run '^$' -bench '^BenchmarkScanIO$/././^Layout(100|1000)$' -benchtime=1x
go test -run '^$' -bench '^BenchmarkScanIO$/././^Scan(100|1000)$' \
  -benchtime=256x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkLog_PositionedPair$' \
  -benchtime=200000x -count=5 -benchmem ./internal/valuelog

profile_dir=$(mktemp -d)
go test -run '^$' -bench '^BenchmarkReadStages$/^VerifiedScan$' -benchtime=8192x \
  -cpuprofile "$profile_dir/scan.cpu" -memprofile "$profile_dir/scan.mem" -o "$profile_dir/scan.test"
go tool pprof -top -focus=benchmarkScanPath "$profile_dir/scan.test" "$profile_dir/scan.cpu"
go tool pprof -top -focus=benchmarkScanPath -sample_index=alloc_objects \
  "$profile_dir/scan.test" "$profile_dir/scan.mem"
go tool pprof -top -focus=benchmarkScanPath -sample_index=alloc_space \
  "$profile_dir/scan.test" "$profile_dir/scan.mem"
```

For the layout profiles, replace the benchmark expression with
`^BenchmarkScanIO$/^Million$/^<layout>$/^Scan1000$`, using a separate process
for each of Shuffled, Overwritten, and Compacted.

KURA-05 should confirm whether uncached page allocation and cache mutation dominate random lookup allocations. The observed value-log adjacency is specific to scan layouts and does not address that point-read cost.

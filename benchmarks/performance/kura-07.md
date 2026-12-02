# KURA-07 — Read convergence gate

- KURA-00 baseline `9f7f7da49b92be108d46f1b70acc912108169592` includes the original read and write code from `1b1d94c`.
- Immediate parent and gate measurement `2eb00d82f9a48bb68c2f4989d3fa7afa03e9ee35` is the verified KURA-06 tip. KURA-07 records the gate evidence and roadmap outcome. The code measured at the immediate parent also serves as the gate candidate.

## Matched million-key comparison

Apple M3 MacBook Air on AC, macOS 26.5.2, Go 1.27.2 darwin/arm64, local APFS, bbolt v1.5.0. Each build came from its exact Git archive. Six fresh processes ran serially in baseline, gate, gate, baseline, baseline, gate order. Both revisions used the same seeded workloads, 4,096-mutation batch limit, durable commit and verification, owned results, cache capacity and warm OS cache after population. The Kura and bbolt benchmark code and modules are identical between trees. Fresh processes avoid carrying a read fixture's cache across observations as the grouped KURA-00 runs did. Compare results within this series.

Cells show medians [minimum–maximum]. The percentage column is the change in the Kura median. Each raw row includes the entire benchmark output. [Raw full runs](kura-07-million.txt)

| Workload | Kura baseline | Kura gate | Kura change | bbolt paired with baseline | bbolt paired with gate |
|---|---:|---:|---:|---:|---:|
| Point p50 (ns) | 1,958 [1,917–1,958] | 1,833 [1,750–1,833] | -6.4% | 1,375 [1,292–1,417] | 1,375 [1,333–1,375] |
| Point p99 (ns) | 5,125 [5,125–5,125] | 4,584 [4,541–4,667] | -10.6% | 2,833 [2,708–3,916] | 3,167 [3,083–3,875] |
| 100-key scans/s | 20,245 [20,207–20,284] | 34,419 [34,116–34,611] | +70.0% | 115,142 [102,787–118,247] | 117,120 [115,069–120,549] |
| 100-key keys/s | 2,024,502 [2,020,680–2,028,386] | 3,441,920 [3,411,628–3,461,096] | +70.0% | 11,514,239 [10,278,714–11,824,704] | 11,712,002 [11,506,916–12,054,859] |
| 1,000-key scans/s | 2,032 [1,921–2,076] | 3,509 [3,395–3,531] | +72.7% | 11,527 [11,391–12,283] | 11,624 [9,185–11,895] |
| 1,000-key keys/s | 2,031,681 [1,920,923–2,076,092] | 3,509,018 [3,395,225–3,530,582] | +72.7% | 11,526,880 [11,390,666–12,282,522] | 11,623,683 [9,185,092–11,895,358] |
| Sequential writes/s | 197,038 [195,737–197,557] | 194,247 [191,891–196,089] | -1.4% | 281,136 [280,659–282,725] | 282,792 [281,866–285,563] |
| Shuffled writes/s | 92,420 [92,413–93,120] | 92,809 [88,903–92,825] | +0.4% | 51,547 [51,448–51,787] | 51,293 [50,094–51,446] |
| Sequential file size (B) | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] | +0.0% | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] |
| Shuffled file size (B) | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] | +0.0% | 496,877,568 [496,877,568–496,877,568] | 496,877,568 [496,877,568–496,877,568] |

Allocated bytes / allocations, normalized to one operation.

| Operation | Kura baseline | Kura gate | bbolt paired with baseline | bbolt paired with gate |
|---|---:|---:|---:|---:|
| Point Get | 3,616.92 [3,616.92–3,616.92] / 6.34 [6.34–6.34] | 3,608.97 [3,608.97–3,608.97] / 5.29 [5.29–5.29] | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] |
| 100-key scan, per key | 414.33 [414.33–414.33] / 2.70 [2.70–2.70] | 402.33 [402.33–402.33] / 2.19 [2.19–2.19] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] |
| 1,000-key scan, per key | 379.99 [379.99–379.99] / 2.60 [2.60–2.60] | 367.99 [367.99–367.99] / 2.09 [2.09–2.09] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] |
| Sequential write, per mutation | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 525.43 [525.37–525.44] / 4.25 [4.25–4.25] | 525.41 [525.38–525.41] / 4.25 [4.25–4.25] |
| Shuffled write, per mutation | 25,384.25 [25,384.25–25,384.26] / 5.43 [5.43–5.43] | 25,384.26 [25,384.25–25,384.26] / 4.96 [4.96–4.96] | 7,547.82 [7,546.69–7,548.55] / 8.34 [8.34–8.34] | 7,547.56 [7,546.81–7,547.68] / 8.34 [8.34–8.34] |

Paired-process peak RSS was 773.23 [772.61–774.91] MiB at the baseline and 775.39 [773.73–777.00] MiB at the gate. Both figures include both engines and fixture setup.

The ranges of all four Kura read timings separate in this series. The 100-key and 1,000-key scan rates rose 70.0% and 72.7%. Point p50 and p99 fell 6.4% and 10.6%. The bbolt p99 medians differ by 11.8% with overlapping ranges, so use the paired figures to describe the observed gap. At the gate, Kura had 1.33× the bbolt p50 and 1.45× the p99. bbolt sustained 3.40× and 3.31× Kura's 100-key and 1,000-key scan rates.

The exact KURA-06 tip in its prior series reached 1.792 µs p50, 4.666 µs p99, 33,978 and 3,477 scans/s, and 193,686 and 92,592 writes/s. The new KURA-07 medians for the same tip differ by at most 2.3%, including both write rates. KURA-00's grouped figures give historical context only. The measured KURA-06 tree is the production candidate for this gate, so the full series includes a fresh immediate-parent control. The gate evidence uses that executable unchanged.

Kura removed 69,147 allocations per 65,536 point Gets and 130,605 per 256,000 returned keys in the 1,000-key scan workload. Point allocated bytes per Get fell 7.95 B. Scans save 12.00 B per key at the displayed precision. Each full Kura fixture used the same persisted byte counts at both revisions, including a 263,000,000-byte value log and an index of 74,305,536 bytes sequential or 2,705,629,184 bytes shuffled. Sequential write medians fell 1.4% with overlapping ranges. Shuffled write medians rose 0.4% with overlapping ranges. The gate remains 1.46× behind bbolt in sequential write throughput and 1.81× ahead in shuffled writes. Its sequential files occupy 57.3% of bbolt's size and its shuffled files occupy 5.97× bbolt's size. These are durable workload measurements before compaction.

## Cumulative read-path review

- Exact key copies keep the public slice independently owned. External reads checksum the same bytes and check reference extent, length and key. Up to 1 KiB of a complete record is staged in stack scratch, and a result uses the same heap allocation size as the original payload. Larger records still check the header before allocating the payload. [Iterator](../../iterator.go) [Value log](../../internal/valuelog/log.go)
- Direct leaf and branch decode share format checks with the editor. Cursor state, key order, slot bounds and immutable page lifetimes remain in the existing paths. [Tree node](../../internal/tree/node.go) [Shared decoders](../../internal/tree/utils.go)
- Cache buckets still publish immutable pointers at the existing capacity. The singleton allocation removes one object while keeping the page and its lifetime independent of the bucket. Store snapshot acquisition and generation teardown are unchanged. [Cache](../../internal/cache/cache.go) [Generation](../../generation.go)
- The root writer, index publication, record append and manifest publication code carry no phase changes. Checksums, flush order and ownership are exercised by the existing corruption, reopen, compaction, snapshot and close tests. [Store](../../store.go) [Index](../../internal/disk/file.go) [Writer](../../writer.go)

## Read matrix

Each diagnostic reports medians [minimum–maximum] for three observations. CPU and allocation profiles ran separately. [Focused raw results](kura-07-focused.txt)

Verified scans, µs per range. The cache-fitting fixture holds 4,096 keys. The larger fixture holds one million keys.

| Fixture, layout and keys per scan | Kura baseline | Kura gate | bbolt paired with gate |
|---|---:|---:|---:|
| Small, inline, 100 | 5.00 [4.89–5.20] | 3.97 [3.96–4.08] | 4.12 [4.12–4.33] |
| Small, inline, 1,000 | 45.54 [44.88–45.55] | 35.21 [34.76–36.35] | 35.38 [35.16–36.89] |
| Small, mixed, 100 | 40.96 [40.41–44.78] | 25.88 [25.40–27.59] | 13.72 [11.01–16.47] |
| Small, mixed, 1,000 | 404.50 [400.36–408.21] | 246.93 [246.57–247.20] | 58.24 [55.02–74.78] |
| Small, external, 100 | 75.50 [75.37–78.77] | 45.94 [45.94–48.84] | 8.85 [8.64–9.62] |
| Small, external, 1,000 | 767.68 [765.16–782.44] | 455.73 [453.03–466.16] | 80.66 [79.58–80.91] |
| Million, inline, 100 | 6.93 [6.43–10.60] | 6.04 [5.48–10.60] | 6.74 [6.17–9.87] |
| Million, inline, 1,000 | 66.37 [65.30–74.96] | 56.31 [56.19–74.51] | 38.50 [37.11–48.15] |
| Million, mixed, 100 | 49.31 [46.35–60.92] | 28.07 [27.07–35.84] | 9.33 [7.72–14.37] |
| Million, mixed, 1,000 | 480.00 [475.74–483.81] | 276.37 [274.09–282.24] | 76.39 [71.23–89.37] |
| Million, external, 100 | 90.11 [90.01–96.75] | 50.55 [47.76–58.94] | 12.24 [10.91–20.31] |
| Million, external, 1,000 | 898.16 [888.12–947.30] | 482.91 [478.43–491.54] | 117.80 [114.42–148.46] |

Verified Get, ns per operation. Each series repeats 256 selected queries, including on the larger store. Full-workload point results use a much larger random trace.

| Fixture and query | Kura baseline | Kura gate | bbolt paired with gate |
|---|---:|---:|---:|
| Small, inline | 115.90 [115.10–117.60] | 103.50 [103.20–105.30] | 297.00 [296.60–329.10] |
| Small, external | 864.90 [863.30–872.90] | 552.40 [551.80–561.40] | 349.80 [344.10–364.70] |
| Small, miss | 70.52 [69.33–71.31] | 65.17 [65.14–65.98] | 282.70 [281.50–283.50] |
| Million, inline | 162.60 [158.80–166.30] | 150.50 [139.80–155.30] | 410.50 [400.90–412.00] |
| Million, external | 1,032.00 [1,025.00–1,045.00] | 622.90 [621.20–630.70] | 458.00 [457.00–458.90] |
| Million, miss | 116.20 [113.40–119.90] | 100.30 [100.00–105.60] | 394.60 [390.30–396.50] |

Isolated read stages, with the underlying OS cache left warm. Forced misses alternate two pages through a capacity-one diagnostic cache.

| Stage | Kura baseline | Kura gate |
|---|---:|---:|
| Tree walk, µs per 1,000 keys | 16.66 [16.53–17.77] | 9.42 [9.40–11.44] |
| Seek only, ns | 182.50 [176.10–208.80] | 181.40 [174.90–230.20] |
| Serial pin and release, ns | 5.97 [5.42–6.21] | 5.45 [5.44–5.56] |
| Inline materialization, ns | 14.98 [14.77–15.61] | 14.70 [14.68–16.06] |
| External materialization, ns | 815.20 [811.40–878.40] | 472.70 [463.30–499.30] |
| Cache hit, ns | 2.32 [2.31–2.52] | 2.44 [2.33–2.50] |
| Forced cache miss, ns | 681.40 [661.30–761.50] | 665.60 [644.30–755.80] |

Page-only cache diagnostics at the production capacity of 4,096 pages. The page trace covers 2,048 fitting or 16,384 oversized pages.

| Cache fixture and access | Baseline ns | Gate ns | Baseline loads/op | Gate loads/op |
|---|---:|---:|---:|---:|
| Fit/Random | 11.67 [11.08–13.52] | 13.54 [10.30–24.22] | 0.0000 [0.0000–0.0000] | 0.0000 [0.0000–0.0000] |
| Oversize/Sequential | 904.90 [904.50–911.70] | 888.20 [887.20–888.80] | 1.0000 [1.0000–1.0000] | 1.0000 [1.0000–1.0000] |
| Oversize/Random | 732.20 [731.80–734.20] | 724.60 [721.50–729.90] | 0.6893 [0.6893–0.6893] | 0.6893 [0.6893–0.6893] |
| Oversize/Parallel | 620.80 [620.20–622.30] | 623.70 [616.00–626.00] | 0.6884 [0.6840–0.6905] | 0.6930 [0.6909–0.6932] |
| Oversize/Disk | 693.80 [687.60–706.50] | 699.20 [685.80–757.30] | 1 by design | 1 by design |

Point lookup and concurrent readers, ns per operation. Concurrent cases use eight workers with verified results. The writer repeats durable batches of 256 existing entries.

| Fixture and access | Kura baseline | Kura gate |
|---|---:|---:|
| Fit/Tree | 117.70 [114.40–139.20] | 105.90 [100.90–121.50] |
| Fit/Parallel | 731.00 [724.20–743.90] | 355.50 [354.10–356.70] |
| Fit/WithWriter | 788.30 [764.50–808.70] | 431.50 [430.60–470.30] |
| Fit/Pin | 167.00 [165.70–173.70] | 179.20 [176.30–180.80] |
| Oversize/Tree | 1,225.00 [1,188.00–1,251.00] | 1,125.00 [1,125.00–1,172.00] |
| Oversize/Parallel | 1,037.00 [1,022.00–1,038.00] | 769.50 [767.90–771.60] |
| Oversize/WithWriter | 1,065.00 [1,064.00–1,072.00] | 823.80 [823.70–825.70] |
| Oversize/Pin | 196.60 [195.20–199.30] | 178.60 [171.80–179.30] |

Million-key layout checks, µs per verified 1,000-key range. The overwrite fixture updates a deterministic quarter of the keys. The compacted fixture rebuilds it.

| Layout | Kura baseline | Kura gate |
|---|---:|---:|
| Sequential | 489.16 [485.82–505.35] | 282.89 [279.46–292.33] |
| Shuffled | 516.93 [512.10–2,593.58] | 326.23 [324.72–2,364.48] |
| Overwritten | 503.11 [502.24–507.77] | 308.13 [307.01–350.19] |
| Compacted | 478.91 [472.83–481.69] | 271.06 [270.28–275.05] |

The fitting inline scans were comparable with bbolt. At one million keys, the gate's mixed 1,000-key median was 276.37 µs versus bbolt's 76.39 µs. In the all-inline fixtures it was 56.31 versus 38.50 µs. This smaller gap supports the external-record attribution alongside the profiles. The homogeneous comparison also includes changes in page layout and cache residency.

## Remaining read costs

| CPU samples in the focused stack | Baseline | Gate |
|---|---:|---:|
| Million-key point, positioned index reads | 0.64 s | 0.90 s |
| Million-key point, positioned value-log reads | 0.49 s | 0.16 s |
| Verified 1,000-key scan, positioned index reads | 0.08 s | 0.08 s |
| Verified 1,000-key scan, positioned value-log reads | 3.25 s | 2.07 s |

These profiles ran separately from timing. The gate point profile attributed 0.90 s of 1.07 s in the focused stack to index loads. Page allocations accounted for about 89% of 2,612 MB sampled in the point allocation stack. Each missed page has a 4,096-byte immutable allocation and a positioned load. Cached and evicted pages can remain live through readers. Warm hits still carry no allocation, and the oversized random page trace measured the same 0.6893 file loads per operation in each revision.

The gate scan captured 2.07 s of 2.15 s in the focused stack under value-log reads. Each healthy 526-byte external record in the sustained workload has one positioned read, half the original call count. A 1,000-key mixed scan makes 500 value-log calls and requests 263,000 logical bytes, with the same record validation and independently owned outputs. That excludes index page loads and any retries. bbolt's cursor reads key and value slices from mapped tree pages. Its adapter clones both slices, and its focused scan profile samples copying, allocation and traversal. Each engine verifies the same workload results. [Kura value reader](../../internal/valuelog/log.go) [bbolt mapped pages](https://github.com/etcd-io/bbolt/blob/v1.5.0/db.go) [bbolt cursor](https://github.com/etcd-io/bbolt/blob/v1.5.0/cursor.go) [Adapters](../../bbolt_bench_test.go)

The 4,096-page live-cache probe retained a median 17,197,920 B [17,197,696–17,213,784] at baseline and 17,197,808 B [17,197,696–17,208,336] at the gate. Retained objects fell from 17,280 [17,277–17,298] to 15,924 [15,923–15,934]. The probe uses the same production cache code with an isolated test index. KURA-03 measured stack and live heap over 2,048 parked readers and held returned values until sampling. Its fixed stack staging used comparable live heap and stack, and the read gate carries the same value-log implementation. [KURA-03 report](kura-03.md)

The matched scan samples show gains on sequential, overwritten and compacted layouts. Both shuffled fixtures have a slow first group after population that broadens the range. The remaining observations improve from 512–517 µs to 325–326 µs. OS file data remained warm after setup. The cold cache case in the diagnostics forces misses in the Go page cache. Device-cold timing and physical I/O counters were unavailable.

## Interleaved controls

Fresh controls ran in gate, baseline, baseline, gate, gate, baseline order. bbolt's point-only p99 moved from 3.709 µs [3.625–3.958] to 3.667 µs [3.208–3.750], reversing the increase in the full series with unchanged bbolt code. The paired gaps describe these run conditions.

The fitting pin benchmark first moved from 167.0 to 179.2 ns. Fresh isolated pin controls gave 172.1 ns [170.2–178.2] and 171.6 ns [113.0–174.7], with zero allocations. Fitting random page reads also reversed the slower grouped cache-hit median, from 11.19 ns [8.61–15.53] at baseline to 9.50 ns [9.20–15.33] at the gate, with no misses or allocations. The controls support treating both grouped changes as timing variation.

The fresh fitting parallel Get controls improved from 730.5 ns [704.7–733.5] to 362.4 ns [354.8–365.1]. With the continuous writer in the same test, Get throughput also improved. The faster series overlaps a median 39 batches versus 59 at baseline because each run ends after a fixed read count. Those timings describe this mixed load. The block profile is dominated by benchmark coordination and writer wait. The mutex profile primarily samples runtime lock release and the I/O path. [Focused raw results and profiles](kura-07-focused.txt)

## Validation

- Passed native `go test -count=1 ./...`, `go test -count=1 -race ./...`, `go vet ./...`, and the bbolt-tagged test suite. Formatting and `git diff --check` passed. The gate commits keep the measured production and Go test files unchanged.
- Eight focused race repetitions covered record checks, page corruption, ownership, snapshots, cache eviction, concurrent append, durable grouped writes, recovery, and pinned Gets/iterators across compaction and close.
- Linux arm64 and amd64 test binaries cross-compiled with `GOOS=linux GOARCH=<arch> go test -exec /usr/bin/true ./...`. Linux execution was unavailable because the local Docker daemon was offline. The repository has no separate process-kill suite or hosted workflow. The existing tests exercise invalid superblocks, partial index tails, value-log recovery, and compaction publication failures.

## Gate decision

**Pass.** The paired series reproduces the cumulative read gains and passes correctness checks. Allocation counts fell on reads, live cache bytes remain comparable, and write throughput and pre-compaction file sizes meet the guardrails. Point loads and external scan reads explain the remaining sampled cost.

The prior passes considered combining owned fields, caching decoded page headers, reusing matched slot and cursor state, reusing the cache hash, and inlining generation release. Their reports document the measured tradeoffs or small effects. KURA-04's contiguous pairing ceiling was about 75 µs per full ordered 1,000-key scan, with negligible benefit after shuffled loading. It also required retaining a later record, nearly doubled early-stop bytes, and needed fallback and error ordering logic. Further scan batching could fit an explicit multi-result contract, and reducing positioned index misses substantially could require a different cache or mapped storage design. Either would need a separate maintainer decision. The current evidence leaves no clear simple, high-value change within this phase. Proceed to KURA-08 and retain the read measurements as its guardrails. [Locality report](kura-04.md) [Cache report](kura-05.md) [Point lookup report](kura-06.md)

## Reproduction

Archive `9f7f7da` and `2eb00d8` into separate directories. Build the primary binaries from the unmodified archives, then run one fresh process per observation in the order above. Capture each child process's Darwin peak RSS through `getrusage(RUSAGE_CHILDREN).ru_maxrss`, reported in bytes. The Go processes and file fixtures use the same temporary filesystem.

```sh
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$test_binary"
"$test_binary" -test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$' \
  -test.benchtime=1x -test.benchmem
```

For the focused baseline only, copy `point_lookup_bench_test.go`, `scan_io_bench_test.go`, `internal/cache/cache_bench_test.go` and `internal/cache/utils_test.go` from the gate tree. These benchmark helpers work with both production revisions. Run the commands in separate processes.

```sh
go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -run '^$' \
  -bench '^Benchmark(Kura|Bolt)ReadPaths$/^(Small|Million)$/^(Mixed|Inline|External)$/^Scan(100|1000)$' \
  -benchtime=512x -count=3 -benchmem
go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -run '^$' \
  -bench '^Benchmark(Kura|Bolt)ReadPaths$/^(Small|Million)$/^Mixed$/^Get' \
  -benchtime=1000000x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkPointLookup$' -benchtime=1000000x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkReadStages$/^(Tree|Seek|ExternalValue|InlineValue|Snapshot|CacheHit|CacheMiss)$' \
  -benchtime=8192x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkScanIO$/^Million$/./^Scan1000$' -benchtime=512x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkCache_Read$' -benchtime=200000x -count=3 -benchmem ./internal/cache
```

For the retained-heap probe, commit 8,192 pages to a test index. Take a post-GC `HeapAlloc` and `HeapObjects` reading. Create a 4,096-page cache, read all pages sequentially, validate the capacity, take a second post-GC reading with the cache still reachable, and subtract the initial readings. Repeat five times for each revision.

Run profiling separately. For point CPU and allocation profiles use `^BenchmarkStoreMillion$/^Read$/^Point$`, 12 iterations and `measurePoints` as the focus. For scans use `^BenchmarkReadStages$/^VerifiedScan$`, 8,192 iterations and `benchmarkScanPath` as the focus. Collect `alloc_objects` and `alloc_space` from each memory profile. For block and mutex profiles use `^BenchmarkPointLookup$/^Fit$/^WithWriter$` and 3,000,000 iterations. The bbolt scan profile uses `^BenchmarkBoltReadPaths$/^Million$/^Mixed$/^Scan1000$` with the tagged alternate module, 16,384 iterations and `benchmarkScanPath` as the focus.

For the interleaved point-only bbolt control, run the original tagged binary with `^BenchmarkBoltMillion$/^Read$/^Point$` and one iteration. For the other fresh controls, build the focused benchmark binaries and run `^BenchmarkPointLookup$/^Fit$/^Pin$`, `^BenchmarkPointLookup$/^Fit$/^(Parallel|WithWriter)$`, or `^BenchmarkCache_Read$/^Fit$/^Random$`, at 2,000,000 operations per leaf benchmark.

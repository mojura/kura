# KURA-06 — Decode branch references directly

Branch traversal reads the child offset from the validated slot body. The tree editor uses the same child decoder. That removes the intermediate editor cell from point and cursor traversal and keeps child length, data offset alignment, and backwards-only references enforced.

- Parent `a034d0e315ad31f4cd10b86659067c081d30e48a`
- Measured commit `ae1a96b4b9c51b2465436af17149811bc76f4f53`

## Attribution

The million-key Get CPU profile sampled 1.14 s under positioned index reads and 0.30 s under positioned value-log reads within the focused read loop. In the corresponding allocation-space profile the page bodies accounted for about 88% of the 3,370 MiB attributed to the point workload. Snapshot pinning used no allocation. The serial pin/release diagnostic was about 5.8 ns. Eight workers contending on the same generation reference count varied from 99 to 170 ns per pin/release in the initial diagnostics. The compiler inlined snapshot lookup and retain. The block and mutex profiles include harness and file coordination. The successful pin and release paths use atomic operations on the generation. [Focused runs and profiles](kura-06-focused.txt)

The cache-fitting tree-only profile separated lookup CPU from page reads and public value materialization. It attributed 1.27 s of 1.94 s under the point loop to binary search, including time spent in the existing slot parser. Node parts collectively accounted for 0.20 s. Branch child traversal accounted for 0.12 s, including 0.10 s in generic cell decoding. A branch needs the child offset only. It can keep the slot bounds and separator-length checks in `Node.parts` and share the final eight-byte reference validation with the editor. The backwards-only constraint still runs after checking a valid data offset. The tree root, search rules, generation reference count, and public ownership stay in their existing paths. [Tree traversal](../../internal/tree/node.go) [Child decoding](../../internal/tree/utils.go)

## Experimental controls

Reusing the matched slot body from binary search replaced a second leaf slot parse. It lowered the initial inline Get median from 104.8 to 97.9 ns. It also expanded the search return state across point lookup, branch descent, and cursor seek. Tree-only medians moved from 105.8 to 103.4 ns, external Gets and parallel reads showed no benefit, and the broad search change offered little gain beyond the simpler branch decoder.

Moving file teardown into a separate method let the compiler inline `generation.release`. The serial pin/release median moved from 5.76 to 5.36 ns with overlapping ranges. Parallel pin/release was variable. Warm public inline Get medians moved from 104.8 to 103.2 ns. The reference operations and existing cleanup path therefore remain as they were. A pin must retain the generation before its files can be used across root replacement, compaction, or Close.

Six uninstrumented fresh runs interleaved the direct branch prototype with the parent. Median cache-fitting misses moved from 69.15 ns [68.36–70.44] to 65.48 ns [63.63–66.66], and inline Gets from 106.4 ns [106.3–109.0] to 103.4 ns [102.4–104.2]. External and parallel timing ranges overlapped. The final measurements below use the archived commit.

## Matched million-key comparison

Apple M3, macOS 26.5.2, Go 1.27.2 darwin/arm64, local APFS, bbolt v1.5.0. The six fresh processes ran serially in parent, candidate, candidate, parent, parent, candidate order. Each build came from its Git archive. The benchmark uses the original seeded data, 4,096-mutation batch limit, durable commits, warm reads after population, caller-owned results, and verification. Entries are medians [minimum–maximum]. [Raw full observations](kura-06-million.txt)

| Engine | Workload | Metric | Parent | Candidate | Change |
|---|---|---|---:|---:|---:|
| Kura | Read/Point | p50-ns | 1,833 [1,792–1,875] | 1,792 [1,791–1,792] | -2.24% |
| Kura | Read/Point | p99-ns | 4,667 [4,500–5,167] | 4,666 [4,375–4,750] | -0.02% |
| Kura | Read/Scan100 | scans/s | 34,235 [33,876–34,429] | 33,978 [33,819–34,448] | -0.75% |
| Kura | Read/Scan100 | keys/s | 3,423,452 [3,387,569–3,442,943] | 3,397,761 [3,381,901–3,444,834] | -0.75% |
| Kura | Read/Scan1000 | scans/s | 3,465 [3,464–3,497] | 3,477 [3,436–3,516] | +0.35% |
| Kura | Read/Scan1000 | keys/s | 3,465,321 [3,463,918–3,496,854] | 3,477,281 [3,436,413–3,515,850] | +0.35% |
| Kura | SequentialWrite | writes/s | 195,731 [173,018–196,035] | 193,686 [187,888–195,351] | -1.04% |
| Kura | SequentialWrite | total-B | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] | +0.00% |
| Kura | RandomWrite | writes/s | 92,065 [84,847–92,233] | 92,592 [89,349–92,858] | +0.57% |
| Kura | RandomWrite | total-B | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] | +0.00% |
| bbolt | Read/Point | p50-ns | 1,375 [1,333–1,500] | 1,375 [1,333–1,375] | +0.00% |
| bbolt | Read/Point | p99-ns | 3,708 [3,042–4,417] | 3,125 [3,041–5,292] | -15.72% |
| bbolt | Read/Scan100 | scans/s | 111,608 [107,216–117,553] | 113,776 [108,499–119,601] | +1.94% |
| bbolt | Read/Scan100 | keys/s | 11,160,758 [10,721,575–11,755,252] | 11,377,570 [10,849,949–11,960,063] | +1.94% |
| bbolt | Read/Scan1000 | scans/s | 11,620 [11,203–11,982] | 11,496 [11,147–11,808] | -1.07% |
| bbolt | Read/Scan1000 | keys/s | 11,620,034 [11,203,174–11,981,864] | 11,496,318 [11,146,609–11,808,208] | -1.06% |
| bbolt | SequentialWrite | writes/s | 285,712 [277,698–286,214] | 278,065 [244,489–283,354] | -2.68% |
| bbolt | SequentialWrite | total-B | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] | +0.00% |
| bbolt | RandomWrite | writes/s | 51,195 [47,644–51,227] | 50,906 [47,886–51,459] | -0.56% |
| bbolt | RandomWrite | total-B | 496,877,568 [496,877,568–496,877,568] | 496,877,568 [496,877,568–496,877,568] | +0.00% |

| Engine | Workload | Parent B / allocs per unit | Candidate B / allocs per unit |
|---|---|---:|---:|
| Kura | Read/Point | 3,608.97 [3,608.97–3,608.97] / 5.29 [5.29–5.29] | 3,608.97 [3,608.97–3,608.97] / 5.29 [5.29–5.29] |
| Kura | Read/Scan100 | 402.33 [402.33–402.33] / 2.19 [2.19–2.19] | 402.33 [402.33–402.33] / 2.19 [2.19–2.19] |
| Kura | Read/Scan1000 | 367.99 [367.99–367.99] / 2.09 [2.09–2.09] | 367.99 [367.99–367.99] / 2.09 [2.09–2.09] |
| Kura | SequentialWrite | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] |
| Kura | RandomWrite | 25,384.26 [25,384.25–25,384.26] / 4.96 [4.96–4.96] | 25,384.25 [25,384.25–25,384.26] / 4.96 [4.96–4.96] |
| bbolt | Read/Point | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] |
| bbolt | Read/Scan100 | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] |
| bbolt | Read/Scan1000 | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] |
| bbolt | SequentialWrite | 525.35 [525.34–525.41] / 4.25 [4.25–4.25] | 525.36 [525.35–525.37] / 4.25 [4.25–4.25] |
| bbolt | RandomWrite | 7,547.58 [7,546.49–7,548.44] / 8.34 [8.34–8.34] | 7,547.62 [7,547.58–7,547.64] / 8.34 [8.34–8.34] |

All Kura primary timing medians moved within 2.3%. Point timing ranges overlap, including a p99 median of about 4.67 µs in both revisions. The two scan and two write timing ranges also overlap. Kura's allocated bytes and counts match at the reported precision except for rounding variation in the shuffled write byte totals. The table normalizes 65,536 point Gets, 25,600 or 256,000 scan results, and one million inserted keys. Sequential index and value-log lengths were 74,305,536 and 263,000,000 bytes. Shuffled insertion produced 2,705,629,184 index bytes and 263,000,000 log bytes. Each file length repeated across all runs. The paired process peak RSS was 773.06 MiB [772.08–773.39] and 773.84 MiB [772.03–774.81] at the parent and candidate, including both engines and setup.

Six additional fresh read-only runs used candidate, parent, parent, candidate, candidate, parent order. Kura p50 was 1.833 µs in both revisions, and p99 moved from 4.500 to 4.541 µs. The 1,000-key scan medians were 3,589 and 3,450 scans/s with overlapping ranges. Unchanged bbolt p99 moved from 3.708 to 3.125 µs in the full suite and from 3.500 to 3.000 µs in the read-only suite. Eight further bbolt-point-only controls reversed the direction, from 2.937 to 3.625 µs. The changes in bbolt timing measure run variation. The evidence for retaining the tree change comes from the isolated fitting tree and miss gains.

## Focused point workloads

The fitting fixture contains 4,096 keys. The oversized fixture contains one million keys. Both use the same seeded mixed inline and external value distribution. The tree diagnostic repeats a 65,536-key uniform trace directly on a stable snapshot, verifies the matched key, and leaves value ownership work to the public Get diagnostics. The inline, external, and miss diagnostics repeatedly visit a seeded set of 256 keys. They model warm lookups even on the oversized fixture. The parallel runs use eight workers starting at different positions in the full trace, with one miss per eight operations. The writer arm replaces the same 256 keys in durable batches while readers run and reports the batches completed. The source benchmark times and verifies the public calls. The table gives the medians and ranges of the three observations per revision. The allocation count in this Go output rounds down. [Raw focused observations](kura-06-focused.txt)

| Fixture | Workload | Parent ns/op | Candidate ns/op | Parent B / allocs | Candidate B / allocs |
|---|---|---:|---:|---:|---:|
| Fit | Tree | 120.20 [119.40–120.30] | 114.70 [114.20–118.80] | 0 / 0 | 0 / 0 |
| Fit | Parallel | 365.90 [351.80–369.10] | 369.60 [356.90–371.20] | 265 / 0 | 265 / 0 |
| Fit | WithWriter | 450.00 [290.50–461.70] | 436.90 [317.80–467.40] | 269 / 0 | 269 / 0 |
| Fit | Pin | 167.90 [162.00–169.60] | 172.60 [161.80–172.90] | 0 / 0 | 0 / 0 |
| Fit | GetInline | 109.70 [109.40–111.40] | 108.40 [107.20–109.30] | 32 / 1 | 32 / 1 |
| Fit | GetExternal | 565.30 [563.60–589.50] | 564.50 [562.00–567.30] | 576 / 1 | 576 / 1 |
| Fit | GetMiss | 70.80 [70.61–73.52] | 64.93 [62.78–69.21] | 0 / 0 | 0 / 0 |
| Oversize | Tree | 1,169.00 [1,158.00–1,181.00] | 1,144.00 [1,144.00–1,182.00] | 2,877 / 3 | 2,877 / 3 |
| Oversize | Parallel | 756.40 [753.10–764.40] | 766.30 [763.10–774.80] | 2,672 / 3 | 2,721 / 3 |
| Oversize | WithWriter | 787.50 [781.10–824.50] | 809.90 [792.10–820.10] | 2,633 / 3 | 2,718 / 3 |
| Oversize | Pin | 173.20 [168.50–175.10] | 174.50 [171.70–174.90] | 0 / 0 | 0 / 0 |
| Oversize | GetInline | 160.40 [159.80–169.10] | 153.90 [150.70–156.50] | 32 / 1 | 32 / 1 |
| Oversize | GetExternal | 638.30 [636.80–645.00] | 638.90 [634.50–648.00] | 576 / 1 | 576 / 1 |
| Oversize | GetMiss | 117.90 [112.90–120.20] | 105.00 [102.70–106.70] | 0 / 0 | 0 / 0 |

The fitting tree and public miss medians improved 4.6% and 8.3% with disjoint ranges. Warm misses on the million-key fixture also improved, from 117.9 to 105.0 ns. The fitting inline effect was smaller, and external timing ranges overlap. The oversized uniform tree trace incurs cache misses and measures a different cost from the warmed 256-key set. Its timing ranges overlap. Pin and both concurrent public timing ranges overlap at each fixture size. The fitting mixed workload completed 22–43 parent and 23–43 candidate write batches. Above cache capacity it completed 24–25 and 21–29, respectively. Reported oversized parallel byte medians were 1.8% higher for reads alone and 3.2% higher with overlapping writes. That diagnostic includes cache insertion under contention and concurrent writer allocations. Serial tree bytes, the primary workload allocation figures, and the page cache capacity matched.

In the candidate's separate fitting tree profile the generic cell decoder is absent from the traversal stack. The compiler inlines the common child decode into both consumers. This profile establishes the removed work. The uninstrumented fitting controls measure its effect. In the concurrent writer profiles, the point read mutex delay primarily follows external positioned reads and runtime work on materialization. The block profiles include worker coordination and durable write completion. The refcount benchmark quantifies atomic contention without changing the pin protocol.

## Validation

- Native `go test -count=1 ./...`, `go test -count=1 -race ./...`, `go vet ./...`, the bbolt-tagged test suite, formatting, and `git diff --check` passed.
- The child test covers wrong node kind, a short reference, invalid slot bounds, zero, reserved, misaligned, self, and forward references. The shared decoder still enforces the eight-byte payload and valid data offsets.
- A targeted interleaving blocks a point Get after pinning its snapshot and before reading its page. While blocked, a durable update changes the value, compaction publishes a new generation, and the store closes. The original Get and a pinned iterator each read the old value and release the retired generation. Both new tests passed eight focused race repetitions. The normal suites also exercise snapshots, output ownership, corruption, compaction, close, and recovery.
- Linux arm64 and amd64 test binaries cross-compiled with `GOOS=linux GOARCH=<arch> go test -exec /usr/bin/true ./...`. Native Linux, an independent process-kill suite, and hosted CI were unavailable. Kernel and device I/O traces and a separate per-generation heap sample were outside this pass. The retained data structures match.

The remaining full-workload point cost is positioned data access, especially index pages in the oversized random working set. KURA-07 can evaluate all accumulated read gains and weigh that residual cost against the scope constraints.

## Reproduction

Archive each measured revision and build before copying the new diagnostic into the parent tree. Run fresh test processes in parent, candidate, candidate, parent, parent, candidate order with the same writable Go caches and temporary volume.

```sh
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$test_binary"
"$test_binary" -test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$' \
  -test.benchtime=1x -test.benchmem
```

For the controls use `^Benchmark(Store|Bolt)Million$/^Read$` and `^BenchmarkBoltMillion$/^Read$/^Point$` as the benchmark expressions. The raw log records the order.

Copy `point_lookup_bench_test.go` from the measured candidate to the parent archive for the focused jobs. Run the fitting diagnostics in fresh processes in candidate, parent, parent, candidate, candidate, parent order. The oversized diagnostics use three observations per revision.

```sh
go test -run '^$' -bench '^BenchmarkPointLookup$/^Fit$|^BenchmarkKuraReadPaths$/^Small$/^Mixed$/^Get' \
  -benchtime=2000000x -count=1 -benchmem
go test -run '^$' -bench '^BenchmarkPointLookup$/^Oversize$' \
  -benchtime=1000000x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkKuraReadPaths$/^Million$/^Mixed$/^Get' \
  -benchtime=1000000x -count=3 -benchmem

profile_dir=$(mktemp -d)
go test -run '^$' -bench '^BenchmarkStoreMillion$/^Read$/^Point$' -benchtime=16x \
  -cpuprofile "$profile_dir/point.cpu" -memprofile "$profile_dir/point.mem" \
  -o "$profile_dir/point.test"
go tool pprof -top -focus=measurePoints "$profile_dir/point.test" "$profile_dir/point.cpu"
go tool pprof -top -focus=measurePoints -sample_index=alloc_objects \
  "$profile_dir/point.test" "$profile_dir/point.mem"
go tool pprof -top -focus=measurePoints -sample_index=alloc_space \
  "$profile_dir/point.test" "$profile_dir/point.mem"
go test -run '^$' -bench '^BenchmarkPointLookup$/^Fit$/^Tree$' -benchtime=20000000x \
  -cpuprofile "$profile_dir/tree.cpu" -o "$profile_dir/tree.test"
go tool pprof -top -focus=benchmarkPointTree "$profile_dir/tree.test" "$profile_dir/tree.cpu"
go test -run '^$' -bench '^BenchmarkPointLookup$/^Fit$/^WithWriter$' -benchtime=5000000x \
  -mutexprofile "$profile_dir/get.mutex" -blockprofile "$profile_dir/get.block" \
  -o "$profile_dir/get.test"
go tool pprof -top "$profile_dir/get.test" "$profile_dir/get.mutex"
go tool pprof -top "$profile_dir/get.test" "$profile_dir/get.block"
go build -gcflags='github.com/mojura/kura/...=-m=2' ./...
```

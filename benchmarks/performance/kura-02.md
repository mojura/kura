# KURA-02 — Decode leaf entries directly

The cursor already seeks once and retains branch frames while walking an immutable leaf. The scan hot path now decodes each leaf into its read result directly. One shared decoder handles inline lengths and external references for reads and tree edits.

- Parent `38febffcbaa6d5b76c2d0df4fa00b451e06d6e15`
- Measured commit `8fec022bcb9391637b1b8d47f90bf26376d4a4c7`

## Attribution and design

A separately profiled parent tree-only scan recorded 220 ms in the filtered `benchmarkTree` stack. `Node.entry` accounted for 140 ms cumulatively, including 90 ms in `Node.cell`. Each entry passed through the larger editor cell, selected its node kind again, and moved the resulting fields into a separate entry. The direct leaf path gets the key and body from the same slot parser and assigns the shared value decoder's results to the entry. The editor calls that same decoder for leaf cells and handles branch references in the existing branch-specific arm. Reads still enforce slot boundaries, key lengths, inline and external flags and record lengths. The returned tree slices continue to refer to immutable pages, and the public iterator and Get path still materialize owned bytes. [Tree node](../../internal/tree/node.go) [Decoder](../../internal/tree/utils.go)

The cursor's saved branch frames retain a node and the next child position. At a leaf boundary it loads one new leaf. At a subtree boundary it pops the exhausted branch and loads a new branch and its first leaf. The focused fixture observes seven page visits for a full scan of its three-level tree, with one visit to each page. Initial seeks with missing lower bounds can land beyond the current leaf and advance using those same frames. [Cursor](../../internal/tree/cursor.go) [Page traversal tests](../../internal/tree/cursor_test.go)

## Warm cursor operations

The in-memory fixture has 64 keys across four leaves, two branch pages, and one root. Cursor setup and positioning run outside the timer. A timed call returns an inline entry within the current leaf or an external reference at the next leaf or subtree. It verifies the returned key. Five runs of 200,000 calls each produced these medians [minimum–maximum]. Both revisions reported zero bytes and zero allocations per call.

| Cursor advance | Parent ns | Direct decode ns | Page visits during call |
|---|---:|---:|---:|
| Within a leaf | 19.94 [19.61–28.67] | 11.93 [11.71–16.21] | 0 |
| Next leaf in same branch | 30.30 [30.11–30.54] | 23.35 [23.29–23.49] | 1 |
| Next subtree | 44.42 [44.24–44.48] | 37.21 [37.11–37.24] | 2 |

An exploratory cached-offset prototype retained the prior cell's start as the next cell's end. Duplicating the entry decode into the cursor lowered the synthetic tree-only median to 5.65 µs per 1,000 entries. Refactoring that prototype to share the decoder yielded 9.33 µs versus 9.24 µs for direct decode alone, and the small inline scan medians differed by 0.10 µs per 1,000 entries. The extra cursor state and eager seek slot read offered no repeatable public-scan benefit. Removing the iterator's eager field resets in isolation also produced overlapping small inline 1,000-key timings (40.03 vs 40.53 µs) and no allocation savings. The existing lazy stack fits both the allocation-free single-leaf case and deeper trees. A fixed two-frame allocation would cost an extra frame for a shallow branched tree to save one allocation on this deeper fixture.

## Matched million-key comparison

Apple M3 MacBook Air, macOS 26.5.2, Go 1.27.2 darwin/arm64, local APFS. Each revision was compiled from a Git archive. The original tagged comparison ran three fresh, serial test processes per revision in parent, candidate, candidate, parent, parent, candidate order. Both builds use the same Go caches, warm reads after population, deterministic benchmark seed, batch size, durability, ownership and verification. Entries are median [minimum–maximum]. Compare fresh-process timings within each matched series. [Raw million-key observations](kura-02-million.txt)

| Engine | Workload | Metric | Parent | Candidate | Change |
|---|---|---|---:|---:|---:|
| Kura | Read/Point | p50-ns | 1,959 [1,917–2,000] | 1,958 [1,917–1,958] | -0.05% |
| Kura | Read/Point | p99-ns | 5,166 [4,917–6,333] | 4,875 [4,833–4,875] | -5.63% |
| Kura | Read/Scan100 | scans/s | 21,908 [21,858–22,056] | 22,286 [21,357–22,800] | +1.73% |
| Kura | Read/Scan100 | keys/s | 2,190,827 [2,185,800–2,205,621] | 2,228,647 [2,135,662–2,279,997] | +1.73% |
| Kura | Read/Scan1000 | scans/s | 2,206 [2,131–2,271] | 2,239 [2,107–2,276] | +1.50% |
| Kura | Read/Scan1000 | keys/s | 2,205,536 [2,131,270–2,270,668] | 2,239,416 [2,107,348–2,276,195] | +1.54% |
| Kura | SequentialWrite | writes/s | 195,951 [189,185–196,502] | 193,579 [190,263–197,559] | -1.21% |
| Kura | SequentialWrite | total-B | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] | +0.00% |
| Kura | RandomWrite | writes/s | 91,542 [89,294–93,143] | 89,758 [87,669–91,174] | -1.95% |
| Kura | RandomWrite | total-B | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] | +0.00% |
| bbolt | Read/Point | p50-ns | 1,333 [1,250–1,416] | 1,333 [1,292–1,333] | +0.00% |
| bbolt | Read/Point | p99-ns | 2,750 [2,541–3,833] | 2,791 [2,708–2,834] | +1.49% |
| bbolt | Read/Scan100 | scans/s | 117,364 [102,289–121,541] | 117,483 [113,830–117,857] | +0.10% |
| bbolt | Read/Scan100 | keys/s | 11,736,390 [10,228,920–12,154,060] | 11,748,282 [11,383,044–11,785,694] | +0.10% |
| bbolt | Read/Scan1000 | scans/s | 12,150 [10,902–12,948] | 11,684 [11,369–12,546] | -3.84% |
| bbolt | Read/Scan1000 | keys/s | 12,150,000 [10,902,316–12,948,449] | 11,683,874 [11,369,188–12,546,251] | -3.84% |
| bbolt | SequentialWrite | writes/s | 282,411 [280,254–290,193] | 278,020 [277,996–283,935] | -1.55% |
| bbolt | SequentialWrite | total-B | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] | +0.00% |
| bbolt | RandomWrite | writes/s | 51,305 [49,987–52,022] | 50,287 [49,993–50,820] | -1.98% |
| bbolt | RandomWrite | total-B | 496,877,568 [496,877,568–496,877,568] | 496,877,568 [496,877,568–496,877,568] | +0.00% |

| Engine | Workload | Parent B / allocs per unit | Candidate B / allocs per unit |
|---|---|---:|---:|
| Kura | Read/Point | 3,608.97 [3,608.97–3,608.97] / 5.84 [5.84–5.84] | 3,608.97 [3,608.97–3,608.97] / 5.84 [5.84–5.84] |
| Kura | Read/Scan100 | 402.33 [402.33–402.33] / 2.20 [2.20–2.20] | 402.33 [402.33–402.33] / 2.20 [2.20–2.20] |
| Kura | Read/Scan1000 | 367.99 [367.99–367.99] / 2.10 [2.10–2.10] | 367.99 [367.99–367.99] / 2.10 [2.10–2.10] |
| Kura | SequentialWrite | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] |
| Kura | RandomWrite | 25,384.26 [25,384.26–25,384.26] / 5.43 [5.43–5.43] | 25,384.25 [25,384.25–25,384.26] / 5.43 [5.43–5.43] |
| bbolt | Read/Point | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] |
| bbolt | Read/Scan100 | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] |
| bbolt | Read/Scan1000 | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] |
| bbolt | SequentialWrite | 525.36 [525.32–525.37] / 4.25 [4.25–4.25] | 525.38 [525.36–525.43] / 4.25 [4.25–4.25] |
| bbolt | RandomWrite | 7,547.51 [7,546.85–7,548.39] / 8.34 [8.34–8.34] | 7,547.47 [7,546.52–7,547.80] / 8.34 [8.34–8.34] |

Point allocations and the scan allocations per returned key matched at the reported precision. The million-key write rows report allocations per mutation. The observed mixed-scan ranges overlap. Both engines reported overlapping write ranges, and the unchanged bbolt build's shuffled-write median declined 1.98%, close to Kura's 1.95% movement. Kura's sequential footprint was 74,305,536 index bytes and 263,000,000 log bytes. Shuffled writes produced 2,705,629,184 index bytes and 263,000,000 log bytes. Those lengths repeated exactly across the series. Peak RSS for the complete paired test process was 774.48 MiB [773.62–775.83] at the parent and 774.95 MiB [773.12–776.17] at the candidate. The peak includes both engines.

Four additional fresh read-only processes ran in candidate, parent, parent, candidate order. Kura point p99 medians shifted from 4.896 µs to 5.062 µs, reversing the direction of the full benchmark. The 1,000-key scan ranges overlapped at 2,292–2,340 scans/s for the parent and 2,299–2,327 for the candidate. The controls support treating the primary point and mixed scan timing differences as run variability.

## Verified scan diagnostics

The focused scan measures the public iterator and verifies every key and value. The first observation warms additional index pages after population. The tree-only test uses the same seeded mixed fixture as KURA-00 and measures cursor seek and progression without value materialization. [Raw diagnostic observations](kura-02-focused.txt)

| Verified scans | Parent µs/scan | Candidate µs/scan | Parent B/key / allocs/key | Candidate B/key / allocs/key |
|---|---:|---:|---:|---:|
| Small mixed 100 | 48.84 [43.45–68.07] | 49.91 [43.27–77.73] | 311.44 / 2.06 | 311.44 / 2.06 |
| Small mixed 1,000 | 421.12 [401.98–449.44] | 394.69 [394.29–423.16] | 308.35 / 2.01 | 308.35 / 2.01 |
| Small inline 100 | 4.50 [4.48–4.81] | 3.95 [3.88–4.18] | 39.44 / 2.06 | 39.44 / 2.06 |
| Small inline 1,000 | 41.21 [41.02–41.87] | 36.33 [36.11–36.66] | 36.34 / 2.01 | 36.34 / 2.01 |
| Million mixed 100 | 44.43 [42.69–55.79] | 44.90 [42.77–54.17] | 312.40 / 2.07 | 312.40 / 2.07 |
| Million mixed 1,000 | 440.23 [436.33–441.88] | 438.57 [434.28–439.32] | 361.18 / 2.08 | 361.18 / 2.08 |
| Million inline 100 | 6.91 [5.76–9.76] | 6.09 [5.30–10.51] | 42.32 / 2.08 | 42.32 / 2.08 |
| Million inline 1,000 | 61.83 [61.24–71.25] | 54.06 [54.03–65.10] | 104.31 / 2.11 | 104.31 / 2.11 |

| Tree stage | Unit | Parent | Candidate |
|---|---|---:|---:|
| Tree | µs per 1,000 entries | 16.25 [16.12–17.32] | 9.39 [9.35–10.03] |
| Seek | ns per seek | 174.10 [170.10–242.40] | 172.20 [165.20–219.40] |

The 1,000-key inline median took 11.8% less time with 4,096 keys and 12.6% less with one million keys. The small fixture's 100-key and 1,000-key inline ranges were disjoint. Both of the million-key fixture's warmed inline observations were faster. The mixed million-key scan stayed close to its parent's median as external records continued to require two positioned reads each. Tree-only seek and traversal took 42.2% less time. Warm tree scans and seeks both used 144 B and two allocations in both builds. The candidate CPU profile shows `Node.entry` reading the slot and decoding the leaf directly. Allocation profiles attribute the tree-only samples to cursor frames and uncached pages. Profile samples support attribution, and the uninstrumented runs establish timing.

## Validation

- Native `go test -count=1 ./...`, `go test -count=1 -race ./...`, `go vet ./...`, the bbolt-tagged test suite, formatting, and `git diff --check` passed.
- Linux arm64 and amd64 test binaries cross-compiled with `GOOS=linux GOARCH=<arch> go test -exec /usr/bin/true ./...`. Native Linux execution and a separate process-kill suite were unavailable.
- The new tree tests cover binary and empty lower bounds, missing starts at leaf and subtree boundaries, exhaustion, and corrupt headers and external lengths at a subtree transition. The early-close follow-up test validates that the iterator releases its generation and callers can retain previously returned bytes. Existing tests cover exclusive, empty, and reversed bounds, concurrent COW snapshots, store close, compaction, and recovery.
- The relevant memory guardrails are operation allocation counts and combined-process peak RSS. The tree diagnostic uses in-memory pages and counts logical visits. Device I/O and live-generation retained memory were outside the measurement.

## Reproduction

Build each archived revision with the alternate module. Run fresh processes in the recorded order. Substitute `^Benchmark(Store|Bolt)Million$/^Read$` for the read-only control.

```sh
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$test_binary"
"$test_binary" -test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$' \
  -test.benchtime=1x -test.benchmem

go test -run '^$' -bench '^BenchmarkKuraReadPaths$/^(Small|Million)$/^(Inline|Mixed)$/^Scan(100|1000)$' \
  -benchtime=512x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkReadStages$/^(Tree|Seek)$' \
  -benchtime=8192x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkCursor_Next$' -benchtime=200000x -count=5 -benchmem ./internal/tree

profile_dir=$(mktemp -d)
go test -run '^$' -bench '^BenchmarkReadStages$/^Tree$' -benchtime=65536x \
  -cpuprofile "$profile_dir/tree.cpu" -memprofile "$profile_dir/tree.mem" -o "$profile_dir/kura.test"
go tool pprof -top -focus=benchmarkTree "$profile_dir/kura.test" "$profile_dir/tree.cpu"
go tool pprof -top -focus=benchmarkTree -sample_index=alloc_objects "$profile_dir/kura.test" "$profile_dir/tree.mem"
go tool pprof -top -focus=benchmarkTree -sample_index=alloc_space "$profile_dir/kura.test" "$profile_dir/tree.mem"
```

For the cursor boundary test on the parent archive, copy `internal/tree/cursor_test.go` and `internal/tree/utils_test.go` from the measured commit. Those test-only files supply the same fixture and benchmark for both builds.

The remaining mixed-scan cost points to KURA-03's external value record reads.

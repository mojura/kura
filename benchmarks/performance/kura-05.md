# KURA-05 — Pack singleton page-cache buckets

The page cache now allocates an immutable singleton bucket and its one-element slice backing in the same object. Cached page pointers, lookup behavior, eviction policy, validation, and the 4,096-page capacity are unchanged.

- Parent `bc8e62cade59fd8fa6a8f5afb636b843b5b344cb`
- Measured candidate `2c303d49f711284be669355d66aa80c1fe9d5f34`

## Attribution and design

A separate profile of the parent million-key point loop sampled 890 ms under positioned index reads and 200 ms under positioned value-log reads. The focused allocation profile estimated 4.56 million objects, including 1.94 million allocations attributed directly to bucket insertion and removal. Fresh index page bodies contributed 2,325 MiB of 2,646 MiB attributed allocation space. The profile percentages for the whole test also include database setup. These observations point to positioned index reads as the largest sampled point cost and bucket publication as a source of avoidable small objects.

A cache miss loads a fresh `disk.Page` through the positioned index reader. A hit returns the immutable cached pointer without copying a page. The tree rechecks the header when it opens a page and verifies cells as callers access them. Both checks remain in place. The file appends new pages, and cache eviction releases its references without reusing the published bytes. An iterator or a tree node can retain the old page while the bucket transitions through insertion or eviction. [Page cache](../../internal/cache/cache.go) [Tree reader](../../internal/tree/reader.go) [Index reader](../../internal/disk/file.go)

The singleton allocation combines the existing slice header and its one backing pointer. Each bucket is fully constructed before atomic publication. Collision buckets still have their own slice and replace the previous bucket by copying its frame pointers. The new test keeps published one- and two-entry buckets through a colliding insert and eviction, then checks their contents, current residents, and the old page. [Bucket constructor](../../internal/cache/bucket.go) [Tests](../../internal/cache/cache_test.go)

The initial repeated-hash prototype held the first slot and skipped the locked recheck when the bucket pointer was unchanged. It did not improve sequential or random page churn repeatably. An exploratory combined variant also had parallel paging runs with more underlying loads and a higher duration. The retained change leaves cache lookups and the contention behavior alone.

A resident leaf measured 3.40 ns per raw cache read and 5.09 ns per checked header read in the parent, with zero allocations in both. The candidate observed 3.42 and 4.84 ns. Header parsing adds a small bounded check to a warm page access. Caching decoded headers would add retained state and cross-package coupling for that small cost. [Raw cache diagnostics](kura-05-focused.txt)

## Matched million-key comparison

Apple M3 MacBook Air, macOS 26.5.2, Go 1.27.2 darwin/arm64, and APFS. Each revision was built from its Git archive. The six fresh paired processes ran serially in parent, candidate, candidate, parent, parent, candidate order. Both used the original seeded million-key comparison, 4,096-mutation batch limit, file durability, caller ownership, value verification, cache capacity, and warm reads after population. The table reports medians and observed ranges. [Raw million-key runs](kura-05-million.txt)

| Engine | Workload | Metric | Parent | Candidate | Change |
|---|---|---|---:|---:|---:|
| Kura | Read/Point | p50-ns | 1,834 [1,833–1,916] | 1,916 [1,875–1,916] | +4.47% |
| Kura | Read/Point | p99-ns | 5,458 [4,709–7,250] | 5,583 [5,292–5,792] | +2.29% |
| Kura | Read/Scan100 | scans/s | 33,859 [33,245–34,301] | 33,228 [32,097–33,682] | -1.86% |
| Kura | Read/Scan100 | keys/s | 3,385,870 [3,324,477–3,430,141] | 3,322,769 [3,209,729–3,368,199] | -1.86% |
| Kura | Read/Scan1000 | scans/s | 3,501 [3,476–3,536] | 3,460 [3,393–3,461] | -1.17% |
| Kura | Read/Scan1000 | keys/s | 3,500,759 [3,476,427–3,535,853] | 3,459,884 [3,393,146–3,461,467] | -1.17% |
| Kura | SequentialWrite | writes/s | 197,119 [195,545–197,710] | 198,256 [196,852–198,852] | +0.58% |
| Kura | SequentialWrite | total-B | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] | +0.00% |
| Kura | RandomWrite | writes/s | 92,599 [92,105–92,683] | 91,891 [89,614–93,274] | -0.76% |
| Kura | RandomWrite | total-B | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] | +0.00% |
| bbolt | Read/Point | p50-ns | 1,292 [1,292–1,334] | 1,291 [1,250–1,333] | -0.08% |
| bbolt | Read/Point | p99-ns | 2,792 [2,791–2,875] | 2,708 [2,542–2,959] | -3.01% |
| bbolt | Read/Scan100 | scans/s | 113,481 [113,185–118,338] | 119,063 [107,076–120,575] | +4.92% |
| bbolt | Read/Scan100 | keys/s | 11,348,147 [11,318,459–11,833,816] | 11,906,285 [10,707,561–12,057,465] | +4.92% |
| bbolt | Read/Scan1000 | scans/s | 11,567 [11,205–12,418] | 11,507 [10,022–12,689] | -0.52% |
| bbolt | Read/Scan1000 | keys/s | 11,567,353 [11,205,075–12,417,992] | 11,507,127 [10,021,972–12,689,417] | -0.52% |
| bbolt | SequentialWrite | writes/s | 284,981 [277,716–287,858] | 289,265 [286,436–290,018] | +1.50% |
| bbolt | SequentialWrite | total-B | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] | +0.00% |
| bbolt | RandomWrite | writes/s | 50,953 [50,850–51,245] | 51,380 [51,185–51,438] | +0.84% |
| bbolt | RandomWrite | total-B | 496,877,568 [496,877,568–496,877,568] | 496,877,568 [496,877,568–496,877,568] | +0.00% |

| Engine | Workload | Parent B / allocs per unit | Candidate B / allocs per unit |
|---|---|---:|---:|
| Kura | Read/Point | 3,608.97 [3,608.97–3,608.97] / 5.84 [5.84–5.84] | 3,608.97 [3,608.97–3,608.97] / 5.29 [5.29–5.29] |
| Kura | Read/Scan100 | 402.33 [402.33–402.33] / 2.20 [2.20–2.20] | 402.33 [402.33–402.33] / 2.19 [2.19–2.19] |
| Kura | Read/Scan1000 | 367.99 [367.99–367.99] / 2.10 [2.10–2.10] | 367.99 [367.99–367.99] / 2.09 [2.09–2.09] |
| Kura | SequentialWrite | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] |
| Kura | RandomWrite | 25,384.25 [25,384.25–25,384.25] / 5.43 [5.43–5.43] | 25,384.25 [25,384.25–25,384.26] / 4.96 [4.96–4.96] |
| bbolt | Read/Point | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] |
| bbolt | Read/Scan100 | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] |
| bbolt | Read/Scan1000 | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] |
| bbolt | SequentialWrite | 525.47 [525.38–525.47] / 4.25 [4.25–4.25] | 525.41 [525.40–525.47] / 4.25 [4.25–4.25] |
| bbolt | RandomWrite | 7,546.78 [7,546.66–7,547.74] / 8.34 [8.34–8.34] | 7,546.85 [7,546.38–7,547.87] / 8.34 [8.34–8.34] |

Point reads saved exactly 36,565 allocations in each full run, taking the workload from 383,039 to 346,474 at the same allocated byte count. Shuffled writes benefited too because tree edits load old pages, falling from 5.43 to 4.96 allocations per mutation. The two scan widths saved 397 and 2,605 allocations per workload. Normalization uses all 65,536 Gets, 25,600 or 256,000 scan results, and one million written keys.

Kura's full timing medians moved within 4.5%, including point p50 and p99 increases of 4.47% and 2.29%. The full 1,000-key scan median declined 1.17% with disjoint observed ranges. In six additional fresh read-only processes in candidate, parent, parent, candidate, candidate, parent order, Kura p50 was 1.875 µs for both, and p99 moved from 4.708 to 4.625 µs. The 100-key scan medians went from 33,378 to 33,536 scans/s and the 1,000-key medians from 3,482 to 3,491. Full-run bbolt control medians also moved by up to 4.92%. The read controls did not reproduce the full-run timing direction. The evidence supports keeping the allocation improvement. [Read-only observations](kura-05-focused.txt)

Sequential and shuffled pre-compaction file lengths were identical in all runs. Kura's index was 74,305,536 bytes sequential and 2,705,629,184 bytes shuffled. The value log was 263,000,000 bytes in either layout. Full paired process peak RSS, including both engines and setup, was 775.83 MiB [773.33–776.14] at the parent and 774.48 MiB [774.23–775.20] at the candidate.

## Focused page diagnostics

A committed warm page fixture compares 2,048 and 16,384 pages using the same 4,096-page capacity. Sequential, seeded random, and eight-worker read loops verify each returned page. Each observation reads 200,000 pages. The parallel reads have independent starting positions and exercise concurrent cache insertion and skip-on-contention. The disk-only control uses the same page fixture without a cache. Counts are logical calls to the warm index reader. Each successful load requests one 4 KiB page. The per-operation allocation count in this Go output is rounded down.

| Cache workload | Parent ns/read | Candidate ns/read | Parent B / allocs | Candidate B / allocs | Parent loads/read | Candidate loads/read |
|---|---:|---:|---:|---:|---:|---:|
| Fit/Sequential | 11.78 [10.51–25.23] | 10.81 [9.79–14.87] | 0 / 0 | 0 / 0 | 0.000 | 0.000 |
| Fit/Random | 10.86 [9.49–11.99] | 10.43 [9.60–10.63] | 0 / 0 | 0 / 0 | 0.000 | 0.000 |
| Fit/Parallel | 4.38 [2.94–15.49] | 3.85 [3.66–4.67] | 0 / 0 | 0 / 0 | 0.000 | 0.000 |
| Fit/Disk | 604.70 [601.40–610.50] | 613.10 [606.80–640.70] | 4,096 / 1 | 4,096 / 1 | 1.000 | 1.000 |
| Oversize/Sequential | 919.00 [915.30–989.60] | 909.30 [904.40–1,109.00] | 4,232 / 6 | 4,232 / 5 | 1.000 | 1.000 |
| Oversize/Random | 751.60 [740.40–763.40] | 729.40 [724.10–817.00] | 2,917 / 4 | 2,917 / 3 | 0.689 | 0.689 |
| Oversize/Parallel | 659.90 [642.20–664.60] | 631.70 [628.70–635.10] | 2,867 / 2 | 2,873 / 2 | 0.687 | 0.688 |
| Oversize/Disk | 704.10 [698.60–761.50] | 695.70 [691.60–702.00] | 4,096 / 1 | 4,096 / 1 | 1.000 | 1.000 |

A warm fitted cache returns both sequential and random pages without allocation or index loads. Sequential churn above capacity saved one allocation per read, from six to five, at 4,232 B/read and one index load. Seeded random churn gave the same allocation reduction at the reported precision, with load counts unchanged. The parallel probe observed about 0.69 loads per read in either revision. Its block profile recorded benchmark channel and wait-group coordination. In the mutex profiles, the positioned file path dominated the `Cache.Read` stack, and insert attributed about 6 ms of sampled delay at the parent and 5 ms at the candidate. The cache still uses a try-lock on misses and can leave the cache unchanged when that lock is occupied.

Three separate runs per revision used eight public Get workers with 200,000 verified reads per observation. One arm overlaps durable 256-mutation writes that replace existing keys with equal values. The fixtures contain 16,384 or one million keys in the same 32-byte and 512-byte value mix. The write counts vary with scheduling and include an in-flight batch completed during teardown.

| Public concurrent workload | Parent ns/Get | Candidate ns/Get |
|---|---:|---:|
| Fit, reads | 416.4 [415.6–454.9] | 428.2 [421.9–456.8] |
| Fit, reads and writes | 449.5 [423.4–479.5] | 457.5 [435.0–457.7] |
| Oversize, reads | 870.0 [868.5–963.6] | 905.8 [894.5–976.8] |
| Oversize, reads and writes | 941.0 [933.4–941.9] | 927.3 [918.7–969.6] |

The focused point allocation profiles estimated 4.56 million objects in the parent read loop and 4.00 million in the candidate. Escape analysis confirms the singleton moves to the heap as one object. The isolated live-heap probe filled a cache to its 4,096-page limit then collected GC while keeping the cache reachable. Retained heap stayed at 17.20 MB, from 17,197,920 B [17,197,712–17,213,656] to 17,197,808 B [17,197,696–17,213,784]. Retained objects fell from 17,279 [17,278–17,296] to 15,924 [15,923–15,943]. This probe includes the cache table, frames, buckets, and resident pages. The full-process peaks measure a different scope, including setup and both engines.

The exploratory hash variant reused the result of the initial slot hash and attempted to skip rechecking an unchanged bucket after acquiring the insertion mutex. Here are five earlier uninstrumented runs on the same page sizes and capacity. Those runs used a different random trace and parallel workers with a common start, so their values compare within this table.

| Oversize exploratory workload | Parent ns/read | Reuse hash | Pack singleton | Combined |
|---|---:|---:|---:|---:|
| Oversize/Sequential | 900.3 [893.3–904.4] | 900.9 [898.3–916.0] | 889.5 [886.1–906.4] | 876.8 [872.9–879.7] |
| Oversize/Random | 739.1 [736.9–747.3] | 743.0 [740.3–768.5] | 743.8 [741.2–749.7] | 724.8 [722.6–778.6] |
| Oversize/Parallel | 463.8 [459.8–468.6] | 472.7 [437.3–498.1] | 481.8 [446.0–490.1] | 489.9 [485.7–498.8] |

The hash variant did not yield a repeatable page-churn timing gain. It also required comparing bucket revisions under the mutex. The combined variant moved some serial timings lower, but higher and more variable concurrent load counts confounded timing. The singleton change retains the existing lookup and contention code and delivers the reproducible object reduction.

## Validation

- Native `go test -count=1 ./...`, `go test -count=1 -race ./...`, `go vet ./...`, the tagged bbolt suite, formatting, and `git diff --check` passed. The targeted tests include cached page lifetime across eviction, snapshots across updates, pinned iterators across compaction and close, corruption, and index recovery. The focused benchmark bookkeeping follow-up `698b648` has the same production code as the full comparison candidate.
- Linux arm64 and amd64 test binaries cross-compiled with `GOOS=linux GOARCH=<arch> go test -exec /usr/bin/true ./...`. Native Linux execution, a separate process-kill suite, and kernel or device I/O tracing were unavailable. The earlier PR reports no configured hosted checks.
- KURA-06 can investigate key lookup and snapshot lifecycle costs without conflating this task's allocation savings with point latency. Positioned index reads remain a primary cost on the million-key random working set.

## Reproduction

Build each archived revision with the alternate module and run in the order recorded in the raw file. Use fresh processes for the paired primary observations.

```sh
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$test_binary"
"$test_binary" -test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$' \
  -test.benchtime=1x -test.benchmem

go test -run '^$' -bench '^BenchmarkCache_Read$' -benchtime=200000x \
  -count=5 -benchmem ./internal/cache
go test -run '^$' -bench '^BenchmarkCache_Read$/^Oversize$/^Parallel$' \
  -benchtime=1500000x -mutexprofile "$profile_dir/cache.mutex" \
  -blockprofile "$profile_dir/cache.block" -o "$profile_dir/cache.test" ./internal/cache

go test -run '^$' -bench '^BenchmarkStoreMillion$/^Read$/^Point$' -benchtime=12x \
  -cpuprofile "$profile_dir/point.cpu" -memprofile "$profile_dir/point.mem" \
  -o "$profile_dir/point.test"
go tool pprof -top -focus=measurePoints "$profile_dir/point.test" "$profile_dir/point.cpu"
go tool pprof -top -focus=measurePoints -sample_index=alloc_objects \
  "$profile_dir/point.test" "$profile_dir/point.mem"
go tool pprof -top -focus=measurePoints -sample_index=alloc_space \
  "$profile_dir/point.test" "$profile_dir/point.mem"
```

For the cache benchmark at the parent, copy `internal/cache/cache_bench_test.go` and `internal/cache/utils_test.go` from the measured candidate. For the heap probe, commit 8,192 test pages to one index, collect `HeapAlloc` and `HeapObjects` after GC before creating a 4,096-entry cache, read all pages sequentially through that cache, then collect the same counters after GC while the cache is reachable. Subtract the baseline sample and verify the cache holds 4,096 pages. The raw log includes the individual observations. [Raw cache diagnostics](kura-05-focused.txt)

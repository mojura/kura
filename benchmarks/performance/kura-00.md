# KURA-00 — Reproduce the PoC and attribute performance costs

Baseline `1b1d94c6b5116ead51d72a7b98c27e6788dc564c` plus documentation setup `524d07918cc3059fe970ddcf3748d7a1219a23a1`. Diagnostic revision `345903feeee0a6e9b0d716c46c89174d884c3b8c` adds test-only benchmarks. Both revisions use identical production code and million-key benchmark code.

## Environment and comparison

Measured on an Apple M3 MacBook Air (4 performance cores, 4 efficiency cores, 24 GB RAM), macOS 26.5.2, Go 1.27.2 darwin/arm64, local APFS, on AC power. Database fixtures and Go caches used writable temporary directories. Runs were serialized. The original command groups three observations per subbenchmark in test registration order, with bbolt first. Each count series reuses the populated read store across its subbenchmarks. Profiles were captured separately.

```sh
go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -run '^$' \
  -bench '^Benchmark(Store|Bolt)Million$' -benchtime=1x -count=3 -benchmem
```

The seeded workload uses 1,000,000 four-byte big-endian keys in an alternating distribution of 500,000 32-byte inline values and 500,000 512-byte external values. Both adapters receive the same insertion order, batches of at most 4,096, point queries, scan bounds, and verification. bbolt v1.5.0 uses one durable update transaction per batch and one read transaction per Get or scan, cloning each returned nonempty value and each scanned key before the transaction closes. Kura uses its normal durable writer and public snapshot API. Both engines verify every returned read and ordered scan entry, including the scan count. Kura additionally verifies record checksums and key association when reading external records as part of its engine contract.

## Million-key results

Entries are median [minimum–maximum] over three observations per revision. The raw log preserves every individual timing, allocation, and size observation. [Raw million-key runs](kura-00-million.txt)

| Engine | Workload | Metric | Baseline | Diagnostic revision |
|---|---|---|---:|---:|
| Kura | Read/Point | p50-ns | 1,667 [1,458–1,875] | 1,666 [1,417–1,916] |
| Kura | Read/Point | p99-ns | 4,167 [3,584–5,125] | 4,084 [3,542–4,792] |
| Kura | Read/Scan100 | scans/s | 21,060 [20,940–21,365] | 20,291 [20,209–20,807] |
| Kura | Read/Scan100 | keys/s | 2,105,999 [2,093,984–2,136,486] | 2,029,062 [2,020,933–2,080,702] |
| Kura | Read/Scan1000 | scans/s | 2,077 [2,074–2,099] | 2,016 [1,972–2,037] |
| Kura | Read/Scan1000 | keys/s | 2,077,469 [2,074,401–2,098,909] | 2,016,495 [1,971,878–2,037,162] |
| Kura | SequentialWrite | writes/s | 191,430 [191,100–194,868] | 192,051 [190,587–196,045] |
| Kura | SequentialWrite | total-B | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] |
| Kura | RandomWrite | writes/s | 93,222 [90,950–93,555] | 90,046 [88,274–92,469] |
| Kura | RandomWrite | total-B | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] |
| bbolt | Read/Point | p50-ns | 834 [791–1,250] | 959 [958–1,375] |
| bbolt | Read/Point | p99-ns | 2,208 [2,000–3,375] | 2,875 [2,750–2,875] |
| bbolt | Read/Scan100 | scans/s | 174,081 [138,822–180,039] | 156,711 [130,142–172,997] |
| bbolt | Read/Scan100 | keys/s | 17,408,062 [13,882,246–18,003,864] | 15,671,064 [13,014,194–17,299,740] |
| bbolt | Read/Scan1000 | scans/s | 15,601 [9,484–16,761] | 15,095 [12,546–16,276] |
| bbolt | Read/Scan1000 | keys/s | 15,601,273 [9,483,867–16,761,012] | 15,095,193 [12,545,919–16,276,187] |
| bbolt | SequentialWrite | writes/s | 285,563 [280,906–285,807] | 283,846 [282,477–289,681] |
| bbolt | SequentialWrite | total-B | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] |
| bbolt | RandomWrite | writes/s | 52,481 [51,881–52,646] | 49,920 [48,281–50,471] |
| bbolt | RandomWrite | total-B | 496,877,568 [496,877,568–496,877,568] | 496,877,568 [496,877,568–496,877,568] |

Go's `/op` is the full workload. The allocation denominators are 65,536 Get calls, 25,600 or 256,000 keys returned by the scan workloads, and 1,000,000 inserts for writes. The raw log includes totals for each 256-scan workload.

| Engine | Workload | Baseline bytes / allocs per unit | Diagnostic bytes / allocs per unit |
|---|---|---:|---:|
| Kura | Read/Point | 3,196.12 [3,196.12–3,616.92] / 5.78 [5.78–6.34] | 3,196.12 [3,196.12–3,616.92] / 5.78 [5.78–6.34] |
| Kura | Read/Scan100 | 413.83 [413.83–414.33] / 2.70 [2.70–2.70] | 413.83 [413.83–414.33] / 2.70 [2.70–2.70] |
| Kura | Read/Scan1000 | 379.67 [379.67–379.99] / 2.59 [2.59–2.60] | 379.67 [379.67–379.99] / 2.59 [2.59–2.60] |
| Kura | SequentialWrite | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] |
| Kura | RandomWrite | 25,384.26 [25,384.25–25,384.26] / 5.43 [5.43–5.43] | 25,384.25 [25,384.25–25,384.26] / 5.43 [5.43–5.43] |
| bbolt | Read/Point | 846.64 [846.64–846.64] / 10 [10–10.00] | 846.64 [846.64–846.64] / 10 [10–10.00] |
| bbolt | Read/Scan100 | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] |
| bbolt | Read/Scan1000 | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] |
| bbolt | SequentialWrite | 525.37 [525.36–525.43] / 4.25 [4.25–4.25] | 525.39 [525.34–525.41] / 4.25 [4.25–4.25] |
| bbolt | RandomWrite | 7,547.61 [7,547.00–7,549.15] / 8.34 [8.34–8.34] | 7,547.42 [7,546.63–7,547.55] / 8.34 [8.34–8.34] |

The fresh baseline reproduced the shape of the historical comparison. Kura had 2.00× bbolt's p50 and 1.89× its p99. bbolt's scan throughput was 8.27× for 100 keys and 7.51× for 1,000 keys, and its sequential-write rate was 1.49× Kura's. Kura's shuffled-write rate was 1.78× bbolt's. All file lengths repeated exactly. Kura's index and value log were 74,305,536 and 263,000,000 bytes for sequential inserts, and 2,705,629,184 and 263,000,000 bytes for shuffled inserts. These are logical file lengths before compaction.

The diagnostic revision's six Kura primary medians were within 4% of baseline. The bbolt controls varied more, particularly for point latency and the 100-key scan. An additional read-only control ran fresh test processes in baseline, diagnostic, diagnostic, baseline order. It reversed the direction of the bbolt p99 and 100-key scan shifts, with bbolt scan throughput varying 20% between the slowest and fastest controls. Kura's 1,000-key scan tracked within 3% across those processes. The controls start with freshly populated stores, so their absolute latency and allocation numbers should be compared within that group. Both revisions used the same production and comparison source. Treat the observed timing shifts as run variability and use repeated controls for later performance claims.

The paired diagnostic run had a peak child RSS of 814,415,872 bytes (777 MiB), collected from Darwin `getrusage` around the complete Go command. This combines workload phases and engines. The original benchmark passed, but the sandbox denied `/usr/bin/time -l` access to `kern.clockrate` while collecting its resource summary. Per-engine peak and live-generation retained heap were unavailable. The post-close heap profile contained runtime allocations. The existing 4,096-page cache can retain up to 16 MiB in page bodies per live generation, plus metadata and separately pinned pages.

## Read cost model

The focused scans use one verified scan per benchmark operation. The repeated 256 seeded point keys isolate warm lookup and materialization. The original workload uses 65,536 point queries and exercises many more index-cache misses. The small fixture uses 4,096 keys. The focused scan matrix also includes homogeneous inline and external fixtures to compare value paths. These change index densities and working sets, so their differences estimate the size of the bottleneck.

| Engine | Fixture | Layout | Width | µs/scan | B/key | Allocations/key |
|---|---|---|---:|---:|---:|---:|
| bbolt | Small | Mixed | 100 | 15.34 [14.92–19.52] | 286.12 [285.92–286.13] | 2.11 [2.11–2.11] |
| bbolt | Small | Mixed | 1,000 | 71.27 [61.91–97.65] | 280.59 [280.59–280.59] | 2.01 [2.01–2.01] |
| bbolt | Small | Inline | 100 | 4.87 [4.85–5.00] | 45.92 [45.92–45.92] | 2.11 [2.11–2.11] |
| bbolt | Small | Inline | 1,000 | 39.81 [37.72–42.61] | 40.59 [40.59–40.59] | 2.01 [2.01–2.01] |
| bbolt | Small | External | 100 | 9.22 [8.59–10.62] | 525.92 [525.92–525.92] | 2.11 [2.11–2.11] |
| bbolt | Small | External | 1,000 | 81.74 [81.41–82.22] | 520.60 [520.59–520.60] | 2.01 [2.01–2.01] |
| bbolt | Million | Mixed | 100 | 8.84 [7.78–15.62] | 286.88 [286.88–286.88] | 2.12 [2.12–2.12] |
| bbolt | Million | Mixed | 1,000 | 74.80 [70.61–102.16] | 280.69 [280.69–280.69] | 2.01 [2.01–2.01] |
| bbolt | Million | Inline | 100 | 6.11 [5.66–9.28] | 46.88 [46.88–46.88] | 2.12 [2.12–2.12] |
| bbolt | Million | Inline | 1,000 | 40.24 [37.28–49.46] | 40.69 [40.69–40.69] | 2.01 [2.01–2.01] |
| bbolt | Million | External | 100 | 12.62 [11.88–20.88] | 526.88 [526.88–526.88] | 2.12 [2.12–2.12] |
| bbolt | Million | External | 1,000 | 112.70 [109.55–157.25] | 520.69 [520.69–520.69] | 2.01 [2.01–2.01] |
| Kura | Small | Mixed | 100 | 43.43 [41.90–48.21] | 323.44 [323.44–334.43] | 2.56 [2.56–2.57] |
| Kura | Small | Mixed | 1,000 | 401.40 [401.25–406.11] | 320.35 [320.35–320.35] | 2.51 [2.51–2.51] |
| Kura | Small | Inline | 100 | 5.01 [4.93–5.28] | 43.44 [43.44–57.87] | 2.06 [2.06–2.07] |
| Kura | Small | Inline | 1,000 | 46.26 [44.92–46.32] | 40.34 [40.34–40.34] | 2.01 [2.01–2.01] |
| Kura | Small | External | 100 | 76.26 [75.95–81.69] | 603.44 [603.44–611.15] | 3.06 [3.06–3.06] |
| Kura | Small | External | 1,000 | 769.03 [765.53–782.52] | 600.35 [600.35–600.35] | 3.01 [3.01–3.01] |
| Kura | Million | Mixed | 100 | 52.12 [47.45–64.34] | 324.40 [324.40–457.19] | 2.57 [2.57–2.72] |
| Kura | Million | Mixed | 1,000 | 477.93 [475.08–489.72] | 373.18 [373.18–383.08] | 2.58 [2.58–2.59] |
| Kura | Million | Inline | 100 | 8.19 [6.90–14.51] | 46.32 [46.32–204.74] | 2.08 [2.08–2.26] |
| Kura | Million | Inline | 1,000 | 66.62 [60.31–79.25] | 108.31 [108.31–122.52] | 2.11 [2.11–2.12] |
| Kura | Million | External | 100 | 90.22 [89.39–101.87] | 604.40 [604.40–714.20] | 3.07 [3.07–3.20] |
| Kura | Million | External | 1,000 | 889.70 [887.35–902.47] | 600.44 [600.44–645.06] | 3.01 [3.01–3.06] |

| Engine | Fixture | Get | ns/Get | B/Get | Allocations/Get |
|---|---|---|---:|---:|---:|
| bbolt | Small | Inline | 384.20 [328.80–628.60] | 512 [512–512] | 9 [9–9] |
| bbolt | Small | External | 349.90 [347.10–351.90] | 992 [992–992] | 9 [9–9] |
| bbolt | Small | Miss | 286.70 [286.10–288.20] | 480 [480–480] | 8 [8–8] |
| bbolt | Million | Inline | 427 [398.70–590.90] | 608 [608–608] | 10 [10–10] |
| bbolt | Million | External | 462.80 [446.90–463.50] | 1,088 [1,088–1,088] | 10 [10–10] |
| bbolt | Million | Miss | 383.60 [375.50–387.90] | 576 [576–576] | 9 [9–9] |
| Kura | Small | Inline | 118.70 [113.50–125] | 32 [32–36] | 1 [1–1] |
| Kura | Small | External | 855 [845.50–862.60] | 592 [592–592] | 2 [2–2] |
| Kura | Small | Miss | 70.71 [68.32–71.22] | 0 [0–0] | 0 [0–0] |
| Kura | Million | Inline | 164.90 [159–186.50] | 32 [32–56] | 1 [1–1] |
| Kura | Million | External | 1,042 [1,034–1,049] | 592 [592–592] | 2 [2–2] |
| Kura | Million | Miss | 112.10 [109.80–112.10] | 0 [0–0] | 0 [0–0] |

| Kura stage | ns/operation | B/operation | Allocations/operation |
|---|---:|---:|---:|
| VerifiedScan | 481,599 [471,276–510,807] | 376,220 [376,220–387,497] | 2,589 [2,589–2,590] |
| Iterator | 470,250 [469,346–474,715] | 376,108 [376,108–376,108] | 2,586 [2,586–2,586] |
| Tree | 17,543 [17,243–21,364] | 144 [144–13,745] | 2 [2–22] |
| Seek | 416.30 [362.10–1,713] | 160 [144–3,928] | 2 [2–7] |
| Snapshot | 6.71 [6.35–7.07] | 0 [0–0] | 0 [0–0] |
| InlineValue | 14.45 [14.29–16.72] | 32 [32–32] | 1 [1–1] |
| ExternalValue | 833.20 [820.70–854.60] | 592 [592–592] | 2 [2–2] |
| CacheHit | 2.15 [2.03–2.17] | 0 [0–0] | 0 [0–0] |
| CacheMiss | 641 [639.30–643.80] | 4,200 [4,200–4,200] | 5 [5–5] |

The mixed-to-inline comparison removed about 95% of the Kura-to-bbolt time gap for 100-key scans and 93% for 1,000-key scans on the million-key fixture. The remaining inline-only 1,000-key gap was about 26 µs per scan on the million-key fixture and 6.5 µs on the small fixture. This implicates external records and their associated layout and allocation costs. The isolated external path cost 833 ns per record. At 500 external records, that is about 417 µs, or 87% of the verified mixed 1,000-key scan median. These are estimates from distinct diagnostic loops.

The verified and count-only iterator medians differed by about 11 µs per 1,000-key scan, including the comparison callbacks and adapter overhead. Warm tree-only seek and traversal took about 18 µs per scan. Seek varied with the cache state, between 0.36 µs and 1.71 µs for the tested starts. Tree-only and iterator loops leave different cache states, and tree-only bypasses result ownership and external validation. The stage differences are directional measurements. An uncontended snapshot pin/release was 6.7 ns and allocated zero bytes. The forced warm-file page-cache miss cost 641 ns and 4,200 bytes including a 4 KiB page. A hit had no allocations and reused the immutable page.

One healthy external result with a four-byte key and 512-byte value reads a 10-byte header and a 516-byte payload with separate positioned reads. This yields 100 read calls and 26,300 bytes for the 100-key mixed scan, or 1,000 calls and 263,000 bytes for the 1,000-key mixed scan, plus index misses. These are logical application counts derived from the validated record path. The operating system may serve the reads from cache. The record checksum covers the length fields and payload. The reader verifies the key and returns the payload suffix from the private allocation. The external path used 592 allocated bytes across two objects. The allocation-object profile estimated 3.8 million allocations at the header and 4.1 million at the payload in the focused scan. Inline materialization used one 32-byte clone. Iteration additionally allocated an owned key. The two result fields and the external temporary header explain the 2.5 allocations per mixed key before scan setup and index misses. [Value log reader](../../internal/valuelog/log.go) [Iterator](../../iterator.go)

Separately profiled over 8,192 scans, the verified scan stack accounted for 3,290 ms in sampled CPU time. Of that, 3,190 ms was on the value-log read path through positioned reads and about 90 ms was on positioned index reads. CPU samples could not give a reliable independent estimate for checksumming or verification. In sampled allocation space under the same scan stack, the value log accounted for about 78%, page allocations 15%, and byte clones 6%. A separate tree-only stack showed cursor advancement and cell decoding. The very small cache-hit time and the existing one initial seek followed by leaf traversal make snapshot and cache redesign poor initial candidates. [Cursor implementation](../../internal/tree/cursor.go) [Page cache](../../internal/cache/cache.go)

In the shuffled-insert and shuffled-update diagnostics, 1,000-key scans reached median 0.549 ms and 0.741 ms, respectively. The first observations took 4.628 ms and 4.504 ms after population. The remaining observations were 0.512–0.549 ms and 0.582–0.741 ms. Those layouts show strong first-pass variability. Use them as locality guardrails and document their cache state separately when investigating batched reads.

## Sequential write guardrails

The 32-batch test used fresh fixtures and 4,096 mixed inserts per batch. Durably queued batches took 20.69 ms [20.15–20.87] and direct commits 19.09 ms [19.01–19.52]. The difference includes batching wait, queue and acknowledgement costs, and sampling variation. Direct stage timing used the same editor, append/sync and index commit calls, with the single writer idle. It included per-append clock instrumentation.

| Stage | Median ms / batch [min–max] |
|---|---:|
| Tree edit | 2.234 [2.206–2.242] |
| Tree encode excluding external appends | 0.266 [0.259–0.284] |
| External append | 4.329 [4.328–4.335] |
| Value-log sync | 4.293 [4.206–4.310] |
| Index page write, sync, superblock write, sync | 8.118 [8.065–8.142] |

The stage benchmark counted 2,048 external appends (1,077,248 bytes) and 303,616 index page bytes (74.125 pages) per batch. Source confirms two index writes including one 4,096-byte superblock and three file sync calls across the log and index, for 1,384,960 logical bytes written per full batch of this fixture. Device-level I/O and index sync timings within the aggregate commit were unavailable. Publication and durability are exercised by the original benchmark. [Generation commit](../../generation.go) [Index commit](../../internal/disk/file.go)

## Validation and next step

- Passed `go test ./...`, `go test -race ./...`, `go vet ./...`, and `go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt ./...`.
- Verified formatting for all new Go files and a clean `git diff --check`. Linux arm64 tests cross-compiled with `GOOS=linux GOARCH=arm64 go test -exec /usr/bin/true ./...`. Native Linux execution was unavailable.
- Existing native tests exercised scan bounds, snapshot and iterator lifetime across writes and close, concurrent cache reads, grouped writes, compaction, partial-tail and superblock recovery, invalid page offsets, and value-log key/CRC validation. This checkout has a PR template and no repository CI workflow or separate process-kill crash test.
- Continue to KURA-01, starting with the two owned fields in an inline scan result and the external reader's temporary header. Measure any reduction in allocations and bytes, including small results, while proving independently writable slices and lifetime guarantees. Keep record I/O changes for KURA-03. The profiles offer little support for prioritizing cursor replacement, a new page cache, or snapshot synchronization changes ahead of materialization.

## Reproducing the diagnostics

Run sequentially from the repository root. Use the original command above for end-to-end comparisons.

```sh
go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -run '^$' \
  -bench '^Benchmark(Kura|Bolt)ReadPaths$/(Small|Million)/(Mixed|Inline|External)/^Scan' \
  -benchtime=256x -count=3 -benchmem
go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -run '^$' \
  -bench '^Benchmark(Kura|Bolt)ReadPaths$/(Small|Million)/^Mixed$/^Get' \
  -benchtime=65536x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkReadStages$/^(VerifiedScan|Iterator|Tree|Seek)$' \
  -benchtime=256x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkReadStages$/^(Snapshot|InlineValue|ExternalValue|CacheHit|CacheMiss)$' \
  -benchtime=200000x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkShuffledReads$' -benchtime=256x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkWriteStages$' -benchtime=32x -count=3 -benchmem

profile_dir=$(mktemp -d)
go test -run '^$' -bench '^BenchmarkReadStages$/^(VerifiedScan|Tree)$' \
  -benchtime=8192x -cpuprofile "$profile_dir/read.cpu" \
  -memprofile "$profile_dir/read.mem" -o "$profile_dir/kura.test"
go tool pprof -top -focus='benchmarkScanPath$' "$profile_dir/kura.test" "$profile_dir/read.cpu"
go tool pprof -top -focus='benchmarkTree$' "$profile_dir/kura.test" "$profile_dir/read.cpu"
go tool pprof -top -sample_index=alloc_objects -focus='benchmarkScanPath$' \
  "$profile_dir/kura.test" "$profile_dir/read.mem"
go tool pprof -top -sample_index=alloc_space -focus='benchmarkScanPath$' \
  "$profile_dir/kura.test" "$profile_dir/read.mem"
```

To repeat the interleaved control, compile each revision with `go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt` and run its test binary with `-test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$/^Read$' -test.benchtime=1x -test.benchmem`.

# KURA-01 — Reduce read allocation overhead

The external value reader reuses its existing payload allocation to checksum the six length bytes before reading the payload. That lets the 10-byte header stay on the stack. The iterator copies each key into a slice of exactly the key's length. Both changes preserve caller-owned values and keys with independent lifetimes.

- Parent `9f7f7da49b92be108d46f1b70acc912108169592`
- Measured production and test commit `783b09a1dab3cdac9c4101c41f9af7a7f13bb97e`

## Allocation and copy accounting

`Store.Get` pins a snapshot, finds a tree entry, and materializes a value. The query key and the immutable page slices stay internal. `Iterator.Next` resolves an entry from its pinned cursor, checks the upper bound, materializes the value, and copies the key once. The empty fields still return empty slices. A cache miss can allocate a page and cache bookkeeping. That work and the iterator's once-per-scan setup are outside this change. [Store](../../store.go) [Iterator](../../iterator.go) [Value log](../../internal/valuelog/log.go)

| Result | Owned materialization | Parent allocations | Candidate allocations |
|---|---|---:|---:|
| Warm inline Get, 32-byte value | One value copy | 1 | 1 |
| Warm external Get, 4-byte key and 512-byte value | Read key and value into the payload, return its value suffix | 2 | 1 |
| Inline scan entry with a nonempty key and value | One key and one value copy | 2 | 2 |
| External scan entry with a nonempty key | One key copy and the owned payload | 3 | 2 |

Escape analysis identifies `crc32.ChecksumIEEE(header[4:])` as the reason the old header goes to the heap. The new path copies those six bytes into the already required payload before its contents are read. The payload allocation still follows reference bounds and exact encoded-length checks. The full positioned read replaces the scratch bytes, and a successful result still requires the same CRC and key comparison. The record requires two reads of 10 and 516 bytes in the benchmark. The second read must succeed before any value can escape. This removes a 16-byte allocation without increasing payload capacity or retained bytes.

Exact-length copying eliminates append's capacity rounding for short keys. The tested 1-byte and 4-byte keys use 7 and 4 fewer allocated bytes per inline scan entry. Keys from 8 through 1,971 bytes had the same measured bytes at the sampled lengths. Callers can mutate or append to a result. Appending to a key can allocate sooner because the returned key has no spare capacity.

## Matched million-key comparison

Apple M3, macOS 26.5.2, Go 1.27.2 darwin/arm64, and local APFS, as in KURA-00. Each revision was built from its Git archive. Six fresh test processes ran serially in parent, candidate, candidate, parent, parent, candidate order, with the same Go caches, temporary volume, deterministic workload, one iteration, and warm reads after population. The original Kura and bbolt benchmarks, batch size, durability, cache size, and verification are identical. A fresh process per observation repeats the initial index-cache state, so compare the results within this series. The KURA-00 grouped `-count=3` runs reused populated read fixtures and measured a warmer state in some observations. Entries below show median [minimum–maximum]. [Raw observations](kura-01-million.txt)

| Engine | Workload | Metric | Parent | Candidate | Change |
|---|---|---|---:|---:|---:|
| Kura | Read/Point | p50-ns | 1,875 [1,875–1,917] | 1,875 [1,833–1,875] | +0.00% |
| Kura | Read/Point | p99-ns | 4,875 [4,750–6,000] | 4,667 [4,667–5,083] | -4.27% |
| Kura | Read/Scan100 | scans/s | 20,292 [19,720–20,316] | 22,121 [22,102–22,320] | +9.01% |
| Kura | Read/Scan100 | keys/s | 2,029,163 [1,971,967–2,031,632] | 2,212,069 [2,210,199–2,232,015] | +9.01% |
| Kura | Read/Scan1000 | scans/s | 2,051 [1,989–2,072] | 2,274 [2,223–2,278] | +10.87% |
| Kura | Read/Scan1000 | keys/s | 2,050,808 [1,989,363–2,071,732] | 2,273,914 [2,223,479–2,277,811] | +10.88% |
| Kura | SequentialWrite | writes/s | 182,084 [179,052–199,125] | 190,185 [188,499–199,726] | +4.45% |
| Kura | SequentialWrite | total-B | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] | +0.00% |
| Kura | RandomWrite | writes/s | 89,919 [85,616–93,043] | 91,720 [90,810–94,734] | +2.00% |
| Kura | RandomWrite | total-B | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] | +0.00% |
| bbolt | Read/Point | p50-ns | 1,250 [1,250–1,250] | 1,291 [1,250–1,292] | +3.28% |
| bbolt | Read/Point | p99-ns | 2,666 [2,625–3,291] | 3,500 [2,666–4,041] | +31.28% |
| bbolt | Read/Scan100 | scans/s | 124,830 [119,587–128,436] | 124,906 [120,146–126,958] | +0.06% |
| bbolt | Read/Scan100 | keys/s | 12,482,982 [11,958,660–12,843,617] | 12,490,602 [12,014,555–12,695,787] | +0.06% |
| bbolt | Read/Scan1000 | scans/s | 11,919 [11,507–12,143] | 12,572 [12,021–12,788] | +5.48% |
| bbolt | Read/Scan1000 | keys/s | 11,918,895 [11,506,631–12,142,797] | 12,572,208 [12,021,248–12,787,506] | +5.48% |
| bbolt | SequentialWrite | writes/s | 282,419 [256,468–295,504] | 290,271 [283,459–291,574] | +2.78% |
| bbolt | SequentialWrite | total-B | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] | +0.00% |
| bbolt | RandomWrite | writes/s | 52,219 [47,590–52,490] | 52,494 [52,293–52,656] | +0.53% |
| bbolt | RandomWrite | total-B | 496,877,568 [496,877,568–496,877,568] | 496,877,568 [496,877,568–496,877,568] | +0.00% |

| Engine | Workload | Parent B / allocs per unit | Candidate B / allocs per unit |
|---|---|---:|---:|
| Kura | Read/Point | 3,616.92 [3,616.92–3,616.92] / 6.34 [6.34–6.34] | 3,608.97 [3,608.97–3,608.97] / 5.84 [5.84–5.84] |
| Kura | Read/Scan100 | 414.33 [414.33–414.33] / 2.70 [2.70–2.70] | 402.33 [402.33–402.33] / 2.20 [2.20–2.20] |
| Kura | Read/Scan1000 | 379.99 [379.99–379.99] / 2.60 [2.60–2.60] | 367.99 [367.99–367.99] / 2.10 [2.10–2.10] |
| Kura | SequentialWrite | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] |
| Kura | RandomWrite | 25,384.25 [25,384.25–25,384.26] / 5.43 [5.43–5.43] | 25,384.26 [25,384.26–25,384.26] / 5.43 [5.43–5.43] |
| bbolt | Read/Point | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] |
| bbolt | Read/Scan100 | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] |
| bbolt | Read/Scan1000 | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] |
| bbolt | SequentialWrite | 525.39 [525.33–525.39] / 4.25 [4.25–4.25] | 525.40 [525.37–525.43] / 4.25 [4.25–4.25] |
| bbolt | RandomWrite | 7,546.47 [7,546.38–7,547.74] / 8.34 [8.34–8.34] | 7,546.79 [7,546.77–7,547.85] / 8.34 [8.34–8.34] |

Point results drop 32,582 allocations per 65,536 Get calls, exactly the number of external hits. The 100-key scan saves about 1,200 bytes and 50 allocations per scan. The 1,000-key scan saves about 12,000 bytes and 500 allocations per scan. Random point read allocation bytes remain dominated by index cache misses. All of the candidate's mixed scan throughput observations exceed those of the parent. The point p99 ranges overlap. Write timing shifts are within the workload's spread and file lengths repeat exactly. The change does not touch the writer. Kura's pre-compaction index and value-log lengths were 74,305,536 and 263,000,000 bytes for sequential writes, and 2,705,629,184 and 263,000,000 bytes for shuffled writes.

RSS across each complete paired test process was 774.17 MiB [771.59–774.58] at the parent and 771.17 MiB [770.78–773.92] at the candidate. These process peaks include both engines and setup. The result buffers are independently owned at both revisions. The candidate allocates the same external payload size and smaller short key slices. A separate live-store retained heap was outside this measurement.

The unchanged bbolt p99 control rose from 2.666 to 3.500 µs in the complete series. Four additional read-only processes in parent, candidate, candidate, parent order reversed the shift, with bbolt p99 medians of 3.188 and 2.771 µs. Kura p99 also changed direction in that control. Kura's 1,000-key rates stayed separated at 1,994–2,098 scans/s for the parent and 2,272–2,297 for the candidate. These results support the scan gain, with point timing sensitive to run conditions. The read-only peak RSS ranges overlapped within 2 MiB across both variants.

## Focused read costs

During the first focused pass, inline Get and misses used the same allocations at both revisions. Representative cache-fitting fixtures measured 32 B / 1 allocation for an inline Get, and 0 B / 0 allocations for a miss. With a warm external entry and the existing 512-byte record diagnostic, the final revisions measured 821 ns [820–863], 592 B, and 2 allocations at the parent versus 745 ns [745–800], 576 B, and 1 allocation at the candidate. Timing and allocation profiles were captured in separate processes. The sampled parent header accounted for about 885,000 objects and 13.5 MB across one million profiled reads. The candidate shows no allocation samples at the header. The owned payload still accounts for about one object per read. The filtered CPU stacks still show positioned reads as the main external cost.

The exploratory matrix used the existing verified read diagnostic with 1,024 scans per observation and three observations per experiment. The key-length sweep used 128 ascending keys, with the last byte distinguishing keys and the preceding bytes zero. The 32-byte values were uniform, and store population preceded the timer. Each observation timed 20,000 complete unbounded scans and checked the count. The final large-fixture diagnostics used the production and test commit with 256 verified scans per observation.

| Small fixture experiment | Scan layout | µs / 1,000 keys | B/key | Allocations/key |
|---|---|---:|---:|---:|
| Parent | Inline | 44.91 [44.48–45.96] | 40.34 [40.34–40.62] | 2.01 [2.01–2.01] |
| Parent | Mixed | 406.30 [400.83–414.91] | 320.35 [320.35–320.35] | 2.51 [2.51–2.51] |
| Parent | External | 751.83 [751.79–757.26] | 600.35 [600.35–600.49] | 3.01 [3.01–3.01] |
| Exact key only | Inline | 40.33 [40.12–42.60] | 36.34 [36.34–36.62] | 2.01 [2.01–2.01] |
| Exact key only | Mixed | 399.48 [393.22–406.01] | 315.01 [315.01–315.01] | 2.51 [2.51–2.51] |
| Exact key only | External | 742.96 [738.30–746.89] | 592.35 [592.35–592.50] | 3.01 [3.01–3.01] |
| Combined inline allocation | Inline | 32.68 [32.30–33.59] | 48.34 [48.34–48.62] | 1.01 [1.01–1.01] |
| Combined inline allocation | Mixed | 402.12 [395.19–409.73] | 324.35 [324.34–324.35] | 2.01 [2.01–2.01] |
| Combined inline allocation | External | 753.12 [750.63–769.74] | 600.35 [600.35–600.49] | 3.01 [3.01–3.01] |
| Header scratch only | Inline | 43.66 [43.43–45.34] | 40.34 [40.34–40.62] | 2.01 [2.01–2.01] |
| Header scratch only | Mixed | 410.82 [395.02–414.93] | 312.35 [312.35–312.35] | 2.01 [2.01–2.01] |
| Header scratch only | External | 744.04 [743.32–750.48] | 584.35 [584.35–584.49] | 2.01 [2.01–2.01] |
| Both retained changes | Inline | 40.59 [40.26–41.80] | 36.34 [36.34–36.62] | 2.01 [2.01–2.01] |
| Both retained changes | Mixed | 404.31 [397.71–413.25] | 308.35 [308.34–308.35] | 2.01 [2.01–2.01] |
| Both retained changes | External | 749.10 [748.51–751.15] | 580.35 [580.35–580.49] | 2.01 [2.01–2.01] |

| Inline key length | Parent µs / 128 keys | Exact copy µs / 128 keys | Parent B/key | Exact copy B/key |
|---:|---:|---:|---:|---:|
| 1 | 5.19 [5.08–6.24] | 4.57 [4.53–5.90] | 41.75 [41.75–41.75] | 34.75 [34.75–34.75] |
| 4 | 5.02 [5.02–5.03] | 4.62 [4.60–4.68] | 41.75 [41.75–41.75] | 37.75 [37.75–37.75] |
| 8 | 5.02 [4.99–5.22] | 4.66 [4.62–4.69] | 41.75 [41.75–41.75] | 41.75 [41.75–41.75] |
| 16 | 5.00 [4.99–5.01] | 4.66 [4.63–4.69] | 49.75 [49.75–49.75] | 49.75 [49.75–49.75] |
| 37 | 5.30 [5.27–5.30] | 4.95 [4.93–4.97] | 81.76 [81.76–81.76] | 81.76 [81.76–81.76] |
| 128 | 6.31 [6.29–6.35] | 6.24 [6.24–7.84] | 161.77 [161.77–161.77] | 161.77 [161.77–161.77] |
| 1971 | 38.32 [38.14–39.20] | 39.04 [38.78–39.11] | 2,087.41 [2,087.41–2,087.41] | 2,087.41 [2,087.41–2,087.41] |

| Million-key focused layout | Parent µs / 1,000 keys | Candidate µs / 1,000 keys | Parent B/key | Candidate B/key |
|---|---:|---:|---:|---:|
| Inline | 70.76 [64.08–88.75] | 67.64 [59.29–84.72] | 111.87 [111.87–126.99] | 107.87 [107.87–122.99] |
| Mixed | 474.94 [471.18–507.00] | 441.97 [438.66–473.62] | 376.22 [376.22–387.50] | 364.22 [364.22–375.50] |

A combined allocation for inline keys and values reduced the all-inline timing and saved one object each, but raised allocated bytes from 40.34 to 48.34 per four-byte key with a 32-byte value. It also ties the lifetimes of the two fields, even when both slice capacities are capped. Retaining a one-byte value from an entry with a maximum-length key would keep the long key's storage live. The combined allocation was rejected. The exact key copy avoids this lifetime coupling and gives a repeatable reduction for small keys. The maximum-key timing spread overlaps in the key-length sweep.

## Validation

- Passed `go test -count=1 ./...`, `go test -count=1 -race ./...`, `go vet ./...`, and `go test -count=1 -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt ./...` on the measured revision. Formatting and `git diff --check` passed.
- Ownership tests cover retained Get and scan results across append, direct mutation, repeated reads, a newer commit, store close, and iterator advancement and exhaustion. The cases include empty keys and values, 64- and 65-byte values, and the maximum key length.
- Tests cover checksum and key mismatch, mismatched header length, and truncated payloads. The ordinary and race suites also include concurrent snapshots, close with a pinned iterator, recovery from invalid superblocks, partial index tails, and compaction.
- Linux arm64 and amd64 test binaries cross-compiled with `go test -exec /usr/bin/true ./...`. Native Linux execution was unavailable. The checkout has no CI workflow or separate process-kill test. Physical I/O was outside this allocation investigation.

## Reproduction

Build from each archived revision and run the two binaries in alternating order. For the read-only control, use `^Benchmark(Store|Bolt)Million$/^Read$` as the expression.

```sh
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$test_binary"
"$test_binary" -test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$' \
  -test.benchtime=1x -test.benchmem

go test -run '^$' -bench '^BenchmarkKuraReadPaths$/^Small$/(Inline|Mixed|External)/^Scan1000$' \
  -benchtime=1024x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkKuraReadPaths$/^Million$/(Inline|Mixed)/^Scan1000$' \
  -benchtime=256x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkReadStages$/^ExternalValue$' \
  -benchtime=200000x -count=3 -benchmem
go build -gcflags='github.com/mojura/kura/...=-m=2' ./...

profile_dir=$(mktemp -d)
go test -run '^$' -bench '^BenchmarkReadStages$/^ExternalValue$' \
  -benchtime=1000000x -cpuprofile "$profile_dir/read.cpu" \
  -memprofile "$profile_dir/read.mem" -o "$profile_dir/kura.test"
go tool pprof -list='Log.*Read' -sample_index=alloc_objects \
  "$profile_dir/kura.test" "$profile_dir/read.mem"
go tool pprof -list='Log.*Read' -sample_index=alloc_space \
  "$profile_dir/kura.test" "$profile_dir/read.mem"
```

KURA-02 should isolate the cost of leaf-cell decoding and boundary navigation in inline scans. External reads still make two positioned calls per result, the dominant external stage for KURA-03 to investigate.

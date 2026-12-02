# KURA-03 — Read small external records in one call

A complete external record of at most 1,024 bytes now uses one positioned read into stack scratch. The reader copies the payload into the same owned allocation used by the header-first path for larger values. Both paths validate the reference extent, encoded lengths, checksum, and key before returning any data.

- Parent `1928c1513498367a4f529308bf1efde5b88dfe9c`
- Measured production and test commit `cbafd0319e5b429b543fde4851bb7193dbd142b4`

## Attribution and design

The parent read a 10-byte header and the key plus value separately. The 512-byte diagnostic with four-byte keys took 740 ns [737–786] per external result and used one 576-byte allocation. In a separate parent profile over one million external reads, 700 ms of sampled CPU under the read diagnostic appeared under the positioned read stack. The parent already kept its header on the stack, so the main remaining cost was the second positioned read.

The new path stages at most 1 KiB on the stack and copies the key and value into the original payload-sized allocation. The reader sees the same encoded little-endian lengths and checksums the same two byte ranges. Header-only reads still validate the encoded lengths before allocating the payload beyond that bound. The complete read checks whether it received a full header, verifies the lengths, then handles any payload read error. A mismatched header with a short payload therefore still returns the invalid-record error. Store generation pinning and durable publication continue through the existing paths. [Value-log reader](../../internal/valuelog/log.go)

| Healthy read with four-byte key and 512-byte value | Parent | Candidate |
|---|---:|---:|
| Positioned reads | 2 | 1 |
| Logical bytes read | 526 | 526 |
| Positioned reads requested by a 100-key mixed scan, value log only | 100 | 50 |
| Positioned reads requested by a 1,000-key mixed scan, value log only | 1,000 | 500 |
| Allocations per external result | 1 | 1 |
| Allocated bytes per external result | 576 | 576 |
| Bytes copied in Go per external result | 6 | 522 |
| CRC updates and coverage | 2, 522 bytes | 2, 522 bytes |

The read counts describe the requests made by the application on healthy records. Each successful full positioned read normally reaches one kernel pread. Cache hits, partial reads, and retries affect the OS and device counts. The benchmark counts refer to external record reads and exclude index page reads. The six copied bytes in both implementations are the length fields. The candidate also copies the staged 516-byte payload.

A prototype read directly into an owned allocation with the header included. For representative payloads at allocator boundaries, this raised the allocation from 80 to 96 bytes and from 512 to 576 bytes. Stack staging preserves the original backing allocation and its lifetime. The 2 KiB staging prototype reached more of the tested size range with a larger frame. The 4 KiB prototype increased the cost of small records. The retained cutoff bounds per-call scratch and gives the larger path its own header-only stack use.

## Million-key comparison

Apple M3 MacBook Air, macOS 26.5.2, Go 1.27.2 darwin/arm64, local APFS. Six serial fresh processes ran in parent, candidate, candidate, parent, parent, candidate order. Each binary was built from its Git archive, with identical Go caches, database workloads, warm reads after population, seeded queries, durability, result ownership, verification, and batch sizes. The original comparison and both adapters are unchanged. Results are median [minimum–maximum]. [Raw million-key observations](kura-03-million.txt)

| Engine | Workload | Metric | Parent | Candidate | Change |
|---|---|---|---:|---:|---:|
| Kura | Read/Point | p50-ns | 1,875 [1,875–1,917] | 1,833 [1,833–1,916] | -2.24% |
| Kura | Read/Point | p99-ns | 4,833 [4,792–5,000] | 4,541 [4,458–5,500] | -6.04% |
| Kura | Read/Scan100 | scans/s | 22,682 [22,372–22,834] | 34,423 [34,158–34,464] | +51.76% |
| Kura | Read/Scan100 | keys/s | 2,268,155 [2,237,184–2,283,429] | 3,442,268 [3,415,762–3,446,400] | +51.77% |
| Kura | Read/Scan1000 | scans/s | 2,217 [2,175–2,274] | 3,398 [3,285–3,422] | +53.27% |
| Kura | Read/Scan1000 | keys/s | 2,216,617 [2,174,674–2,273,675] | 3,398,097 [3,284,789–3,421,795] | +53.30% |
| Kura | SequentialWrite | writes/s | 194,512 [193,872–195,550] | 195,501 [195,085–196,158] | +0.51% |
| Kura | SequentialWrite | total-B | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] | +0.00% |
| Kura | RandomWrite | writes/s | 92,131 [91,459–92,679] | 91,944 [87,504–92,645] | -0.20% |
| Kura | RandomWrite | total-B | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] | +0.00% |
| bbolt | Read/Point | p50-ns | 1,375 [1,333–1,375] | 1,333 [1,292–1,375] | -3.05% |
| bbolt | Read/Point | p99-ns | 3,875 [3,083–3,917] | 3,416 [3,083–3,458] | -11.85% |
| bbolt | Read/Scan100 | scans/s | 119,213 [118,238–120,327] | 116,386 [114,074–119,552] | -2.37% |
| bbolt | Read/Scan100 | keys/s | 11,921,304 [11,823,798–12,032,665] | 11,638,570 [11,407,351–11,955,170] | -2.37% |
| bbolt | Read/Scan1000 | scans/s | 11,851 [11,699–11,985] | 11,444 [11,308–12,377] | -3.43% |
| bbolt | Read/Scan1000 | keys/s | 11,850,663 [11,699,493–11,984,926] | 11,443,941 [11,307,670–12,376,516] | -3.43% |
| bbolt | SequentialWrite | writes/s | 282,649 [279,950–286,705] | 284,149 [283,438–284,567] | +0.53% |
| bbolt | SequentialWrite | total-B | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] | +0.00% |
| bbolt | RandomWrite | writes/s | 51,643 [51,632–51,728] | 51,576 [51,440–51,959] | -0.13% |
| bbolt | RandomWrite | total-B | 496,877,568 [496,877,568–496,877,568] | 496,877,568 [496,877,568–496,877,568] | +0.00% |

| Engine | Workload | Parent B / allocs per unit | Candidate B / allocs per unit |
|---|---|---:|---:|
| Kura | Read/Point | 3,608.97 [3,608.97–3,608.97] / 5.84 [5.84–5.84] | 3,608.97 [3,608.97–3,608.97] / 5.84 [5.84–5.84] |
| Kura | Read/Scan100 | 402.33 [402.33–402.33] / 2.20 [2.20–2.20] | 402.33 [402.33–402.33] / 2.20 [2.20–2.20] |
| Kura | Read/Scan1000 | 367.99 [367.99–367.99] / 2.10 [2.10–2.10] | 367.99 [367.99–367.99] / 2.10 [2.10–2.10] |
| Kura | SequentialWrite | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] |
| Kura | RandomWrite | 25,384.25 [25,384.25–25,384.26] / 5.43 [5.43–5.43] | 25,384.26 [25,384.26–25,384.26] / 5.43 [5.43–5.43] |
| bbolt | Read/Point | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] |
| bbolt | Read/Scan100 | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] |
| bbolt | Read/Scan1000 | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] |
| bbolt | SequentialWrite | 525.38 [525.37–525.44] / 4.25 [4.25–4.25] | 525.42 [525.40–525.43] / 4.25 [4.25–4.25] |
| bbolt | RandomWrite | 7,547.76 [7,547.72–7,547.95] / 8.34 [8.34–8.34] | 7,548.19 [7,546.64–7,548.32] / 8.34 [8.34–8.34] |

All candidate mixed-scan observations exceeded their parent counterparts. The medians rose 51.8% for 100 keys and 53.3% for 1,000 keys. The candidate paired bbolt scan medians were 116,386 and 11,444 scans/s. The recorded workload made 65,164 value-log positioned reads for 32,582 external point hits at the parent, and 32,582 at the candidate. Read bytes remain the same. Kura point p99 ranges overlap and the unchanged bbolt p99 median shifted 11.9%. The full comparison establishes the scan gain. The focused Get measurements below isolate the external path.

Kura write medians moved by +0.51% sequential and −0.20% shuffled. The write ranges overlap and file lengths repeated exactly across both revisions. The sequential index and value log were 74,305,536 and 263,000,000 bytes. Shuffled insertion produced 2,705,629,184 index bytes and 263,000,000 value-log bytes. Headline allocation metrics agree at the reported precision.

The peak RSS of each paired process includes both engines and setup. Parent median was 774.59 MiB [774.23–775.33], and candidate median was 772.44 MiB [771.81–775.84]. A separate probe ran one public Get per goroutine from 2,048 concurrent readers, with each returned 512-byte value held live until after sampling. The parked readers after a forced GC used a median 8.69 and 8.59 MiB of in-use stack memory, and 2.72 and 2.73 MiB of live heap, respectively. This probe uses an identical caller stack and one read per goroutine. The new per-call scratch stays on the stack according to compiler escape analysis.

## Focused read diagnostics

Each measurement is the median [minimum–maximum] across three observations. The column units are ns per read and allocated B per read. All record cases allocated one object per operation. The complete record includes its header, key, and value. [Raw diagnostics and profiles](kura-03-focused.txt)

| External record | Parent ns/read | Candidate ns/read | B/read, both revisions |
|---|---:|---:|---:|
| Empty key, 65-byte value | 677.5 [665.7–885.0] | 407.7 [382.5–627.5] | 80 |
| 4-byte key, 76-byte value | 682.0 [672.6–689.8] | 394.1 [382.6–394.7] | 80 |
| 8-byte key, 248-byte value | 704.5 [692.9–705.6] | 412.8 [405.7–420.1] | 256 |
| 4-byte key, 512-byte value | 732.8 [725.9–734.9] | 453.5 [451.1–457.5] | 576 |
| 4-byte key, 508-byte value | 732.8 [729.6–733.5] | 463.6 [451.3–474.8] | 512 |
| 1,024-byte record | 801.2 [795.7–803.1] | 542.6 [542.3–571.9] | 1,024 |
| 1,025-byte record | 802.2 [797.3–804.4] | 828.1 [826.7–835.2] | 1,024 |
| 1,971-byte key, 65-byte value | 967.5 [964.1–968.3] | 990.3 [983.3–999.9] | 2,048 |
| 4,096-byte record | 1,299 [1,297–1,353] | 1,309 [1,308–1,310] | 4,096 |
| 4,097-byte record | 1,299 [1,295–1,324] | 1,316 [1,301–1,316] | 4,096 |
| 32-byte key, 65,536-byte value | 11,635 [11,625–11,717] | 11,711 [11,664–11,728] | 73,728 |

The grouped measurements showed a small increase just beyond the cutoff. Six fresh interleaved processes measured a median 802.1 ns [801.7–806.6] at the parent and 805.6 ns [800.1–808.7] at the candidate for a 1,025-byte record. Long-key and 4 KiB fallback timing ranges overlapped in these runs. The cutoff keeps the larger path on two positioned reads and its original allocation size.

The public read diagnostics verify each returned value and, for scans, each key. The isolated stage operates on confirmed external references from the million-key tree. These loops use different query sets and cache states from the primary comparison.

| Public workload or stage | Parent timing | Candidate timing |
|---|---:|---:|
| Small, external Get, ns/Get | 832.0 [821.2–921.8] | 564.0 [559.0–615.7] |
| Million, external Get, ns/Get | 1,004 [1,003–1,015] | 635.4 [626.7–638.5] |
| Large fixture, inline Get, ns/Get | 163.7 [152.7–200.6] | 174.3 [152.2–193.6] |
| Small, mixed 1,000, µs/scan | 394.83 [393.73–394.86] | 254.74 [252.83–255.44] |
| Small, inline 1,000, µs/scan | 35.87 [35.48–35.98] | 36.26 [35.61–36.38] |
| Small, external 1,000, µs/scan | 761.59 [753.22–766.04] | 470.29 [467.74–510.96] |
| Million, mixed 1,000, µs/scan | 442.28 [439.31–444.95] | 282.63 [281.59–293.36] |
| Million, inline 1,000, µs/scan | 57.88 [56.12–65.81] | 57.81 [55.92–66.72] |
| Million, external 1,000, µs/scan | 798.97 [792.97–804.00] | 491.19 [485.52–494.81] |
| Isolated external value, ns/read | 783.3 [761.0–786.4] | 462.2 [455.9–491.6] |

The isolated value stage used 576 B and one allocation on either revision. The parent and candidate profiles over one million external reads attributed 660 ms and 370 ms of sampled CPU to the positioned-read stack. Allocation sampling identified the owned payload as the only per-record heap allocation. The profiles ran separately from timing.

For 1,000-key scans after shuffled insertion, the parent median was 535 µs [474–4,476] and the candidate median was 328 µs [327–343]. After shuffled updates the medians were 546 µs [499–4,668] and 424 µs [349–4,261]. First scans were sensitive to fixture cache state, especially after updates. The allocation medians matched at 308 B and 2.01 allocations per key after insertion, and 364 B and 2.09 allocations per key after updates.

## Validation

- Native `go test -count=1 ./...`, `go test -count=1 -race ./...`, `go vet ./...`, the bbolt-tagged suite, formatting, and `git diff --check` passed.
- Linux arm64 and amd64 test binaries cross-compiled with `GOOS=linux GOARCH=<arch> go test -exec /usr/bin/true ./...`. Native Linux execution and a separate process-kill suite were unavailable.
- Tests cover empty keys and values, 64 and 65 bytes, both sides of the read cutoff, larger records, wrong keys and offsets, oversized references, CRC damage, a short header, a short payload, and header errors taking precedence over a short payload. The new ownership test mutates the returned value and rereads the same reference. Concurrent append coverage and the existing snapshot, recovery, and compaction tests passed, including a pinned reader over the unlinked old generation.
- Kernel and device traces were unavailable. Application-level positioned call and byte counts follow the successful paths, and the CPU profile identifies the pread stack.

## Reproduction

Build the two exact revisions with the alternate module and run the original benchmark in serial fresh processes in the recorded order.

```sh
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$test_binary"
"$test_binary" -test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$' \
  -test.benchtime=1x -test.benchmem

go test -run '^$' -bench '^BenchmarkLog_Read$' -benchtime=100000x -count=3 -benchmem ./internal/valuelog
go test -run '^$' -bench '^BenchmarkKuraReadPaths$/^(Small|Million)$/^(Inline|Mixed|External)$/^Scan(100|1000)$' \
  -benchtime=512x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkKuraReadPaths$/^(Small|Million)$/^Mixed$/^Get' \
  -benchtime=65536x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkShuffledReads$' -benchtime=256x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkReadStages$/^ExternalValue$' -benchtime=200000x -count=3 -benchmem
go build -gcflags='github.com/mojura/kura/internal/valuelog=-m=2' ./internal/valuelog

profile_dir=$(mktemp -d)
go test -run '^$' -bench '^BenchmarkReadStages$/^ExternalValue$' -benchtime=1000000x \
  -cpuprofile "$profile_dir/read.cpu" -memprofile "$profile_dir/read.mem" -o "$profile_dir/kura.test"
go tool pprof -top -focus=benchmarkReadValue "$profile_dir/kura.test" "$profile_dir/read.cpu"
go tool pprof -list='Log.*readRecord|Log.*Read' -sample_index=alloc_objects "$profile_dir/kura.test" "$profile_dir/read.mem"
go tool pprof -list='Log.*readRecord|Log.*Read' -sample_index=alloc_space "$profile_dir/kura.test" "$profile_dir/read.mem"
```

For the value-log size benchmark and interleaved fallback control on the parent archive, copy `internal/valuelog/log_bench_test.go` and `internal/valuelog/utils_test.go` from the measured revision. The fallback control runs three fresh processes per revision with `-test.bench '^BenchmarkLog_Read$/^(Record102[45]|LongKey|Record409[67])$' -test.benchtime=200000x -test.benchmem`.

KURA-04 should measure physical record locality and the remaining cost of one positioned read per small external result in sequential, shuffled, updated, and compacted layouts.

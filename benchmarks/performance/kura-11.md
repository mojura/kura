# KURA-11 — Batch value-log records before syncing

- Parent `b72bd3d0459db68fdc3b416ca632453acafa3615`
- Measured candidate `ae9d0ab474456a9fe7439313504d8ce525e68ef2`

## Attribution and design

A fresh parent diagnostic measured a median 4.71 ms constructing and appending 2,048 external records in each ordered 4,096-mutation commit. Page encoding apart from those appends took 0.28 ms, value-log sync 4.59 ms, and index commit 8.28 ms. The independent million-key sequential profile sampled 1.16 of 1.66 s in `Log.Append` and estimated 509,092 record allocations holding 279.65 MiB. The evidence favored fewer writes and record allocations before changing the tree encoder.

The editor still assigns references in its existing traversal order. The single writer stages adjacent record bytes in a commit-local slice and flushes when the next record would exceed 16 KiB. The slice grows only when needed, starts at the exact first-record size, and reuses its capacity within that commit. Inline-only commits leave it empty. Records above 16 KiB flush any staged prefix and follow the existing direct append path. Compaction also keeps direct append. Both paths share length checks and the checksum and record encoder. [Batch](../../internal/valuelog/batch.go) · [Log](../../internal/valuelog/log.go)

A successful commit flushes all staged bytes, syncs the log, and enters the existing index page write and sync, alternating superblock write and sync, root publication, and acknowledgement sequence. A failed encode discards its unwritten buffer. A failed flush returns before the index commit. Bytes already written can remain orphaned. The log retains the extent of those bytes so the next append and recovery agree. [Generation commit](../../generation.go) · [Index commit](../../internal/disk/file.go)

The Darwin file-size-limit probe produced `EFBIG` with a zero byte count from `os.File.WriteAt` even though the file grew by 111 bytes. On failure only, the writer checks file size and keeps the maximum of that size and its known extent. If Stat fails, it keeps known progress and returns both errors. Committed readers retain their original references throughout. [Recovery tests](../../generation_test.go) · [Extent fallback test](../../internal/valuelog/log_test.go)

## Matched million-key comparison

Apple M3, macOS 26.5.2, Go 1.27.2 darwin/arm64, APFS, bbolt 1.5.0, and eight logical CPUs. The unchanged benchmark uses one million keys, half 32-byte inline values and half 512-byte external values, warm OS cache, up to 4,096 mutations per durable request, and owned read results. Each exact archive was built with the same alternate module. Fresh processes ran parent, candidate, candidate, parent, parent, candidate. Cells give median and [minimum–maximum] across three observations per build. [Raw full runs](kura-11-million.txt)

| Engine | Workload | Metric | Parent | Candidate | Change |
|---|---|---|---:|---:|---:|
| Kura | Read/Point | p50-ns | 2,000 [1,791–2,041] | 1,917 [1,917–2,167] | -4.15% |
| Kura | Read/Point | p99-ns | 6,791 [4,500–8,875] | 5,625 [5,417–7,458] | -17.17% |
| Kura | Read/Scan100 | scans/s | 33,627 [25,250–34,893] | 33,377 [30,921–33,758] | -0.74% |
| Kura | Read/Scan100 | keys/s | 3,362,650 [2,524,956–3,489,323] | 3,337,698 [3,092,068–3,375,787] | -0.74% |
| Kura | Read/Scan1000 | scans/s | 3,491 [2,846–3,609] | 3,399 [3,112–3,487] | -2.64% |
| Kura | Read/Scan1000 | keys/s | 3,491,324 [2,845,556–3,608,533] | 3,398,542 [3,112,372–3,486,715] | -2.66% |
| Kura | SequentialWrite | writes/s | 205,211 [203,999–206,665] | 223,327 [219,983–227,883] | +8.83% |
| Kura | SequentialWrite | total-B | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] | +0.00% |
| Kura | RandomWrite | writes/s | 92,774 [91,414–93,001] | 98,399 [97,383–99,788] | +6.06% |
| Kura | RandomWrite | total-B | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] | +0.00% |
| bbolt | Read/Point | p50-ns | 1,333 [1,292–1,334] | 1,333 [1,292–1,375] | +0.00% |
| bbolt | Read/Point | p99-ns | 3,042 [2,834–3,584] | 3,709 [2,708–4,083] | +21.93% |
| bbolt | Read/Scan100 | scans/s | 118,594 [115,132–120,089] | 116,931 [115,959–117,656] | -1.40% |
| bbolt | Read/Scan100 | keys/s | 11,859,401 [11,513,168–12,008,918] | 11,693,059 [11,595,946–11,765,609] | -1.40% |
| bbolt | Read/Scan1000 | scans/s | 11,938 [11,528–13,136] | 11,630 [11,191–11,857] | -2.58% |
| bbolt | Read/Scan1000 | keys/s | 11,938,350 [11,528,221–13,135,671] | 11,630,483 [11,191,053–11,857,067] | -2.58% |
| bbolt | SequentialWrite | writes/s | 283,215 [278,940–285,458] | 284,237 [282,078–284,985] | +0.36% |
| bbolt | SequentialWrite | total-B | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] | +0.00% |
| bbolt | RandomWrite | writes/s | 50,012 [49,883–50,831] | 50,167 [49,931–50,692] | +0.31% |
| bbolt | RandomWrite | total-B | 496,877,568 [496,877,568–496,877,568] | 496,877,568 [496,877,568–496,877,568] | +0.00% |

| Engine | Workload | Parent B / allocs per unit | Candidate B / allocs per unit |
|---|---|---:|---:|
| Kura | Read/Point | 3,608.97 [3,608.97–3,608.97] / 5.29 [5.29–5.29] | 3,608.97 [3,608.97–3,608.97] / 5.29 [5.29–5.29] |
| Kura | Read/Scan100 | 402.33 [402.33–402.33] / 2.19 [2.19–2.19] | 402.33 [402.33–402.33] / 2.19 [2.19–2.19] |
| Kura | Read/Scan1000 | 367.99 [367.99–367.99] / 2.09 [2.09–2.09] | 367.99 [367.99–367.99] / 2.09 [2.09–2.09] |
| Kura | SequentialWrite | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 536.91 [536.91–536.92] / 0.02 [0.02–0.02] |
| Kura | RandomWrite | 25,384.25 [25,384.25–25,384.26] / 4.96 [4.96–4.96] | 25,104.77 [25,104.77–25,104.77] / 4.46 [4.46–4.46] |
| bbolt | Read/Point | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] |
| bbolt | Read/Scan100 | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] |
| bbolt | Read/Scan1000 | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] |
| bbolt | SequentialWrite | 525.43 [525.36–525.44] / 4.25 [4.25–4.25] | 525.40 [525.36–525.41] / 4.25 [4.25–4.25] |
| bbolt | RandomWrite | 7,547.26 [7,546.82–7,547.68] / 8.34 [8.34–8.34] | 7,546.84 [7,546.66–7,547.11] / 8.34 [8.34–8.34] |

Sequential throughput rose 8.83% and shuffled throughput rose 6.06%. The observed ranges separate for both. Paired bbolt writes reached 284,237 sequential and 50,167 shuffled per second. Kura remains at about 79% of bbolt's sequential rate and reaches 1.96× bbolt's shuffled rate. Sequential allocated bytes fell 34.2%, and the allocation count fell from about 521,000 to 22,300 per million mutations. Read allocations matched across builds. Scan throughput ranges overlapped.

Paired-process peak RSS was 775.36 MiB [773.23–775.44] at the parent and 776.73 MiB [775.02–778.03] at the candidate. The process measure includes both engines and setup. Post-workload in-use profiles sampled runtime allocations after the stores closed. The candidate keeps no record buffer across commits.

## Write stages, allocations, and logical I/O

The exact native binaries each measured three fresh series of 32 durable groups per stage or request row. The stage probe times record processing and the final flush together and samples the log extent before and after candidate appends to count positioned writes. The encoder remainder includes this diagnostic bookkeeping. The tree editor and index encoding code are unchanged. Medians and observed ranges are per request.

| Stage per 4,096 mutations | Ordered parent | Ordered candidate | Shuffled parent | Shuffled candidate |
|---|---:|---:|---:|---:|
| Edit, ms | 1.36 [1.25–1.69] | 1.99 [1.50–2.47] | 6.04 [5.70–7.22] | 6.34 [6.14–6.74] |
| Encoding apart from log staging, ms | 0.30 [0.29–0.31] | 0.61 [0.43–0.86] | 2.92 [2.68–2.94] | 2.58 [2.39–2.94] |
| Log append and flush, ms | 4.52 [4.20–4.96] | 1.07 [0.90–1.33] | 4.18 [3.87–4.59] | 0.79 [0.70–0.80] |
| Log sync, ms | 4.55 [4.30–4.83] | 4.53 [4.48–5.40] | 4.41 [4.38–4.76] | 4.47 [4.39–4.77] |
| Index commit, ms | 8.33 [8.11–9.31] | 8.63 [8.32–9.12] | 10.46 [10.08–10.62] | 10.08 [9.98–11.26] |
| Elapsed, ms | 19.06 [18.15–21.09] | 17.21 [16.65–17.78] | 28.08 [27.44–29.35] | 25.03 [23.60–25.74] |
| Allocated B | 3,335,670 [3,335,668–3,335,674] | 2,190,937 [2,190,775–2,191,273] | 36,536,937 [36,536,772–36,536,940] | 35,391,877 [35,391,874–35,391,887] |
| Allocations | 2,128 [2,128–2,128] | 86 [86–86] | 7,620 [7,619–7,620] | 5,578 [5,577–5,578] |
| Positioned log writes | 2,048 [2,048–2,048] | 67 [67–67] | 2,048 [2,048–2,048] | 67 [67–67] |
| Value-log bytes | 1,077,248 [1,077,248–1,077,248] | 1,077,248 [1,077,248–1,077,248] | 1,077,248 [1,077,248–1,077,248] | 1,077,248 [1,077,248–1,077,248] |
| Index page bytes | 303,616 [303,616–303,616] | 303,616 [303,616–303,616] | 3,318,784 [3,318,784–3,318,784] | 3,318,784 [3,318,784–3,318,784] |
| Index page loads | 2.84 [2.84–2.84] | 2.84 [2.84–2.84] | 758.80 [758.80–758.80] | 758.80 [758.80–758.80] |
| Combined sync calls | 3 [3–3] | 3 [3–3] | 3 [3–3] | 3 [3–3] |

| Durable request | Parent ms | Candidate ms | Parent B | Candidate B | Parent allocations | Candidate allocations |
|---|---:|---:|---:|---:|---:|---:|
| Ordered/Put | 11.34 [11.31–11.47] | 11.47 [11.46–11.63] | 14,322 [14,319–14,326] | 14,319 [14,312–14,319] | 15 [15–15] | 15 [15–15] |
| Ordered/Batch16 | 14.06 [13.80–14.34] | 13.87 [13.56–14.34] | 50,039 [50,039–50,039] | 54,330 [54,324–54,337] | 28 [28–28] | 24 [24–24] |
| Ordered/Batch256 | 15.81 [15.69–17.24] | 14.68 [14.40–15.24] | 233,489 [233,489–233,662] | 194,509 [194,505–194,512] | 158 [158–158] | 36 [36–36] |
| Ordered/Batch4096 | 20.22 [19.41–20.81] | 18.68 [16.81–19.52] | 3,336,065 [3,336,050–3,336,067] | 2,191,151 [2,191,150–2,191,168] | 2,133 [2,133–2,133] | 91 [91–91] |
| UpdateDelete/Batch256 | 14.69 [14.56–14.91] | 14.53 [14.34–14.81] | 205,051 [205,051–205,055] | 202,939 [202,939–202,953] | 117 [117–117] | 59 [59–59] |

The ordered append/flush stage took 76% less time. The shuffled stage took 81% less. Both used 67 positioned log writes per 4,096 mutations, down from 2,048, with exactly the same record and index payload bytes and three syncs. The separate sequential profiles sampled 1.15→0.52 s in `os.File.WriteAt` and 1.57→1.30 s total CPU. The sampled record allocation site fell from about 491,789 objects and 270.15 MiB to 1,865 objects and 8.09 MiB. These estimates show the shift in CPU and allocation work. The unprofiled timings establish throughput.

The exploratory 4, 16, and 64 KiB caps needed 293, 67, and 17 log writes per full group. Their median append/flush times were 2.61, 1.22, and 0.83 ms respectively. The 4 KiB cap left substantial small-write overhead. The 64 KiB cap used about 106 KiB more cumulative allocation per group than 16 KiB and raised the single buffer limit fourfold. The selected 16 KiB cap removes about 97% of the calls at the smaller limit. The remaining sync wall time and this call reduction gave little reason to change the editor serializer in this pass.

The million-key fixture submits 245 groups, each with external records. Applying the seeded workload's exact record counts to the batch limit gives 500,000→16,358 positioned log writes for ordered input and 500,000→16,250 shuffled. The log appends 263,000,000 bytes in both revisions and orders. Each workload still makes 490 positioned index writes and 735 syncs after initialization. Using the growth of both files plus the rewritten 4,096-byte superblock per group, application writes total 338,300,864 ordered and 2,969,624,512 shuffled, or 1.23× and 10.76× the 276,000,000 input bytes. These are logical application counts. Kernel retries, physical bytes, and device write amplification were unavailable.

An individual Put preserved its allocation count and byte budget. The 16-mutation fixture showed extra allocation traffic from growth. Each commit encodes eight 526-byte records, and the parent allocates 8×576 = 4,608 B. The candidate buffer grows through 576, 1,152, 2,304 and 4,864 allocator bytes, totaling 8,896 B. Its live slice capacity settles at 4,208 logical bytes. The last growth temporarily holds 7,168 allocator bytes across the old and new buffers. The approach limits each backing array to 16 KiB for the one active writer group. The buffer expires after the group. Conventional slice growth would also copy the staged bytes. A fixed upfront buffer would increase individual Put allocations. An exact upfront size would need another pass over the reachable editor records or couple the buffer to request estimates.

Three additional fresh runs per revision at 256 requests measured 57,751 [57,748–57,752]→62,036 [62,035–62,037] B per Batch16 (+4,285 B, +7.4%) and 30→26 allocations. Latency overlapped at 13.845 [13.817–14.204]→13.874 [13.824–14.060] ms. The transient extra traffic is about 4.2 KiB once per group, the full writer's RSS spans overlap, and the larger 256- and 4,096-mutation requests allocate less. The bounded increase with stable timing did not warrant adding request-size plumbing or a second serialization pass. [Stage, request and memory observations](kura-11-focused.txt)

## Read and compaction guardrails

Point p99 moved in opposite directions across the full and read-only series. In the full series, Kura's p99 median moved 6.791→5.625 µs and unchanged bbolt moved 3.042→3.709 µs. In additional fresh read-only runs, Kura moved 5.167→7.708 µs and unchanged bbolt moved 2.958→3.834 µs. One candidate Kura observation reached 15.125 µs. Both readers in a follow-up opened the same pre-populated parent store and ran the original read loops. Point p50 then measured 1.750 µs in both builds, and p99 was 4.875 [4.792–6.292]→4.500 [4.292–5.042] µs. The 100- and 1,000-key scan medians were within 3% with overlapping ranges. The guardrails support stable read performance and no read-speed claim for this change.

The compaction sequence is the same and uses direct log appends on the detached generation. Overwritten and compacted fixtures had exact lengths in both revisions.

| Compaction fixture | Revision | Pre-compaction B | Post-compaction B | Compaction ms |
|---|---:|---:|---:|---:|
| Small | parent | 7,771,500 [7,771,500–7,771,500] | 4,902,912 [4,902,912–4,902,912] | 61 [58–63] |
| Small | candidate | 7,771,500 [7,771,500–7,771,500] | 4,902,912 [4,902,912–4,902,912] | 65 [62–66] |
| Million | parent | 1,358,923,544 [1,358,923,544–1,358,923,544] | 298,500,032 [298,500,032–298,500,032] | 1,220 [1,220–1,220] |
| Million | candidate | 1,358,923,544 [1,358,923,544–1,358,923,544] | 298,500,032 [298,500,032–298,500,032] | 1,167 [1,167–1,167] |

The million-key timings are individual observations. Fresh small fixture timings varied across both initial and repeated series. To separate fixture population from compaction, six fresh processes per revision compacted copies of one parent-built 16,384-key fixture and verified scan results. That control measured 61.12 [60.40–66.85]→61.91 [60.67–71.96] ms. A direct-append control measured 1,481 [1,467–1,495]→1,494 [1,457–1,860] ns per 512-byte value, holding at 576 B and one allocation. The controls support comparable compaction and direct append performance. [Read and compaction controls](kura-11-focused.txt)

## Validation

- Passed `go test -count=1 ./...`, `go test -count=1 -race ./...`, `go vet ./...`, formatting and diff checks, and the alternate bbolt-module tests with the bbolt build tag.
- Passed three focused race repetitions covering buffered record bytes, boundaries and large records, the real partial flush and process-exit recovery, failed encoding, extent fallback on a Stat error, and existing snapshot, compact, group, close and index recovery checks. The partial-flush subprocess verifies the actual filesystem extent, the absence of index writes from the failed group, a successful subsequent write at the preserved offset, and recovery with and without that retry.
- Linux arm64 and amd64 test binaries cross-compiled with `GOOS=linux GOARCH=<arch> go test -exec /usr/bin/true ./...`. Linux execution, physical device I/O tracing, and power-loss simulation were unavailable. The subprocess test exercises app-level partial writes and recovery on Darwin.
- KURA-12 can now review queue control flow with the original batching and acknowledgement boundaries still in place.

## Reproduction

Extract both commits with `git archive`. Build each paired benchmark from its own archive, then invoke fresh processes in the recorded order. Use the normal module for diagnostics and keep profile observations separate from timing.

```sh
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$binary"
"$binary" -test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$' \
    -test.benchtime 1x -test.benchmem

go test -c -o "$native"
"$native" -test.run '^$' -test.bench '^BenchmarkWriteStages$/^(Stages|ShuffledStages)$' \
    -test.benchtime 32x -test.benchmem
"$native" -test.run '^$' -test.bench '^BenchmarkWriteRequests$/^Ordered$/^(Put|Batch16|Batch256|Batch4096)$|^BenchmarkWriteRequests$/^UpdateDelete$/^Batch256$' \
    -test.benchtime 32x -test.benchmem
"$native" -test.run '^$' -test.bench '^BenchmarkScanIO$/^Million$/^(Overwritten|Compacted)$/^(Layout1000|Scan1000)$' \
    -test.benchtime 1x -test.benchmem
"$native" -test.run '^$' -test.bench '^BenchmarkStoreMillion$/^SequentialWrite$' \
    -test.benchtime 1x -test.cpuprofile sequential.cpu -test.memprofile sequential.mem
go tool pprof -top "$native" sequential.cpu
go tool pprof -top -sample_index=alloc_objects "$native" sequential.mem
go tool pprof -top -sample_index=alloc_space "$native" sequential.mem
go tool pprof -top -sample_index=inuse_space "$native" sequential.mem
```

The candidate stage probe counts one write each time its 512-byte fixture records advance the log extent, including the final flush. The parent wrote once per appended record. Neither counter measures physical device I/O or syscall retries.

For the exploratory buffer comparison, change only `maxBatchBytes` in temporary source copies to 4, 16, and 64 KiB. Build the normal test binary for each and run the ordered stage for 16 batches per fresh process. Raw output contains the interleaved run groups.

The read-only control uses the paired benchmark binary and `-test.bench '^Benchmark(Store|Bolt)Million$/^Read$'`. The longer Batch16 repeat uses the native binary with `-test.bench '^BenchmarkWriteRequests$/^Ordered$/^Batch16$' -test.benchtime 256x`. Use three fresh runs per revision in the same interleaved order as the full comparison.

Build one sequential million-key fixture in a parent build for the shared-file control. Open that existing directory in each revision and time the existing point and scan loops, excluding fixture creation and closing. For the compaction control, build the same small overwritten fixture as `BenchmarkScanIO` once with the parent, then clone its directory with `cp -cR` to a new path before each process. Open each clone before the timer and time one `Compact()` call. Verify a 1,000-key scan after the timer. In the direct append control, time 16,384 calls to `Log.Append` on a temporary log using a four-byte key and 512-byte value. Alternate both native builds for six fresh samples per revision.

For logical call accounting, reproduce the existing parity-based 500,000 external records and the seeded shuffle. For each 4,096-mutation group, count its external records and divide by 31, rounding up. This is the capacity in 526-byte records of one 16 KiB write. Sum calls across the groups.

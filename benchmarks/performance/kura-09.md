# KURA-09 — Apply grouped write requests without flattening

The reference is KURA-08 `adef676e74743a1268487e9b4fb65530f72d6dc1`. The measured implementation and tests are `daf1488ec91ae5d669a19a6d95bc09f44d8bff19`.

The writer previously allocated one slice for a multi-request group and copied all mutation descriptors into it. The value bytes already went directly from the caller slices through the editor to serialization. An exact-parent probe confirmed 8,192 allocated bytes and one object for eight requests with 128 total mutations, and 229,376 bytes and one object for eight with 4,096. One prebuilt request used no delivery allocation. [KURA-08 report](kura-08.md) [Focused raw results](kura-09-focused.txt)

One editor now applies each accepted request's existing slice in order. The mutation order within a request and across the group still determines effects on duplicate keys. The editor consumes the caller buffers before the existing durable publication path returns and the writer sends results. This removes the count, allocation and descriptor copy with one common path for all group sizes. The tree editor, request input ownership, group timer, barriers, result channels, syncs, and file layout stay in place. [Store](../../store.go) [Writer](../../writer.go)

## Matched million-key comparison

Apple M3, macOS 26.5.2, arm64 Go 1.27.2, local APFS and AC power. Each revision was built from its exact Git archive with the bbolt v1.5.0 benchmark module. Three fresh full processes per revision ran serially in parent, candidate, candidate, parent, parent, candidate order. Both revisions used identical workloads, verification, ownership, durability, Go and filesystem settings. Entries give the median and observed range. [Raw full observations](kura-09-million.txt)

| Engine | Workload | Metric | Parent | Candidate | Change |
|---|---|---|---:|---:|---:|
| Kura | Read/Point | p50-ns | 1,708 [1,708–1,709] | 1,708 [1,708–1,708] | +0.00% |
| Kura | Read/Point | p99-ns | 4,250 [4,208–4,791] | 4,250 [4,084–4,292] | +0.00% |
| Kura | Read/Scan100 | scans/s | 34,798 [34,606–34,952] | 34,833 [34,801–35,166] | +0.10% |
| Kura | Read/Scan100 | keys/s | 3,479,758 [3,460,589–3,495,159] | 3,483,289 [3,480,073–3,516,624] | +0.10% |
| Kura | Read/Scan1000 | scans/s | 3,605 [3,543–3,612] | 3,603 [3,570–3,615] | -0.06% |
| Kura | Read/Scan1000 | keys/s | 3,604,720 [3,543,455–3,611,681] | 3,602,782 [3,570,098–3,614,932] | -0.05% |
| Kura | SequentialWrite | writes/s | 197,323 [196,700–198,408] | 195,502 [193,578–199,410] | -0.92% |
| Kura | SequentialWrite | total-B | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] | +0.00% |
| Kura | RandomWrite | writes/s | 94,779 [94,627–95,095] | 94,948 [90,859–95,267] | +0.18% |
| Kura | RandomWrite | total-B | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] | +0.00% |
| bbolt | Read/Point | p50-ns | 1,209 [1,208–1,250] | 1,250 [1,209–1,291] | +3.39% |
| bbolt | Read/Point | p99-ns | 2,625 [2,583–2,958] | 2,750 [2,583–3,625] | +4.76% |
| bbolt | Read/Scan100 | scans/s | 122,801 [122,254–124,478] | 124,254 [123,838–129,809] | +1.18% |
| bbolt | Read/Scan100 | keys/s | 12,280,139 [12,225,406–12,447,826] | 12,425,423 [12,383,847–12,980,922] | +1.18% |
| bbolt | Read/Scan1000 | scans/s | 12,700 [12,501–12,828] | 12,670 [12,299–13,147] | -0.24% |
| bbolt | Read/Scan1000 | keys/s | 12,700,328 [12,500,866–12,828,007] | 12,670,366 [12,298,798–13,147,421] | -0.24% |
| bbolt | SequentialWrite | writes/s | 287,773 [283,781–291,980] | 290,029 [278,948–292,735] | +0.78% |
| bbolt | SequentialWrite | total-B | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] | +0.00% |
| bbolt | RandomWrite | writes/s | 52,841 [52,601–52,977] | 52,827 [51,374–52,877] | -0.03% |
| bbolt | RandomWrite | total-B | 496,877,568 [496,877,568–496,877,568] | 496,877,568 [496,877,568–496,877,568] | +0.00% |

| Engine | Workload | Parent B / allocs per unit | Candidate B / allocs per unit |
|---|---|---:|---:|
| Kura | Read/Point | 3,608.97 [3,608.97–3,608.97] / 5.29 [5.29–5.29] | 3,608.97 [3,608.97–3,608.97] / 5.29 [5.29–5.29] |
| Kura | Read/Scan100 | 402.33 [402.33–402.33] / 2.19 [2.19–2.19] | 402.33 [402.33–402.33] / 2.19 [2.19–2.19] |
| Kura | Read/Scan1000 | 367.99 [367.99–367.99] / 2.09 [2.09–2.09] | 367.99 [367.99–367.99] / 2.09 [2.09–2.09] |
| Kura | SequentialWrite | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] |
| Kura | RandomWrite | 25,384.26 [25,384.25–25,384.26] / 4.96 [4.96–4.96] | 25,384.26 [25,384.26–25,384.26] / 4.96 [4.96–4.96] |
| bbolt | Read/Point | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] |
| bbolt | Read/Scan100 | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] |
| bbolt | Read/Scan1000 | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] |
| bbolt | SequentialWrite | 525.46 [525.42–525.48] / 4.25 [4.25–4.25] | 525.40 [525.38–525.42] / 4.25 [4.25–4.25] |
| bbolt | RandomWrite | 7,547.38 [7,547.07–7,547.81] / 8.34 [8.34–8.34] | 7,547.51 [7,547.27–7,548.10] / 8.34 [8.34–8.34] |


Kura's primary timing medians moved within 1%. Both point medians match and the scan and write ranges overlap. The original million-key write fixture submits one prebuilt request per commit, so it already avoided the flat descriptor allocation at the parent. Its normalized allocation medians match at the displayed precision. The unchanged bbolt point p99 moved 4.76% with overlapping observations. At the candidate, bbolt sustained 1.48× Kura's sequential write rate, and Kura sustained 1.80× bbolt's shuffled write rate.

Both revisions used exactly 337,305,536 sequential and 2,968,629,184 shuffled bytes before compaction. The sequential index and value log were 74,305,536 and 263,000,000 bytes. The shuffled index was 2,705,629,184 bytes and the log held the same 263,000,000 bytes. The unchanged 245 nonempty commits request 500,000 value-log writes, 490 positioned index writes, and 735 file syncs per write fixture. Including the repeated 4,096-byte superblock writes, the application requests 338,300,864 and 2,969,624,512 total logical write bytes. [KURA-08 I/O accounting](kura-08.md#time-allocation-and-storage-amplification)

Peak process RSS, including both engines and setup, was 774.36 MiB [773.05–774.67] and 771.91 MiB [771.73–773.30]. These observations overlap. The removed buffer was local to an accepted write group. There is no new per-store or per-request retained allocation.

## Grouped write diagnostics

The local delivery probe calls the existing writer commit and drains each result channel. It isolates writer bookkeeping with a closed store. It includes the prior flattening work and excludes caller handoff, the batching timer, editor work, and durable I/O. The real durable probes run the same ordered and concurrent requests through the queue on fresh stores. Their measurements include caller wait and filesystem effects. Each row gives the median of three fresh observations and its observed minimum and maximum. Delivery, initial request and saturated probes ran in candidate, parent, parent, candidate, candidate, parent order. The longer eight-caller repeat ran in the same order as the full comparison. [Focused raw results](kura-09-focused.txt)

| Delivery group | Median ns [range], parent → candidate | Allocated B | Allocations |
|---|---|---:|---:|
| One128 | 29.98 [29.92–59.98] → 28.79 [24.35–50.15] | 0 [0–0] → 0 [0–0] | 0 [0–0] → 0 [0–0] |
| Eight128 | 967.10 [892.30–1,142.00] → 202.30 [195.70–319.30] | 8,192 [8,192–8,192] → 0 [0–0] | 1 [1–1] → 0 [0–0] |
| One4096 | 23.62 [23.49–24.93] → 26.23 [24.38–34.25] | 0 [0–0] → 0 [0–0] | 0 [0–0] → 0 [0–0] |
| Eight4096 | 33,199.00 [19,678.00–34,539.00] → 187.60 [187.60–242.50] | 229,376 [229,376–229,376] → 0 [0–0] | 1 [1–1] → 0 [0–0] |

| Durable workload | Median ms per request [range], parent → candidate | Allocated B/request | Writes/s |
|---|---|---|---|
| Serial Put | 11.528 [11.342–11.595] → 11.781 [11.435–11.812] | 14,319 [14,315–14,322] → 14,319 [14,312–14,322] | 87 [86–88] → 85 [85–87] |
| Serial 4,096 | 21.810 [21.654–21.997] → 21.307 [20.873–21.496] | 3,336,075 [3,336,068–3,336,096] → 3,336,073 [3,336,068–3,336,090] | 187,802 [186,208–189,159] → 192,236 [190,545–196,230] |
| Eight concurrent callers, Put | 1.730 [1.659–1.748] → 1.801 [1.754–1.832] | 5,331 [5,323–5,335] → 5,279 [5,274–5,280] | 578 [572–603] → 555 [546–570] |
| Eight concurrent callers, 16 | 1.894 [1.734–1.894] → 1.949 [1.941–1.992] | 16,672 [16,670–16,685] → 15,666 [15,602–15,761] | 8,447 [8,447–9,227] → 8,210 [8,031–8,244] |
| Eight concurrent callers, Put, repeat | 1.732 [1.675–1.790] → 1.734 [1.732–1.746] | 6,388 [6,385–6,391] → 6,329 [6,328–6,331] | 577 [559–597] → 577 [573–577] |
| Eight concurrent callers, 16, repeat | 1.892 [1.834–1.902] → 1.883 [1.874–1.884] | 19,950 [19,864–19,983] → 18,910 [18,834–18,951] | 8,454 [8,414–8,725] → 8,498 [8,494–8,538] |
| 256 concurrent callers, 16 | 0.076 [0.075–0.082] → 0.077 [0.077–0.082] | 14,212 [14,211–14,249] → 13,336 [13,242–13,347] | 210,713 [195,029–212,043] → 208,726 [195,618–208,827] |

The short eight-caller runs showed lower throughput with the candidate. The longer repeat held Put throughput at about 577 writes/s and moved 16-key requests from 8,454 to 8,498 writes/s, with overlapping timings. The repeat reproduced the byte reduction at both request sizes. For the 16-key groups it was 1,040 B per request, consistent with eliminating 8,192 B per eight requests. The full-queue probe used 256 synchronous callers with `GOMAXPROCS=8` and reached exactly 256 requests per commit. It saved 876 B per 16-key request at the median and produced overlapping throughput ranges. The reported per-request allocation count is rounded down by the Go benchmark, which can hide a fraction of one allocation per request.

At eight concurrent callers, the median commit rate was 0.125 per request. Each 16-key request appended eight records, totaling 4,208 bytes, and averaged 0.25 index syncs plus 0.125 value-log syncs. The 256-caller probe averaged about 0.0078 index syncs and 0.0039 value-log syncs per request at the same log bytes per request. On the serial 4,096-key fixture, each revision wrote 303,616 index-page bytes and 1,077,248 log bytes per request, with the same one log and two index syncs. Index page bytes in concurrent 16-key cases varied slightly with the order in which disjoint requests reached the queue. The change keeps the accepted order.

In a separate 1,024-request Batch16 profile with every allocation sampled, the parent attributed 128 objects and 1 MiB to the flat slice. The candidate no longer allocated there. Profiled aggregate caller blocking was 15.64 and 15.71 seconds, mostly waiting for the result that follows the durable commit. These are overlapping goroutine waits and include the fixed batching window and synchronization. The CPU profiles still sampled the same I/O stack, and both post-cleanup retained-heap profiles were dominated by runtime and harness allocations. The captured text includes allocation objects, allocation space, retained space, CPU, block and mutex views.

## Acceptance and validation

Retain the direct group loop. It removes one transient object per multi-request group and the descriptor copy, and gives the measured allocation savings in real durable groups without a repeatable timing regression. A separate inline mutation representation would enlarge queue entries and need another case to avoid the existing one-element Put/Delete slice. It was outside the measured savings here. Existing editor, pack buffer, timer, and record write allocations remain opportunities for their scoped follow-ups. [KURA-08 priorities](kura-08.md#ranked-opportunities)

The new tests exercise an empty request amid repeated updates, deletes and reinsertion in one deterministic group. They check one publication, a reader pinned to the old root, caller buffer reuse after acknowledgement, and recovery after close and reopen. A failed group checks that both requests receive the same error, the earlier staged write remains unpublished, and the store can accept a subsequent valid write. The existing concurrent submission, close drain and compaction barrier tests used their normal queue paths.

- Passed the native test and race suites, vet, the bbolt-tagged test suite, formatting, and diff checks.
- Passed eight focused race repetitions covering grouped write order and failure, snapshot lifetime, queue drain, compaction order, and index and value-log recovery. The concurrent Batch16 benchmark also passed with race instrumentation.
- Linux arm64 and amd64 test binaries cross-compiled with `go test -exec /usr/bin/true ./...`. Native Linux execution, hosted CI, a separate process-kill crash suite and kernel/device tracing were unavailable. Logical file work is derived from requests and the observed byte counts.


## Reproduction

Build each stated Git archive separately. Run one fresh process per observation in the stated alternating order. The original command below uses the original benchmark and bbolt adapter. Point counts are 65,536 Gets, scan counts are 25,600 and 256,000 returned keys, and the write fixtures use 1,000,000 mutations. The process RSS includes both engines and setup. On macOS it comes from the fresh Python parent's `resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss`.

```sh
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$test_binary"
"$test_binary" -test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$' -test.benchtime 1x -test.benchmem

go test -c -o "$native_binary"
"$native_binary" -test.run '^$' -test.bench '^BenchmarkWriterDelivery$' -test.benchtime 50000x -test.benchmem
"$native_binary" -test.run '^$' -test.bench '^BenchmarkWriteRequests$/^Concurrent$' -test.benchtime 256x -test.benchmem
"$native_binary" -test.run '^$' -test.bench '^BenchmarkWriteRequests$/^Ordered$/^(Put|Batch4096)$' -test.benchtime 32x -test.benchmem
"$native_binary" -test.run '^$' -test.bench '^BenchmarkWriteRequests$/^Concurrent$/^Batch16$' \
  -test.benchtime 1024x -test.cpuprofile "$profile_dir/write.cpu" -test.memprofile "$profile_dir/write.mem" \
  -test.memprofilerate 1 -test.blockprofile "$profile_dir/write.block" -test.mutexprofile "$profile_dir/write.mutex"
go tool pprof -list='writer.*commit|Store.*commit|writer.*submit' -sample_index=alloc_objects "$native_binary" "$profile_dir/write.mem"
go tool pprof -list='writer.*commit|Store.*commit|writer.*submit' -sample_index=alloc_space "$native_binary" "$profile_dir/write.mem"
go tool pprof -top -sample_index=inuse_space "$native_binary" "$profile_dir/write.mem"
go tool pprof -top "$native_binary" "$profile_dir/write.cpu"
go tool pprof -top "$native_binary" "$profile_dir/write.block"
go tool pprof -top "$native_binary" "$profile_dir/write.mutex"
```

The 256-caller probe used the excerpt below in a test-only file named `saturated_probe_test.go` in both archives. Run it with `-test.cpu 8 -test.bench '^BenchmarkGroupSaturated$' -test.benchtime 4096x -test.benchmem`.

```go
package kura

import "testing"

func BenchmarkGroupSaturated(b *testing.B) {
	var d = makeReadBenchmarkDataset(benchmarkBatchSize*32, "Mixed")
	b.SetParallelism(32)
	benchmarkWriteRequests(b, d.mutations, nil, 16, true)
}
```

The longer eight-caller control repeats the concurrent expression above with `-test.benchtime 1024x`, without a profiler.

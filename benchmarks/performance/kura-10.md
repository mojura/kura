# KURA-10 — Skip size scans on branches that cannot grow

The editor now checks branch size when a child split adds a fence. In other branch edits, the existing child offset may be replaced or a fence may be removed. Replacing an offset leaves encoded size unchanged, and deleting the first fence can also shorten the new first key. Leaf sizes still account for value and key changes. The editor's sort order, child split and packing decisions, copy-on-write page reuse, and commit and sync sequence stay the same. [Editor](../../internal/tree/editor.go) · [Tree validation and packing](../../internal/tree/utils.go)

- Immediate parent `5db175a0d61e0062227541d3af635e342f32df5b`
- Exact measured production and regression commit `58e7ca6835ace36829e6e3aa202ad0577f4f919d`

## Attribution and design

A fresh CPU capture of the exact parent's durable sequential million-key run sampled 230 ms under `Editor.Apply`, including 40 ms in `nodeSize`. Positioned syscalls accounted for 1.28 s of 1.82 s total samples. In separate 32-batch stage runs, ordered 4,096-mutation commits used a median 2.18 ms for editing and 0.26 ms for encoding apart from appends. They loaded about 2.84 existing pages and packed 74.12 pages per batch. Shuffled commits in that same 131,072-key diagnostic used 6.28 ms to edit and 2.48 ms to encode apart from appends, with 758.8 existing page loads and 810.25 packed pages per batch. The editor already retains dirty copies. The branch walk checks packed size again even when the child offset is the only change.

The candidate records each node's input cell count locally before descending. Valid loaded pages fit by construction, and already-staged nodes fit after their preceding edit. The branch's stable fence keys and fixed-width child fields make an increase in cell count the signal to check capacity. The existing split calculation and serializer continue to check capacity and the encoded data. This removes repeated work on both ordered and shuffled inputs with no added state on the editor or the pages.

In three initial 32-batch observations of each prototype, the branch-only path reduced ordered edit time from 2.049 to 1.301 ms and shuffled edit time from 6.249 to 5.665 ms. A variant also passed the already-computed size into `splitCells`. Its medians were 1.301 and 5.737 ms. The extra nesting and signature changes offered no distinct benefit. A saved right-edge path and per-node size accounting would add state, so the selected patch uses the existing dirty-page reuse for all mutation orders. [Raw diagnostics](kura-10-focused.txt)

## Matched million-key comparison

Apple M3, macOS 26.5.2, Go 1.27.2 with darwin/arm64, APFS, bbolt v1.5.0. Three fresh full observations per revision ran serially in parent, candidate, candidate, parent, parent, candidate order. Both engines used the unchanged fixture, seeded insertion and read patterns, up to 4,096 mutations per durable request, and owned read values. Results are medians [minimum–maximum]. [Raw full observations](kura-10-million.txt)

| Engine | Workload | Metric | Parent | Candidate | Change |
|---|---|---|---:|---:|---:|
| Kura | Read/Point | p50-ns | 1,833 [1,791–1,834] | 1,792 [1,792–1,833] | -2.24% |
| Kura | Read/Point | p99-ns | 5,208 [4,625–5,375] | 4,583 [4,375–5,000] | -12.00% |
| Kura | Read/Scan100 | scans/s | 34,063 [33,237–34,149] | 33,924 [33,300–34,926] | -0.41% |
| Kura | Read/Scan100 | keys/s | 3,406,256 [3,323,650–3,414,851] | 3,392,413 [3,330,027–3,492,596] | -0.41% |
| Kura | Read/Scan1000 | scans/s | 3,538 [3,512–3,556] | 3,539 [3,500–3,554] | +0.03% |
| Kura | Read/Scan1000 | keys/s | 3,538,111 [3,512,302–3,555,901] | 3,538,930 [3,499,722–3,554,340] | +0.02% |
| Kura | SequentialWrite | writes/s | 196,812 [192,683–199,362] | 204,000 [201,484–204,246] | +3.65% |
| Kura | SequentialWrite | total-B | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] | +0.00% |
| Kura | RandomWrite | writes/s | 91,735 [91,313–93,255] | 94,795 [91,776–95,430] | +3.34% |
| Kura | RandomWrite | total-B | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] | +0.00% |
| bbolt | Read/Point | p50-ns | 1,333 [1,292–1,333] | 1,292 [1,166–1,292] | -3.08% |
| bbolt | Read/Point | p99-ns | 2,625 [2,541–3,750] | 2,750 [2,208–2,750] | +4.76% |
| bbolt | Read/Scan100 | scans/s | 120,094 [112,571–125,270] | 119,687 [116,746–133,719] | -0.34% |
| bbolt | Read/Scan100 | keys/s | 12,009,386 [11,257,077–12,527,017] | 11,968,679 [11,674,619–13,371,938] | -0.34% |
| bbolt | Read/Scan1000 | scans/s | 12,188 [11,297–13,018] | 11,481 [11,399–13,209] | -5.80% |
| bbolt | Read/Scan1000 | keys/s | 12,187,913 [11,296,630–13,017,805] | 11,481,065 [11,398,548–13,209,239] | -5.80% |
| bbolt | SequentialWrite | writes/s | 284,334 [278,687–294,381] | 287,602 [286,876–290,027] | +1.15% |
| bbolt | SequentialWrite | total-B | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] | +0.00% |
| bbolt | RandomWrite | writes/s | 50,992 [50,751–51,411] | 51,902 [51,661–51,940] | +1.78% |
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
| bbolt | SequentialWrite | 525.41 [525.40–525.42] / 4.25 [4.25–4.25] | 525.40 [525.33–525.43] / 4.25 [4.25–4.25] |
| bbolt | RandomWrite | 7,547.26 [7,546.60–7,547.92] / 8.34 [8.34–8.34] | 7,547.24 [7,547.18–7,548.53] / 8.34 [8.34–8.34] |

Ordered throughput rose 3.65% and all candidate observations exceeded the fastest parent. Shuffled throughput rose 3.34% with overlapping ranges. At the candidate, bbolt delivered 1.41× Kura's sequential throughput, and Kura delivered 1.83× bbolt's shuffled throughput. Both engines' pre-compaction file lengths repeated exactly. The Kura sequential index and log lengths were 74,305,536 and 263,000,000 B. Shuffled index and log lengths were 2,705,629,184 and 263,000,000 B. Normalized allocated bytes and objects matched at the displayed precision except small rounding differences. Paired-process peak RSS was 774.39 [772.66–776.02] MiB at the parent and 773.53 [772.92–777.12] MiB at the candidate, including both engines and setup.

Kura point p99 fell 12% in the full series while its range overlapped. In a fresh read-only interleave, the parent and candidate p99 results were 4.313 [4.250–4.375] and 5.188 [4.375–6.000] µs, while Kura 1,000-key scan ranges continued to overlap. The unchanged bbolt 1,000-key scan median moved down 5.8% in the full series. The read-only and standalone single-scan repeats also had lower bbolt candidate medians. With three successive scan observations per fresh standalone bbolt process, the third-observation medians were 14,605 and 14,535 scans/s, with overlapping ranges. All controls are in the raw diagnostic file. The read result paths and full workload code are identical in both revisions. The editor timing and sequential throughput support retention of the patch. [Raw diagnostics](kura-10-focused.txt)

## Editor work and durable stages

The stage diagnostic times 32 batches of 4,096 ordered or shuffled mutations. The edit column covers the same editor operation in both builds. The encode column excludes external record appends. Total includes the unchanged sync and I/O steps.

| Workload | Stage | Parent ms/batch | Candidate ms/batch |
|---|---|---:|---:|
| Ordered | Edit | 2.25 [2.22–2.30] | 1.50 [1.34–1.51] |
| Ordered | Encode excluding appends | 0.28 [0.28–0.30] | 0.30 [0.27–0.33] |
| Ordered | Total | 19.53 [19.50–19.59] | 19.34 [18.50–20.21] |
| Shuffled | Edit | 6.12 [6.04–6.46] | 6.01 [5.79–6.13] |
| Shuffled | Encode excluding appends | 2.42 [2.40–2.53] | 2.54 [2.32–2.60] |
| Shuffled | Total | 26.56 [26.21–27.47] | 26.94 [26.40–32.47] |

Ordered edit time fell 33.5% with disjoint ranges. The shorter shuffled edit median and the encode and total stage medians all have overlapping ranges. The code change removes work in the editor and leaves encoding unchanged. Stage allocation medians matched at 2,128 objects per ordered batch and 7,620 per shuffled batch, and the allocated-byte medians differed by at most two bytes per batch.

Separate counter builds ran the same workload with probe increments inside the tree. These are logical work counts, independent of the timing observations. Occupancy is encoded bytes including the page header divided by capacity across the new pages. [Counter observations](kura-10-focused.txt)

| Work per batch | Ordered parent | Ordered candidate | Shuffled parent | Shuffled candidate |
|---|---:|---:|---:|---:|
| Recursive node visits | 11,913 | 11,913 | 11,775 | 11,775 |
| Branch size checks | 7,817 | 71.75 | 7,679 | 51.59 |
| Branch cells sized | 650,216 | 10,671 | 615,510 | 7,543 |
| Leaf cells sized | 370,637 | 370,637 | 355,547 | 355,547 |
| Branch splits | 0.6250 | 0.6250 | 0.3438 | 0.3438 |
| Leaf splits | 70.56 | 70.56 | 50.97 | 50.97 |
| Existing page loads through the reader | 2.84 | 2.84 | 758.80 | 758.80 |
| Packed pages | 74.12 | 74.12 | 810.25 | 810.25 |
| Packed branch occupancy | 43.16% | 43.16% | 63.12% | 63.12% |
| Packed leaf occupancy | 50.12% | 50.12% | 69.75% | 69.75% |

The ordered counter run removed 98.4% of branch cell sizing and the shuffled run removed 98.8%. Recursion, packing and splits are identical in these runs. Ordered and shuffled batches wrote 303,616 and 3,318,784 index page bytes, respectively, and each wrote the same additional 4,096-byte superblock and 1,077,248 value-log bytes. Each issued 2,048 positioned value-log writes, two positioned index writes, and three syncs. These are application-level counts, and index reader loads include cache hits.

The durable update/delete probe delivered 17,089 [16,847–17,129] and 17,210 [16,863–17,463] mutations/s for 256-mutation requests. Eight concurrent 16-mutation callers delivered 8,092 [7,763–8,129] and 8,310 [8,033–8,539] mutations/s. Timing ranges overlap, their allocation counts match, and commit ratios and value-log bytes agree. Workload and concurrency retain the existing request-order and sync paths. [Raw staged, request and CPU observations](kura-10-focused.txt)

Separate full sequential profiles sampled 40 ms and 10 ms flat in node sizing, with 50 ms and 20 ms cumulative. Positioned syscalls remained the dominant CPU samples. The allocation profiles sampled the same dominant sources in both builds, including pack buffer growth, value-log record construction, and cell slice growth. Their approximate sizes varied by sampling. The post-run in-use profiles sampled runtime support after the fixtures closed. The measured allocation and peak-process guardrails, and the unchanged editor fields, are the relevant memory checks.

## Validation

- Passed `go test -count=1 ./...`, `go test -count=1 -race ./...`, `go vet ./...`, and the alternate bbolt module test suite with its build tag. Formatting and diff checks passed.
- Passed eight focused race repetitions of the new branch regression and existing mixed-tree, snapshot, recovery, compaction, grouped write, close, metadata and node checks. The new test uses maximum-length keys to force leaf and branch splits, removes a first fence after an external replacement, verifies an immutable scan, reopens the store and checks root collapse.
- Linux arm64 and amd64 test binaries cross-compiled with `GOOS=linux GOARCH=<arch> go test -exec /usr/bin/true ./...`. Native Linux, a separate process-kill suite, and hosted CI were unavailable. Kernel/device tracing was unavailable.

Proceed to KURA-11. External value-log construction and individual positioned writes still precede each required log and index sync. KURA-08 measured their cost and identifies bounded batch-local encoding and appends as the next candidate. [KURA-08 write attribution](kura-08.md)

## Reproduction

Extract each measured commit with `git archive`. Build the unchanged paired benchmark in each archive, then invoke the fresh test binaries in the recorded interleaved order.

```sh
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$binary"
"$binary" -test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$' \
    -test.benchtime 1x -test.benchmem
```

Build each native diagnostic binary with `go test -c -o "$native"`. Keep the primary timing, staged timing, and profile runs separate. Use the same settings on both revisions.

```sh
"$native" -test.run '^$' -test.bench '^BenchmarkWriteStages$/^(Stages|ShuffledStages)$' \
    -test.benchtime 32x -test.benchmem
"$native" -test.run '^$' -test.bench '^BenchmarkWriteRequests$/^(UpdateDelete|Concurrent)$/^Batch(16|256)$' \
    -test.benchtime 256x -test.benchmem
"$native" -test.run '^$' -test.bench '^BenchmarkStoreMillion$/^SequentialWrite$' \
    -test.benchtime 1x -test.cpuprofile sequential.cpu -test.memprofile sequential.mem
go tool pprof -top "$native" sequential.cpu
go tool pprof -list='nodeSize|Editor.edit|splitCells' "$native" sequential.cpu
go tool pprof -top -sample_index=alloc_objects "$native" sequential.mem
go tool pprof -top -sample_index=alloc_space "$native" sequential.mem
go tool pprof -top -sample_index=inuse_space "$native" sequential.mem
```

For the separate work-count probe, increment a counter on entry to the recursive editor, count calls to `nodeSize` and input cells by node kind, and count calls to `Editor.split` by node kind. Run the 32-batch staging command once per revision with those test-only counters. The raw file labels these observations separately. Use them only for logical work counts.

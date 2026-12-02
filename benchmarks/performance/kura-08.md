# KURA-08 — Attribute sequential write costs

Parent `34f59e71cd5679d077282b7bc15e3163f29676a3` is the passing read gate. The matched workload ran on the parent and diagnostic commit `4d8012c37f037a9a649b931a69dd33ce63181a76`. Both revisions use identical production code, million-key workloads, and dependencies.

The parent’s existing 4,096-key stage benchmark took a median 20.75 ms through the queue and 19.50 ms through a direct commit. The instrumented direct loop spent 2.27 ms editing, 0.28 ms encoding apart from external appends, 4.59 ms appending records, 4.42 ms syncing the log, and 8.08 ms in the combined index commit. That distribution motivated isolating the index syncs and separating write request throughput from the time spent collecting and delivering a batch. [Raw focused observations](kura-08-focused.txt)

## Matched million-key comparison

Apple M3, macOS 26.5.2, arm64 Go 1.27.2, local APFS and AC power. Each revision was archived and built using the alternate bbolt v1.5.0 module. Three fresh full processes per revision ran serially in parent, candidate, candidate, parent, parent, candidate order with identical workloads, verification, ownership, durability, and Go and filesystem settings. Each entry is a median followed by the observed minimum and maximum. [Raw full observations](kura-08-million.txt)

The test-only delivery probe was measured at `1a4086059efd986fa4db82ca47c16b440c3390b3`. It leaves both production and the ordinary benchmark source intact.

| Engine | Workload | Metric | Parent | Candidate | Change |
|---|---|---|---:|---:|---:|
| Kura | Read/Point | p50-ns | 1,792 [1,791–1,792] | 1,834 [1,792–1,875] | +2.34% |
| Kura | Read/Point | p99-ns | 4,583 [4,542–4,625] | 4,792 [4,417–5,125] | +4.56% |
| Kura | Read/Scan100 | scans/s | 33,880 [33,773–34,466] | 34,307 [34,286–34,497] | +1.26% |
| Kura | Read/Scan100 | keys/s | 3,387,961 [3,377,253–3,446,612] | 3,430,696 [3,428,610–3,449,708] | +1.26% |
| Kura | Read/Scan1000 | scans/s | 3,457 [3,455–3,533] | 3,496 [3,477–3,509] | +1.13% |
| Kura | Read/Scan1000 | keys/s | 3,457,231 [3,454,960–3,532,929] | 3,495,646 [3,476,621–3,509,085] | +1.11% |
| Kura | SequentialWrite | writes/s | 195,770 [189,795–196,306] | 197,086 [193,278–198,056] | +0.67% |
| Kura | SequentialWrite | total-B | 337,305,536 [337,305,536–337,305,536] | 337,305,536 [337,305,536–337,305,536] | +0.00% |
| Kura | RandomWrite | writes/s | 92,575 [89,366–92,704] | 92,463 [91,847–92,534] | -0.12% |
| Kura | RandomWrite | total-B | 2,968,629,184 [2,968,629,184–2,968,629,184] | 2,968,629,184 [2,968,629,184–2,968,629,184] | +0.00% |
| bbolt | Read/Point | p50-ns | 1,334 [1,292–1,375] | 1,375 [1,333–1,416] | +3.07% |
| bbolt | Read/Point | p99-ns | 3,292 [2,625–4,000] | 3,917 [2,791–3,958] | +18.99% |
| bbolt | Read/Scan100 | scans/s | 115,465 [114,858–120,421] | 114,959 [111,073–117,521] | -0.44% |
| bbolt | Read/Scan100 | keys/s | 11,546,490 [11,485,837–12,042,100] | 11,495,930 [11,107,293–11,752,100] | -0.44% |
| bbolt | Read/Scan1000 | scans/s | 12,100 [11,798–13,037] | 11,361 [11,284–12,852] | -6.11% |
| bbolt | Read/Scan1000 | keys/s | 12,099,824 [11,798,051–13,036,891] | 11,360,589 [11,284,057–12,852,293] | -6.11% |
| bbolt | SequentialWrite | writes/s | 283,551 [279,162–285,539] | 281,459 [280,198–282,499] | -0.74% |
| bbolt | SequentialWrite | total-B | 588,759,040 [588,759,040–588,759,040] | 588,759,040 [588,759,040–588,759,040] | +0.00% |
| bbolt | RandomWrite | writes/s | 51,647 [51,230–51,648] | 51,472 [51,430–51,611] | -0.34% |
| bbolt | RandomWrite | total-B | 496,877,568 [496,877,568–496,877,568] | 496,877,568 [496,877,568–496,877,568] | +0.00% |

| Engine | Workload | Parent B / allocs per unit | Candidate B / allocs per unit |
|---|---|---:|---:|
| Kura | Read/Point | 3,608.97 [3,608.97–3,608.97] / 5.29 [5.29–5.29] | 3,608.97 [3,608.97–3,608.97] / 5.29 [5.29–5.29] |
| Kura | Read/Scan100 | 402.33 [402.33–402.33] / 2.19 [2.19–2.19] | 402.33 [402.33–402.33] / 2.19 [2.19–2.19] |
| Kura | Read/Scan1000 | 367.99 [367.99–367.99] / 2.09 [2.09–2.09] | 367.99 [367.99–367.99] / 2.09 [2.09–2.09] |
| Kura | SequentialWrite | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] | 816.40 [816.40–816.40] / 0.52 [0.52–0.52] |
| Kura | RandomWrite | 25,384.26 [25,384.26–25,384.26] / 4.96 [4.96–4.96] | 25,384.26 [25,384.25–25,384.26] / 4.96 [4.96–4.96] |
| bbolt | Read/Point | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] | 846.64 [846.64–846.64] / 10.00 [10.00–10.00] |
| bbolt | Read/Scan100 | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] | 286.88 [286.88–286.88] / 2.12 [2.12–2.12] |
| bbolt | Read/Scan1000 | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] | 280.69 [280.69–280.69] / 2.01 [2.01–2.01] |
| bbolt | SequentialWrite | 525.42 [525.36–525.42] / 4.25 [4.25–4.25] | 525.41 [525.37–525.44] / 4.25 [4.25–4.25] |
| bbolt | RandomWrite | 7,548.31 [7,547.67–7,548.38] / 8.34 [8.34–8.34] | 7,548.15 [7,547.12–7,548.31] / 8.34 [8.34–8.34] |

Point denominators are 65,536 Gets. Scan allocations are divided by 25,600 or 256,000 returned keys. Write allocations are per one of 1,000,000 mutations. Both revisions had the same pre-compaction file lengths and normalized Kura allocation medians at the shown precision. Peak process RSS was 775.05 MiB [773.84–776.17] at the parent and 774.36 MiB [774.14–775.28] at the candidate. Those figures include both engines and setup.

Kura's six primary timing medians moved within 4.6%. On both revisions the measured Kura sequential writer sustained about 196,000–197,000 writes/s at a 337,305,536-byte footprint, compared with about 281,000–284,000 writes/s and 588,759,040 bytes for bbolt. Kura also preserved its shuffled rate of about 92,500 writes/s versus bbolt's approximately 51,500. The performance goal for this change is attribution with unchanged production code.

Unchanged bbolt point p99 and 1,000-key scan medians varied by +19.0% and −6.1%, with overlapping ranges. Six additional fresh read-only processes in candidate, parent, parent, candidate, candidate, parent order matched bbolt point p99 at 2.625 µs and reversed the scan movement (12,135→12,547 scans/s). Kura point p50 was 1.708 µs in both cohorts and the scan shifts stayed within 2.5%. The variation is consistent with measurement jitter. [Read controls](kura-08-focused.txt)

## Ordered commit costs

The stage benchmark applied 32 requests of 4,096 ascending keys to a new store. The shuffled variant uses a seeded permutation of the same 131,072 mutations. The queued and direct paths use production entry points. The instrumented path calls the production editor, append, log sync, and index commit methods and times each boundary. Allocations include benchmark timing counters and a wrapper around the editor's immutable page reader. Each table gives the median and range of three observations.

| Workload | ms / batch | Allocated B / batch | Allocs / batch |
|---|---:|---:|---:|
| Queued | 20.88 [20.66–21.86] | 3,336,052 [3,336,045–3,336,087] | 2,133 [2,133–2,133] |
| Commit | 19.53 [19.37–19.59] | 3,335,659 [3,335,659–3,335,662] | 2,127 [2,127–2,128] |
| Stages | 19.84 [19.68–19.87] | 3,335,667 [3,335,667–3,335,667] | 2,127 [2,127–2,127] |
| ShuffledStages | 26.87 [26.82–27.63] | 36,536,768 [36,536,768–36,536,934] | 7,619 [7,619–7,620] |

The difference between ordered queued and direct medians was 1.35 ms and 393 allocated bytes per request. A serial request reaches the writer alone, and the separate collection probe below measured about 1.28 ms until its timer fired. Each benchmark observes different runs, so the residual also includes queue handoff, acknowledgement, and run variation.

| Workload | Editor | Pack and walk | Log append | Log sync | Index commit |
|---|---:|---:|---:|---:|---:|
| Ordered | 2.27 [2.25–2.30] | 0.28 [0.28–0.29] | 4.45 [4.37–4.64] | 4.52 [4.29–4.59] | 8.36 [8.13–8.39] |
| Shuffled | 6.23 [6.19–6.37] | 2.56 [2.55–2.70] | 3.66 [3.63–3.67] | 4.56 [4.53–4.67] | 9.95 [9.80–10.23] |

Stage times are in ms per batch and include clock calls in the per-record append probe. The ordered index commit and log sync spent about 12.88 ms combined. The byte-matched index probe below places most of that index-commit time in its two syncs. External append accounted for about 4.45 ms with one positioned write per record. The editor and packing excluding log appends used about 2.55 ms in total. Shuffled mutations increased the time in the editor, packing, and index publication.

| Workload | Editor page loads | Packed pages | Index page bytes | Log records | Log bytes |
|---|---:|---:|---:|---:|---:|
| Ordered | 2.84 [2.84–2.84] | 74.12 [74.12–74.12] | 303,616 [303,616–303,616] | 2,048.00 [2,048.00–2,048.00] | 1,077,248 [1,077,248–1,077,248] |
| Shuffled | 758.80 [758.80–758.80] | 810.20 [810.20–810.20] | 3,318,784 [3,318,784–3,318,784] | 2,048.00 [2,048.00–2,048.00] | 1,077,248 [1,077,248–1,077,248] |

Editor page loads count immutable pages brought into the editor. On these insert-only paths, each load opens an existing node for editing, after which the dirty copy is reused in that batch. Packed pages include both revised existing nodes and new nodes. Counts are application-level requests, including cache hits on immutable pages. Each batch made two positioned index writes, for packed pages and a 4,096-byte superblock, two index syncs, one log sync, and 2,048 positioned log writes. The staged 131,072-key shuffled fixture starts empty, so it writes fewer index pages per batch than the late batches of the million-key workload.

The isolated index probe appends synthetic page ranges of one, 74, or 2,700 pages, syncs the pages, encodes and writes alternating superblocks, syncs the superblock, and verifies recovered metadata. It runs on a separate file and omits the value-log sync and tree work. These are component costs, with their own filesystem history. The production path's combined measurement is above. [Index commit](../../internal/disk/file.go)

| Workload | Page write ms | Page sync ms | Superblock encode and write ms | Superblock sync ms |
|---|---:|---:|---:|---:|
| Small | 0.09 [0.07–0.11] | 4.24 [4.21–4.45] | 0.05 [0.05–0.08] | 4.15 [4.07–4.20] |
| Ordered | 0.32 [0.19–0.32] | 4.37 [4.33–4.50] | 0.08 [0.05–0.09] | 4.08 [4.03–4.22] |
| Shuffled | 2.40 [2.26–2.68] | 10.36 [9.92–10.41] | 0.02 [0.02–0.02] | 4.17 [4.09–4.34] |

The ordered index probe spent 4.37 ms syncing data and 4.08 ms syncing metadata. A 2,700-page append increased the data sync to 10.36 ms, while the metadata sync stayed near 4 ms. The one-page case still needed roughly 8.4 ms across both syncs. Kura's existing ordering keeps both index syncs and the prior value-log sync when a batch contains new external records.

## Request sizes and concurrency

The ordered cases insert increasing keys through the public single-key Put or through the same internal durable batch entry point as the million-key benchmark. The shuffled cases use the same keys in a different order. The update/delete case starts from a populated database and submits an ordered mixture with one half deletes, one quarter inline replacements, and one quarter external replacements. The concurrent cases use eight synchronous callers and disjoint request ranges, with their actual queue arrival order determined by scheduling. Their ns/op represents elapsed time divided by completed requests across all workers. The serial ns/op is elapsed time per acknowledged request.

| Workload | ms / request | Mutations/s | Commits / request | Allocated B / request | Allocations / request |
|---|---:|---:|---:|---:|---:|
| Ordered/Put | 11.998 [11.963–12.026] | 83 [83–84] | 1.000 [1.000–1.000] | 14,315 [14,311–14,318] | 15 [15–15] |
| Ordered/Batch16 | 14.689 [14.460–14.780] | 1,089 [1,083–1,107] | 1.000 [1.000–1.000] | 50,032 [50,032–50,033] | 28 [28–28] |
| Ordered/Batch256 | 16.368 [15.747–16.495] | 15,641 [15,520–16,257] | 1.000 [1.000–1.000] | 233,481 [233,481–233,498] | 158 [158–158] |
| Ordered/Batch4096 | 21.244 [21.031–21.678] | 192,808 [188,950–194,757] | 1.000 [1.000–1.000] | 3,336,050 [3,336,035–3,336,056] | 2,133 [2,133–2,133] |
| Shuffled/Batch256 | 16.778 [14.710–17.118] | 15,258 [14,955–17,404] | 1.000 [1.000–1.000] | 2,094,220 [2,094,220–2,094,220] | 441 [441–441] |
| Shuffled/Batch4096 | 28.972 [28.464–29.311] | 141,378 [139,742–143,899] | 1.000 [1.000–1.000] | 36,537,195 [36,537,160–36,537,209] | 7,625 [7,625–7,625] |
| UpdateDelete/Batch256 | 15.065 [14.719–15.247] | 16,993 [16,790–17,392] | 1.000 [1.000–1.000] | 205,055 [205,051–205,058] | 117 [117–117] |
| UpdateDelete/Batch4096 | 18.655 [18.440–20.319] | 219,568 [201,585–222,126] | 1.000 [1.000–1.000] | 2,783,692 [2,783,692–2,783,692] | 1,442 [1,442–1,442] |
| Concurrent/Put | 1.816 [1.804–1.867] | 551 [536–554] | 0.125 [0.125–0.125] | 5,318 [5,315–5,332] | 5 [5–5] |
| Concurrent/Batch16 | 2.000 [1.964–2.039] | 8,001 [7,849–8,145] | 0.125 [0.125–0.125] | 16,731 [16,705–16,914] | 13 [13–13] |

| Workload | Pages / request | Page B / request | Log records / request | Log B / request | Index syncs / request | Log syncs / request |
|---|---:|---:|---:|---:|---:|---:|
| Ordered/Put | 1.00 [1.00–1.00] | 4,096 [4,096–4,096] | 0.50 [0.50–0.50] | 263 [263–263] | 2.000 [2.000–2.000] | 0.500 [0.500–0.500] |
| Ordered/Batch16 | 2.00 [2.00–2.00] | 8,192 [8,192–8,192] | 8.00 [8.00–8.00] | 4,208 [4,208–4,208] | 2.000 [2.000–2.000] | 1.000 [1.000–1.000] |
| Ordered/Batch256 | 6.38 [6.38–6.38] | 26,112 [26,112–26,112] | 128.00 [128.00–128.00] | 67,328 [67,328–67,328] | 2.000 [2.000–2.000] | 1.000 [1.000–1.000] |
| Ordered/Batch4096 | 74.12 [74.12–74.12] | 303,616 [303,616–303,616] | 2,048.00 [2,048.00–2,048.00] | 1,077,248 [1,077,248–1,077,248] | 2.000 [2.000–2.000] | 1.000 [1.000–1.000] |
| Shuffled/Batch256 | 50.59 [50.59–50.59] | 207,232 [207,232–207,232] | 127.60 [127.60–127.60] | 67,114 [67,114–67,114] | 2.000 [2.000–2.000] | 1.000 [1.000–1.000] |
| Shuffled/Batch4096 | 810.20 [810.20–810.20] | 3,318,784 [3,318,784–3,318,784] | 2,048.00 [2,048.00–2,048.00] | 1,077,248 [1,077,248–1,077,248] | 2.000 [2.000–2.000] | 1.000 [1.000–1.000] |
| UpdateDelete/Batch256 | 7.41 [7.41–7.41] | 30,336 [30,336–30,336] | 64.00 [64.00–64.00] | 33,664 [33,664–33,664] | 2.000 [2.000–2.000] | 1.000 [1.000–1.000] |
| UpdateDelete/Batch4096 | 74.16 [74.16–74.16] | 303,744 [303,744–303,744] | 1,024.00 [1,024.00–1,024.00] | 538,624 [538,624–538,624] | 2.000 [2.000–2.000] | 1.000 [1.000–1.000] |
| Concurrent/Put | 0.21 [0.21–0.21] | 848 [848–848] | 0.50 [0.50–0.50] | 263 [263–263] | 0.250 [0.250–0.250] | — |
| Concurrent/Batch16 | 0.52 [0.52–0.52] | 2,112 [2,112–2,112] | 8.00 [8.00–8.00] | 4,208 [4,208–4,208] | 0.250 [0.250–0.250] | 0.125 [0.125–0.125] |

Every reported commit in these fixtures changes a nonempty tree. Each includes an index page write, a superblock write, and two index syncs. The report derives record write counts from log bytes and known record lengths. Serial requests containing an external value require one additional log sync. Concurrent Batch16 requests each contain external values, so their commits also require that sync. Concurrent Put can group inline and external values in different combinations. Its dash indicates an unobserved per-group log sync count. The exact metadata transaction delta shows about eight requests per commit in both concurrent cases, amortizing publication on the same writer. An ordered single Put took about 12.0 ms, and a 16-key request took 14.7 ms. At 4,096 keys the ordered queue sustained about 193,000 mutations/s.

## Queue, assembly, and acknowledgement

The collection probe calls the existing writer's collection method with only the first request accepted or with 255 additional requests ready in its channel. Its timed path includes timer creation and channel selection. The ready benchmark excludes filling the channel from timing, and all observations collected a full 256-request group.

| Workload | µs / group | Allocated B / group | Allocations / group |
|---|---:|---:|---:|
| Timeout | 1,281.48 [1,280.78–1,321.49] | 248 [248–249] | 3 [3–3] |
| Ready | 25.40 [20.03–38.52] | 248 [248–248] | 3 [3–3] |

The collector's 248 B and three allocations are incurred once per group. Write submission queues slice descriptors. The writer refers to the caller’s key and value bytes until the synchronous request receives its result. The path contains no duplicate key or value clone, and the editor retains references until serialization. An individual Put supplies a one-element mutation slice. A prebuilt batch passes its existing mutation slice. Every submission makes a buffered result channel. Groups with more than one accepted request allocate a flat mutation slice and copy descriptors into it before one editor applies them in their original order. [Write queue](../../writer.go) [Store commit](../../store.go)

The delivery probe executes the production grouping and acknowledgement loop against a closed store so tree/file work drops out. Each request already has a result channel. It includes sending and draining the result in the same goroutine and excludes a scheduler handoff, timer, submission, and channel allocation. The 128-key shapes approximate an eight-caller Batch16 group. The 4,096-key shapes show how the same descriptor copy scales.

| Workload | Delivery ns / group | Allocated B / group | Allocations / group |
|---|---:|---:|---:|
| One128 | 21.6 [21.3–21.8] | 0 [0–0] | 0 [0–0] |
| Eight128 | 863.0 [828.6–864.5] | 8,192 [8,192–8,192] | 1 [1–1] |
| One4096 | 22.2 [22.1–22.6] | 0 [0–0] | 0 [0–0] |
| Eight4096 | 34,664.0 [34,570.0–34,821.0] | 229,376 [229,376–229,376] | 1 [1–1] |

With prebuilt mutation slices, one request with either width took about 22 ns and allocated nothing for the local delivery path. Eight requests with 128 mutations took 0.86 µs and allocated 8,192 B. Eight requests with 4,096 mutations took 34.7 µs and allocated 229,376 B. Both groups allocated one combined descriptor slice. The result estimates local assembly and delivery overhead apart from real queue and commit waiting.

A separate concurrent profile at allocation rate 1 attributes 1,025 single-mutation objects and 64.06 kB to Put in 1,024 timed requests plus one trial request. The same profile observed 2,050 objects and 128.12 kB at channel creation, or 128 allocated bytes and two objects per submission. That includes the channel object and its buffered element space. The 128 concurrent groups have one flat slice each, totaling 56 kB for eight one-key requests at a time. The concurrent Batch16 profile similarly records 128 flat slices accounting for 1 MB. This matches the 8,192 bytes per 128-key allocation in the isolated probe. Timer and channel wait bookkeeping contribute smaller allocations; the acknowledgement send line had no allocations. [Focused allocation profiles](kura-08-focused.txt)

The block profile attributes 15.64 seconds of aggregate caller wait in the eight-worker Batch16 run to submit and 0.16 seconds of writer wait to the selector in collect. Aggregate waiter time includes durable commit on the writer and adds overlapping waits across callers. The mutex profiler attributed about 0.10 ms to the submit path, including channel internals, across the separate profiled run. These measurements and the local delivery probe put acknowledgement processing far below the intentional window and the durable I/O stages.

## Time, allocation, and storage amplification

In the separately profiled sequential million-key write, the commit stack accounted for about 1.46 seconds of sampled CPU. The positioned value-log write line accounted for 1.34 seconds, and editor application accounted for 0.11 seconds. The wall-clock breakdown above captures sync waiting, which a CPU profile understates. The shuffled write profile attributed about 2.22 seconds to positioned index loads and 2.30 seconds to append, with 0.27 seconds under index page writes. The larger read and packing work in shuffled writes makes it a useful guardrail for future changes. [Raw write profiles](kura-08-focused.txt)

The sampled sequential allocation estimates were about 355 MB of flat allocation under packed output growth, 273 MB for roughly 497,000 temporary external record allocations, and 137 MB in cell slice insertions. For reference, each 526-byte external record uses a 576-byte allocation on this Go build, and the workload writes exactly 500,000 records. Shuffled estimated allocation space was about 14.23 GB for output growth, 3.99 GB for editor loads excluding nested calls, 2.54 GB for cell insertion and 2.49 GB for immutable index pages. These are cumulative allocation estimates and exceed the live heap. All source and raw allocation estimates are preserved in the diagnostic output.

The full million-key workload appends one state for each of 245 nonempty requests. Model application write bytes as the growth in the two files after initialization plus one 4,096-byte superblock rewrite per commit. It requests 500,000 positioned log writes and 490 positioned index writes and performs 735 file syncs. The observed 276,000,000 input key/value bytes produce 338,300,864 logical write bytes when ordered (1.23×) and 2,969,624,512 when shuffled (10.76×). These counts measure the successful application path. Kernel decompositions, physical write amplification and device bytes were unavailable on this host.

The compaction guardrail uses a separate million-key fixture with a quarter of its keys overwritten. Its observed logical footprint was 1,358,923,544 B before compaction and 298,500,032 B after it, including index and log. The rebuild took 1.19 s in this fixture. The repeated measurement rows report the same fixture and compaction event. This measures existing behavior and keeps compaction redesign out of KURA-08.

## Ranked opportunities

1. **KURA-11 — External record serialization and append.** Revisit the one allocation and one positioned write per record. The ordered stage spent 4.45 ms on these appends, and the profiler located the strongest CPU and object-count signal there. Explore bounded batch-local serialization compatible with the exact record bytes, offset assignment, key association, and partial-error behavior. Measure file sync and allocation guardrails separately. Keep the value-log, page, and superblock durability sequence.
2. **KURA-10 — Repeated editor accounting.** An ordered request loaded about three existing pages and emitted 74 packed pages, so dirty page reuse already avoids repeated reading and copying of the same pages. Examine the repeated size walk when a parent only replaces a child offset, and whether an overflow can reuse the size already computed by the editor. Profile shorter logic before considering a separate traversal state.
3. **KURA-09 — Group assembly and bounded allocation.** Apply each accepted request's existing mutation slice in order when that removes the flat slice without adding a second commit path or changing caller lifetimes. Multi-request groups allocate and copy 8,192 B for 128 mutations, and the common serial 4,096-key comparison already passes the caller's mutation slice directly. Pack buffer growth and cell allocation warrant attention only where the destination is provably bounded, including delete-heavy batches and unreachable edits.
4. **KURA-12 — Queue overhead within the current policy.** The measured 1.28 ms idle wait is intentional and already amortizes to one publication across about eight callers in these tests. A full ready queue collected in about 25 µs. Check whether a simpler timer lifecycle is worthwhile under the supported Go versions and stress ordering, fairness, and close. The measured queue, assembly, and delivery CPU costs are small beside sync.

The largest elapsed-time component is the three required durability barriers for a batch with external records. Large-write improvement should target the measured work around those barriers. The profiling and request-size experiments give a concrete basis for the next task without changing algorithms in this branch.

## Validation

The original million-key comparison and production code match the parent. The normal native suite, race suite, vet, formatting, bbolt-tagged suite, and Linux arm64 and amd64 cross-builds passed. The focused durability and close race selection passed eight repetitions, and the concurrent benchmark itself passed under race instrumentation. The index-stage probe reopened every synthetic index and verified the published metadata. Native Linux execution, a separate process-kill crash suite, hosted CI, and kernel/device tracing were unavailable.

## Reproduction

Build the primary binaries separately from the two stated Git archives. Run one fresh process per observation in the stated alternating order, using the same writable temporary directory volume and Go module and build caches. On macOS the parent Python process reported the child peak RSS in bytes using `resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss`.

```sh
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$test_binary"
"$test_binary" -test.run '^$' -test.bench '^Benchmark(Store|Bolt)Million$' -test.benchtime=1x -test.benchmem

go test -run '^$' -bench '^BenchmarkWriteStages$' -benchtime=32x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkWriteRequests$/^(Ordered|Shuffled|UpdateDelete)$' -benchtime=32x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkWriteRequests$/^Concurrent$' -benchtime=256x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkWriterCollection$' -benchtime=256x -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkWriterDelivery$' -benchtime=250ms -count=3 -benchmem
go test -run '^$' -bench '^BenchmarkIndexWriteStages$' -benchtime=32x -count=3 -benchmem ./internal/disk
go test -run '^$' -bench '^BenchmarkScanIO$/^Million$/^(Overwritten|Compacted)$/^Layout1000$' -benchtime=1x -count=3 -benchmem
```

Collect profiles in separate processes using the normal module. Use `SequentialWrite` and `RandomWrite` separately. Inspect `alloc_objects` and `alloc_space` in the memory profile. The concurrent request attribution uses separate `Put` and `Batch16` processes, `-benchtime=1024x`, and an allocation sample rate of 1 to count the actual allocations at the inspected lines.

```sh
profile_dir=$(mktemp -d)
go test -run '^$' -bench '^BenchmarkStoreMillion$/^SequentialWrite$' -benchtime=1x \
  -cpuprofile "$profile_dir/write.cpu" -memprofile "$profile_dir/write.mem" -o "$profile_dir/write.test"
go tool pprof -top -focus='benchmarkDataset.populate|writer.*commit|writer.*collect' "$profile_dir/write.test" "$profile_dir/write.cpu"
go tool pprof -top -sample_index=alloc_space -focus='writer.*commit|writer.*submit|writer.*collect' "$profile_dir/write.test" "$profile_dir/write.mem"
go tool pprof -list='File.*flush|Log.*Append' "$profile_dir/write.test" "$profile_dir/write.cpu"
go test -run '^$' -bench '^BenchmarkWriteRequests$/^Concurrent$/^Batch16$' -benchtime=1024x \
  -memprofile "$profile_dir/concurrent.mem" -memprofilerate=1 -mutexprofile "$profile_dir/concurrent.mutex" \
  -blockprofile "$profile_dir/concurrent.block" -o "$profile_dir/concurrent.test"
go tool pprof -list='writer.*commit|writer.*submit|writer.*collect|Store.*Put' -sample_index=alloc_objects \
  "$profile_dir/concurrent.test" "$profile_dir/concurrent.mem"
```

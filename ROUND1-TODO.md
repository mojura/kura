# Kura — Performance Optimization Roadmap

## Objective

Turn the completed proof of concept into a fast, minimalist, durable key-value store. Optimize **reads first**, then **sequential writes**. Prefer fewer allocations, fewer copies, fewer system calls, and shorter execution paths over new mechanisms. Preserve the shuffled-write advantage and monitor disk amplification throughout.

Performance should be a consequence of simplicity, not an excuse for complexity.

## Baseline

Historical medians supplied by the maintainer: three Apple M3 runs; one million keys; equal mix of 32-byte inline and 512-byte external values; warm reads; durable batches of up to 4,096 mutations. bbolt v1.5.0. Both engines return caller-owned bytes. These are reference numbers, not substitutes for a fresh paired baseline.

| Metric | Kura PoC | bbolt | Gap / advantage |
|---|---:|---:|---:|
| Point read p50 | 1.708 µs | 0.875 µs | 1.95× latency |
| Point read p99 | 4.875 µs | 2.375 µs | 2.05× latency |
| 100-key scans/s | 20,816 | 165,996 | 7.97× throughput gap |
| 1,000-key scans/s | 2,078 | 15,400 | 7.41× throughput gap |
| Sequential writes/s | 180,090 | 284,092 | 1.58× throughput gap |
| Shuffled writes/s | 90,115 | 47,072 | 1.91× Kura advantage |
| Sequential storage | 337.3 MB | 588.8 MB | 0.57× bbolt size |
| Shuffled storage | 2.97 GB | 496.9 MB | ~6× bbolt size |

The target is to approach or exceed bbolt on equivalent read workloads and then on sequential writes. Parity is an aspiration, not a reason to compromise correctness or a promise of achievable performance. Reduce transient memory and GC work even when throughput is already competitive. Never optimize exclusively for the million-key workload.

## Non-negotiable constraints

- Read `AGENTS.md`, `STYLEGUIDE.md`, README, benchmark documentation and relevant package tests. Follow the current local checkout, including package organization and file-per-type conventions; do not move internal types into the root or create unnecessary packages.
- Preserve the public API, caller-owned key/value bytes, lexicographic ordering, scan bounds, empty keys/values, missing-key semantics, snapshot consistency, concurrent store use, iterator lifetime, compaction and close behavior.
- Preserve existing corruption detection, validation, record/key association, checksums, error propagation, crash recovery and durable acknowledgement. Preserve value-log/index/superblock publication ordering and manifest durability. No benchmark-only production paths, weakened checks, borrowed public slices, unsafe aliases, or delayed durability.
- Keep standard-library-only production dependencies and macOS/Linux support. Avoid `unsafe`, assembly, mmap, new cache layers, pooling, new concurrency machinery and format changes by default. If simpler paths are exhausted, document evidence and obtain maintainer approval before introducing materially different architecture, storage format or public contracts.
- Reuse existing responsibilities: root store/snapshot/generation/writer, `internal/tree`, `internal/cache`, `internal/disk`, `internal/valuelog`. Actual paths and symbols must be verified locally before changes.
- Prefer deleting redundant work over moving it elsewhere. Distinguish unavoidable ownership allocations from temporary allocations. Use bounded scratch only with clear lifetime and concurrency guarantees. Do not trade transient allocation savings for unbounded retained memory.
- Keep every pass narrow, independently reviewable, and evidence-driven. A task is an investigation, not a mandate to ship a proposed technique. If the hypothesis fails, revert the experimental production changes and record the result. No speculative optimization or unrelated cleanup.

## Execution and measurement contract

Execute tasks in order, one at a time, with a fresh implementation agent per task and orchestrator review before the next. Each task gets a chained branch and its own PR; a completed investigation may be documentation-only. No parallel implementation or benchmark runs. Do not merge PRs automatically.

Run the existing benchmark unchanged for comparisons (confirm command against the local README):

```sh
go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -run '^$' \
  -bench '^Benchmark(Store|Bolt)Million$' -benchtime=1x -count=3 -benchmem
```

Use the normal module for ordinary tests and profiling of Kura. Use the alternate benchmark module for bbolt. Identify exact benchmark names locally. Measure matched parent and candidate builds using the same machine, Go version, filesystem, configuration, fixture, seeds, cache state, durability, batch size and ownership semantics. Alternate run order where practical; retain individual observations, median and spread, and repeat noisy or borderline results. Do not compare profiler-instrumented wall times to ordinary runs. Record machine/OS, Go version, commit IDs, commands and environmental conditions. If the M3 is unavailable, report a new local baseline instead of claiming comparable absolute results.

For each performance pass:

1. Establish the current hotspot from profiles, counters, microbenchmarks or escape analysis. Describe the proposed simplification and the expected effect before editing.
2. Add targeted tests and microbenchmarks where they isolate the cost, retaining the original end-to-end comparison unchanged.
3. Capture CPU, allocation (`alloc_space`, `alloc_objects`), retained heap (`inuse_space`), and mutex/block profiles where appropriate; inspect I/O counts and bytes when relevant. Separate setup/population from timed reads. Normalize workload-level allocations to per Get, scan and returned key as applicable; do not confuse benchmark `/op` with one database operation.
4. Run `go test ./...`, `go test -race ./...`, `go vet ./...`, formatting checks and existing CI/platform/crash tests as applicable. Run focused corruption, concurrency, snapshot and durability tests for affected paths. Record any check that could not run and why.
5. Measure before/after all six primary workloads, storage sizes, relevant allocation metrics and peak/retained memory. Include diagnostic workloads (inline/external, hits/misses, cold/warm as feasible) without replacing the primary comparison. For writes include sync calls and bytes written where relevant.
6. Accept only repeatable improvements or evidence-backed simplifications with no material regression. As a proposed review rule, investigate a repeatable regression exceeding 5% in any primary metric or notable memory/storage increase; do not accept it automatically. Use variance and absolute costs to judge smaller changes. A tradeoff needs explicit maintainer approval. Revert changes with no defensible benefit.
7. Record a concise report per task under `benchmarks/performance/` (or the existing repository report convention): baseline/candidate commits, hotspot evidence, changes, results, correctness evidence, rejected experiments, limitations and next recommendation. Include raw observations or reproducible commands, not enormous binary profiles in Git. Update the corresponding checkbox and outcome in this file in the task PR.

## Phase 0 — Establish the measurement foundation

### KURA-00 — Reproduce the PoC and attribute performance costs

- [x] Task complete

The matched M3 baseline reproduced the mixed scan gap. External record reads account for most of that gap, and allocation profiles show a temporary header per external read. [KURA-00 report](benchmarks/performance/kura-00.md)

**Scope:** Benchmark and diagnostic work only; do not alter production algorithms.

- Verify the checked-out architecture, existing tests and benchmark methodology. Pin the starting commit and reproduce Kura/bbolt results. Check the bbolt adapter's ownership and verification behavior for parity.
- Add focused benchmarks for point hit/miss, inline versus external value reads, mixed versus homogeneous scans, initial seek versus steady-state iteration, page-cache hit/miss, record reads/validation, writer batches and commit stages. Use representative key/value sizes and small and million-key datasets; include larger working sets and shuffled/updated datasets where feasible.
- Attribute scan time and allocations to snapshot acquisition, tree navigation, decoding, cache access, key/value copies, record I/O, validation and benchmark overhead. Measure read calls/bytes per external value and per scan. Measure write stage and sync costs as guardrails only.
- Document baseline profiles, allocation counts/bytes, key and record distributions, and prioritized hypotheses. Quantify how much of the scan gap can be explained by external values versus the all-inline path.

**Exit:** Reproducible baseline and a cost model sufficient to select the next simplest change. If baseline integrity or correctness fails, stop and report before optimization.

## Phase 1 — Read performance

### KURA-01 — Eliminate redundant read allocations and copies

- [x] Task complete

Reused the owned payload for the external header checksum and sized scan key copies exactly. The matched runs saved 12 allocated bytes and half an allocation per mixed scan key and improved 100-key and 1,000-key scan throughput by 9.0% and 10.9%. [KURA-01 report](benchmarks/performance/kura-01.md)

- Trace `Store.Get` → snapshot → tree lookup → value materialization and `Iterator.Next` → cursor → value materialization. Use allocation profiles and escape analysis to identify temporary objects, redundant decoding/copies and error-path work on success paths.
- Keep immutable internal references internal; allocate owned results only at the public boundary when possible. Review inline and external values separately. Preserve key/value lifetime across iterator advancement, mutation by the caller and store close, as promised by existing behavior.
- Prefer simple destination ownership and stack-local state; avoid pooling unless separately approved and proven necessary.

**Exit:** Per-read and per-key allocation/copy accounting, focused ownership tests and end-to-end results. Report remaining necessary allocations.

### KURA-02 — Simplify tree cursor traversal and scan hot path

- [x] Task complete

Decoded leaf entries directly with shared validation. Tree-only 1,000-key scans took 42.2% less time and verified inline 1,000-key scans took 11.8–12.6% less time. Mixed scans and write ranges overlapped with the parent. [KURA-02 report](benchmarks/performance/kura-02.md)

- Inspect `tree.MakeCursor`, cursor advancement, internal/leaf page search, iterator bounds and end-of-scan handling. Measure work on each key and at page boundaries.
- Ensure navigation does only the necessary work: one initial seek, efficient traversal within a leaf, and minimal parent/child navigation at boundaries where supported by the existing tree. Avoid repeated decoding or re-searching of already visited entries/pages. Preserve COW snapshot semantics; do not introduce persistent sibling pointers or format changes.
- Test cross-leaf/subtree scans, bounds, empty/reversed ranges, binary keys, missing boundaries, early close, exhaustion and errors.

**Exit:** Reduced per-key navigation/decoding work if evidenced, with inline-only and mixed scan measurements.

### KURA-03 — Streamline external value record reads

- [x] Task complete

Read external records up to 1 KiB with one positioned call while preserving the owned allocation size and validation. Matched 100-key and 1,000-key scan throughput rose 51.8% and 53.3%. [KURA-03 report](benchmarks/performance/kura-03.md)

- Profile `generation.readValue` and `internal/valuelog` read/validation. Count system calls, copies, checksum passes, temporary headers/buffers and allocation size per record.
- Investigate reading the required record bytes with fewer calls and allocating/materializing the owned value with fewer intermediate copies. Keep record/key matching, length bounds, checksum coverage and truncated/corrupt-record handling unchanged. Reject untrusted lengths before unbounded allocation. Preserve concurrent append/read safety and committed snapshot limits where present.
- Test boundary sizes (including 64/65 bytes), empty values, wrong keys/offsets, truncated/corrupt records, oversized references and reads during writes/compaction.

**Exit:** Quantified syscall/allocation/byte-copy changes for external Get and scans, with original integrity guarantees intact.

### KURA-04 — Reduce per-entry scan I/O where locality permits

- [x] Task complete

Kept one positioned read per small external result. Million-key offsets were fully adjacent after sequential writes and compaction, but only 0.4% adjacent after shuffled insertion. Batching ordered pairs would require lookahead and nearly double requested bytes when callers stop after the first external result. [KURA-04 report](benchmarks/performance/kura-04.md)

- Re-profile mixed scans after KURA-02/03. Establish physical record adjacency in sequential, shuffled, overwritten and compacted data. Quantify the fraction of remaining time due to individual value-log reads.
- Only if justified, evaluate a small bounded contiguous-read strategy using existing ownership/lifetime mechanisms. Avoid sorting logical results by physical offset, unbounded buffering, extra goroutines, speculative prefetch, or a second cache. Keep output order, error timing/semantics, bounds, snapshot isolation and owned results; validate every consumed record. Handle short reads and noncontiguous offsets via the simple existing path.
- Compare useful bytes vs read amplification, early termination, random-layout reads and retained memory. If an uncomplicated win is unavailable, retain the simpler single-record path and document why.

**Exit:** Evidence of reduced syscall overhead without excessive amplification or a documented no-change result.

### KURA-05 — Simplify cached page access and decoding

- [x] Task complete

Packed singleton buckets into one allocation. The million-key Get workload saved 36,565 allocations at the same byte count, and 4,096 resident pages occupied the same heap size with 1,355 fewer live objects. The comparison and read controls showed no repeatable timing shift. [KURA-05 report](benchmarks/performance/kura-05.md)

- Profile cache hits/misses, cache lock contention, tree page parsing and disk reads. Determine whether immutable cached pages are copied, decoded or validated repeatedly and why.
- Remove only demonstrably redundant work. Reuse validated immutable state only with a proof that its backing storage cannot change or be reused within a live snapshot. Preserve corruption detection at the correct boundary, generation isolation, cache bounds and safe eviction.
- Compare sequential and random access, cache-fitting and larger-than-cache datasets, concurrent readers and writers, and retained heap. Do not increase cache capacity merely to fit the benchmark or introduce a decoded-object cache without approval.

**Exit:** Measured page-path simplification or evidence that the current cache is already adequate.

### KURA-06 — Shorten point lookup and snapshot lifecycle paths

- [x] Task complete

Direct branch reference decoding reduced cache-fitting tree lookup time by 4.6% and public misses by 8.3%. The full paired Kura timing medians stayed within 2.3%, and the existing generation reference protocol passed the pinned Get lifecycle stress test. [KURA-06 report](benchmarks/performance/kura-06.md)

- Profile `Store.Get`, snapshot acquisition/release, root traversal, key comparison/search, synchronization, interface calls and escapes after prior passes.
- Remove avoidable locks, allocations, repeated state checks or indirection only when ownership and atomic publication remain provably safe. Do not weaken generation pinning, introduce lock-free reclamation, or bypass snapshot isolation. Prefer existing synchronization over clever fast paths.
- Stress reads with concurrent writes, close, compaction and iterator lifetimes. Compare p50/p99, misses, parallel Get and mixed workload behavior.

**Exit:** Shorter measured hot paths or documented rejection of unsafe/unhelpful changes.

### KURA-07 — Read optimization convergence and phase gate

- [x] Task complete

The read gate passed. In the fresh paired comparison against KURA-00, Kura's 100-key and 1,000-key scan throughput improved 70.0% and 72.7%, and point p50/p99 fell 6.4% and 10.6%. Write and storage guardrails held. Positioned index and value-log reads explain the remaining gap. [KURA-07 report](benchmarks/performance/kura-07.md)

- Repeat paired Kura/bbolt benchmarks and profiles against KURA-00 and the preceding task. Review cumulative changes for opportunities to remove now-redundant code and ensure ownership, durability and memory guarantees still hold.
- Recheck the read matrix (inline/external/mixed, seek/scan, hit/miss, cache states, concurrency, shuffled and compacted layouts) plus write/storage guardrails.
- If a significant attributable hotspot has a simple remedy, propose a narrowly scoped follow-up read task; do not silently expand this roadmap. Document remaining gaps, reasons, risk and alternatives, including any architecture-level options only as proposals.

**Gate:** Read phase is complete when reproducible gains and remaining limitations are understood, correctness checks pass, no unapproved material regression exists, and no clear in-scope simple high-value read optimization remains. Parity is desired but not mandatory. If the gate passes, proceed to Phase 2; otherwise stop and report the blocker or proposed additional task to the maintainer.

## Phase 2 — Sequential write performance

Start only after the read gate passes. Preserve read gains and shuffled throughput.

### KURA-08 — Attribute sequential write costs

- [x] Task complete

Three syncs dominate elapsed time for ordered durable batches. External record serialization and append dominate sampled write CPU and allocation counts. The report also quantifies editor work, buffer growth, assembly, and the batching window. [KURA-08 report](benchmarks/performance/kura-08.md)

- Refresh the durable-write baseline at the end of Phase 1. Split time/allocations across request ownership, queue wait, batch assembly, tree editor traversal/mutation, page encoding, external log append, index write, sync and acknowledgement.
- Measure sequential/shuffled writes, ordered and mixed batches, individual writes, batch sizes through 4,096, updates/deletes, and concurrent requests. Count modified/encoded pages, bytes appended, write calls and syncs. Separate intentional batching wait from CPU and actual I/O.
- Identify amplification, repeated processing and unnecessary allocations. Do not change production code in this task.

**Exit:** Quantified sequential bottlenecks and a ranked set of simple opportunities.

### KURA-09 — Reduce write request, batch and editor allocations

- [x] Task complete

Apply each accepted request's mutations in order without a flat group copy. Eight concurrent 16-key callers allocated about 1 KiB less per request in the longer comparison, with overlapping throughput ranges. The six primary medians moved within 1% and file sizes matched. [KURA-09 report](benchmarks/performance/kura-09.md)

- Trace copies from request acceptance through writer queue, editor and serialization. Remove intermediate allocations and repeated conversion/validation where correctness permits. Retain caller input ownership until the request is safely consumed; never rely on caller slices after the contract allows reuse.
- Use existing bounded batch lifetimes to avoid duplicate temporary slices/maps/buffers. Do not add global pools or retain peak-sized storage indefinitely.
- Test concurrent submissions, mutation ordering, duplicate keys, updates/deletes, failure and close paths.

**Exit:** Lower allocation pressure or simpler write logic with unchanged durable semantics and no read/shuffled regression.

### KURA-10 — Eliminate redundant COW work for ordered inserts

- [x] Task complete

Checking branch size only when a child split adds a fence cut ordered edit time from 2.25 to 1.50 ms per 4,096-mutation batch. Paired sequential throughput rose 3.65% with the same page work and file sizes. [KURA-10 report](benchmarks/performance/kura-10.md)

- Inspect repeated tree descents, node edits, split/encode work, page occupancy and dirty-page tracking for ascending keys. Determine whether existing editor state already amortizes these operations.
- Prefer reusing already-dirty nodes and simple batch-local traversal state when proven valid. Avoid a second write engine or bulk-load path that only benefits the benchmark. Do not reorder mutations across observable boundaries or change duplicate-key/delete semantics. Fall back correctly for nonascending or overlapping updates.
- Verify old snapshots remain immutable, page and separator invariants, splits, root changes, reopen and mixed-order batches.

**Exit:** Measured reduction in repeated tree work/page writes with equivalent results on ordered and shuffled input.

### KURA-11 — Simplify page encoding and durable I/O

- [x] Task complete

Bounded batch-local value-log encoding reduced a full ordered group's positioned log writes from 2,048 to 67 at the same bytes and sync count. Matched sequential and shuffled throughput rose 8.83% and 6.06%, and exact file lengths and partial-write recovery held. [KURA-11 report](benchmarks/performance/kura-11.md)

- Profile tree encoding, value-log append, index writes and commit operations. Remove temporary encodings, repeated copying and avoidable small writes using existing batch boundaries, only if measured.
- Prefer contiguous encoding/writes and bounded batch-local memory where appropriate; verify partial writes and all error paths. Preserve existing sync ordering, alternating superblocks, recovery guarantees and acknowledgement semantics; no reduced fsync frequency or weakened durability merely for speed.
- Track bytes written, file lengths, write amplification and disk footprint before/after compaction. Use existing fault-injection/crash tests and add missing coverage for changed commit paths.

**Exit:** Demonstrably lower CPU/allocation/I/O cost without altered durability or recovery semantics.

### KURA-12 — Review batching and writer control flow

- [ ] Superseded by Round 2 before work started.

- Determine whether the existing batching timer, queue handling, completion signaling or repeated editor/commit setup is a measured bottleneck. Simplify only redundant work; preserve accepted-request ordering, batch limits, concurrency and fairness.
- Measure both single-request latency and saturated throughput, multiple batch sizes and concurrent submissions. Do not change benchmark batch sizes, introduce acknowledgement before sync, or silently change externally observable batching policy.
- If sync latency dominates and no simple equivalent improvement exists, record that bound instead of introducing asynchronous durability.

**Exit:** Evidence-backed improvement or a justified no-change outcome.

### KURA-13 — Final convergence, correctness and comparison

- [ ] Superseded by Round 2 before work started.

- Run complete paired Kura/bbolt comparisons and compare against PoC, KURA-00 and KURA-07. Report p50/p99, scan and key throughput, writes/s, B/op and allocs/op (normalized), memory, disk size, physical bytes written and compaction results where measurable.
- Review implementation complexity, platform support, race/crash/recovery/corruption tests and all original contracts. Check fresh, reopened, updated, shuffled and compacted stores. Reproduce key results from the final pushed commit.
- Summarize wins, regressions, rejected experiments and residual hotspots. Explicitly state whether parity was reached, without extrapolating unmeasured performance.

**Gate:** All correctness checks required for changed behavior pass; no unapproved material regression; performance claims are reproducible; remaining opportunities are documented. Finish with the PR chain ready for human review.

## Deferred work

- Dedicated shuffled-write disk amplification and compaction optimization (measure throughout but do not broaden the current initiative).
- Storage layout/inline threshold changes, mmap, borrowed/zero-copy public APIs, new caches, alternative indexes or durability models. Consider only in a separate approved initiative supported by measurements.

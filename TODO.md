# Kura — Round 2: Deep Performance Optimization

## Mission

Make Kura a genuinely competitive read-heavy embedded key-value store, then improve durable sequential writes. Favor simpler execution, fewer allocations and copies, fewer I/O operations, and fewer layers of indirection. Do not trade correctness for speed or optimize a benchmark at the expense of realistic workloads.

This roadmap supersedes the unfinished portion of the original optimization roadmap, not its completed work. The numbered investigations below are a starting order and decision framework, not a mandate to implement every proposed technique. The next optimization must be justified by the latest measurements.

## Historical transition from Round 1

- [x] KURA-R00: Establish the verified Round 2 starting point. [Diagnostic report](benchmarks/performance/kura-r00.md)

KURA-11 merged in PR #19 before Round 2 began. KURA-R00 verified the predecessor and pinned the starting source. The original roadmap is archived in [ROUND1-TODO.md](ROUND1-TODO.md), with genuinely unstarted investigations marked superseded. The [KURA-11 report](benchmarks/performance/kura-11.md) records the durable I/O results.

## Historical evidence and current questions

Original PoC medians: Apple M3, one million keys, half 32-byte and half 512-byte values, warm reads, durable batches of up to 4,096 mutations, equivalent caller-owned results.

| Metric | PoC Kura | Historical bbolt |
|---|---:|---:|
| Point p50 (µs) | 1.708 | 0.875 |
| Point p99 (µs) | 4.875 | 2.375 |
| Scan100/s | 20,816 | 165,996 |
| Scan1000/s | 2,078 | 15,400 |
| Sequential writes/s | 180,090 | 284,092 |
| Shuffled writes/s | 90,115 | 47,072 |
| Sequential storage | 337.3 MB | 588.8 MB |
| Shuffled storage before compaction | 2.97 GB | 496.9 MB |

Round 1 read gate (KURA-07 / PR #15, as reported in prior review):

| Metric | Kura | Paired bbolt | Gap |
|---|---:|---:|---:|
| Point p50 (µs) | 1.833 | 1.375 | 1.33× |
| Point p99 (µs) | 4.584 | 3.167 | 1.45× |
| Scan100/s | 34,419 | 117,120 | 3.40× |
| Scan1000/s | 3,509 | 11,624 | 3.31× |

These are historical references from different runs, not a fresh Round 2 comparison. Verify reports locally. Do not combine the best figures from unrelated runs or compare unlike test harnesses.

Prior evidence to validate, not rediscover unnecessarily:

- KURA-01 removed read allocations; KURA-03 consolidated two positioned value reads into one and delivered roughly 52–53% scan throughput gains in its paired runs. Several later read changes yielded marginal gains or only diagnostic evidence. Reuse their reports.
- Maintainer's intermediate M3 run: mixed million-key Scan1000 ~272 µs; all-inline ~49 µs; all-external ~484 µs. Isolated external read ~470 ns; tree-only scan ~9.3 µs; snapshot ~5 ns; cache hit ~2 ns. These separately timed stages are not an exact additive profile.
- A mixed 1,000-key scan has about 500 external records. Warm positioned reads still incur per-call overhead. Sequential/compacted values are often contiguous; shuffled million-key records showed very little adjacency. KURA-04 investigated but did not retain coalescing in production.
- Previous write profiling showed about 2,048 value-log record writes per 4,096-mutation batch, with substantial log append, sync, and index commit costs. KURA-11 may already address some of this: measure the residual costs instead of implementing the same change twice.

## Success criteria

Use a freshly paired bbolt baseline on the same machine/configuration to establish ratios. The absolute M3 goals below are provisional engineering milestones, not performance promises. If the hardware changes, prioritize paired ratios and measured end-to-end improvements; document why absolute comparisons are invalid.

| Primary metric | Near-term M3 milestone | Stretch M3 goal |
|---|---:|---:|
| Point p50 | ≤1.0 µs | ≤0.75 µs |
| Point p99 | ≤3.0 µs | ≤2.0 µs |
| Scan100 | ≥75,000/s | ≥150,000/s |
| Scan1000 | ≥7,500/s | ≥15,000/s |
| Sequential writes | ≥250,000/s | ≥300,000/s |

Read gate: aim for at least 80% of paired bbolt throughput on both scans, with both point latencies at most 1.25× bbolt (lower is better). Parity or better is the stretch goal. Write gate: aim for at least 90% of paired bbolt sequential throughput; preserve the established shuffled-write advantage and review storage and memory costs. These ratios are proposed gate thresholds, not claims of attainability. The orchestrator may not silently lower them.

## Engineering and safety contract

Read and follow the current `AGENTS.md`, `STYLEGUIDE.md`, README, tests and package boundaries. Retain the Go style conventions (including file per primary type, methods with their type, constructor placement, explicit returns, variable and whitespace conventions, and helpers in `utils.go` where appropriate). Do not change style rules to fit an implementation.

Preserve public API, owned key/value results, ordering, range bounds, missing and empty values, iterator/snapshot lifetimes, concurrent reads/writes, compaction, close, error propagation, corruption checks, record association/checksums, durable acknowledgement, publication ordering, manifest/recovery semantics. No benchmark-only production path, skipped validation, borrowed public slices, or relaxed sync guarantees. Standard library production dependencies and macOS/Linux support remain defaults. No unbounded buffers, hidden retained memory, uncontrolled cache growth, or arbitrary goroutine fan-out.

Round 2 explicitly authorizes **bounded, reversible experiments** with read-only mmap, inline threshold/page sizing and batched I/O. This does not authorize retaining a materially different production architecture. Run prototypes in an isolated task branch or temporary local worktree, on disposable data. Never ship a persistent format/API change, unsafe code, new production dependencies, materially new caching or reclamation scheme, or production mmap backend without maintainer approval of a concrete evidence-backed design. Experimental branches must not contaminate the next task; revert rejected code and retain the evidence. Never weaken correctness even in a prototype used for a performance claim. A lower-level diagnostic that omits production semantics must be explicitly labeled a cost probe, not an equivalent comparison.

## Measurement and acceptance protocol

1. Identify the largest remaining avoidable **end-to-end** cost via CPU/alloc profiles, syscall counts, memory data, and appropriate stage probes. Estimate the maximum possible benefit (Amdahl's law: if fraction f is sped up by s, total speedup = 1 / ((1-f)+f/s)). Do not chase tiny functions unless the cost is multiplied materially in the real workload. Explain the proposed simplification and falsifiable hypothesis.
2. Verify exact commands from local repository docs; do not assume benchmark tags or alternate modules from earlier revisions. Preserve the original million-key Kura and bbolt workloads unchanged. Match commits, toolchain, hardware, filesystem, seeds, cache state, ownership, validation, durability, batch size and concurrency. Report raw observations, median and spread; alternate run order where practical. Keep profiling separate from ordinary timing.
3. Stage the experiments: use focused probes and short paired A/B runs to eliminate unpromising candidates, then confirm any retained production change with at least three matched parent/candidate full runs (more if noisy) and primary workload guardrails. Reuse existing evidence only when revision, command and conditions match; no repeated expensive runs simply because a new agent starts. Re-run fresh paired bbolt comparisons at phase gates, and when harness/environment changes. Record all six primary metrics, allocation counts/bytes normalized to actual reads/scans/keys, storage, and relevant retained/peak memory and I/O. Preserve raw logs outside conversational context, with reproducible paths/commands; do not commit huge binary profiles.
4. Add targeted tests, then run `go test ./...`, `go test -race ./...`, `go vet ./...`, formatting and applicable existing crash, corruption, snapshot, compaction, concurrency and platform checks for retained production changes. Verify exact revision and CI state. Disclose unavailable checks. A diagnostic-only PR needs appropriate checks for its changed code/documentation; final gates require the complete suite.
5. For a retained optimization, seek a repeatable ≥5% improvement in a primary end-to-end workload beyond noise; prioritize candidates with ≥10% plausible upside. Smaller gains may be retained only if they clearly simplify production code or materially reduce allocations/bytes without measurable throughput regression or hidden retention. Explain the exception; do not stack trivial complexity to accumulate theoretical gains. A repeatable >5% regression in any primary metric, material p99 regression, memory or storage cost, or correctness uncertainty blocks acceptance without explicit maintainer review. Investigate smaller regressions when meaningful. No automatic acceptance based on microbenchmarks alone.
6. Record the experiment outcome separately from the performance result: `accepted`, `rejected`, `diagnostic-only`, `blocked`, or `superseded`. A checked box means the investigation concluded, not that performance improved or a phase gate passed. Reports should be concise, with actual baseline/candidate SHAs, commands, evidence, changed costs, end-to-end results, allocations, guardrails, tests, complexity and next recommendation. Keep a living cumulative scoreboard at the existing performance report location (or `benchmarks/performance/ROUND2.md`) comparing the pinned Round 2 start, current accepted tip, and most recent paired bbolt results, with dates and conditions clearly labeled.

Continue automatically after routine checkpoints while authorized work remains in the current phase. Track production designs awaiting approval separately from investigation outcomes. Continue independent investigations without bypassing a phase gate or relying on an unapproved design.

## Phase R0 — Baseline and priorities

### KURA-R00 — Recover state and establish the real baseline

- Verify the original PR stack, KURA-11 outcome, and actual code/report state. Preserve the original roadmap and import Round 2 without restarting completed work.
- Reproduce the primary Kura and paired bbolt comparison; confirm benchmark adapters have equivalent ownership, verification, and durability. Record `-benchmem` plus normalized allocations and bytes; record peak/retained memory where relevant.
- Reuse previous focused diagnostics where valid; update only stale measurements. Quantify current scan cost, external versus inline path, read calls per key, and current write guardrails. Record workloads/commands and choose next task using estimated upside.
- Exit: verified branch/PR baseline, cumulative scoreboard, cost model, and prioritized investigations. If correctness or baseline comparability fails, stop and resolve it.

## Phase R — Deep read optimization

### KURA-R01 — Eliminate per-record read overhead: read-only mmap feasibility

- [x] Investigation concluded. Production mmap design was deferred when KURA-R02 proceeded with positioned reads. [Diagnostic report](benchmarks/performance/kura-r01.md)

Test whether explicit positioned file reads, rather than checksumming/copying, are the dominant avoidable cost. Measure record read, validation, materialization, and full public Get/Scan separately; compare existing `ReadAt` with a bounded read-only mapping prototype. Prioritize the external value log independently from the index.

- Measure equivalent owned outputs on sequential, shuffled, overwritten and compacted datasets; include all-inline control, mixed/all-external, warm and cold/working-set-larger-than-cache cases when feasible. Record page faults, RSS/retained memory and syscall counts where tooling permits.
- Design the minimum viable mapping lifetime: generation/snapshot pinning, committed extent bounds, growth/remapping, close/unmap, concurrent append, compaction/file replacement, failure paths and platform portability. Never map or access uncommitted/out-of-range record bytes; protect against truncation and stale mapping hazards. Validate checksums and copy only into owned results. No write mapping or unsafe borrowed public results.
- Provide focused lifetime, bounds, corruption, concurrent growth/compaction and reopen tests for any proposed implementation. Consider platform constraints and whether standard-library-only implementation is practical.
- Exit: paired public-workload evidence and a simple feasible design or documented rejection. **Stop for maintainer approval before retaining production mmap**. If promising but blocked on a design choice, keep production unchanged and retain only evidence in the PR. If rejected, move to the next strongest measured hypothesis.

### KURA-R02 — Reevaluate inline thresholds and page sizing

- [x] Investigation concluded. Retain the 64-byte inline cutoff and 4 KiB pages. [Diagnostic report](benchmarks/performance/kura-r02.md)

The 64-byte threshold must justify itself for a read-heavy store. Measure 64, 128, 256, 512 and 1,024 byte thresholds (where layout supports them); test a representative range of values on both sides of each boundary, not merely the historical 32/512-byte mix. Test page-size sensitivity only if the current implementation permits a meaningful isolated experiment. Change one dimension at a time, then investigate interactions only if justified.

- Measure leaf occupancy, fanout, depth, cache behavior, page decoding, COW/index bytes, read latency and scans, durable sequential and shuffled writes, disk footprint, and compaction. Include small and million-key workloads plus larger sets if feasible. Use fresh disposable files; explicitly document format compatibility and reopening behavior.
- Prefer existing representation and simple policy. Do not change the default threshold, page format, persistent metadata or public options merely to inline the benchmark's 512-byte values. A materially different default with write/storage tradeoffs or format implications requires maintainer approval.
- Exit: Pareto comparison and recommendation; retain changes only with representative benefits, guardrails, compatibility evidence and required approval. Otherwise retain the current policy.

### KURA-R03 — Revisit value-log coalescing and cache-miss costs

- [x] Investigation concluded. Same-leaf pairing improved complete ordered scans, with higher early-stop tail latency and retained iterator heap. [Diagnostic report](benchmarks/performance/kura-r03.md)

Choose which of these residual costs is worth investigating after R01/R02. If mmap eliminated the cost, document why the I/O hypothesis is superseded rather than adding a redundant path.

- Reuse KURA-04 layout measurements. Prototype the simplest bounded contiguous record read/reuse for ordered extents, avoiding speculative reordering, per-entry read-ahead complexity, oversized buffers and wasted I/O. Preserve individual validation, scan ordering, bounds, early termination/error behavior and result ownership. Measure reads/bytes per returned key, first-result latency, ordered vs shuffled layouts and memory overhead. Do not depend on compaction to make every workload fast.
- Reprofile cache misses only if they represent a meaningful end-to-end cost in realistic workloads. Look for redundant page buffers, decoding, copies, and I/O. Do not optimize the already-cheap cache-hit path unless a new profile proves it matters.
- Exit: retain only measured, simpler or clearly worthwhile improvements; record rejected designs and remaining limits.

### KURA-R04+ — Adaptive read passes

- [x] At least one fresh residual-cost review completed

After each accepted change, recompute hotspot rankings, attainable end-to-end gain, and next simplest experiment. Create numbered tasks (`KURA-R04`, `KURA-R05`, etc.) as evidence warrants, one PR each. Investigations may include result allocation/copy efficiency, checksum cost without reduced integrity, page decoding, cache-miss behavior, or another newly dominant cost. Avoid revisiting cheap operations or failed hypotheses without new evidence. Do not implement a predetermined list merely to finish it.

Use a review checkpoint after two consecutive rejected/marginal passes or three adaptive investigations without meeting the read gate: report the remaining gap and best alternatives; stop for maintainer direction if no credible high-impact work remains. Do not loop endlessly, and do not silently proceed to writes.

#### KURA-R04 — Reassess small external reads and point cache misses

- [x] Investigation concluded. Reading directly into an owned record slowed complete ordered scans and raised retained bytes near allocation size boundaries. The point probe quantified the cost of a leaf cache miss. [Diagnostic report](benchmarks/performance/kura-r04.md)

### KURA-R-GATE — Read convergence and acceptance

- [ ] Read phase accepted

The fresh paired comparison missed both scan and both point thresholds. The gate awaits either new evidence that meets the thresholds or an explicit maintainer exception. [Read gate report](benchmarks/performance/kura-r-gate.md)

- Fresh paired Kura/bbolt comparison, complete tests, ownership, lifecycle, corruption and crash/recovery checks, allocation/retained memory, storage and write guardrails. Compare to Round 2 start and historical PoC separately.
- Meet both scan and point ratio objectives above without unapproved tradeoffs, or stop and request explicit maintainer approval of a documented exception. An exception report must identify measured residual costs, experiments attempted, realistic alternatives, and why further simple optimization is unlikely or requires a larger architectural choice. Exhausting a checklist is not an exception.
- If required approval or validation is missing, mark gate blocked. No write optimization starts until this gate is accepted. Routine progression after a fully satisfied gate needs no additional approval.

## Phase W — Durable sequential writes

### KURA-W00 — Reprofile writes after the read phase

- [ ] Investigation concluded

Review KURA-08 through KURA-11 and any changes in Round 2 that affect writes. Establish paired sequential/shuffled durable throughput and stage attribution, including actual log append/write calls, index page writes, data bytes, sync calls/timing, edit/encode, queueing and commit publication. Determine what KURA-11 already optimized. Do not repeat it without evidence of remaining avoidable work. Estimate upside and reprioritize W01/W02 accordingly.

### KURA-W01 — Consolidate residual value-log append work

- [ ] Investigation concluded

If per-record writes remain costly, use existing batch boundaries to investigate bounded contiguous encoding and fewer write calls. Avoid a second serialization pass or new asynchronous queue. Reuse existing buffers only with clear ownership/lifetime. If KURA-11 already solved this, record it as superseded or investigate only measured remaining cost.

- Preserve record offsets and checksums, partial-write/error handling, publication and sync ordering, failure recovery, and durable acknowledgement. Test write failures, truncation/reopen, batch edge cases, concurrent readers and compaction. Measure syscall count, allocated/retained bytes, throughput, p99/commit latency and write amplification across batch sizes and data layouts.
- Exit: measurable durable end-to-end gain without correctness or unapproved memory/storage cost, or a documented rejection/supersession.

### KURA-W02 — Reduce index commit and publication overhead

- [ ] Investigation concluded

Separate actual page writes, encoding, redundant dirty work, superblock publication and synchronization latency. Investigate simple ways to eliminate duplicated COW edits, writes, unnecessary copies and repeated buffer assembly. Coalesce contiguous writes only when existing format and error semantics permit. Quantify sync costs, but do not remove/reorder barriers or acknowledge early. A new durability protocol requires explicit approval and a separate correctness design/recovery audit; do not make it part of an ordinary performance pass.

- Measure sequential and shuffled workloads, single writes and full batches, read visibility, bytes written, storage, compaction, peak memory and crash/recovery behavior.
- Exit: demonstrated end-to-end improvement or a documented bound showing unavoidable durable I/O dominates.

### KURA-W03+ — Adaptive sequential write passes

- [ ] At least one residual-cost review completed

Follow the same evidence-driven process as R04+. Consider ordered edit locality, allocation/copy elimination, encoding or queue/batch control only if current measurements show material upside. Preserve queue ordering, fairness, bounded batch sizes and concurrency. Do not introduce a special benchmark-oriented bulk path. Review after two consecutive rejected/marginal passes or three adaptive investigations without meeting the gate; stop for direction if no credible high-impact change remains.

### KURA-W-GATE — Final convergence

- [ ] Write phase accepted

Run fresh paired comparison, full correctness/CI checks, all read and write guardrails, allocation/retained memory, storage and compaction measurements. Meet the write ratio objective without compromising read gate or shuffled-write advantage, or request a documented maintainer exception. Report cumulative gains versus Round 2 start, the historical PoC and current paired bbolt, with variance and rejected approaches. Do not automatically merge the stack.

## Out of scope unless separately approved

Dedicated shuffled-write space amplification redesign and compaction optimization; API changes; unsafe optimizations; speculative cache layers; new durability semantics; storage format migrations. Measure these as guardrails throughout. A surprising measured architectural opportunity can be proposed, not silently implemented.

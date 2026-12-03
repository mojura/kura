# KURA-R-GATE · Read acceptance

**Outcome · Blocked.** The read phase requires maintainer acceptance of a documented exception or new performance evidence that meets the existing thresholds. Write optimization remains gated on that decision.

## Measurement

The measured revision is `27f1348c7fdf1e74a4102116a4b27897dd16df47`, the verified R04 tip. Its changes from the pinned Round 2 source, `20b92544c7fb3f51eef30e58f5af299ffbf2ba46`, are confined to roadmap and evidence files. Both engines, adapters and the workload match the R00 source.

Measured December 2, 2026 on the same Apple M3, macOS 26.5.2 (25F84), local APFS, and Go 1.27.2 darwin/arm64, with bbolt v1.5.0. The original harness writes a million four-byte keys with equal numbers of 32 B and 512 B values. Both engines verify caller-owned results and complete durable requests of up to 4,096 mutations. After sequential read-store population, each engine performs 65,536 deterministic point reads and 256 verified scans per width with the OS cache left warm. Each process runs bbolt first, then Kura, in registration order. There were three fresh serial processes, matching the R00 process boundaries. [Harness instructions](../../README.md#million-key-benchmarks) · [Ownership and durability details](kura-r00.md#measurement) · [Raw paired benchmark observations](kura-r-gate-million.txt)

## Fresh paired results

Each cell reports median [minimum–maximum]. Ratios use the two medians. Lower latency and higher throughput are better. The read gate requires every read row to pass.

| Metric | Kura | bbolt | Kura / bbolt | Objective and result |
|---|---:|---:|---:|---|
| Get p50 (µs) | 1.958 [1.792–1.959] | 1.375 [1.333–1.375] | 1.42× | ≤1.25× · miss |
| Get p99 (µs) | 6.208 [4.542–6.375] | 2.958 [2.750–4.083] | 2.10× | ≤1.25× · miss |
| Scan100/s | 34,564 [33,748–34,683] | 117,952 [116,232–118,213] | 29.30% | ≥80% · miss |
| Scan1000/s | 3,623 [3,528–3,625] | 11,416 [11,408–11,508] | 31.74% | ≥80% · miss |
| Scan100 keys/s | 3,456,443 [3,374,767–3,468,267] | 11,795,197 [11,623,161–11,821,303] | 29.30% | Same scan workload |
| Scan1000 keys/s | 3,622,530 [3,527,507–3,624,541] | 11,415,916 [11,408,051–11,508,074] | 31.73% | Same scan workload |
| Ordered durable writes/s | 219,016 [217,860–223,712] | 283,685 [282,482–285,556] | 77.20% | Future write phase ≥90% · below |
| Shuffled durable writes/s | 101,214 [97,126–102,093] | 50,883 [50,080–51,680] | 1.99× | Throughput advantage preserved |

The scans need 94,362 and 9,133 scans/s, or 2.73× and 2.52× present throughput. At unchanged bbolt speed this requires about 18.3 and 166.5 µs less per scan. Point p50/p99 need to fall 12.2% and 40.4% to 1.719 and 3.698 µs. The three paired p99 ratios span 1.11–2.26×. The best p99 pair cleared its ceiling. The scan ratios ranged from 28.55–29.84% and 30.93–31.75%, leaving the decision stable across runs. The provisional Apple M3 milestones of ≤1.0/3.0 µs, ≥75,000/7,500 scans/s, and ≥250,000 ordered writes/s are all unmet.

## Comparisons to earlier measurements

| Metric | R00 Kura / bbolt | Kura change since R00 | Original PoC Kura / bbolt | Kura change since PoC |
|---|---:|---:|---:|---:|
| Get p50 (µs) | 1.875 / 1.292 | +4.4% | 1.708 / 0.875 | +14.6% |
| Get p99 (µs) | 5.375 / 2.542 | +15.5% | 4.875 / 2.375 | +27.3% |
| Scan100/s | 34,555 / 118,054 | +0.0% | 20,816 / 165,996 | +66.0% |
| Scan1000/s | 3,578 / 11,645 | +1.3% | 2,078 / 15,400 | +74.4% |
| Ordered durable writes/s | 237,811 / 289,193 | −7.9% | 180,090 / 284,092 | +21.6% |
| Shuffled durable writes/s | 102,627 / 51,295 | −1.4% | 90,115 / 47,072 | +12.3% |

The R00 and gate series ran in separate time windows on identical runtime sources. The p99 movement affects both engines (Kura +15.5%, bbolt +16.4%), with overlapping spreads. Ordered Kura writes show a cross-window guardrail concern: the new median is down 7.9% and its new maximum of 223,712/s is below R00's minimum of 235,579/s. bbolt ordered throughput fell 1.9%. The cause is unmeasured. Byte-identical production source excludes a Round 2 code-change explanation. Shuffled throughput, allocations and file lengths show no material movement versus R00. Historical PoC values are separate observations with different run conditions and reference bbolt latencies. The percentage columns describe observed medians across those series. [R00 raw runs](kura-r00-million.txt) · [Original PoC reference](../../TODO.md#historical-evidence-and-current-questions)

## Allocation, storage and memory guardrails

Values report median [minimum–maximum] from the benchmark allocation counters. Denominators are 65,536 Gets, 256 scans per width, 25,600 or 256,000 returned keys, and one million mutations.

| Workload / denominator | Kura B | Kura allocs | bbolt B | bbolt allocs |
|---|---:|---:|---:|---:|
| Point / Get | 3,608.97 [3,608.97–3,608.97] | 5.29 [5.29–5.29] | 846.64 [846.64–846.64] | 10.00 [10.00–10.00] |
| Scan100 / key | 402.33 [402.33–402.33] | 2.19 [2.19–2.19] | 286.88 [286.88–286.88] | 2.12 [2.12–2.12] |
| Scan100 / scan | 40,233.25 [40,233.25–40,233.25] | 218.82 [218.82–218.82] | 28,688.00 [28,688.00–28,688.00] | 212.00 [212.00–212.00] |
| Scan1000 / key | 367.99 [367.99–367.99] | 2.09 [2.09–2.09] | 280.69 [280.69–280.69] | 2.01 [2.01–2.01] |
| Scan1000 / scan | 367,986.84 [367,986.84–367,986.84] | 2,085.18 [2,085.18–2,085.18] | 280,688.00 [280,688.00–280,688.06] | 2,012.00 [2,012.00–2,012.00] |
| Ordered / write | 536.91 [536.91–536.91] | 0.02 [0.02–0.02] | 525.42 [525.36–525.43] | 4.25 [4.25–4.25] |
| Shuffled / write | 25,104.77 [25,104.76–25,104.77] | 4.46 [4.46–4.46] | 7,547.52 [7,547.01–7,547.76] | 8.34 [8.34–8.34] |

| Engine | Ordered index + log = total B | Shuffled index + log = total B |
|---|---:|---:|
| Kura | 74,305,536 + 263,000,000 = 337,305,536 | 2,705,629,184 + 263,000,000 = 2,968,629,184 |
| bbolt | 588,759,040 + 0 = 588,759,040 | 496,877,568 + 0 = 496,877,568 |

File lengths are pre-compaction logical bytes and agree across all three runs and R00. Kura uses 57.3% of bbolt's ordered space and 5.97× its shuffled space. Each engine stores the same 276,000,000 B of logical input. The existing write model counts 245 durable groups per original load for either engine. It gives 16,358 ordered or 16,250 shuffled Kura value-log writes, 490 index writes, and 735 syncs after initialization. These are application-level counts from the pinned path. The fresh timing runs did not trace syscalls, physical I/O or bbolt page accesses. [KURA-11 write model](kura-11.md)

Peak RSS for the paired processes including setup, both engines and mapped bbolt pages was 773.31 [772.33–773.58] MiB. macOS peak footprint was 289.08 [287.81–291.53] MiB. R00's respective medians were 774.92 and 293.50 MiB. Per-engine live heap was outside the fresh paired measurement. Kura's unchanged 4,096-page cache bounds page bodies to 16 MiB per generation, plus cache metadata and pages pinned elsewhere. The earlier isolated KURA-05 cache-only probe for that implementation measured 17.20 MB of retained heap at capacity. R03 and R04 separately measured about 3,859 B of incremental heap per stock open iterator after three results. These retained-memory probes isolate different scopes. [KURA-05 cache heap](kura-05.md) · [R04 held iterators](kura-r04.md#allocation-memory-and-io)

## Remaining read costs and decision

- **Scans are limited by positioned value-log reads.** The original ordered fixture makes 50 or 500 requests for 26,300 or 263,000 logical log B per warm scan, respectively (12,800 and 128,000 requests per complete iteration). Each external result takes one checked 526 B request and each inline result takes none. The seeded point pass takes 32,582 log requests, or 17,138,132 logical log B. In R04's separately warmed ordered count run, positioned 4 KiB index requests averaged 0.02113 per returned Scan100 key and 0.01400 per Scan1000 key. R00 profiled 1.86 s of value-log read stacks and 0.08 s of index-read stacks across 8,192 mixed Scan1000s. Logical requests, CPU samples and physical reads measure different things. [R00 profiles and isolation](kura-r00.md#read-costs) · [R04 counters](kura-r04.md#allocation-memory-and-io)
- **Point tails are limited primarily by index misses in the checked profile.** R04's separately warmed ordered probe saw exactly one 4 KiB positioned read for each of 44,688 misses across 65,536 Gets (68.2%). Those page bodies account for about 2,793 B/Get in that probe. Ordered external hits and misses had p50/p99 of 1.333/2.750 µs and 2.125/5.500 µs, respectively. The difference includes I/O, allocation, insertion and the sampled accesses. Removing external positioned reads alone leaves the index path. The existing index reader loads directly into the immutable cache page. [R04 point groups](kura-r04.md#residual-point-cost-and-read-gate)
- **R03's lookahead is too small for the gap and fails early-close guardrails.** Same-leaf exact-adjacency pairing improved complete ordered scan throughput by 28.9% and 33.1% to 45,438/s and 4,913/s. It saved one request across 256 shuffled Scan1000s. On an ordered scan stopped after three results, p99 rose 18.7% and held heap increased by 617 B per iterator. Even ideal 4 KiB contiguous grouping projects around 1.97× ordered Scan1000 throughput under the two-record transport assumption, with little adjacency after shuffled insertion. [R03 results and bounds](kura-r03.md#reads-and-attainable-speedup)
- **R04's direct read saves too little in isolation and slows the public scan.** It saves 29.5 ns per isolated 526 B record. At 500 records that conditionally removes about 14.8 µs from a 279 µs scan. Ordered public Scan100 and Scan1000 throughput instead fell 9.3% and 6.6%. Other supported payload lengths held up to 64 B more per result. [R04 timings and retained values](kura-r04.md#allocation-memory-and-io)
- **R02's inlining trades scan time for format, point and write costs.** The 512 B cutoff improved Scan1000 32–35% on a varied fixture, with shuffled throughput down 8.7%, shuffled space up 40%, and point p99 up 19–23%. Older readers reject affected cells. The one original-size-mix control moved Scan1000 from 288 to 236 µs, still well above the gate. [R02 comparison](kura-r02.md#warm-public-workloads)
- **R01's read-only mapping is the only experiment with gains at gate scale.** With independently verified committed extents, the full-coverage sequential prototype reached 94,708 Scan100/s and 10,654 Scan1000/s (2.78× and 2.85× its ReadAt arms) and Get p50/p99 of 1.416/3.167 µs. These are warmed, repeated passes from a distinct harness. Sequential p99 ranged from 3.042 to 4.084 µs and the separate isolated first-touch Scan1000 median reached 8,400/s. The full-coverage sequential prototype increased peak RSS by 231 MiB. The deferred compaction-scoped design would cover only the mapped prefix of freshly compacted generations in the same open session. That coverage leaves the original just-populated and reopened stores on positioned reads. Backing-file I/O errors can terminate a process with a fatal page fault where the positioned reader can return an error. A design still needs committed-prefix provenance, safe lifetime through pinned and retired generations, a shared memory budget, and a way to preserve fault and recovery behavior. [R01 evidence and limitations](kura-r01.md#production-design-decision)

The narrow decision for the current tip is whether to grant an explicit read-gate exception for the four measured ratio misses at this runtime, or keep the gate blocked. An exception would accept the measured performance without altering published API, ownership, validation, durability, cache limits or format. Keeping the gate blocked leaves a separately approved, disposable design study as the next high-impact read option. For a value-log design, first establish safe backing-file failure behavior and committed-prefix provenance for a newly populated store, measure coverage with a shared budget across pinned generations, and require a fresh original-harness comparison. Compaction-only mapping can answer lifetime and memory questions for compacted stores. It cannot prove improvement in this gate's just-populated workload. For points, a separate bounded index-miss study could isolate positioned page I/O from cache insertion and heap pressure before proposing any cache or reclamation change. It cannot close the scan gap. Existing evidence does not identify a simple authorized production change with the required end-to-end upside.

## Reproduction and validation

The canonical harness command from the README is:

```sh
go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -run '^$' \
  -bench '^Benchmark(Store|Bolt)Million$' -benchtime=1x -count=3 -benchmem
```

The measured series uses the same harness and workload flags with repetitions split into serial independent processes, as in R00. Set `scratch` to an existing absolute directory, use writable Go caches and temporary paths, and run from the repository root.

```sh
mkdir "$scratch/source"
git archive 27f1348c7fdf1e74a4102116a4b27897dd16df47 | tar -x -C "$scratch/source"
cd "$scratch/source"
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$scratch/paired"
for run in 1 2 3; do
  /usr/bin/time -l "$scratch/paired" -test.run '^$' \
    -test.bench '^Benchmark(Store|Bolt)Million$' -test.benchtime=1x -test.benchmem \
    > "$scratch/paired-$run.txt" 2>&1 || exit
done
```

All five packages passed the full Darwin suite, race suite, vet and alternate-module bbolt-tagged suite on the archived revision. All Go files passed formatting. The focused suite passed owned results, snapshot isolation, ranges, early close, pinned-reader close and compaction, accepted writes during close, concurrent reads and appends, malformed records and index pages, recovery, and the abrupt subprocess-exit test for partial value-log flush, both with and without a retry. The subprocess test exercises reopen after a failed partial write and process exit. Device power-loss behavior was outside its scope.

Linux amd64 and arm64 test cross-compilation passed for all five packages via `CGO_ENABLED=0 GOOS=linux GOARCH=<arch> go test -count=1 -exec /usr/bin/true ./...`. Native Linux execution was unavailable. The Docker daemon was inactive and the local Lima and Podman VMs were stopped. Raw benchmark logs, summaries, environment details and validation output are in `/private/tmp/kura-r-gate.J5M6hm/run`. Benchmark text is also committed alongside this report. [Three raw paired runs](kura-r-gate-million.txt)

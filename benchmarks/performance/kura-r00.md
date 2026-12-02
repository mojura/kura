# KURA-R00 — Round 2 baseline

**Outcome: diagnostic-only.** The benchmark source is `20b92544c7fb3f51eef30e58f5af299ffbf2ba46` from `origin/main`. The Round 1 stack, PRs #8–#19, was already merged. KURA-11's head `3c7a22cc7de7bbd9b705f7ed79dff721be976cdf` is an ancestor through merge `178e94d3129b440084823e204fe16b6c685cc6e2`. Compared with the KURA-11 head, the pinned source removes the original TODO. Setup commit `827bf27389aa4f2c77bd3a28b917a4ca640b802c` on `perf/kura-r00-baseline` imports the roadmap and orchestrator brief and restores the old roadmap as an archive. Round 1's unstarted KURA-12 and KURA-13 are superseded. The setup and evidence introduce no build or harness changes. The branch started clean. The GitHub transition check found no open PRs or remaining task heads, an empty PR #19 status check rollup, and no Actions workflows, check runs or commit statuses on the pinned main SHA. [KURA-11 report](kura-11.md) · [PR #19](https://github.com/mojura/kura/pull/19) · [Round 1 archive](../../ROUND1-TODO.md)

## Measurement

Measured December 2, 2026 on an Apple M3 Mac15,13 with eight logical CPUs and 24 GiB RAM, macOS 26.5.2 (25F84), local APFS, Go 1.27.2 darwin/arm64, and bbolt v1.5.0. Three fresh processes ran serially. Each process ran bbolt then Kura in the harness's registration order. Read stores were newly populated in sequential order, with the OS cache left warm. These are local observations without cold-cache or memory-pressure controls.

The engines share the seed, one million four-byte keys, 500,000 values of each size (32 and 512 B), 65,536 point queries, 256 scans per width, and a maximum of 4,096 mutations in each write request. Both adapters expose owned bytes and the harness verifies point values, scan count, key order and every scanned key and value. Kura reads a committed root through its public APIs and validates external records. bbolt uses one read transaction per Get or scan and clones mmap-backed slices before returning them. Each request waits for default durable commit. Kura syncs the value log, then index pages, then the alternate superblock. bbolt uses one update transaction and flushes dirty pages and metadata, with additional sync work possible on file growth. The protocols share request boundaries and differ in barrier count. Power-loss behavior is outside this comparison. [Kura adapter](../../benchmark_store_test.go) · [bbolt adapter](../../bbolt_bench_test.go) · [Shared harness](../../store_bench_test.go)

[Scoreboard and gate gaps](ROUND2.md) · [Raw paired runs and peak RSS](kura-r00-million.txt) · [Raw focused probes and validation](kura-r00-focused.txt)

## Allocation and storage guardrails

B and allocation counts use the median [minimum–maximum] of three observations, normalized from Go's full-iteration metrics. The denominators are 65,536 calls, 25,600 or 256,000 returned keys, and 1,000,000 mutations. The per-scan rows use 256 scans as the denominator.

| Workload / denominator | Kura B | Kura allocs | bbolt B | bbolt allocs |
|---|---:|---:|---:|---:|
| Point / Get | 3,608.97 [3,608.97–3,608.97] | 5.29 [5.29–5.29] | 846.64 [846.64–846.64] | 10.00 [10.00–10.00] |
| Scan100 / key | 402.33 [402.33–402.33] | 2.19 [2.19–2.19] | 286.88 [286.88–286.88] | 2.12 [2.12–2.12] |
| Scan100 / scan | 40,233.25 [40,233.25–40,233.25] | 218.82 [218.82–218.82] | 28,688.00 [28,688.00–28,688.00] | 212.00 [212.00–212.00] |
| Scan1000 / key | 367.99 [367.99–367.99] | 2.09 [2.09–2.09] | 280.69 [280.69–280.69] | 2.01 [2.01–2.01] |
| Scan1000 / scan | 367,986.91 [367,986.84–367,986.91] | 2,085.18 [2,085.18–2,085.18] | 280,688.06 [280,688.06–280,688.06] | 2,012.00 [2,012.00–2,012.00] |
| Ordered / write | 536.91 [536.91–536.91] | 0.02 [0.02–0.02] | 525.39 [525.34–525.44] | 4.25 [4.25–4.25] |
| Shuffled / write | 25,104.77 [25,104.77–25,104.77] | 4.46 [4.46–4.46] | 7,547.24 [7,546.87–7,547.85] | 8.34 [8.34–8.34] |

| Engine | Ordered index + log = total B | Shuffled index + log = total B |
|---|---:|---:|
| Kura | 74,305,536 + 263,000,000 = 337,305,536 | 2,705,629,184 + 263,000,000 = 2,968,629,184 |
| bbolt | 588,759,040 + 0 = 588,759,040 | 496,877,568 + 0 = 496,877,568 |

File lengths agreed across the three runs. They exclude compaction and represent logical file lengths. Kura used 57.3% of bbolt's ordered footprint and 5.97× its shuffled footprint. Each engine received 276,000,000 B of logical input. Peak RSS is for the paired process including both engines, setup and mapped bbolt pages. Live per-engine retained heap and physical I/O were unavailable. Kura's 4,096-page cache limits page bodies to 16 MiB per generation, plus metadata and pages pinned outside the cache.

Darwin `time -l` reported peak RSS of 774.92 [773.88–776.64] MiB and peak memory footprint of 293.50 [288.94–294.59] MiB. The screening run completed the benchmarks, but the sandbox denied the resource query. It is preserved separately in the raw log and excluded from the three-run series.

The KURA-11 write-stage data survives as historical context. Its write-throughput medians improved 8.83% ordered and 6.06% shuffled when 2,048 positioned log writes in a full mixed group became 67. On the pinned write path each million-key load still has 245 durable groups. KURA-11's deterministic logical model gives 16,358 ordered or 16,250 shuffled log writes, 490 index writes and 735 syncs after initialization. Its 32-group stage measurements put the median ordered log append/flush at 1.07 ms and the separate log sync plus index commit at 4.53 and 8.63 ms. KURA-W00 should reprofile the accepted read tip before choosing residual write work. [KURA-11 stage measurements and write model](kura-11.md)

## Read costs

For a healthy external result the 10-byte header, four-byte key and 512-byte value fit in one 526-byte positioned request. The inline path clones the value and issues zero value-log reads. A full mixed Scan100 or Scan1000 reads exactly 50 or 500 external records, respectively, or 0.5 requests and 263 logical log B per key. That gives 26,300/263,000 B per scan and 12,800/128,000 requests across the 256 deterministic windows. Shuffling insertion leaves those counts intact. Index cache misses separately read 4,096-byte pages. These are application-level counts from healthy-path code and fixture parity. Kernel retries and device I/O were unavailable. [Value log](../../internal/valuelog/log.go) · [KURA-03](kura-03.md)

Fresh unprofiled controls took 62.41 µs for all-inline Scan1000, 277.14 µs mixed, and 475.61 µs all-external. Each measurement runs 2,048 verified scans on its own million-key fixture. The layouts change tree geometry, cache residency and bytes compared. Their timing differences provide a cross-check on the cost ordering. Separate stages on the mixed store took 13.77 ns and 32 B per inline value, versus 458.9 ns and 576 B per external value, each with one owned allocation. Tree-only traversal of 1,000 keys took 8.99 µs. The repeated isolated stages warm a smaller set of entries than the headline point benchmark. [Focused outputs](kura-r00-focused.txt)

Separate CPU captures on the pinned source attributed 1.86 s to positioned value-log reads and 0.08 s to positioned index reads in 8,192 verified mixed Scan1000 calls. The 12-iteration point profile attributed 0.75 s to positioned index reads and 0.29 s to positioned value-log reads. KURA-07 had the same ordering, with 2.07 s value log and 0.08 s index for scans, and 0.90 s index and 0.16 s value log for points. All samples surviving the fresh workload filters were in positioned-read stacks. The captures rank those stacks but provide no reliable measure of CPU spent on copying, validation or allocation. The full capture totals include fixture setup, and the longer point capture repeats the deterministic query set. Latency percentiles come from the unprofiled paired runs. [Fresh CPU captures](kura-r00-focused.txt) · [KURA-07 historical profiles](kura-07.md)

KURA-03 previously removed the second positioned call and delivered 51.8% and 53.3% more end-to-end throughput for the two widths. KURA-04 measured 100% forward adjacency for ordered and compacted external records and about 0.4% after shuffled loading. Its paired contiguous-read probe estimated at most about 75 µs saved per ordered Scan1000 through same-leaf pairing, and less than 1 µs after a shuffled load. Treat the older locality and timings as historical. They support testing external read overhead independently of offset adjacency. [KURA-03](kura-03.md) · [KURA-04](kura-04.md)

## Investigation order

1. **R01 · Value-log positioned reads.** A repeatable reduction of roughly 60 ns per external result would yield about 12% more throughput on each width if all else stayed fixed. The paired gates require removing 63.4% and 61.6% of present wall time, equivalent to roughly 367 and 344 ns per external result. Amdahl's law gives speedup `1 / ((1 - f) + f/s)` for wall fraction `f` improved by `s`. As a sensitivity case, the profiled Scan1000 accumulated about 227 µs of positioned value-log samples per scan against 292 µs timed wall per scan. If the corresponding removable wall fraction were 0.78, doubling that stage gives 1.64× overall, perfect elimination caps at 4.55×, and the 2.60× gate would take about 4.75× at that stage. At a true fraction below 0.616, even elimination misses the Scan1000 gate. These are conditional bounds. CPU sample attribution does not establish the removable wall fraction, and the separate small-record stage includes validation and result ownership. Use an owned, validated read-only mapping prototype and paired full-workload timing to test actual gains across file layouts. Check committed bounds, lifetime, file growth and memory before proposing any production change for approval.
2. **R02 · Inline threshold and page geometry.** Use the homogeneous controls as motivation to measure both the log calls avoided and the index/cache work added. The point profile ranks positioned page misses above value-log reads. Remeasure both point percentiles after R01 and use misses, residency and bytes moved to decide whether index work should take priority over further log changes.
3. **R03 · Coalescing or remaining page misses.** Revisit only if a residual measured hotspot justifies it. Existing locality evidence limits contiguous reads for shuffled data. Defer write re-profiling until the read gate is accepted.

## Reproduction and validation

Run from the repository root with `scratch` set to an existing absolute scratch directory. Set writable `GOCACHE`, `GOMODCACHE`, and `TMPDIR` as needed.

```sh
mkdir "$scratch/source"
git archive 20b92544c7fb3f51eef30e58f5af299ffbf2ba46 | tar -x -C "$scratch/source"
cd "$scratch/source"
go test -c -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt -o "$scratch/paired"
for run in 1 2 3; do
  /usr/bin/time -l "$scratch/paired" -test.run '^$' \
    -test.bench '^Benchmark(Store|Bolt)Million$' -test.benchtime 1x -test.benchmem \
    > "$scratch/paired-$run.txt" 2>&1
done

go test -c -o "$scratch/native"
"$scratch/native" -test.run '^$' \
  -test.bench '^BenchmarkKuraReadPaths$/^Million$/^(Inline|Mixed|External)$/^Scan1000$' \
  -test.benchtime 2048x -test.benchmem
"$scratch/native" -test.run '^$' \
  -test.bench '^BenchmarkReadStages$/^(Tree|InlineValue|ExternalValue)$' \
  -test.benchtime 250ms -test.benchmem
"$scratch/native" -test.run '^$' -test.bench '^BenchmarkReadStages$/^VerifiedScan$' \
  -test.benchtime 8192x -test.benchmem -test.cpuprofile "$scratch/scan.cpu"
"$scratch/native" -test.run '^$' -test.bench '^BenchmarkStoreMillion$/^Read$/^Point$' \
  -test.benchtime 12x -test.benchmem -test.cpuprofile "$scratch/point.cpu"
go tool pprof -top -cum -nodecount=45 -focus=benchmarkScanPath "$scratch/native" "$scratch/scan.cpu"
go tool pprof -top -cum -nodecount=45 -focus=measurePoints "$scratch/native" "$scratch/point.cpu"
```

The exact archived source passed `go test -count=1 ./...`, `go test -count=1 -race ./...`, `go vet ./...`, and `go test -count=1 -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt ./...` on Darwin. The evidence consists of Markdown and text logs, so Go formatting does not apply. Linux execution and cold-cache runs were outside this baseline. [Validation output](kura-r00-focused.txt)

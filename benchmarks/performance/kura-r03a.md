# KURA-R03a · Point-read allocations

**Diagnostic-only.** Index page bodies account for 87.6% of allocation bytes in the warm ordered Get trace. Increasing the scratch cache from 4,096 to 16,384 pages reduced the original post-population Point workload from 3,609.05 to 1,419.09 B/Get. The same control reached 398.02 B/Get on an immediately repeated trace over a reopened store. It retained 49.11 MiB more Go heap on that ordered fixture and increased peak process RSS by 67.95 MiB through the scan and subsequent point pass. Keep the 4,096-page cache. The 700 B/Get objective remains open on the original workload.

## Measurement

The parent is `f35ab978ddf4ed48f2608de17ef8e14b2037dc3a`. Its production and benchmark Go sources and modules match the legacy paired gate. Measurements ran December 3, 2026 on Apple M3, macOS 26.5.2/APFS and Go 1.27.2 darwin/arm64. The stock and sizing-control binaries differ in the capacity of the existing per-generation cache. Both keep the same index, tree validation, record checksum and value-ownership paths.

- **Original Point.** Run only `BenchmarkStoreMillion/Read/Point` with `-benchtime=1x -benchmem`. Each process populates one million four-byte keys sequentially, using alternating 32 B inline and 512 B external values and groups of up to 4,096 mutations. The first 65,536 seeded Gets follow population in the same store. The timed loop verifies returned values, and the latency samples end before verification. The original paired gate measured 3,608.97 B/Get and 5.29 allocations/Get at the same workload boundary. [Harness](../../store_bench_test.go) · [Paired gate](kura-r-gate.md#allocation-storage-and-memory-guardrails)
- **Reopened fixtures.** Reuse the verified R04 sequential mixed, shuffled mixed and all-inline fixtures. Check their file lengths and SHA-256 hashes and prime the OS cache before each pair. Each process checks the generation, root and extents, then runs the seeded Point trace once from an empty application cache, repeats those same Gets, runs the 256 original Scan1000 windows, and repeats the Gets again. Report uninstrumented timings from three independent process pairs per layout and for the original Point, reversing order in the middle pair. All tables of timings and memory use median [minimum–maximum]. [Fixture provenance and prior strata](kura-r04.md#verified-public-reads)
- **Counters and profiles.** Separate serial trace processes count logical index and log reads, distinct offsets by tree level, slot probes, admission and eviction. A traversal through the checked disk reader counts all pages reachable from the fixture root without filling the application cache. Two more processes capture allocation profiles at a sampling rate of one byte, with two collections before each snapshot. Subtract the cumulative profile after the first reopened ordered pass from the one after the repeat, and restrict the difference to `Store.Get` stacks. Timings from these instrumented runs are excluded from the comparisons.

## Allocation attribution

The ordered repeated trace traversed 65,536 index nodes at each of three levels. Its 17,025 distinct offsets comprised one root, 167 internal pages and 16,857 leaves. The full current tree holds 17,241 leaves. The stock warm pass loaded exactly 44,688 pages, all leaves. This reproduces R04's 68.2% miss rate, including its 10,455 inline hits, 10,393 external hits, 22,499 inline misses and 22,189 external misses. Each miss requested one positioned 4 KiB read. The separate profiles corroborate the count and isolate the other allocations. [R04 strata and timings](kura-r04.md#residual-point-cost-and-read-gate)

| Allocation site, ordered repeat | Stock B/Get | Stock objects in 65,536 Gets | Larger cache B/Get | Larger cache objects in 65,536 Gets |
|---|---:|---:|---:|---:|
| Disk index page | 2,793.00 | 44,688 | 92.50 | 1,480 |
| Cache bucket publication | 43.61 | 114,054 | 1.44 | 3,774 |
| Cache list element | 32.73 | 44,688 | 1.08 | 1,480 |
| Cache frame | 16.37 | 44,688 | 0.54 | 1,480 |
| Inline result clone | 16.09 | 32,954 | 16.09 | 32,954 |
| External result backing buffer | 286.37 | 32,582 | 286.37 | 32,582 |
| **Total** | **3,188.16** | **313,654** | **398.02** | **73,750** |

The inline result allocates 32 B. A checked external Get stages the 526 B record in stack scratch, then returns the value suffix of one 576 B allocation that holds the key and value. The trace averages 302.46 B and one object per Get for caller-owned results. The fully resident shuffled control measured that exact floor. All profiled Get allocations appear in the table. Branch decoding, snapshot acquisition and value-log scratch use existing or stack memory. Cache metadata accounts for 92.71 B/Get and 3.104 objects/Get on the stock ordered repeat, 2.36 B/Get and 0.103 objects/Get with the larger cache. Eliminating all stock metadata allocations would still leave 3,095.46 B/Get. [Page reader](../../internal/disk/file.go) · [Tree reader](../../internal/tree/reader.go) · [Result materialization](../../generation.go) · [Value-log reader](../../internal/valuelog/log.go)

The stock cache was full at 4,096 entries. Before the ordered repeat, 168 ancestors and 3,928 leaves from the trace were already resident. The warm snapshot had 1,551 empty buckets, 1,434 singleton buckets, 1,111 buckets with chains of length two or greater, and a longest chain of eight. Collisions coexist in buckets and leave the global entry limit intact. Every serial miss in both arms was admitted. Stock ordered repeats performed 44,688 evictions and 44,689 victim probes. The larger cache was full at 16,384 entries and reduced ordered repeats to 1,480 admissions and evictions, with 3,800 victim probes. The serial counters for lock contention, duplicate loads and the eviction probe limit were all zero. [Cache implementation](../../internal/cache/cache.go) · [Earlier concurrent cache measurements](kura-05.md#focused-page-diagnostics)

Immediately after population both capacities held 730 cached pages. The current root reached none of them. The exact first-pass trace had 51,225 index loads in stock and 17,393 at larger capacity, including the first visit to every distinct page. At 302.46 B/Get for owned results, the 700 B budget permits at most 6,360 fresh 4 KiB pages across 65,536 Gets even with free cache metadata. With no current-root pages resident, first touches alone imply at least 1,366.52 B/Get. For the repeat, a cache would need at least 10,665 of the 17,025 trace pages resident at entry, or 41.66 MiB of page bodies, to have any chance under this allocation model. Even a perfectly managed 8,192-page cache would have a lower bound of 854.52 B/Get on the ordered repeat. These bounds allow zero repeat loads after each page's first access.

## Sizing control

The table reports the identical original benchmark command on three fresh processes per arm. In that series allocation counts were stable. The p50 fell by 25.5% in this series. p99 varied sharply in both arms. An independent clean replay of three more pairs reproduced the allocation medians to 0.01 B/Get and measured p50 of 1.708 [1.708–1.750] → 1.250 [1.250–1.292] µs and p99 of 4.959 [4.292–5.125] → 3.750 [3.417–4.417] µs. The difference across series limits a first-pass tail claim.

| Original Point | Stock | 16,384 pages |
|---|---:|---:|
| p50, µs | 1.791 [1.750–1.959] | 1.334 [1.250–1.458] |
| p99, µs | 6.584 [4.917–160.667] | 134.084 [3.708–152.625] |
| Mean including verification, µs/Get | 2.713 [2.066–10.409] | 5.189 [1.471–9.273] |
| B/Get | 3,609.05 [3,609.05–3,609.05] | 1,419.09 [1,419.09–1,419.09] |
| Allocations/Get | 5.287 [5.287–5.287] | 2.197 [2.197–2.197] |
| Peak process RSS, MiB | 162.41 [161.36–165.08] | 154.56 [154.00–155.09] |

This control reduced first-pass allocated bytes by 60.7% and objects by 58.4%. On reopened fixtures, the same capacity reduced ordered repeat bytes by 87.5% and objects by 76.5%. Reopened stock ordered allocations were 3,188.16–3,188.25 B/Get on the immediate repeat and 3,184.63–3,184.71 B/Get after scans. R04's separately warmed public workload with intervening scans used 3,184.44 B/Get. [R04 public allocations](kura-r04.md#allocation-memory-and-io)

| Reopened fixture | Phase | Stock → larger index reads / 65,536 Gets | Stock → larger B/Get | Stock → larger allocations/Get |
|---|---|---:|---:|---:|
| Sequential mixed | First | 51,225 → 17,393 | 3,608.63 → 1,418.66 | 5.271 → 2.180 |
| Sequential mixed | Repeat | 44,688 → 1,480 | 3,188.25 → 398.02 | 4.786 → 1.125 |
| Sequential mixed | After scans | 44,633 → 1,178 | 3,184.63 → 378.53 | 4.782 → 1.100 |
| Shuffled mixed | First | 43,787 → 12,338 | 3,128.05 → 1,093.79 | 4.630 → 1.813 |
| Shuffled mixed | Repeat | 37,230 → 0 | 2,706.49 → 302.46 | 4.149 → 1.000 |
| Shuffled mixed | After scans | 37,209 → 0 | 2,705.04 → 302.46 | 4.147 → 1.000 |
| All inline | First | 54,663 → 26,412 | 3,559.95 → 1,730.52 | 5.550 → 2.943 |
| All inline | Repeat | 48,506 → 9,470 | 3,164.25 → 643.47 | 5.105 → 1.802 |
| All inline | After scans | 48,431 → 8,817 | 3,159.32 → 601.34 | 5.098 → 1.748 |

| Reopened fixture, immediate repeat | Stock p50 / p99, µs | Larger p50 / p99, µs |
|---|---:|---:|
| Sequential mixed | 1.750 [1.750–1.875] / 7.917 [5.583–19.666] | 1.084 [1.084–1.250] / 2.916 [2.833–3.667] |
| Shuffled mixed | 1.583 [1.542–1.625] / 4.292 [3.917–4.750] | 1.000 [0.917–1.042] / 2.625 [1.958–2.667] |
| All inline | 1.625 [1.583–1.625] / 6.625 [4.083–15.917] | 0.708 [0.667–0.709] / 2.250 [2.042–2.416] |

Every mixed point pass issued 32,582 value-log requests for 17,138,132 logical bytes. The corresponding all-inline count was zero. At 4,096 B per index load, the ordered repeat went from 183,042,048 to 6,062,080 logical index bytes, or 2,793.00 to 92.50 B/Get. These totals describe application requests and bytes, with device I/O outside the probe. The arms used identical fixture lengths totaling 337,305,536 B sequential mixed, 2,968,629,184 B shuffled mixed, and 94,965,760 B all inline. The freshly populated original fixtures had the same ordered index and log lengths.

| Reopened fixture | Live heap above initial after repeat, MiB, stock → larger | Peak RSS through scans and final point pass, MiB, stock → larger | Intervening Scan1000, µs/scan, stock → larger |
|---|---:|---:|---:|
| Sequential mixed | 16.37 [16.36–16.37] → 65.48 [65.48–65.48] | 169.98 [163.08–170.09] → 237.94 [237.92–238.02] | 321.84 [321.55–356.70] → 386.07 [309.85–388.98] |
| Shuffled mixed | 16.37 [16.37–16.37] → 49.32 [49.32–49.32] | 163.34 [163.16–165.97] → 215.52 [215.50–215.55] | 374.94 [368.86–383.82] → 383.39 [364.21–474.70] |
| All inline | 16.37 [16.37–16.38] → 65.48 [65.48–65.48] | 164.36 [162.67–164.77] → 188.53 [188.53–188.78] | 61.39 [60.61–63.49] → 51.60 [49.59–52.01] |

With the store and dataset kept reachable, the live heap measurement compares post-GC heap before points and after the immediate repeat. The early, point-only RSS can fall as transient allocation churn drops. The larger mixed-fixture cache retains enough heap to increase process RSS in the combined workload even when scans leave the repeated point working set mostly resident. The ordered Scan1000 median took 20.0% longer in that short sequence, with overlapping observed ranges. Each full cache holds 16 or 64 MiB of page bodies per generation before bookkeeping and pages held by readers outside the cache. Multiple stores or pinned generations can multiply that cost. The control covers three million-key layouts, including the inline tree with 22,222 reachable leaves, and a reopen with an empty application cache. Physical cold-cache, larger-than-memory and concurrent reader/writer performance were outside these serial measurements.

## Decision and validation

The first-pass lower bound rules out reaching 700 B/Get by tuning eviction or simplifying cache metadata under the current per-load allocation model. The larger cache achieves the goal after a repeat by retaining most of the working set, with a substantial per-generation and mixed-workload memory cost. Reusing a mutable pooled page would require proving which cache, tree or iterator readers can still hold page-backed bytes. A bounded change to bucket bookkeeping could remove several small objects per miss, but it leaves most allocation bytes and positioned reads. The capacity change remained a scratch control. The legacy paired gate remains the production comparator for both engines and the write workloads.

KURA-R05 should remeasure the same first and repeated traces after the mapped value path is evaluated. Start with the per-level index request counts here. Compare any mapped candidate with the existing cache on the just-populated and reopened paths, including an above-capacity working set and concurrent reader/writer and pinned-generation runs. Measure Go heap, RSS and mapped footprint across retained generations, account for fault behavior, and validate committed page bounds, file lifetime, structural checks and caller-owned results before considering cache replacement. The immediate next task remains KURA-R03b's separate checksum experiment. [Audit prerequisites](kura-audit-01.md#recovery-format-and-compaction)

The unchanged Darwin tree passed `go test -count=1 ./...`, `go test -count=1 -race ./...`, `go vet ./...`, and `go test -count=1 -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt ./...`. A clean replay passed for both controls across the original Point benchmark and all three fixtures. It reproduced the first-pass index loads and the warm Get profile totals. Native Linux and power-loss behavior were outside this allocation diagnostic.

## Reproduction

The local scratch root is `/private/tmp/kura-r03a.XzRoIG`. Its `run/` contains `original-*.log`, `reopen-*.log`, `trace-*.log`, the before/after `profile-*.pprof` snapshots and derived text profiles, `summary.txt`, and validation logs. The `repro/` directory contains the probe sources, fixture verifier, build and run scripts, summary script and SHA-256 manifest. The clean replay logs are under `/private/tmp/kura-r03a-replay.Fjsl2q/replay/run`. Replay requires a new scratch directory on APFS and the existing fixture root from R04.

```sh
(cd "$bundle" && shasum -a 256 -c SHA256SUMS)
"$bundle/reproduce.sh" "$repo" "$new_scratch" /private/tmp/kura-r04.vDgOzT/fixtures
```

The original point command used for both isolated binaries is:

```sh
"$binary" -test.run '^$' -test.bench '^BenchmarkStoreMillion$/^Read$/^Point$' \
  -test.benchtime=1x -test.benchmem
```

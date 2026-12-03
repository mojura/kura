# KURA-R04 · Materialize small external values directly

**Diagnostic-only.** Reading a complete small record into the allocation that backs the returned value saved 29.5 ns per isolated 526 B read. In the verified public workload, ordered Scan100 and Scan1000 throughput fell 9.3% and 6.6%. The header also pushed several supported payload lengths into larger allocation classes, adding up to 64 B per held result in the cases measured. Keep stack staging and the payload-sized allocation.

## Experiment

The immediate parent is `698194dc9c85495a3f8bec5bbc053baf7dfc4e24`, the verified PR #23 tip. Both arms used fresh archives of that revision. The direct arm applied only the scratch value-log patch with SHA-256 `47e8a27d2130b039b9f7497a3b11a11c19534060c5d19707411e42802b84f1a6`. Measurements ran December 2, 2026 on Apple M3, macOS 26.5.2/APFS and Go 1.27.2 darwin/arm64.

For complete records up to 1 KiB, the parent reads into fixed stack scratch, checks the lengths, allocates the key and value payload, and copies it out. It computes IEEE CRC32 in two calls over the six length bytes and the payload. The prototype reads the same bytes into one heap allocation, checks the lengths and errors in the same order, checks the CRC over the contiguous lengths and payload, verifies the key, and returns the value suffix with exact length and capacity. The returned slice retains the backing allocation, including the 10-byte record header. Public scan keys keep their existing independent allocation. Larger records still use a header read and a separately allocated payload read. The outer extent and reference checks are shared with the parent. [Value-log reader](../../internal/valuelog/log.go) · [Original single-read change](kura-03.md)

A 526 B record and its 516 B payload both use the 576 B allocation class here. KURA-03 had previously observed allocation increases at other lengths. R04 compares the effect in whole public workloads and measures the actual heap retained behind near-boundary values. R01 timed 426.7 ns for a full 526 B positioned read and 329.7 ns for transport in independent probes. At 500 external results per Scan1000, a 40–50 ns per-record saving would conditionally remove 20–25 µs and improve throughput by 8–10% versus R03's 271 µs ordered scan, assuming everything else stayed fixed. The 29.5 ns observed in R04's isolated read would imply 14.8 µs and 5.6% against the fresh 279 µs parent median under the same assumption. The public results went in the opposite direction. [R01 cost probes](kura-r01.md#cost-io-and-memory) · [R03 public scans](kura-r03.md#public-workload)

## Verified public reads

Three serial matched process pairs per layout reversed arm order for the middle pair. Each pair used the same APFS-cloned, fully verified R03 fixture. Before each pair, the driver checked the file lengths and SHA-256 hashes and primed the OS cache by reading both files. Each process reopened the fixture and checked its recovered generation, root and file lengths. A preliminary pass warmed the seeded queries. The measured pass verified 65,536 Gets and 2,048 complete scans per width, covering eight repetitions of the 256 original windows. Scan timing includes verification of returned keys, values, ordering, count and exhaustion. Short-run times are median [minimum–maximum]. [R03 fixture provenance](kura-r03.md#experiment) · [Original million-key workload](../../README.md#million-key-benchmarks)

| Fixture | Width | Parent µs/scan | Direct µs/scan | Parent → direct scans/s | Change |
|---|---:|---:|---:|---:|---:|
| Sequential mixed | 100 | 28.10 [27.69–28.63] | 30.99 [30.32–31.10] | 35,591 → 32,272 | −9.3% |
| Sequential mixed | 1,000 | 279.03 [272.97–286.90] | 298.77 [294.84–340.02] | 3,584 → 3,347 | −6.6% |
| Shuffled mixed | 100 | 35.06 [34.85–35.74] | 37.03 [35.61–37.14] | 28,526 → 27,002 | −5.3% |
| Shuffled mixed | 1,000 | 338.75 [330.19–343.78] | 339.20 [338.59–347.49] | 2,952 → 2,948 | −0.1% |
| All inline | 100 | 6.61 [6.57–6.72] | 6.40 [6.30–6.46] | 151,274 → 156,309 | +3.3% |
| All inline | 1,000 | 59.12 [58.12–59.35] | 58.14 [58.05–65.30] | 16,916 → 17,201 | +1.7% |

The direct arm was slower in every ordered pair at both scan widths. The all-inline fixture exercises the same public harness without using the modified reader.

| Fixture | Parent Get p50 µs | Direct Get p50 µs | Parent Get p99 µs | Direct Get p99 µs |
|---|---:|---:|---:|---:|
| Sequential mixed | 1.500 [1.500–1.500] | 1.542 [1.500–1.583] | 3.833 [3.750–4.167] | 4.333 [3.709–4.875] |
| Shuffled mixed | 1.417 [1.416–1.417] | 1.417 [1.417–1.458] | 3.666 [3.459–4.958] | 3.959 [3.459–4.000] |
| All inline | 1.375 [1.375–1.375] | 1.375 [1.334–1.417] | 3.166 [3.083–3.708] | 4.125 [3.041–4.542] |

The point p99 moved substantially even in the all-inline control. The mixed early-exit p99 ranges also overlapped. On the ordered fixture the median through the first result was 3.292 → 3.250 µs and through the third result 6.584 → 6.500 µs. Those prefixes issued the same one and two value-log requests in both readers. The prefix timings came after the complete workload in the same processes.

## Allocation, memory and I/O

The isolated warm benchmark reread one record per case and verified the value. Timings show three alternating pairs of 150 ms benchmark runs. Every case allocated one object per read. The held-value probe kept 8,192 independently owned results reachable through GC, checked exact slice length and capacity, and confirmed mutation of one result left its neighbor intact. Heap deltas below are rounded to the nearest byte per live result.

| Key + value B | Record B | Parent ns/read | Direct ns/read | Parent → direct allocated B/read | Parent → direct held B/value |
|---|---:|---:|---:|---:|---:|
| 0 + 65 | 75 | 383.9 [375.7–387.0] | 359.1 [349.6–362.5] | 80 → 80 | — |
| 4 + 76 | 90 | 381.5 [372.7–384.0] | 357.2 [353.5–363.5] | 80 → 96 | 80 → 96 |
| 8 + 248 | 266 | 405.4 [403.1–409.9] | 379.5 [378.3–380.7] | 256 → 288 | 256 → 288 |
| 4 + 508 | 522 | 447.1 [446.0–452.1] | 420.3 [420.1–426.6] | 512 → 576 | 512 → 576 |
| 4 + 512 | 526 | 452.4 [448.3–455.7] | 422.9 [422.3–423.8] | 576 → 576 | 576 → 576 |
| 16 + 998 | 1,024 | 536.5 [529.8–537.5] | 501.0 [498.8–501.2] | 1,024 → 1,024 | 1,024 → 1,024 |
| 16 + 999 | 1,025 | 813.4 [804.0–813.9] | 809.5 [805.4–810.4] | 1,024 → 1,024 | 1,024 → 1,024 |

Normalized public allocation medians match at the precision below. In both ordered arms Get used 3,184.44 B and 4.7815 allocations per call. Scan100 and Scan1000 used 401.83 and 367.67 B per key with 2.1876 and 2.0848 allocations. The corresponding shuffled numbers were 2,704.38 B and 4.1452 allocations per Get, 376.54 B and 2.1536 per Scan100 key, and 346.06 B and 2.0560 per Scan1000 key. Peak process RSS through the ordered public workload was 164.14 [163.48–164.14] → 163.30 [163.13–163.92] MiB. Holding 4,096 ordered iterators after the third result added 3,859 B per iterator in both arms. The homogeneous mixed fixture uses an allocation class that holds the full external record without increasing the allocation size. The boundary cases above show the cost for other supported value sizes.

Separate instrumentation recorded the same application-level requests and bytes in both arms. Each healthy mixed Scan100 used 50 log requests and 26,300 B. Scan1000 used 500 requests and 263,000 B. The ordered workload used 0.681 index reads per Get, 0.02113 per Scan100 key and 0.01400 per Scan1000 key. Shuffled used 0.56761, 0.01516 and 0.00889 respectively. Both arms read identical fixture file lengths totaling 337,305,536 B ordered, 2,968,629,184 B shuffled and 94,965,760 B all-inline. These counts describe logical requests, with kernel retries and device I/O outside the measurement. The diagnostic ended before rerunning the durable writes or the bbolt gate harness.

## Residual point cost and read gate

A separate stock binary classified each verified Get by whether its actual calls included an index page load and an external value read. Three fresh processes per layout warmed then repeated the same 65,536 seeded keys with no intervening scans. Each miss required exactly one 4 KiB positioned page read. Ordered missed on 44,688 Gets (68.2%) and shuffled on 37,230 (56.8%). Earlier R00 and Round 1 profiles also placed positioned index reads ahead of value-log reads for points. The sequences used for the standalone cost groups and instrumented full workload have different warm-up and cache contents. [R00 profiles](kura-r00.md#read-costs) · [Round 1 point stages](kura-06.md#attribution)

| Index path and result | Sequential Gets | Sequential p50 / p99 µs | Shuffled Gets | Shuffled p50 / p99 µs |
|---|---:|---:|---:|---:|
| Hit, inline | 10,455 | 0.666 / 1.334 | 14,170 | 0.625 / 1.125 |
| Miss, inline | 22,499 | 1.458 / 4.208 | 18,784 | 1.417 / 3.709 |
| Hit, external | 10,393 | 1.333 / 2.750 | 14,136 | 1.333 / 2.084 |
| Miss, external | 22,189 | 2.125 / 5.500 | 18,446 | 2.125 / 4.792 |

These are observed medians of the subgroup percentiles. On the ordered fixture, inline hit and miss p99 ranges were 1.209–1.500 and 4.042–4.541 µs, and external hit and miss ranges were 2.292–2.834 and 5.416–5.792 µs. Differences between groups include index I/O, allocation, insertion and different page accesses. They do not isolate a removable latency component. KURA-05 independently measured 695.7 ns per warm disk-only 4 KiB load on its oversized fixture. At the observed ordered miss rate this gives a conditional mean of about 0.47 µs per Get and 9.7 µs per ordered Scan1000 if that cost transferred. The 4 KiB page bodies account for about 2,790 B of the 3,184 B allocated per ordered Get. [KURA-05 disk-only control](kura-05.md#focused-page-diagnostics)

The read gate still calls for ordered scans at approximately 94,443 and 9,316 scans/s and point p99 at or below 3.178 µs against the paired R00 reference. The current evidence favors a design checkpoint before another production experiment. A scan design would need to remove a substantial fraction of positioned value-log reads across layouts while preserving bounded memory, fault handling and early-close behavior. Point tails warrant a separate design for the remaining positioned index misses. Existing miss code loads directly into the immutable cache page, and the prior cache and branch-decode changes leave little evidence for a local copy or decode improvement at gate scale. [Round 2 gates](ROUND2.md#phase-gates) · [R01 mapping tradeoffs](kura-r01.md#production-design-decision) · [R03 early-exit cost](kura-r03.md#early-exit-and-memory)

## Validation and replay

`go test -count=1 ./...` passed on the archived parent and direct arms. The direct arm also passed `go test -count=1 -race ./...`, `go vet ./...`, and Linux arm64 and amd64 test cross-compilation with `go test -exec /usr/bin/true ./...`. Existing coverage exercises short header and payload errors, header mismatch precedence, wrong keys, CRC corruption, range bounds, concurrent append, committed batch extent, recovery, compaction and pinned readers. The held-value probe passed and source files were formatted. Native Linux execution, cold-cache conditions and a new crash injection suite were outside this diagnostic.

The local scratch root is `/private/tmp/kura-r04.vDgOzT`. Its `run/` directory contains raw process logs, individual observations and spreads in `summary.tsv`, fixture manifests, hashes and validation logs. Its `repro/` directory contains the source patch, fixture builder, measurement and guardrail drivers, and their `SHA256SUMS`. A clean replay reapplied the same patch and passed the verified ordered public workload. Pass the existing fixture directory as the third argument to reuse its files, or omit it to rebuild and verify the three fixtures from the pinned parent.

```sh
(cd "$bundle" && shasum -a 256 -c SHA256SUMS)
"$bundle/reproduce.sh" "$repo" "$scratch" "$fixtures"
"$scratch/repro/measure.sh" "$scratch"
"$scratch/repro/guardrails.sh" "$scratch"
"$scratch/repro/validate.sh" "$scratch"
python3 "$scratch/repro/summarize.py" "$scratch/run"
```

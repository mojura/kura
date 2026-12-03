# KURA-R03 · Exact-adjacent value-log reads

**Diagnostic-only.** Exact-adjacent reads raised verified ordered Scan100 and Scan1000 throughput by 29% and 33%. The smallest tested staging buffer increased retained heap by 617 B per open ordered iterator. Stopping just after pairing began requested 49% more value-log bytes and raised p99 by 19% in a dedicated early-exit workload. Keep one positioned read per small external result.

## Experiment

The exact parent was `53ce6b9b8da03fcc02070624c1f417c72085df7e` on `perf/kura-r02-inline-policy` (PR #22). Measurements ran December 2, 2026 on Apple M3, macOS 26.5.2/APFS and Go 1.27.2 darwin/arm64. Each arm was built from an archived parent in scratch. The stock arm used the unmodified reader. The shared million-key fixtures were APFS clones of the fully verified R01 fixtures. Changes between the R01 fixture writer and this parent were documentation only. The mixed layouts used alternating 32 and 512 B values and deterministic durable batches of up to 4,096. The overwritten fixture replaced a seeded quarter of its keys. The all-inline control used 32 B values. Both fixture files were read and SHA-256 checked before each matched group. Every process checked the recovered generation, root, and file lengths. [R01 fixtures](kura-r01.md#paired-public-results) · [Original benchmark](../../README.md#million-key-benchmarks)

The prototype considers a pair only after consecutive external references in scan order prove forward adjacency. The first external result uses the ordinary read. Lookahead stays within the current leaf, through at most one inline cell, and respects the exclusive upper bound. Each record is at most 1 KiB and the two extents must touch and fit in the log. Both references come from the pinned snapshot. A full combined read validates and copies the current value and stages the second record's raw bytes for validation on its own `Next`. Failure of the combined read falls back to the individual read for the current result. The cursor still reports a later cell error on the call that reaches it. Closing or exhausting the iterator releases its saved bytes and generation. [Iterator](../../iterator.go) · [Cursor](../../internal/tree/cursor.go) · [Value log](../../internal/valuelog/log.go)

The first prototype lazily allocated a fixed 1 KiB buffer. A separate arm disabled pairing for the rest of a scan if it encountered a discontinuity before staging its first pair. The final arm used the same pairing decisions as the first prototype and a lazily sized reusable buffer capped at 1 KiB.

## Public workload

Each process reopened one fixture, warmed the seeded queries in an initial pass, and then verified 65,536 public Gets plus eight repetitions of the 256 public scan windows per width. Scans checked every key and value, order, count, and exhaustion. Three serial matched groups used fresh processes and reversed arm order for the middle pair. Times are median [minimum–maximum] in µs per verified scan. The throughput change uses the inverse of median scan time.

| Fixture | Width | Stock | Final buffer | Throughput change |
|---|---:|---:|---:|---:|
| Sequential mixed | 100 | 28.36 [28.11–30.84] | 22.01 [21.25–22.07] | +28.9% |
| Sequential mixed | 1,000 | 270.83 [267.91–274.70] | 203.56 [201.58–209.15] | +33.1% |
| Shuffled mixed | 100 | 34.12 [33.57–34.38] | 34.71 [34.52–36.22] | −1.7% |
| Shuffled mixed | 1,000 | 328.73 [325.00–337.97] | 331.11 [325.82–335.47] | −0.7% |
| All-inline | 100 | 6.52 [6.50–6.64] | 6.75 [6.60–8.21] | −3.4% |
| All-inline | 1,000 | 59.47 [59.01–59.61] | 58.33 [58.29–58.85] | +2.0% |

The initial fixed-buffer screen showed 6.4% higher shuffled Scan1000 median latency. The three-arm recheck measured 330.80 µs stock, 332.44 µs fixed, and 334.47 µs gated. On the overwritten fixture the same arms took 304.31, 278.81, and 293.22 µs. The gate reduced the overwritten Scan1000 throughput benefit from 9.1% to 3.8% and cut the number of reads saved from 118 to 45 per scan. KURA-04 previously measured almost complete adjacency after compaction. The sequential and overwritten gains were measured before compaction. [KURA-04 layouts](kura-04.md#layout-and-read-counts)

The point control showed sequential p50 of 1.500 µs in both final arms and p99 of 3.959 µs [3.375–4.000] stock versus 3.667 µs [3.584–3.667] with pairing. Shuffled p50 was 1.416 versus 1.417 µs and p99 was 3.333 µs [3.292–3.458] versus 3.500 µs [3.333–3.541]. Each arm's public point path used the stock value-log reader.

## Reads and attainable speedup

Separate untimed counters recorded actual Go `ReadAt` requests and bytes requested. Index reads count 4,096 B page loads on cache misses. These counts exclude filesystem retries, device I/O and open-time metadata reads. Each full scan count covers the 256 seeded windows after one warm pass.

| Fixture and scan width | Stock → final log requests/key | Log B/key, both arms | Index reads/key, both arms |
|---|---:|---:|---:|
| Sequential 100 | 0.50000 → 0.26375 | 263 | 0.02113 |
| Sequential 1,000 | 0.50000 → 0.25907 | 263 | 0.01400 |
| Shuffled 100 | 0.50000 → 0.50000 | 263 | 0.01516 |
| Shuffled 1,000 | 0.50000 → 0.50000 | 263 | 0.00889 |
| Overwritten 100 | 0.50000 → 0.38309 | 263 | 0.02113 |
| Overwritten 1,000 | 0.50000 → 0.38174 | 263 | 0.01400 |
| All-inline 100 | 0 | 0 | 0.02715 |
| All-inline 1,000 | 0 | 0 | 0.01910 |

Ordered Scan1000 used 66,321 versus 128,000 log requests across the 256 scans, or 241 fewer per scan. Shuffled Scan1000 saved one request across all 256 scans. KURA-04 measured a 311.4 ns transport saving for a warm 526 B record pair. Applying that to the observed ordered pair counts gives conditional savings of 7.36 µs per Scan100 and 75.0 µs per Scan1000. With all other costs fixed, Amdahl's law gives about 1.35× and 1.38× throughput from the stock medians. The actual results were 1.29× and 1.33×, or 45,438 and 4,913 scans/s. The Round 2 gates require about 94,443 and 9,316 scans/s. Even KURA-04's ideal 4 KiB grouping of 428 fewer requests per ordered Scan1000 gives about 1.97× under the same per-request transport assumption. That last number projects a larger read from a two-record microbenchmark. [KURA-04 transport](kura-04.md#bounded-batching-assessment) · [Round 2 gates](ROUND2.md#phase-gates)

## Early exit and memory

The dedicated early-only runs opened the same 1,000-key bounds, consumed and verified the first one or three keys, and closed the iterator. Each mixed range started at an external record. The measured latency began at `Scan` and ended when the requested `Next` returned. Each process warmed then measured 8,192 visits per prefix. The counter runs recorded the same prefixes in the full public workload. Their byte counts describe logical application requests.

| Fixture | Prefix | Stock → final p50 µs | Stock → final p99 µs | Log requests/visit | Stock → final log B/visit |
|---|---:|---:|---:|---:|---:|
| Sequential | 1 | 0.708 → 0.667 | 2.041 [2.000–2.083] → 1.916 [1.875–2.042] | 1 | 526 → 526 |
| Sequential | 3 | 1.167 → 1.292 | 2.667 [2.583–2.708] → 3.167 [3.084–3.292] | 2 | 1,052 → 1,572 |
| Shuffled | 1 | 0.708 → 0.667 | 2.083 [2.042–2.125] → 2.000 [1.958–2.042] | 1 | 526 → 526 |
| Shuffled | 3 | 1.209 → 1.250 | 2.708 [2.667–2.750] → 2.667 [2.625–2.709] | 2 | 1,052 → 1,052 |

The ordered third result triggers pairing when the next external cell is eligible. The value-log request count stays flat for that prefix, but the request includes a future record. In all three dedicated ordered pairs, third-result p99 rose 18.7–21.6%. A caller can end any public scan immediately after that result, including when the declared bound is distant.

Ordered Scan100 allocated 401.83 B and 2.188 allocations per returned key stock versus 408.07 B and 2.198 with the final buffer. Scan1000 moved from 367.67 B and 2.085 allocations to 368.30 B and 2.086. Holding 4,096 iterators open immediately after the first three results, with the dataset and store kept alive through the before/open/closed GC measurements, raised incremental ordered heap from 3,859 to 4,476 B per iterator. The fixed buffer had raised it from 3,858 to 5,013 B in the recheck. The final buffer added about 47 B per live iterator with shuffled data and 49 B with all-inline data. Ordered peak process RSS through the public workload was 163.4 MiB [163.2–164.3] versus 163.6 MiB [163.4–164.3]. The heap probe isolates retained Go objects more directly than RSS. The initial before/open heap difference was discarded because compiler liveness released fixture data during the measurement. The corrected probe explicitly kept those inputs alive.

The experiment used identical fixture files within each comparison. The ordered index plus log totaled 337,305,536 B and the shuffled pair totaled 2,968,629,184 B. The early-exit regression and additional retained heap ended the evaluation before the full durable-write comparison.

## Residual opportunity

On the stock ordered fixture, points incurred 44,630 index page reads per 65,536 Gets (0.681 per Get), versus 0.021 and 0.014 per returned key on the two scan widths. Those point page bodies account for approximately 2,789 B/Get of the 3,184 B/Get allocated in this warmed loop. Applying R01's 330 ns warm small-record transport cost gives an illustrative 0.225 µs per Get of index request time and 4.6 µs per Scan1000. The previous filtered profiles also ranked index reads higher for points than scans. The remaining point opportunity is to measure 4 KiB page load cost directly, attribute miss latency by percentile and separate page load, allocation and cache insertion. [R01 I/O stages](kura-r01.md) · [R00 profiles](kura-r00.md#read-costs) · [Page read](../../internal/disk/file.go) · [Cache read](../../internal/cache/cache.go)

## Validation and replay

`go test -count=1 ./...` passed on Darwin for the archived stock reader and all three prototypes. The sized prototype passed `go test -count=1 -race ./...`, `go vet ./...`, and focused tests for current and later checksum failures, later short headers and payloads, exclusive bounds, owned outputs, and a staged record with a generation pinned across append, compaction and store close. Scratch Go files were formatted. A clean replay applied the patches, passed the sized ordered public workload, and rebuilt a verified ordered fixture with the same root, lengths and file hashes. Native Linux execution and cold-cache measurement were outside this diagnostic.

The local scratch root is `/private/tmp/kura-r03.4HEuwgLi`. Its `run/` directory holds raw runs, count traces, fixture manifests with hashes, binary hashes and validation logs. Its `repro/` directory holds the patches, fixture builder, driver versions, counters, tests and their `SHA256SUMS`. The first setup command can reuse the cloned fixtures as a third argument. Omit it to rebuild and verify all four with the archived reader.

```sh
(cd "$bundle" && shasum -a 256 -c SHA256SUMS)
"$bundle/reproduce.sh" "$repo" "$scratch" "$fixtures"
"$scratch/repro/measure.sh" "$scratch" '' 3
"$scratch/repro/install-driver.sh" "$scratch" recheck
"$scratch/repro/recheck.sh" "$scratch"
"$scratch/repro/install-driver.sh" "$scratch" confirm
"$scratch/repro/confirm.sh" "$scratch"
"$scratch/repro/trace-final.sh" "$scratch"
"$scratch/repro/validate.sh" "$scratch"
```

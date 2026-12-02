# KURA-R02 — Inline threshold and page geometry

**Outcome · Diagnostic only.** Keep the 64-byte default and 4 KiB pages. On the varied million-key workload, 128 bytes delivered 11–12% more Scan1000 throughput, and 512 bytes delivered 32–35% more. Both increased shuffled pre-compaction storage and reduced durable shuffled write throughput. The 512-byte cutoff also raised median point p99 by 19–23%. Existing readers fail when they reach a new-format cell, so any higher cutoff would require a format and rollout decision.

## Method

The stock source was published main at `b6d7cfd9f1a4fb28d5e307eaa71eb48fbd7b3565`, the merge of R01 and descendant of the R00 merge. All 108 tracked blobs in the stock archive matched that revision. Its tree `8ba7c4807c60aaa2eddb2f532743c861e047cf44` matches R01’s final head `47880b8f900fe2621866986c95c44c9e5f310b63`. Both arms used positioned reads, the default durable writer, and the common scratch driver. The original million-key and bbolt benchmarks were preserved. An initial probe omitted extended-cell checksums and was excluded. Both reported prototypes validate the same CRC and produce byte-identical files. Measurements ran December 2, 2026, on Apple M3 (Mac15,13, 24 GiB), local APFS, macOS 26.5.2 (25F84), and Go 1.27.2 darwin/arm64.

Each fresh database held 16,384 or one million four-byte keys. Seed 1141 selects uniformly among 33 synthetic value sizes and 64 deterministic byte patterns per size. Sizes cover 8–4,096 B, including each cutoff and its immediate neighbors. The million-key fixture contains 552.13 MB of keys and values, with 12.2% of values above 1,024 B. Seed 1 determines shuffled insertion and the repeated read query streams. Both layouts submit up to 4,096 mutations per durable request. Each read stage verifies the entire committed store, warms 8,192 point queries and 32 scans per width, then runs 65,536 timed public Gets and 256 public scans per width. The Get percentiles time the owned result with value verification immediately afterward. Timed scans consume and check every key and value. The OS cache stays warm.

The serial screen ran one observation for each combination of size, layout and arm, including stock and a prototype capped at 64. This version calculated the CRC by updating it over separate slices. Escape analysis showed that its two-byte key-length buffer allocated once per extended cell. Its extra confirmation runs and single ordered historical control are in the split-CRC series. The final prototype checksums the contiguous encoded cell, removing that allocation. The contiguous-CRC confirmation ran three fresh observations per million-key layout for stock, 128 and 512, moving stock to the end in the second repetition. Every varied run measured the populated store and the same store after compaction. Tables identify single observations and medians with min–max spreads.

## Warm public workloads

The single-observation million-key split-CRC screen reports **ordered / shuffled**, with times in µs and file lengths in decimal MB. Pre-compaction storage includes both index and log.

| Cutoff (B) | Durable kwrites/s | Get p50 | Get p99 | Scan100 | Scan1000 | Pre-compaction MB |
|---:|---:|---:|---:|---:|---:|---:|
| Stock 64 | 222 / 103 | 1.88 / 1.79 | 4.21 / 4.12 | 54 / 71 | 534 / 636 | 616 / 3,098 |
| 128 | 218 / 92 | 1.92 / 1.83 | 4.42 / 4.33 | 50 / 64 | 487 / 577 | 631 / 3,519 |
| 256 | 221 / 90 | 1.79 / 1.79 | 4.58 / 4.79 | 45 / 57 | 448 / 527 | 661 / 3,937 |
| 512 | 223 / 89 | 1.67 / 1.67 | 4.71 / 4.92 | 42 / 52 | 419 / 489 | 723 / 4,350 |
| 1,024 | 222 / 82 | 1.71 / 1.79 | 5.04 / 6.21 | 40 / 43 | 403 / 435 | 835 / 4,814 |

The 64-byte prototype matched fresh stock file lengths and measured index geometry, cache misses and logical log I/O in every varied layout and size. Its million-key Scan1000 times were 530 / 637 µs and point p99 was 4.21 / 4.62 µs. At 16,384 keys, populated Scan1000 was 511 / 507 µs stock, 322 / 334 µs at 512, and 258 / 248 µs at 1,024. Small stores had at most 2,223 live leaf pages and fewer than 0.002 misses per point lookup after warm-up. The separate cache probe recorded zero small-case Scan1000 misses. Small-case point p99 varied by layout and observation.

Three fresh observations per row using the contiguous-CRC prototype confirmed the following populated results. Times are in µs.

| Layout | Cutoff (B) | Durable kwrites/s | Get p50 | Get p99 | Scan100 | Scan1000 |
|---|---:|---:|---:|---:|---:|---:|
| Ordered | Stock 64 | 222.3 [219.8–226.2] | 1.88 [1.88–1.92] | 4.54 [4.33–4.79] | 57.2 [55.1–58.5] | 553.7 [540.7–559.8] |
| Ordered | 128 | 224.1 [202.0–226.0] | 1.92 [1.88–1.92] | 4.54 [4.42–4.71] | 50.6 [48.9–53.4] | 496.3 [494.1–502.1] |
| Ordered | 512 | 231.3 [227.8–231.5] | 1.71 [1.67–1.88] | 5.58 [5.29–7.04] | 42.1 [41.3–42.6] | 419.2 [413.3–421.8] |
| Shuffled | Stock 64 | 101.6 [101.1–101.6] | 1.79 [1.75–1.83] | 4.04 [3.96–4.25] | 73.0 [68.5–75.1] | 638.5 [617.3–639.4] |
| Shuffled | 128 | 93.6 [91.9–94.2] | 1.88 [1.83–1.88] | 4.54 [4.29–4.83] | 64.9 [64.4–75.2] | 574.2 [572.4–587.2] |
| Shuffled | 512 | 92.7 [89.5–93.0] | 1.71 [1.67–1.71] | 4.79 [4.75–5.83] | 50.5 [49.4–51.6] | 472.7 [470.6–481.6] |

After compaction, the three-run medians retained the scan gains. File lengths were identical across input layouts and runs at each cutoff. Point times and scan times are in µs. The TSV includes the compacted point and Scan100 spreads.

| Cutoff (B) | Compaction s, ordered / shuffled | Compacted index + log MB | Compacted Get p50 / p99, ordered · shuffled | Compacted Scan100, ordered / shuffled | Compacted Scan1000, ordered / shuffled |
|---:|---:|---:|---:|---:|---:|
| Stock 64 | 2.02 [1.99–2.05] / 2.12 [2.10–2.17] | 29.81 + 553.73 | 1.46 / 3.75 · 1.46 / 3.75 | 56.8 / 56.5 | 552.0 [538.2–559.0] / 553.9 [553.8–554.5] |
| 128 | 1.79 [1.68–1.81] / 1.80 [1.77–2.31] | 48.81 + 531.59 | 1.62 / 4.08 · 1.67 / 4.71 | 50.3 / 51.1 | 487.4 [478.0–494.6] / 496.7 [494.5–504.1] |
| 512 | 1.17 [1.17–1.18] / 1.28 [1.26–1.66] | 163.59 + 415.86 | 1.54 / 4.67 · 1.62 / 4.75 | 40.0 / 40.6 | 388.4 [385.4–391.3] / 394.2 [388.6–395.7] |

The historical control carries over only the 32/512-byte size mix. It used the R02 harness and the split-CRC prototype and ran once per arm. At a 512-byte cutoff it moved all values inline. Scan1000 fell from 288 to 236 µs and durable ordered throughput rose from 205k to 306k writes/s. Get p99 rose from 3.62 to 3.96 µs, the footprint grew from 337 to 521 MB, and Scan1000 index misses increased from 14 to 123. This mix stopped writing to the value log entirely. The varied fixture still had external values above every cutoff.

## Why the tradeoffs change

An external result reads the 10-byte header, four-byte key and payload in one positioned request for value lengths through 1,010 B. Larger values use two requests. Measured tree references in the 256 Scan1000 windows account for 1,030 healthy-path log requests and 553 KB per stock scan. The 128 / 256 / 512 / 1,024 policies leave 848 / 665 / 484 / 243 requests and 531 / 491 / 415 / 266 KB per scan. The corresponding fixture inline hit rates are approximately 15%, 33%, 52%, 70% and 88%. At the approximately 330 ns warm transport cost in R01, the request savings in this mix are worth about 60 / 120 / 180 / 260 µs per Scan1000 if other costs stay fixed. Against the ordered stock screen time of 534 µs, that gives conditional speedups of 1.13× / 1.29× / 1.51× / 1.95×. Measured screen gains were 1.10× / 1.19× / 1.27× / 1.33×. The borrowed transport cost came from the 526-byte record stage. Call size, layout, cache misses, checksum and ownership costs can all change here. [R01 stage measurements](kura-r01.md) · [Positioned value reads](../../internal/valuelog/log.go)

| Cutoff (B) | Leaf keys, ordered / shuffled / compacted | Leaf byte occupancy %, ordered / shuffled / compacted | Tree depth, ordered / shuffled / compacted | Ordered point index misses/Get | Ordered Scan1000 index lookups / misses |
|---:|---:|---:|---:|---:|---:|
| Stock 64 | 69.7 / 95.9 / 138.2 | 50.4 / 69.2 / 99.6 | 3 / 3 / 3 | 0.70 | 17.5 / 11.1 |
| 128 | 43.1 / 58.7 / 84.4 | 50.7 / 68.9 / 99.0 | 4 / 3 / 3 | 0.81 | 27.5 / 20.2 |
| 256 | 25.0 / 33.5 / 47.9 | 51.2 / 68.8 / 98.1 | 4 / 4 / 3 | 0.89 | 44.4 / 37.4 |
| 512 | 13.6 / 17.8 / 25.2 | 52.2 / 68.4 / 96.3 | 4 / 4 / 3 | 0.95 | 78.0 / 70.6 |
| 1,024 | 7.3 / 9.1 / 12.5 | 54.3 / 67.2 / 92.8 | 4 / 4 / 4 | 0.98 | 141.4 / 134.6 |

The separate tree probe used the same 4,096-page SIEVE cache and queries, counting calls to its backing reader. Mean branch fanout remained near 103 in ordered trees, was 117–161 after shuffling, and was 197–204 after compaction. Leaf-byte occupancy stayed broadly similar for each insertion order, while keys per leaf fell as values grew. The hot single-leaf header/search/cell probe took 39 ns at stock and 49 ns at 512 in the split-CRC ordered screen. In the contiguous-CRC confirmation the medians were 40 and 40 ns. In the ordered Scan1000 at 512, estimated healthy-path index bytes rose from 46 to 289 KB while log bytes fell from 553 to 415 KB. The modeled log counts and observed cache misses describe application-level I/O. Kernel retries and physical I/O were outside the measurement.

Shuffled append-only index growth rose from 2,544 MB stock to 2,988 / 3,445 / 3,934 / 4,547 MB. The total pre-compaction logical footprint per input byte rose from 5.61× to 6.37× / 7.13× / 7.88× / 8.72×. Relative to live index pages, the same shuffled index held 59× at stock and 42× / 28× / 17× / 10× at higher thresholds. The lower ratio has a larger live-page denominator. Compaction dropped this page ratio to 1× and wrote 578–595 MB for each rebuilt database. It writes each surviving external record to the fresh log, so moving records inline reduces those appends. The scratch inline cells still require a checksum. During durable writes the batch flushes and syncs whenever it contains a new external record, then syncs index pages and the alternate superblock. Index and log write traffic here are logical file growth, excluding superblock rewrites and filesystem write amplification. [Commit and compaction](../../generation.go) · [Index commit](../../internal/disk/file.go)

The allocation table shows contiguous-CRC medians as **bytes / allocations** per mutation, Get, or returned scan key. Moving from split to contiguous CRC reduced ordered 512-byte Scan1000 allocations from 2.94 to 2.40 per key. The remaining increase over stock coincides with more index page loads. Shuffled metrics and each observation are in the TSV. Post-GC heap after full verification was about 75 MiB per populated million-key process, including the fixture and the 16 MiB bound on cached page bodies. Peak process RSS through populated public work ranged from 164–171 MiB ordered and 379–434 MiB shuffled in the final series. These peaks include setup, mutation buffers, verification and runtime memory. OS file-cache residency was outside the measurement.

| Cutoff (B) | Durable write | Get | Scan100 | Scan1000 |
|---:|---:|---:|---:|---:|
| Stock 64 | 447 / 0.021 | 3,568 / 4.88 | 710 / 2.14 | 676 / 2.07 |
| 128 | 642 / 0.027 | 4,043 / 5.49 | 736 / 2.18 | 712 / 2.12 |
| 512 | 1,797 / 0.061 | 4,604 / 6.23 | 922 / 2.44 | 917 / 2.40 |

## Policy, format and page size

- **128 is the smallest tested increase.** Ordered write throughput and median point p99 were close to stock. Shuffled writes fell 7.8%, pre-compaction shuffled bytes rose 14%, and shuffled median point p99 rose 12%. The compacted point p50 also worsened. The scan and compaction benefits would need to justify those costs and a format change.
- **512 is the scan-oriented candidate.** Point p50 improved before compaction, scan and compaction gains survived both insert orders, and shuffled storage grew 40%. Shuffled writes fell 8.7% and point p99 increased in both layouts. The ordered write median rose 4.0%. The split-CRC screen put 256 between 128 and 512 in scan throughput and file growth. Its 1,024-byte arm was fastest on scans, with a 55% shuffled storage increase and four levels even after compaction. Final contiguous-CRC timings cover only stock, 128 and 512.
- **The scratch encoding preserves the legacy cases.** The stock one-byte flag carries inline lengths or marks an external reference. The 64-byte constant also constrains log record validity and the public key limit. The prototype retains original bytes for values through 64 B and for external references, including the 65 B minimum log-record value. Reserved flag `0x81` introduces a two-byte little-endian length for values 65–1,024 B and a CRC32 over the encoded key length, key, flag, encoded value length and payload. The format includes a four-byte checksum trailer. Contiguous CRC covers the same bytes through a single checksum call on the encoded cell. The writer and shared decoder enforce the exact body size and half-page cell bound. The largest supported key remains 1,971 B, and large keys use a value-log reference when the extended cell would exceed the bound. The 64-byte prototype and stock emitted byte-identical index and value-log files in the interop fixture.
- **Upgraded files need a reader rollout plan.** The prototype reopened a stock fixture, preserved untouched external references through an update, and rewrote covered values inline during compaction. A pinned iterator read the previous generation. The 64-byte prototype reopened the upgraded database and returned owned values. Stock also opened it because metadata still used the legacy signature. It could read an unaffected entry, then rejected the extended cell in Get and Compact. An approved rollout would need an explicit format boundary before emitting these cells. [Cell format](../../internal/tree/cell.go) · [Metadata validation](../../internal/disk/metadata.go)
- **Page size stayed fixed.** The same constant controls superblock locations and recovery alignment, index I/O, split bounds and maximum public key size, cache bytes per entry, and the compaction buffer. The existing format has no page-size field. Changing one constant would alter several controls. A separate experiment would need explicit format handling and a matched cache-byte budget, public key limit and write-buffer budget. The measured tradeoffs already give a recommendation at the current page size. [Index pages](../../internal/disk/page.go) · [Tree builder](../../internal/tree/builder.go)

## Validation and reproduction

Stock and both checked prototypes passed `go test -count=1 ./...`, `go test -count=1 -race ./...` and `go vet ./...` on Darwin. Modified scratch Go files passed formatting. A clean bundle restart rebuilt both binaries from the pinned archive and passed targeted interop and byte comparison, including split-to-contiguous checksum byte parity. Targeted checks covered every threshold boundary, the max key and half-page split bound, legacy refs and invalid flags, truncated and oversized extended bodies, legacy external and extended inline checksum failures, key association, pinned snapshots across compaction, owned values, and the stock-reader behavior on upgraded data. Get, Scan, Put and Compact all rejected an extended inline payload bit flip. The experiment leaves the value-log validation and durability implementation intact. Linux execution, cold reads, pressure tests, and a fresh paired bbolt gate were outside this investigation.

The final reproducibility bundle is at /private/tmp/kura-r02.rpUbcH0p/run/repro. The split-CRC bundle is at /private/tmp/kura-r02.rpUbcH0p/run-crc-split/repro. Each contains the exact patch, driver, tests, scripts and SHA256SUMS. Their adjacent run directories hold original process logs, binary and raw hashes, validation logs and normalized observations. The TSV has 122 stage rows from the 44 split-CRC and 18 contiguous-CRC processes. The first unchecksummed probe remains in scratch under run-no-crc. [Normalized observations](kura-r02-observations.tsv)

Replay both variants serially with fresh scratch paths and writable Go caches. The split and contiguous source bundles each reconstruct the same pinned parent archive.

```sh
(cd "$split_bundle" && shasum -a 256 -c SHA256SUMS)
"$split_bundle/reproduce.sh" "$repo" "$split_scratch"
(
  cd "$split_scratch/run"
  ./validate.sh full
  ./measure.sh screen
  ./measure.sh repeat 128 512
  ./measure.sh historical
  python3 summarize.py > observations.tsv
)
(cd "$bundle" && shasum -a 256 -c SHA256SUMS)
"$bundle/reproduce.sh" "$repo" "$scratch"
(
  cd "$scratch/run"
  ./validate.sh full
  ./compare-encodings.sh "$split_scratch/run/prototype.test"
  ./measure.sh repeat 128 512
  python3 summarize.py > observations.tsv
  python3 merge-observations.py "$split_scratch/run/observations.tsv" observations.tsv > combined-observations.tsv
)
```

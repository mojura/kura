# Round 2 performance scoreboard

The pinned Round 2 start and current accepted production source both resolve to `20b92544c7fb3f51eef30e58f5af299ffbf2ba46`. The latest paired comparison measured the R04 tip, `27f1348c7fdf1e74a4102116a4b27897dd16df47`, on December 2, 2026 on Apple M3, macOS 26.5.2/APFS, Go 1.27.2 darwin/arm64, and bbolt v1.5.0. Both Round 2 series use medians [minimum–maximum] across three fresh processes. Ratios divide the latest Kura median by its paired bbolt median. The PoC figures are historical measurements from separate run conditions. [KURA-R00 report](kura-r00.md) · [KURA-R-GATE report](kura-r-gate.md)

| Metric | PoC Kura | PoC bbolt | R00 Kura | R00 paired bbolt | Read gate Kura | Read gate paired bbolt | Read gate Kura / bbolt |
|---|---:|---:|---:|---:|---:|---:|---:|
| Point p50 (µs) | 1.708 | 0.875 | 1.875 [1.834–1.916] | 1.292 [1.291–1.417] | 1.958 [1.792–1.959] | 1.375 [1.333–1.375] | 1.42× |
| Point p99 (µs) | 4.875 | 2.375 | 5.375 [4.917–5.792] | 2.542 [2.500–4.625] | 6.208 [4.542–6.375] | 2.958 [2.750–4.083] | 2.10× |
| Scan100/s | 20,816 | 165,996 | 34,555 [34,218–34,566] | 118,054 [117,042–118,208] | 34,564 [33,748–34,683] | 117,952 [116,232–118,213] | 29.3% |
| Scan1000/s | 2,078 | 15,400 | 3,578 [3,396–3,589] | 11,645 [11,485–12,644] | 3,623 [3,528–3,625] | 11,416 [11,408–11,508] | 31.7% |
| Ordered writes/s | 180,090 | 284,092 | 237,811 [235,579–240,512] | 289,193 [283,650–290,609] | 219,016 [217,860–223,712] | 283,685 [282,482–285,556] | 77.2% |
| Shuffled writes/s | 90,115 | 47,072 | 102,627 [100,900–102,772] | 51,295 [51,283–51,573] | 101,214 [97,126–102,093] | 50,883 [50,080–51,680] | 1.99× |
| Scan100 keys/s | — | — | 3,455,509 [3,421,792–3,456,579] | 11,805,390 [11,704,200–11,820,839] | 3,456,443 [3,374,767–3,468,267] | 11,795,197 [11,623,161–11,821,303] | 29.3% |
| Scan1000 keys/s | — | — | 3,578,055 [3,395,567–3,589,353] | 11,644,612 [11,484,563–12,643,719] | 3,622,530 [3,527,507–3,624,541] | 11,415,916 [11,408,051–11,508,074] | 31.7% |

At the read gate, Kura used 337,305,536 B ordered and 2,968,629,184 B shuffled before compaction. bbolt used 588,759,040 B and 496,877,568 B. These are the same file lengths as R00. The gate report also records normalized allocations and peak process memory. [KURA-R-GATE report](kura-r-gate.md) · [KURA-R00 guardrails](kura-r00.md#allocation-and-storage-guardrails)

## Phase gates

| Phase | Status after KURA-R03a |
|---|---|
| R0 · Baseline | Diagnostic-only. Baseline and hotspot measurements recorded. |
| R · Read | The legacy comparison missed all four thresholds. R03a confirmed the point allocation bottleneck and left the production cache unchanged. R03b follows. A new paired measurement is required for acceptance. |
| W · Durable writes | Write optimization remains gated on read acceptance. The measured sequential ratio is 77.2% and the shuffled advantage is 1.99×. |

Point medians need to fall 12.2% and 40.4% to reach the fresh paired ceilings of 1.719 and 3.698 µs. Individual paired p99 ratios ranged from 1.11× to 2.26×. The scans need 2.73× and 2.52× their current throughput, or about 94,362 and 9,133 scans/s. Ordered writes need 16.6% more throughput to reach the write phase's 90% ratio, about 255,317 writes/s. [KURA-R-GATE measurements](kura-r-gate.md)

## KURA-R01 diagnostic checkpoint

Three matched prototype pairs across each of six layouts found sequential mixed medians of 94,708 Scan100/s and 10,654 Scan1000/s, up 2.78× and 2.85× from the corresponding ReadAt arms. Peak process RSS increased by 231 MiB on that fixture, and point p99 varied. The prototype ran on verified disposable files under a different warm-up protocol. The maintainer chose to proceed to KURA-R02 with positioned reads. [KURA-R01 report](kura-r01.md) · [Raw observations](kura-r01-observations.txt)

## KURA-R02 diagnostic checkpoint

The checked inline threshold screen covered 64, 128, 256, 512 and 1,024 B. Three matched confirmation runs per insert layout used the final prototype and a varied million-key fixture. At 128 B, Scan1000 throughput rose 11–12%, shuffled writes fell 7.8%, and the pre-compaction shuffled footprint grew 14%. At 512 B, Scan1000 throughput rose 32–35%, shuffled writes fell 8.7%, and the footprint grew 40%. Larger inline cells require an encoding older readers reject on access. The production policy stays at 64 B and 4 KiB pages. The accepted production figures and paired bbolt results above come from R00. [KURA-R02 report](kura-r02.md) · [Normalized observations](kura-r02-observations.tsv)

## KURA-R03 diagnostic checkpoint

Exact-adjacency same-leaf pairing increased complete ordered Scan100 and Scan1000 throughput by 28.9% and 33.1% in the final short matched runs. In a dedicated early-close control, stopping after three results increased median p99 latency by 18.7%. Ordered iterators in the retention probe used an additional 617 B each. The production iterator keeps one positioned read per small external result. [KURA-R03 report](kura-r03.md)

## KURA-R04 diagnostic checkpoint

Reading a small external record directly into an owned allocation reduced isolated 526 B record latency from 452.4 to 422.9 ns. Complete ordered Scan100 and Scan1000 throughput fell 9.3% and 6.6%, and values near allocation boundaries retained more bytes. The instrumented point workload observed one 4 KiB index read for each leaf cache miss. Ordered external point p50 was 1.333 µs with an index hit and 2.125 µs with a miss in that probe. [KURA-R04 report](kura-r04.md)

## KURA-AUDIT-01 findings

R04's ordered miss trace accounts for 2,793 B/Get in index page allocations alone. A four-group check verified within-group reuse of edited pages and repeated descriptor allocation on missing-key deletes. Current recovery has an index page count, a physical value-log bound and a plain-text manifest. Versioned checksums, root-specific committed extents and safe retirement across close/reopen are prerequisites for production mapping. The audit adds no production performance measurement. [Audit and test gaps](kura-audit-01.md)

## KURA-R03a point allocation

The Get-filtered allocation profile attributed 87.6% of warm ordered allocation bytes to 4 KiB index pages. The stock trace missed 44,688 times on leaf pages. A 16,384-page sizing control cut the original post-population trace from 3,609.05 to 1,419.09 B/Get and the immediate replay after reopen from 3,188.25 to 398.02 B/Get. The larger cache held 49.11 MiB more live heap on the ordered repeat, and no cached page belonged to the new root immediately after population in either arm. The production cache and paired gate measurements stand. [KURA-R03a report](kura-r03a.md)

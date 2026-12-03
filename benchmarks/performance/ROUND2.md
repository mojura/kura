# Round 2 performance scoreboard

The pinned Round 2 start and current accepted production source both resolve to `20b92544c7fb3f51eef30e58f5af299ffbf2ba46`. KURA-R00 through R04 retained the baseline production code, so the accepted-tip column repeats the baseline medians. The current paired comparison was measured December 2, 2026 on Apple M3, macOS 26.5.2, APFS, Go 1.27.2 darwin/arm64, and bbolt v1.5.0. Current timing spreads are median [minimum–maximum] across three fresh processes. Ratios divide Kura's median by bbolt's median. Lower point latencies and higher throughputs are better. Historical PoC figures are the separate runs preserved in the active roadmap and use different run conditions. [KURA-R00 measurement and limitations](kura-r00.md) · [Raw runs](kura-r00-million.txt) · [Historical roadmap evidence](../../TODO.md)

| Metric | PoC Kura | PoC bbolt | Round 2 Kura baseline | Accepted Kura tip median | Current paired bbolt | Current Kura / bbolt |
|---|---:|---:|---:|---:|---:|---:|
| Point p50 (µs) | 1.708 | 0.875 | 1.875 [1.834–1.916] | 1.875 | 1.292 [1.291–1.417] | 1.45× |
| Point p99 (µs) | 4.875 | 2.375 | 5.375 [4.917–5.792] | 5.375 | 2.542 [2.500–4.625] | 2.11× |
| Scan100/s | 20,816 | 165,996 | 34,555 [34,218–34,566] | 34,555 | 118,054 [117,042–118,208] | 0.29× |
| Scan1000/s | 2,078 | 15,400 | 3,578 [3,396–3,589] | 3,578 | 11,645 [11,485–12,644] | 0.31× |
| Ordered writes/s | 180,090 | 284,092 | 237,811 [235,579–240,512] | 237,811 | 289,193 [283,650–290,609] | 0.82× |
| Shuffled writes/s | 90,115 | 47,072 | 102,627 [100,900–102,772] | 102,627 | 51,295 [51,283–51,573] | 2.00× |
| Scan100 keys/s | — | — | 3,455,509 [3,421,792–3,456,579] | 3,455,509 | 11,805,390 [11,704,200–11,820,839] | 0.29× |
| Scan1000 keys/s | — | — | 3,578,055 [3,395,567–3,589,353] | 3,578,055 | 11,644,612 [11,484,563–12,643,719] | 0.31× |

The historical ordered footprint was 337.3 MB for Kura and 588.8 MB for bbolt. The historical shuffled footprint was 2.97 GB for Kura and 496.9 MB for bbolt. The fresh footprint, normalized allocation costs, and peak memory are in the baseline report. [KURA-R00 guardrails](kura-r00.md#allocation-and-storage-guardrails)

## Phase gates

| Phase | Status after KURA-R04 |
|---|---|
| R0 · Baseline | Diagnostic-only. Baseline and hotspot measurements recorded. |
| R · Read | Gate thresholds are unmet. |
| W · Durable writes | Write work waits for read-gate acceptance. The ordered-write threshold is currently unmet and the shuffled advantage is 2.00×. |

Point medians need to fall 13.9% and 40.9% to reach the paired ceilings of 1.615 and 3.178 µs. Individual paired p99 ratios ranged from 1.16× to 2.28× as bbolt's p99 varied. The scans need 2.73× and 2.60× their current throughput, or about 94,443 and 9,316 scans/s. That corresponds to reducing median scan time from 28.94 to 10.59 µs and from 279.49 to 107.34 µs. Ordered writes need 9.4% more throughput to reach the 90% gate (about 260,274 writes/s).

## KURA-R01 diagnostic checkpoint

Three matched prototype pairs across each of six layouts found sequential mixed medians of 94,708 Scan100/s and 10,654 Scan1000/s, up 2.78× and 2.85× from the corresponding ReadAt arms. Peak process RSS increased by 231 MiB on that fixture, and point p99 varied. The prototype ran on verified disposable files under a different warm-up protocol. The maintainer chose to proceed to KURA-R02 with positioned reads. [KURA-R01 report](kura-r01.md) · [Raw observations](kura-r01-observations.txt)

## KURA-R02 diagnostic checkpoint

The checked inline threshold screen covered 64, 128, 256, 512 and 1,024 B. Three matched confirmation runs per insert layout used the final prototype and a varied million-key fixture. At 128 B, Scan1000 throughput rose 11–12%, shuffled writes fell 7.8%, and the pre-compaction shuffled footprint grew 14%. At 512 B, Scan1000 throughput rose 32–35%, shuffled writes fell 8.7%, and the footprint grew 40%. Larger inline cells require an encoding older readers reject on access. The production policy stays at 64 B and 4 KiB pages. The accepted production figures and paired bbolt results above come from R00. [KURA-R02 report](kura-r02.md) · [Normalized observations](kura-r02-observations.tsv)

## KURA-R03 diagnostic checkpoint

Exact-adjacency same-leaf pairing increased complete ordered Scan100 and Scan1000 throughput by 28.9% and 33.1% in the final short matched runs. In a dedicated early-close control, stopping after three results increased median p99 latency by 18.7%. Ordered iterators in the retention probe used an additional 617 B each. The production iterator keeps one positioned read per small external result. [KURA-R03 report](kura-r03.md)

## KURA-R04 diagnostic checkpoint

Reading a small external record directly into an owned allocation reduced isolated 526 B record latency from 452.4 to 422.9 ns. Complete ordered Scan100 and Scan1000 throughput fell 9.3% and 6.6%, and values near allocation boundaries retained more bytes. The instrumented point workload observed one 4 KiB index read for each leaf cache miss. Ordered external point p50 was 1.333 µs with an index hit and 2.125 µs with a miss in that probe. [KURA-R04 report](kura-r04.md)

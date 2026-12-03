# Round 2 progress

```yaml
task: KURA-R03
outcome: diagnostic-only
agent_id: /root/kura_r03
model_and_effort: gpt-6.2-sol / high
parent_sha: 53ce6b9b8da03fcc02070624c1f417c72085df7e
head_sha: a88014efc171165b0e38d3d371365f8978d110f2
branch: perf/kura-r03-scan-io
pr: https://github.com/mojura/kura/pull/23 (open, verified base perf/kura-r02-inline-policy)
results: sized prototype improved ordered Scan100 and Scan1000 throughput 28.9% and 33.1% in short runs, with 18.7% higher early-close p99 and 617 B more live heap per iterator
validation: Darwin go test on the unchanged production tree and all scratch arms passed, with final scratch race, vet, targeted tests and reproduction checks passing. GitHub reported no check runs and the target had no active required-check rules.
report: benchmarks/performance/kura-r03.md
pending_approval: R01 production mmap remains deferred, including fault handling and an aggregate mapping budget
worktree: clean at the verified PR head before this checkpoint, with production source at the verified parent
scratch: /private/tmp/kura-r03.4HEuwgLi (run/ logs and repro/ bundle)
next: branch KURA-R04 from the final verified PR #23 tip and measure residual read costs
```

```yaml
task: KURA-R04
outcome: diagnostic-only
agent_id: /root/kura_r04
model_and_effort: gpt-6.2-sol / medium
parent_sha: 698194dc9c85495a3f8bec5bbc053baf7dfc4e24
head_sha: 604806402b06fde11bbf221065fe7d47d513144f
branch: perf/kura-r04-read-materialization
pr: https://github.com/mojura/kura/pull/24 (open, verified base perf/kura-r03-scan-io)
results: direct-owned prototype cut isolated 526 B record latency 6.5%, but complete ordered scan throughput fell 9.3% and 6.6%, with size-class retention costs
validation: Darwin go test passed for stock and scratch. Scratch race, vet, Linux amd64/arm64 test compilation and clean replay passed. GitHub reported no check runs.
report: benchmarks/performance/kura-r04.md
pending_approval: R01 production mmap remains deferred
worktree: clean at the verified PR head before this checkpoint, with production source at the verified parent
scratch: /private/tmp/kura-r04.vDgOzT
next: branch KURA-R-GATE from the final verified PR #24 tip and run the fresh paired read gate
```

```yaml
task: KURA-R-GATE
outcome: blocked
agent_id: /root/kura_r_gate
model_and_effort: gpt-6.2-sol / low
parent_sha: 27f1348c7fdf1e74a4102116a4b27897dd16df47
head_sha: 1719f16860ac1b1862c47adaf911a76abc09f323
branch: perf/kura-r-gate
pr: https://github.com/mojura/kura/pull/25 (open, verified base perf/kura-r04-read-materialization)
results: fresh paired Kura median ratios vs bbolt were 1.424x and 2.099x for point p50 and p99, 29.3% and 31.7% for scans, 77.2% for ordered writes and 1.99x for shuffled writes
validation: Darwin full, race, vet, tagged, focused correctness and formatting passed. Linux amd64 and arm64 test compilation passed. Native Linux execution was unavailable. GitHub reported no check runs and the target had no active required-check rules.
report: benchmarks/performance/kura-r-gate.md
pending_approval: explicit read-gate exception to start KURA-W00 or a production design direction for mapping coverage of ordinary committed generations. R01 production mmap remains deferred.
worktree: clean at the verified PR head before this checkpoint, with production source at the verified parent
scratch: /private/tmp/kura-r-gate.J5M6hm
next: obtain the maintainer decision. On an explicit read-gate exception, branch KURA-W00 from the final verified gate tip. Otherwise retain the read thresholds and evaluate the approved production design scope.
```

## KURA-AUDIT-01 evidence

The audit inspected `c657bf1e80e92818e10d5662a42ca72770652006`. The report was introduced at `190399e5f552d28691d4ef7b77efa2a54dd31b36`. The warmed legacy trace accounts for 2,793 B/Get in page-body allocations. The four-group probe distinguishes page reuse on changed paths from repeated decoding on absent-key deletes. The audit identified the versioned checksum, committed extent and generation-retirement requirements for mapped reads. Both the original paired metrics and the failed legacy read gate remain the comparator for future measurements. [Audit, validation and open test gaps](kura-audit-01.md) · [Legacy gate observations](kura-r-gate-million.txt)

## KURA-R03a evidence

The ordered trace touched 17,025 distinct index pages. The warmed stock profile charged 2,793.00 B/Get to pages, 92.71 B/Get to cache metadata and 302.46 B/Get to owned results. The sizing control reached 398.02 B/Get after the trace repeated, with 49.11 MiB more live heap. It used 1,419.09 B/Get immediately after population. Both caches started with zero current-root pages. At one new 4 KiB allocation per miss, first touches and owned values give a 1,366.52 B/Get floor on this trace. The stock cache remains in production. [Allocation profiles, cache counters and guardrails](kura-r03a.md)

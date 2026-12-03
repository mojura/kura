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
head_sha: ae6968bf416bdf5cf8c549993ea0d6863ba22e38
branch: perf/kura-r04-read-materialization
pr: pending, planned base perf/kura-r03-scan-io (PR #23)
results: direct-owned prototype cut isolated 526 B record latency 6.5%, but complete ordered scan throughput fell 9.3% and 6.6%, with size-class retention costs
validation: Darwin go test passed for stock and scratch; scratch race, vet, Linux amd64/arm64 test compilation and clean replay passed
report: benchmarks/performance/kura-r04.md
pending_approval: R01 production mmap remains deferred
worktree: documentation only, with production source at the verified parent
scratch: /private/tmp/kura-r04.vDgOzT
next: review and publish the diagnostic report, then run the fresh paired read gate
```

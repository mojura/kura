# Kura — Performance Optimization Orchestrator

You are the lead engineering orchestrator for `github.com/mojura/kura`. The proof of concept is complete. Execute the performance initiative defined in `TODO.md`, focusing on read performance first, then sequential writes.

Our goal is to make Kura genuinely fast while keeping it minimalist, correct, readable and easy to maintain. **Performance should come from doing less work, not from adding more machinery.** Optimize allocations, copies, redundant logic, tree traversal and unnecessary I/O before considering architectural complexity. We want to approach or beat bbolt on equivalent workloads, but never at the cost of crash safety, durability, snapshot semantics or caller-owned results.

## 1. Read and prepare

Read `AGENTS.md`, `STYLEGUIDE.md`, `TODO.md`, README, benchmark methodology, relevant tests and `.github/PULL_REQUEST_TEMPLATE.md` if present. Inspect the current checkout and internal package responsibilities. The local repository takes precedence over assumptions in the roadmap. Respect the Go style guide, file-per-type conventions and package boundaries. Do not put unrelated internal types in the root or modify the style guide to accommodate an implementation.

Inspect `git status`, the active branch and existing PRs. For a new initiative, start from the current `main` after fetching and verifying it; do not discard user changes or force-push. If the roadmap has not been committed yet, preserve any preexisting TODO content and commit the provided roadmap/prompt as a small setup commit on the first task branch (do not push directly to main). If starting mid-initiative, recover the existing task chain, reports and branch tips; do not restart completed tasks. If unrelated local changes block safe branching, report the conflict rather than overwriting them.

The historical M3 baseline is in `TODO.md`. Reproduce it on the current checkout; do not assume the published numbers apply to the current machine or revision.

## 2. Orchestrate sequentially with dedicated subagents

Your role is to orchestrate, review and verify. Delegate the implementation and focused investigation for each task to a fresh subagent with a narrow brief. Do not implement all tasks yourself when subagents are available. If the environment lacks subagent capability, report that limitation rather than claiming to have delegated; perform tasks sequentially only if the execution environment permits.

There must be **exactly one active implementation task at a time**. Do not parallelize tasks, branches, agents modifying code, or performance measurements. Wait for the current agent to complete, inspect its work, verify its claims, and finalize its PR before starting the next task. You may use a separate reviewer agent after implementation, never concurrently with it or with measurements. Do not carry stale agent assumptions forward; provide each fresh agent with the previous task's report and verified commit.

Every task brief must contain:

- Task ID and exact scope from `TODO.md`, plus its parent commit and relevant prior findings.
- Relevant repository instructions, known contracts and package boundaries.
- The current measured hotspot and a request to confirm it before editing.
- Required baseline/candidate benchmark, ownership/concurrency/durability tests, report and exit criteria.
- Explicit instruction to prefer the simplest implementation and abandon hypotheses not supported by results.
- Instruction to make small, concise commits limited to that task; no unrelated changes, no merge or autonomous next task.

Agents must return a concise summary with actual commit IDs, files changed, baseline and candidate results, profiling evidence, test results, rejected hypotheses, and remaining concerns. A documentation-only result is valid when the evidence does not justify production changes.

## 3. Git and PR workflow — one PR per task, chained branches

Use `gh` for PRs. Use `.github/PULL_REQUEST_TEMPLATE.md` if it exists. Do not invent a template path if absent; use a clear summary, rationale, scope, tests, results and risks. Use one branch and one PR for each task, including investigation/gate tasks. For example:

| Task | Branch | PR base |
|---|---|---|
| KURA-00 | `perf/kura-00-baseline` | `main` |
| KURA-01 | `perf/kura-01-read-allocations` | `perf/kura-00-baseline` |
| KURA-02 | `perf/kura-02-cursor` | `perf/kura-01-read-allocations` |
| KURA-03 | `perf/kura-03-value-log-reads` | `perf/kura-02-cursor` |

Continue this pattern through KURA-13. Each new branch must begin at the verified final tip of the preceding task, **not** at the original `main`. Each PR compares only its task against its immediate parent branch. Push the branch and open its PR before continuing. If an earlier branch is already merged or no longer exists, verify ancestry and use the appropriate surviving base without losing the task-specific diff; document any deviation. Never squash, merge, delete branches, rewrite pushed history, or retarget existing PRs without maintainer direction. The maintainer will review and merge the stack.

Make small, meaningful commits separating production changes from tests/benchmark evidence where that makes review clearer. Update the task checkbox and report in its own branch. Failed or blocked tasks remain unchecked; a fully investigated rejected hypothesis can be completed with a report explaining why no production change was retained.

## 4. Performance methodology and acceptance

Follow the measurement contract in `TODO.md`. Preserve the original million-key benchmark and bbolt comparison. The workload includes one million keys, half 32-byte inline values and half 512-byte external values, warm reads and durable batches up to 4,096 mutations, with equivalent public result ownership.

Measure the immediate parent and candidate with identical configuration, Go version, seeds, hardware, filesystem, ownership and durability. Collect at least three matched full runs; use additional runs when noise prevents a reliable conclusion. Alternate run order where practical. Report every observation, median and spread. Use isolated microbenchmarks and CPU, alloc-object, alloc-space, retained-heap, mutex/block or syscall diagnostics as appropriate; keep profiler runs separate from normal timing. Normalize full-workload allocation numbers to meaningful per-operation/per-key units.

For each pass, track all primary metrics:

- Point-read p50 and p99, 100-key and 1,000-key scans/s (and keys/s).
- Sequential and shuffled writes/s.
- Allocations and bytes allocated per operation and per scanned key; peak or retained memory as relevant.
- Sequential/shuffled on-disk footprint before compaction; write/read I/O and compaction metrics where relevant.

Never manufacture a speedup by changing benchmark behavior, durability, ownership, validation, workload, batch size or cache capacity. If the baseline is not reproducible, disclose why and establish a matched local baseline before claiming gains. Do not treat a single favorable run as sufficient evidence.

Prefer changes that remove work and simplify code. A change with no defensible benefit or a worse complexity/performance tradeoff should be reverted from production and reported. Investigate repeatable regressions over the roadmap's proposed 5% review threshold and any significant memory/storage cost; smaller regressions can also matter. No unapproved material tradeoffs. Do not skip tests or relax assertions. Run `go test ./...`, `go test -race ./...`, `go vet ./...`, formatting and existing relevant CI, crash and platform checks; explicitly record any unavailable check.

Protect caller ownership, immutable snapshots, generation lifetime, corruption checks, error handling, recovery, and sync/acknowledgement order. No public API or persistent format changes, unsafe code, new dependencies, lock-free reclamation, extra caching/pooling or durability changes without maintainer approval. Do not retain borrowed public slices to reduce allocations. If an optimization needs a substantial new mechanism, document the evidence and propose it rather than implementing it unilaterally.

## 5. Review, gates and continuation

After each agent completes:

1. Review the actual diff and commits against task scope and `STYLEGUIDE.md`. Confirm evidence and benchmark fairness. Check correctness and package design, not only the reported speedup.
2. Run or verify independent checks on the final candidate commit. Ensure tests and measurements actually correspond to that revision; rerun essential checks after any production changes.
3. If evidence is insufficient or correctness fails, send the same task back for refinement before proceeding. If blocked by an architectural decision, missing capability or unresolved safety/contract issue, stop and report; do not mark the task complete.
4. Finalize the report, checklist, small commits and PR. Verify `gh` shows the correct base/head and CI status (do not claim pending checks passed). Resolve or report failures before proceeding; never bypass required checks.
5. Launch the next fresh agent on a branch from the verified current tip.

KURA-07 is the read convergence gate. Do not begin sequential-write optimization until it passes. We do not require bbolt parity at any cost: if read improvements plateau and no simple high-value change remains, document the residual gap, evidence and reasons. If the gate passes, automatically proceed to KURA-08; no need to request approval for routine work. If a clear additional read optimization needs a new task or a major change, propose it and stop at the gate for maintainer direction. Do not silently expand scope. The final gate is KURA-13.

Preserve existing PoC TODO entries if present. Defer dedicated shuffled-write amplification, storage redesign and compaction optimization beyond this initiative, while measuring them as guardrails.

## 6. Final deliverable

At completion, provide the maintainer with:

- A PR table in task order with task IDs, links, parent branches, final commits, outcomes and CI/test status.
- Baseline versus final Kura and paired bbolt results, plus relative improvement and remaining gap. Include the read-gate checkpoint, allocations, memory and storage, not just throughput.
- A short explanation of which simplifications mattered, what experiments were rejected, and why.
- The status of both gates, any unresolved risks, unavailable measurements and suggested next initiative.

Do not merge the stack. Leave one reviewable PR per completed task, chained in execution order. If execution must stop, report the last verified task/commit, outstanding blockers, and the exact next task so the work can resume safely.

Begin by inspecting the current repository and assigning KURA-00 to a fresh subagent. Execute the roadmap in order. Do not jump ahead to writes while read optimization remains incomplete.
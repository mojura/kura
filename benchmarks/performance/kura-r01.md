# KURA-R01 · Read-only mmap feasibility

**Diagnostic-only.** A fixed, read-only value-log mapping improved warm scans across all four mixed layouts while preserving validated, caller-owned results. Sequential mixed scans increased **2.78× at 100 keys** and **2.85× at 1,000 keys** by median throughput. Point reads improved less, tails varied, and sequential peak RSS grew by 231 MiB. The experiment supports a production design review for freshly compacted generations, with coverage, fault behavior and memory requiring maintainer approval.

## Paired public results

The exact parent was `e7e9572a4a6517166b590a7a26a075a719db091f` (R00 PR #20). The baseline used that archive plus a scratch test driver. The candidate used the same driver and a value-log-only patch. Measurements ran December 2, 2026 on Apple M3, macOS 26.5.2/APFS, and Go 1.27.2 darwin/arm64. Each layout had one shared, fully verified, one-million-key fixture built via the baseline durable writer, with the same 4,096-mutation batches, seed, and key/value sizes as the original benchmarks. Overwritten repeated writes to a seeded quarter of the keys, and compacted rebuilt that layout. The all-inline and all-external controls used 32- and 512-byte values, respectively.

An unprimed screen showed a large first-pass cache discrepancy. The reported comparison uses three new process pairs per layout, with the middle pair reversed. Preflight read and checked the size and SHA-256 of both files before each process. Each process reopened the same verified fixture and ran two identical passes in the order Point, Scan100, Scan1000. Each pass used public `Get` for 65,536 seeded keys and public `Scan` for 256 seeded windows per width. The driver timed each Get, consumed and verified all successful values, and checked scan order, keys, counts and iterator errors. The table shows second-pass medians. The raw observations include every arm, process memory counters, fixture and binary hashes, and source input hashes. [Observations](kura-r01-observations.txt)

| Fixture | Get p50 µs, ReadAt → mmap | Get p99 µs, ReadAt → mmap | Scan100/s, ReadAt → mmap | Scan1000/s, ReadAt → mmap |
|---|---:|---:|---:|---:|
| Sequential mixed | 1.500 → 1.416 | 3.458 → 3.167 | 34,069 → 94,708 | 3,743 → 10,654 |
| Shuffled mixed | 1.375 → 1.292 | 3.291 → 2.917 | 25,096 → 59,611 | 3,138 → 7,788 |
| Overwritten mixed | 1.459 → 1.417 | 3.417 → 4.000 | 30,973 → 66,268 | 3,421 → 9,528 |
| Compacted mixed | 1.291 → 0.958 | 2.959 → 2.625 | 34,004 → 107,546 | 3,659 → 11,695 |
| All inline, empty map | 1.334 → 1.334 | 2.875 → 3.083 | 92,430 → 142,242 | 17,410 → 16,407 |
| All external | 1.916 → 1.458 | 3.583 → 3.167 | 19,749 → 63,006 | 2,016 → 7,366 |

Every mixed pair improved at least 1.97× for Scan100 and 2.07× for Scan1000, including shuffled and overwritten data. Sequential scan speedup ranged from 2.70× to 2.88× and 2.80× to 2.85×, respectively. Sequential mapped p99 ranged from 3.042 to 4.084 µs, with a 22.5% regression in the first pair. All three overwritten p99 observations regressed in the short runs. In three focused eight-pass overwritten point pairs, the within-process median after pass 1 improved from 3.459–3.708 µs to 3.125–3.250 µs. The empty-map Scan100 improvement also disappeared with longer runs. Three focused 24-pass pairs on the inline control produced ratios of 0.97–1.02× using within-process medians after pass 1. The short operations and p99 measurements are sensitive to warm-up and workload order.

The R00 paired bbolt medians were 1.292/2.542 µs for point p50/p99 and 118,054/11,645 scans/s. Relative to those references, the sequential prototype reached 1.10×/1.25× and 80.2%/91.5%. One candidate Scan100 observation fell below the implied 94,443/s floor, and one p99 exceeded the implied 3.178 µs ceiling. R01 primed and repeated the workload differently from R00, and its positioned p99 was 3.458 µs versus R00’s 5.375 µs. A fresh, equivalent bbolt comparison with the production coverage and normal cache conditions is needed for the read gate. [R00 scoreboard](ROUND2.md)

## Cost, I/O and memory

Five warm isolated repetitions cycled over 256 external records of 526 bytes. Both transport probes copied the full record into stack scratch and compared all bytes. Validation checked stored lengths, CRC and key. The owned-copy probe allocated and copied the value and verified the result. The full `Log.Read` comparison retained every check and returned one owned result per record. The probes measure isolated operations. The public comparisons measure complete Get and Scan workloads.

| Cost probe | Median ns [min–max] | B/op | Allocs/op |
|---|---:|---:|---:|
| ReadAt transport | 329.7 [326.6–338.2] | 0 | 0 |
| Mapped transport | 24.33 [24.22–24.35] | 0 | 0 |
| Validation | 40.98 [40.84–41.72] | 0 | 0 |
| Owned copy | 51.49 [50.16–52.87] | 512 | 1 |
| ReadAt full | 426.7 [425.7–428.5] | 576 | 1 |
| Mapped full | 96.06 [95.37–97.35] | 512 | 1 |

The 305 ns transport difference accounts for most of the 331 ns full-record difference in these probes. The mapped reader checks the record in place and copies the 512-byte value. The positioned reader copies the 516-byte key and value payload into a 576-byte size-class allocation. Sequential allocation medians were 3,184 → 3,153 B per Get, 402 → 370 B per Scan100 key, and 368 → 336 B per Scan1000 key, at 4.782, 2.188 and 2.085 allocations per key in both arms. In separate CPU captures, the positioned reader accumulated 2.78 seconds of samples in the value-log positioned stack for Scan1000 and 0.31 seconds for point, versus 0.19 and 1.55 seconds in index reads. Index positioned reads dominated the candidate captures. The CPU samples describe the profiled stacks. The paired gains use elapsed wall time.

Each small external result uses one 526-byte positioned request in the baseline and zero in the mapped path. A mixed scan replaces 50 or 500 requests for 26,300 or 263,000 logical bytes, and the seeded mixed point pass replaces 32,582 such requests. Both paths still inspect each record. Index I/O and the positioned tail path remain. These are application-level counts from the code and fixture layout. Kernel syscall and device I/O traces were unavailable.

Sequential peak process RSS was 160.7 → 391.5 MiB and macOS peak footprint was 157.6 → 160.5 MiB. Page reclaims were 10,474 → 25,255 and reported page faults were zero in both arms across those pairs. The all-external run reached 625.8 MiB median RSS. In three isolated sequential Scan1000 pairs with a primed OS cache and no public warm-up, throughput was 3,424 [3,399–3,452] → 8,400 [8,188–8,701] scans/s and peak RSS was 120.4 → 177.8 MiB. That comparison includes first mapped touches and new in-process index caches. Process counters include setup, Go heap and file residency. Device-cold, larger-than-cache, sustained memory pressure, and overlapping pinned generations’ aggregate residency were outside these measurements.

Both arms read the same durable bytes, including 337.3 MB ordered and 2.969 GB shuffled mixed footprints. The prototype uses a read-only mapping and leaves append, sync, index commit and publication calls intact. A write throughput rerun with a mapped generation, compaction write and memory guardrails, and sustained reader/writer pressure remain necessary for production review.

## Production design decision

- **Prove the prefix before mapping.** The test driver used an independently counted extent from successful commits on disposable fixtures and verified every live key and value before recording its checkpoint. It carried the verified fixture extent and root into the measurement process. The prototype used standard-library `syscall.Mmap` and `Munmap` with `PROT_READ` and `MAP_SHARED`, with a 512 MiB cap. It checks file length before mapping the existing file descriptor and only slices a complete record within the logical mapping length. The OS can round the mapping to a whole page. Empty maps are skipped. Larger offsets and records that cross the cap retain the existing positioned read and validation.
- **Limit the first production design to detached compaction.** After the new value log and index root have been synced successfully, create an optional read-only prefix on the new file descriptor before publishing the generation. Use a fixed cap and round the map length down to a whole OS page so a page shared with the append tail stays outside the map. Keep positioned reads for tail records, reopened stores, platform or setup errors, and ordinary generations that lack proven committed bounds. The generation owns the map until its last reader releases, including readers of an unlinked old generation. Appends extend the file without moving the mapping. The expected upside applies to the mapped portion of freshly compacted generations in the same open session. Full-coverage results for sequential and shuffled fixtures measure potential upside under the experiment’s stronger provenance.
- **Keep recovery and faults explicit.** The index records the root and page extent but has no committed value-log extent. Physical size can include bytes from failed appends or failed index publication, and a later successful write can leave orphan bytes in the middle. Mapping at reopen or growing coverage would require a separate provenance design for a contiguous committed prefix. A pre-map stat only protects against truncation already visible at setup. In-tree append, compaction by replacement and unlink, and generation pinning preserve the mapped inode. External modification or truncation of a live file can defeat the store’s advisory lock. Positioned reads can return I/O errors where a file-backed page access can fault fatally, and Go’s fault control applies to one goroutine at a time. Truncation tests ran before mapping. [Apple mmap manual](https://developer.apple.com/library/archive/documentation/System/Conceptual/ManPages_iPhoneOS/man2/mmap.2.html) · [Linux mmap manual](https://man7.org/linux/man-pages/man2/mmap.2.html) · [Go runtime fault behavior](https://go.dev/src/runtime/debug/garbage.go?h=ide)
- **Approval sought.** Decide whether to investigate the compaction-only design, including a correctness plan for backing-file faults and a quantified memory budget across pinned generations. Pinned generations can each retain up to the mapping cap, so an aggregate budget would need to account for retired generations. A production design must preserve existing error guarantees. If this scope or its likely coverage does not justify the cost, resume at KURA-R02 with positioned reads. Recovery metadata, dynamic remapping and any change to existing guarantees require separate review.

## Validation and restart

The exact baseline and candidate passed Darwin `go test -count=1 ./...`, `go test -count=1 -race ./...`, and `go vet ./...`. The prototype tests exercised wrong keys and lengths, CRC corruption, invalid bounds, pre-map truncation, complete-record fallback at a prefix boundary, concurrent reads during append, retained owned outputs, pins across compaction and store close, final unmap, and unmapped recovery with an orphan tail. The candidate also passed the alternate bbolt-tagged test suite and cross-compiled every test package for Linux amd64. Linux execution was unavailable. All modified scratch Go files were formatted.

The local bundle at `/private/tmp/kura-r01.8goUOJPV/run/repro` contains the patch, harness, tests, scripts and `SHA256SUMS`. `/private/tmp/kura-r01.8goUOJPV/run` holds raw process logs, fixture checkpoints, CPU captures and validation logs. The mappings were explicitly enabled only by the scratch harness, and the review branch contains the evidence files. To reproduce, set writable Go caches and scratch paths, then use the local bundle.

```sh
(cd "$bundle" && shasum -a 256 -c SHA256SUMS)
"$bundle/reproduce.sh" "$repo" "$scratch"
cd "$scratch/run"
./repeat.sh
./followup.sh
./profiles.sh
python3 summarize.py
cd "$scratch/source"
go test -run '^$' -bench '^BenchmarkR01LogStages$' -benchtime=250ms -count=5 -benchmem ./internal/valuelog
```

A clean restart from the pinned archive passed validation and rebuilt all six fixtures with identical roots, file sizes and content hashes. The run scripts use macOS `/usr/bin/time -l`, which required a scoped sandbox escalation for the counters. The profile script uses standalone `pprof` or `KURA_R01_PPROF`.

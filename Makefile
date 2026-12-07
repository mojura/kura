COUNT ?= 1
BENCH ?=
BENCHFLAGS ?=
BENCH_ARGS = -run='^$$' -benchmem -count=$(COUNT) $(BENCHFLAGS)

.PHONY: help test bench bench-kura bench-bbolt bench-lmdb bench-badger

help:
	@echo "Targets:"
	@echo "  test          Run unit tests"
	@echo "  bench         Run benchmarks for Kura and all comparison engines"
	@echo "  bench-kura    Run Kura benchmarks"
	@echo "  bench-bbolt   Run bbolt comparison benchmarks"
	@echo "  bench-lmdb    Run LMDB comparison benchmarks"
	@echo "  bench-badger  Run BadgerDB comparison benchmarks"
	@echo ""
	@echo "Variables: BENCH=<regex> COUNT=$(COUNT) BENCHFLAGS=<flags>"

test:
	go test ./...

bench: bench-kura bench-bbolt bench-lmdb bench-badger

bench-kura:
	go test $(BENCH_ARGS) -bench='$(or $(BENCH),^BenchmarkKura)' .

bench-bbolt:
	go test -mod=readonly -modfile=benchmarks/bbolt.mod -tags=bbolt $(BENCH_ARGS) -bench='$(or $(BENCH),^BenchmarkBolt)' .

bench-lmdb:
	go test -mod=readonly -modfile=benchmarks/lmdb.mod -tags=lmdb $(BENCH_ARGS) -bench='$(or $(BENCH),^BenchmarkLMDB)' .

bench-badger:
	go test -mod=readonly -modfile=benchmarks/badger.mod -tags=badger $(BENCH_ARGS) -bench='$(or $(BENCH),^BenchmarkBadger)' .

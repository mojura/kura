COUNT ?= 1
BENCH ?=
BENCHFLAGS ?=
BENCH_ARGS = -run='^$$' -benchmem -count=$(COUNT) $(BENCHFLAGS)

.PHONY: help test bench bench-kura

help:
	@echo "Targets:"
	@echo "  test          Run unit tests"
	@echo "  bench         Run Kura benchmarks"
	@echo "  bench-kura    Run Kura benchmarks"
	@echo ""
	@echo "Variables: BENCH=<regex> COUNT=$(COUNT) BENCHFLAGS=<flags>"

test:
	go test ./...

bench: bench-kura

bench-kura:
	go test $(BENCH_ARGS) -bench='$(or $(BENCH),^BenchmarkKura)' .

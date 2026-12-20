.PHONY: build vet test race fmt bench bench-smoke rules dependencies dependencies-test dependencies-negative convergence-test shard-e2e-test ci

# Pinned Prometheus tooling. Override with a docker wrapper, e.g.
#   make rules PROMTOOL="docker run --rm -v $$PWD:/w -w /w --entrypoint promtool prom/prometheus:$(PROMETHEUS_VERSION)"
PROMETHEUS_VERSION ?= v3.16.0
ALERTMANAGER_VERSION ?= v0.35.1
PROMTOOL ?= promtool
AMTOOL ?= amtool
RULES := deploy/prometheus/gochainkit-alerts.yaml
ALERTMANAGER_CONFIG := deploy/prometheus/alertmanager.example.yaml

build:
	go build ./...

vet:
	go vet ./...

test:
	go test ./...

race:
	go test -race ./...
	# Skipped under -race (minutes of Wasm compilation); run it plainly.
	go test -count=1 -run TestContractNode ./tests/integration

fmt:
	@out=$$(gofmt -l $$(git ls-files '*.go')); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# Full local baseline (tens of minutes at default scale; see docs/performance.md).
bench:
	go test ./tests/bench -run '^$$' -bench '^Benchmark(LedgerStages|Block|StateCommitment|ChainHeight|Branches|Restart)$$' -benchmem -timeout 0
	go test ./tests/bench -run '^$$' -bench '^BenchmarkDiskGrowth$$' -benchmem -benchtime=1x -timeout 0

# Small-scale single-iteration run of every baseline so the suite cannot rot
# (CI job bench-smoke). Scale knobs are documented in tests/bench/harness_test.go.
BENCH_SMOKE_ENV := GCK_BENCH_HEIGHTS=100 GCK_BENCH_SIDES=0,4 GCK_BENCH_BASE=100 \
	GCK_BENCH_STATES=1000 GCK_BENCH_DISK_STATE=1000 GCK_BENCH_WRITES=10 GCK_BENCH_BLOCKS=5
bench-smoke:
	go test ./tests/bench -run '^$$' -benchtime=1x \
		-bench '^BenchmarkBlock$$/^memory$$/^state=1000$$'
	go test ./tests/bench -run '^$$' -benchtime=1x \
		-bench '^BenchmarkStateCommitment$$/^entries=1000$$'
	$(BENCH_SMOKE_ENV) go test ./tests/bench -run '^$$' -benchtime=1x \
		-bench '^Benchmark(LedgerStages|ChainHeight|Branches|DiskGrowth|Restart)$$'

# Validates the example alert rules and Alertmanager routing. Without the
# tools it prints how to get them and succeeds, so local `make ci` never
# depends on Prometheus binaries; CI always runs the pinned tools.
rules:
	@if command -v $(firstword $(PROMTOOL)) >/dev/null 2>&1; then \
		$(PROMTOOL) check rules $(RULES); \
	else \
		echo "promtool not found; skipping rule check. Install Prometheus $(PROMETHEUS_VERSION) or run:"; \
		echo "  make rules PROMTOOL=\"docker run --rm -v \$$PWD:/w -w /w --entrypoint promtool prom/prometheus:$(PROMETHEUS_VERSION)\""; \
	fi
	@if command -v $(firstword $(AMTOOL)) >/dev/null 2>&1; then \
		$(AMTOOL) check-config $(ALERTMANAGER_CONFIG); \
	else \
		echo "amtool not found; skipping Alertmanager config check (Alertmanager $(ALERTMANAGER_VERSION))."; \
	fi

dependencies:
	python3 scripts/check-dependencies.py

dependencies-test:
	python3 scripts/check-dependencies-test.py

shard-e2e-test:
	bash scripts/shard-election-drill-test.sh
	bash -n scripts/shard-wallet-demo.sh
	python3 -B scripts/shard-demo-check-test.py
	python3 -B scripts/shardnet-restart-check-test.py
	bash scripts/shard-wallet-demo-negative.sh

convergence-test:
	python3 scripts/shardnet-convergence-test.py

dependencies-negative:
	python3 scripts/check-dependencies-negative.py

ci: dependencies dependencies-test convergence-test shard-e2e-test fmt build vet race rules

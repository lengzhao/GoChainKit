.PHONY: build vet test race fmt bench rules ci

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

fmt:
	@out=$$(gofmt -l $$(git ls-files '*.go')); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

bench:
	go test ./tests/bench -run '^$$' -bench . -benchmem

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

ci: fmt build vet race rules

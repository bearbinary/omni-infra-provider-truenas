BINARY := omni-infra-provider-truenas
IMAGE := ghcr.io/bearbinary/$(BINARY)
TAG ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test test-v test-integration test-e2e test-record test-stress lint lint-concurrency lint-helm scan setup-hooks image clean dev-setup dev-doctor dev-diff

build:
	CGO_ENABLED=0 go build -o _out/$(BINARY) ./cmd/$(BINARY)

# NOTE: vet enable-all lives in .golangci.yml (see govet.enable-all).
# Do NOT re-enable -vet=all here — running vet twice is redundant and
# makes the two configs drift.
test:
	go test -race ./... -count=1

test-v:
	go test -race ./... -v -count=1

test-stress:  ## Deterministic race stress: iterate concurrency-heavy packages 30× to surface probabilistic races (Emil's WaitGroup class)
	# No -run filter: the previous `Test.*(Concurrent|Race|Lifecycle|Stress)` regex
	# quietly excluded real concurrency tests (ReaderGoroutineExitsOnClose,
	# CallAfterCloseReturnsErrTransportClosed, WSChaos_*, every noderotation test).
	# Iteration is the sole source of truth: `-count=30` catches Emil-class
	# regressions >99% (per test-body comments) at a fraction of the prior
	# 100× wall time. Package list stays scoped to the concurrency-heavy
	# subtrees so the job stays under ~45 min on GHA runners.
	go test -race -count=30 -timeout=1200s \
		./internal/client/... \
		./internal/singleton/... \
		./internal/noderotation/...

test-integration:  ## Run client integration tests against a real TrueNAS
	go test -tags=integration ./internal/client/... -v -count=1 -timeout=120s

test-singleton:  ## Run singleton integration tests against a real Omni (requires OMNI_ENDPOINT + OMNI_SERVICE_ACCOUNT_KEY)
	go test -v -count=1 -timeout=120s -run "TestIntegration_" ./internal/singleton/

# The singleton live tests take the real Omni provider lease; only test-singleton runs them.
LIVE_TEST_PACKAGES = $$(go list ./internal/... | grep -v '/internal/singleton$$')

test-e2e:  ## Run all integration + cleanup tests except the singleton package against a real TrueNAS
	go test -tags=integration $(LIVE_TEST_PACKAGES) -v -count=1 -timeout=300s -p 1

test-record:  ## Record TrueNAS 27 cassettes from live TrueNAS, except the singleton package (requires TRUENAS_TEST_HOST, TRUENAS_TEST_API_KEY, TRUENAS_TEST_API_USERNAME, TRUENAS_TEST_POOL, TRUENAS_TEST_NETWORK_INTERFACE)
	RECORD_CASSETTES=1 go test $(LIVE_TEST_PACKAGES) -v -count=1 -timeout=300s -p 1 -run "TestIntegration_|TestContract_|TestStepOrchestration_|TestStepOrchestration_MaybeResizeZvol"

lint:
	golangci-lint run ./...

lint-concurrency:  ## Enforce: every long-lived goroutine owner (sync.WaitGroup / errgroup.Group on struct) has a *_lifecycle_test.go / *_stress_test.go / *_race_test.go companion
	go run ./internal/hack/lintconcurrency/cmd/lintconcurrency ./...

lint-helm:  ## Lint and validate Helm chart
	helm lint deploy/helm/omni-infra-provider-truenas
	helm template test deploy/helm/omni-infra-provider-truenas --namespace omni-infra-provider > /dev/null

scan:  ## Scan for secrets with betterleaks
	betterleaks git --baseline-path .betterleaks-baseline.json --verbose --exit-code 1

setup-hooks:  ## Install git hooks (pre-push secret scanning)
	@cp scripts/pre-push .git/hooks/pre-push
	@chmod +x .git/hooks/pre-push
	@echo "Git hooks installed"

image:
	docker build --build-arg VERSION=$(TAG) -t $(IMAGE):$(TAG) .

generate:
	protoc --go_out=. --go_opt=paths=source_relative api/specs/specs.proto

clean:
	rm -rf _out/

# ─── Developer environment (jarvy.dev) ────────────────────────────────
# Declarative dev-tool provisioning. Config in ./jarvy.toml; keep in
# sync with CLAUDE.md § Prerequisites.

dev-setup:  ## Install/update every dev tool declared in jarvy.toml
	jarvy setup --file ./jarvy.toml

dev-diff:  ## Preview what dev-setup would install (dry-run)
	jarvy diff --file ./jarvy.toml

dev-doctor:  ## Diagnose local dev environment against jarvy.toml
	jarvy doctor --file ./jarvy.toml

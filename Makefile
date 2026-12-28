.PHONY: fmt fmt-check vet test-go test-race test-js build-admin-ui check-admin-assets check-shell build check

GO ?= go
NODE ?= node
NPM ?= npm
BIN ?= bin/harness-cloud

fmt:
	gofmt -w cmd internal

fmt-check:
	@unformatted="$$(gofmt -l cmd internal)"; \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted Go files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

vet:
	$(GO) vet ./...

test-go:
	$(GO) test -count=1 ./...

test-race:
	$(GO) test -race -count=1 ./...

build-admin-ui:
	$(NPM) --prefix internal/admin/frontend run typecheck
	$(NPM) --prefix internal/admin/frontend run build

test-js: build-admin-ui
	$(NODE) --test pi-guest-shim/tests/shim.test.mjs
	$(NODE) --test internal/webassets/tests/cloud-common.test.mjs
	$(NODE) --test internal/admin/frontend/tests/*.test.mjs

check-admin-assets: build-admin-ui
	git diff --exit-code internal/admin/assets

check-shell:
	bash -n images/entrypoint.sh images/pi-entrypoint.sh images/cloud-entrypoint.sh deploy/cubesandbox-host-firewall.sh

build:
	mkdir -p $(dir $(BIN))
	$(GO) build -trimpath -o $(BIN) ./cmd/harness-cloud

check: fmt-check vet test-race test-js check-shell

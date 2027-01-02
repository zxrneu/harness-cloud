.PHONY: fmt fmt-check vet test-go test-race test-js build-admin-ui check-admin-assets check-shell build check build-superagent-bundle test-superagent-bundle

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

test-js: build-admin-ui test-browser-bridge
	$(NODE) --test pi-guest-shim/tests/*.test.mjs
	$(NODE) --test guest-plugin/tests/*.test.mjs
	$(NODE) --test internal/webassets/tests/cloud-common.test.mjs
	$(NODE) --test internal/admin/frontend/tests/*.test.mjs

test-browser-bridge:
	@if [ ! -f dsh-browser-bridge/package.json ]; then \
		echo "dsh-browser-bridge submodule is not initialized; run: git submodule update --init --recursive" >&2; \
		exit 1; \
	fi
	$(NODE) dsh-browser-bridge/scripts/sync-shared.mjs --check
	$(NODE) dsh-browser-bridge/scripts/pack-extension.mjs --check
	$(NODE) --test dsh-browser-bridge/packages/protocol/tests/*.test.mjs
	$(NODE) --test dsh-browser-bridge/extension/tests/*.test.mjs
	$(NODE) --test dsh-browser-bridge/tests/*.test.mjs

check-admin-assets: build-admin-ui
	git diff --exit-code internal/admin/assets

check-shell:
	bash -n images/entrypoint.sh images/pi-entrypoint.sh images/cloud-entrypoint.sh deploy/cubesandbox-host-firewall.sh

build-superagent-bundle:
	pnpm --dir superagent-bundle build

test-superagent-bundle:
	pnpm --dir superagent-bundle check

build:
	mkdir -p $(dir $(BIN))
	$(GO) build -trimpath -o $(BIN) ./cmd/harness-cloud

check: fmt-check vet test-race test-js check-shell

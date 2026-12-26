.PHONY: generate generate-go generate-ts install-codegen \
	build-cli test-go test-integration vet lint-go build-all build-release-targets build-release-linux-amd64 check-release-client-id \
	darwin-universal darwin-notifier \
	generate-ipc-client \
	generate-platform-operations check-platform-operations require-openapi-spec \
	generate-terminal-kind-table check-terminal-kind-table \
	test-platform-integration test-e2e-docker integration-gitlab \
	integration-gitlab-up integration-gitlab-down test-parity \
	integration-mattermost integration-mattermost-up integration-mattermost-down

# The platform OpenAPI document these two targets read.
#
# It is NOT in this repository and never has been: `git log --all -- $(OPENAPI_SPEC)`
# is empty, yet api/generated/go/platform/types.gen.go and
# api/generated/ts/platform-api.ts are both committed. The outputs were vendored
# without their input, so neither target below can run here or in CI, and no
# operation can be added to the oapi-codegen client until the document is
# vendored or fetched. The guard makes that fail loudly instead of as an
# obscure "file not found" from the generator. See api/platform-operations.yaml.
OPENAPI_SPEC := api/openapi.yaml

require-openapi-spec:
	@test -f $(OPENAPI_SPEC) || { \
		echo "error: $(OPENAPI_SPEC) is missing."; \
		echo "  The vendored clients under api/generated/ were committed without their"; \
		echo "  source document, so this target cannot run. Vendor the platform OpenAPI"; \
		echo "  document at $(OPENAPI_SPEC) first. Operations the binary calls outside"; \
		echo "  the generated client are declared in api/platform-operations.yaml."; \
		exit 1; \
	}

# Install codegen tools. Pinned: an unpinned @latest makes the generated client
# a function of the day it was generated, which turns any drift check into a
# coin flip. Keep in step with the version in types.gen.go's header.
OAPI_CODEGEN_VERSION := v2.6.0

install-codegen:
	go install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@$(OAPI_CODEGEN_VERSION)

# Generate Go client types from OpenAPI spec
generate-go: require-openapi-spec install-codegen
	mkdir -p api/generated/go/platform
	oapi-codegen -generate types,client -package platform \
		-o api/generated/go/platform/types.gen.go $(OPENAPI_SPEC)

# Generate TypeScript types from OpenAPI spec
generate-ts: require-openapi-spec
	npx openapi-typescript $(OPENAPI_SPEC) -o api/generated/ts/platform-api.ts

# Generate the platform operation registry from api/platform-operations.yaml
# (#750). This is the artifact internal/platform builds every non-oapi-codegen
# request from, and the one that carries each operation's credential
# requirement — the thing the OpenAPI document cannot express.
generate-platform-operations:
	go run ./cmd/platform-opsgen \
		--in api/platform-operations.yaml \
		--out api/generated/go/platform/operations.gen.go

# Drift check for the above — used by scripts/ci-local.sh, mirroring the
# generated-IPC-client check. A hand-edited operations.gen.go is a contract
# nobody reviewed, which is how the class of bug in #741 gets back in.
check-platform-operations: generate-platform-operations
	git diff --exit-code api/generated/go/platform/operations.gen.go

# Generate all client types
generate: generate-go generate-ts generate-platform-operations

# Generate TypeScript IPC client from Go method signatures
generate-ipc-client:
	go run ./cmd/ipc-codegen \
		--server internal/ipc/server.go \
		--protocol internal/ipc/protocol.go \
		--out packages/nightgauge/src/services/IpcClient.generated.ts

# Generate the TypeScript view of the canonical terminal-kind rule table (#306)
# plus its behaviour golden. The table itself is hand-maintained at
# internal/terminalkind/table.json and embedded by Go; these outputs are how the
# SDK and the test suites see it, and they must never be edited by hand.
generate-terminal-kind-table:
	go run ./cmd/terminalkind-codegen --root .

# Drift check for the above — used by .husky/pre-commit and scripts/ci-local.sh.
check-terminal-kind-table:
	go run ./cmd/terminalkind-codegen --root . --check

# --- Go CLI Binary ---

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
VENDOR ?= Edibu, LLC
# Release binaries ship UNSTRIPPED: no -s, no -w. Microsoft Defender's model
# flagged the stripped Go ELF (Wacatac.*!ml); DWARF debug information is what
# keeps it clean, and the symbol table alone does not. A test fails if either
# flag returns. See docs/RELEASE_BINARIES.md.
LDFLAGS := -ldflags "-X main.version=$(VERSION) -X 'main.vendor=$(VENDOR)'"

# Every release target keeps DWARF uncompressed. Signed darwin/amd64 builds
# with compressed DWARF were flagged by Microsoft's model at some version
# strings (#3161); the signed universal file below, built this way, was clean
# at all five measured. The Linux amd64 ELF sits at the same model's threshold:
# on go1.27.3 with uncompressed DWARF it was flagged at 1 of 18 version
# strings, the lowest rate of 86 measured builds (#3192). Each RC also builds
# and scans three neighbouring version strings to prove the margin. A test
# fails if a release target loses -compressdwarf=false. build-cli, the native
# dev build, keeps LDFLAGS. See docs/RELEASE_BINARIES.md.
# Release builds embed the public GitHub OAuth client ID (#4124) from
# NIGHTGAUGE_RELEASE_GITHUB_CLIENT_ID, which the release and staging workflows
# read from the Actions variable of the same name. Unset or empty adds no -X,
# so dev builds embed none. check-release-client-id rejects a malformed value.
NIGHTGAUGE_RELEASE_GITHUB_CLIENT_ID ?=
export NIGHTGAUGE_RELEASE_GITHUB_CLIENT_ID
GITHUB_CLIENT_ID_LDFLAG := $(if $(NIGHTGAUGE_RELEASE_GITHUB_CLIENT_ID),-X github.com/nightgauge/nightgauge/internal/platform.GitHubOAuthClientID=$(NIGHTGAUGE_RELEASE_GITHUB_CLIENT_ID))
RELEASE_LDFLAGS := -ldflags "-compressdwarf=false -X main.version=$(VERSION) -X 'main.vendor=$(VENDOR)' $(GITHUB_CLIENT_ID_LDFLAG)"

# -trimpath removes local filesystem paths from the binary, so a build of a
# given commit is reproducible by anyone rather than carrying the builder's
# home directory. That is what lets a third party -- a Marketplace reviewer
# responding to an antivirus flag, say -- rebuild the tag and compare hashes
# instead of taking our word that an artifact is clean. GoReleaser defaults
# its own builds to -trimpath and .goreleaser.yml now states it explicitly;
# without this the .vsix-bundled binary and the CLI archive binary were built
# two different ways from the same commit.
GOFLAGS_BUILD := -trimpath

# The Linux amd64 release CLI compiles first-party packages without inlining:
# about 2.4 MB smaller stripped, which keeps it under release-dwarf-check's
# 30 MiB limit (#4369). Linux only: a test fails if this argument changes, or
# if a darwin target or build-cli gains it. See docs/RELEASE_BINARIES.md.
RELEASE_LINUX_GCFLAGS := -gcflags=github.com/nightgauge/nightgauge/...=-l
BIN_DIR := bin

# CGO_ENABLED=0 produces a statically linked binary, matching what GoReleaser
# ships for the standalone CLI. Without it, a NATIVE linux build (as on CI's
# ubuntu runner) links against glibc's loader, so the binary we bundle into the
# linux .vsix runs on glibc distros but fails on musl (Alpine) and minimal
# container images. The extension loads this binary directly, so it must be as
# portable as the released CLI.
CGO_ENABLED ?= 0
export CGO_ENABLED

# Build CLI for current platform
build-cli:
	go build $(GOFLAGS_BUILD) $(LDFLAGS) -o $(BIN_DIR)/nightgauge ./cmd/nightgauge

# Build CLI for all target platforms
build-all: build-cli build-release-targets

# The three release binaries alone. scripts/release-margin-builds.sh calls this
# with another VERSION and BIN_DIR, so the margin builds use these exact flags.
build-release-targets: check-release-client-id build-release-linux-amd64
	GOOS=darwin GOARCH=arm64 go build $(GOFLAGS_BUILD) $(RELEASE_LDFLAGS) -o $(BIN_DIR)/nightgauge-darwin-arm64 ./cmd/nightgauge
	GOOS=darwin GOARCH=amd64 go build $(GOFLAGS_BUILD) $(RELEASE_LDFLAGS) -o $(BIN_DIR)/nightgauge-darwin-amd64 ./cmd/nightgauge

# The Linux amd64 release binary alone. Pull-request CI builds it with this
# target and runs the 30 MiB stripped-size check on it (#3674), so the PR, the
# margin builds and the release share one recipe.
build-release-linux-amd64: check-release-client-id
	GOOS=linux GOARCH=amd64 go build $(GOFLAGS_BUILD) $(RELEASE_LINUX_GCFLAGS) $(RELEASE_LDFLAGS) -o $(BIN_DIR)/nightgauge-linux-amd64 ./cmd/nightgauge

# A GitHub client ID is Iv1.<hex> or Ov23li<alnum>. Anything else in the
# variable could smuggle extra linker arguments into RELEASE_LDFLAGS. The
# recipe reads the exported variable, never a make-expanded literal, so a
# quote in the value cannot rewrite the check itself.
check-release-client-id:
	@case "$$NIGHTGAUGE_RELEASE_GITHUB_CLIENT_ID" in \
	  '') ;; \
	  *[!A-Za-z0-9._-]*) echo "ERROR: NIGHTGAUGE_RELEASE_GITHUB_CLIENT_ID has characters outside [A-Za-z0-9._-]" >&2; exit 1 ;; \
	esac

# Join the two darwin builds into one universal (fat) Mach-O. Both darwin VSIXs,
# both darwin archives and the cask ship this one file: the workflows sign it
# once and copy it over bin/nightgauge-darwin-{amd64,arm64} (#3161). It needs
# macOS lipo, so it is its own target and build-all stays portable.
darwin-universal:
	lipo -create $(BIN_DIR)/nightgauge-darwin-amd64 $(BIN_DIR)/nightgauge-darwin-arm64 \
		-output $(BIN_DIR)/nightgauge-darwin-universal
	@archs="$$(lipo -archs $(BIN_DIR)/nightgauge-darwin-universal)"; \
		[ "$$archs" = "x86_64 arm64" ] || \
		{ echo "ERROR: universal archs are '$$archs', want 'x86_64 arm64'" >&2; exit 1; }

# Build bin/nightgauge-notifier.app, the universal helper that posts macOS
# banners under the Nightgauge bundle identity (#3249). Needs swiftc, so like
# darwin-universal it is its own target and build-all stays portable.
darwin-notifier:
	bash scripts/build-darwin-notifier.sh $(BIN_DIR) $(VERSION)

# Run Go tests
test-go:
	go test ./... -parallel 8 -count=1

# Run integration tests (requires Docker Compose platform — see docs/INTEGRATION_TESTING.md)
test-integration:
	go test -tags integration ./... -count=1

# Run go vet
vet:
	go vet ./...

# Run golangci-lint (requires: go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest)
lint-go:
	golangci-lint run ./...

# Run platform integration tests (mock server mode, no Docker required)
test-platform-integration:
	go test ./internal/ipc/... -run TestIPCPlatform -v -count=1
	npx -w packages/nightgauge vitest run tests/integration/authFlowsIntegration.test.ts

# Run E2E tests against real Docker Compose platform
test-e2e-docker:
	bash scripts/test-e2e-platform.sh

# --- GitLab CE integration harness (#3366, Wave 5-2 of #3349) ---

GITLAB_E2E_PORT ?= 8929
GITLAB_E2E_URL  ?= http://localhost:$(GITLAB_E2E_PORT)
GITLAB_ROOT_PASSWORD ?= nightgauge-test
GITLAB_COMPOSE := tests/integration/docker-compose.gitlab.yml

# Boot GitLab CE locally and wait for /-/health.
integration-gitlab-up:
	@echo "Starting GitLab CE harness..."
	docker compose -f $(GITLAB_COMPOSE) up -d
	@echo "Waiting for GitLab CE to become ready (max 5 min)..."
	@i=0; until curl -sf $(GITLAB_E2E_URL)/-/health > /dev/null 2>&1; do \
		i=$$((i+1)); if [ $$i -gt 60 ]; then \
			echo "ERROR: GitLab CE did not become healthy within 5 minutes — check 'docker logs gitlab-ce'"; exit 1; \
		fi; \
		echo "  waiting... ($$i/60)"; sleep 5; \
	done
	@echo "GitLab CE ready at $(GITLAB_E2E_URL)"

# Tear down the harness (idempotent).
integration-gitlab-down:
	docker compose -f $(GITLAB_COMPOSE) down -v

# Full local run: boot, seed, test, tear down.
integration-gitlab: integration-gitlab-up
	@echo "Generating root PAT via initial-root-password login..."
	@ROOT_TOKEN=$$(curl -sf -X POST "$(GITLAB_E2E_URL)/oauth/token" \
		-d "grant_type=password&username=root&password=$(GITLAB_ROOT_PASSWORD)" | jq -r '.access_token'); \
	if [ -z "$$ROOT_TOKEN" ] || [ "$$ROOT_TOKEN" = "null" ]; then \
		echo "ERROR: failed to obtain root oauth token"; exit 1; \
	fi; \
	echo "Running seeder..."; \
	GITLAB_URL=$(GITLAB_E2E_URL) GITLAB_ROOT_TOKEN=$$ROOT_TOKEN \
		go run ./tests/integration/cmd/seed > /tmp/gitlab-fixtures.json; \
	echo "Running integration tests..."; \
	GITLAB_E2E_URL=$(GITLAB_E2E_URL) \
	GITLAB_ROOT_TOKEN=$$ROOT_TOKEN \
	IB_FORGE=gitlab \
		go test -tags integration ./tests/integration/... -count=1 -timeout 600s -v
	$(MAKE) integration-gitlab-down

# --- Dockerized Mattermost integration harness (#3381) ---

MATTERMOST_E2E_PORT ?= 8065
MATTERMOST_E2E_URL  ?= http://localhost:$(MATTERMOST_E2E_PORT)
MATTERMOST_ADMIN_USER ?= admin
MATTERMOST_ADMIN_PASSWORD ?= Nightgauge-Test-1
MATTERMOST_COMPOSE := tests/integration/docker-compose.mattermost.yml

# Boot Mattermost + Postgres locally and wait for /api/v4/system/ping.
integration-mattermost-up:
	@echo "Starting Mattermost harness..."
	docker compose -f $(MATTERMOST_COMPOSE) up -d
	@echo "Waiting for Mattermost to become ready (max 90s)..."
	@i=0; until curl -sf $(MATTERMOST_E2E_URL)/api/v4/system/ping > /dev/null 2>&1; do \
		i=$$((i+1)); if [ $$i -gt 30 ]; then \
			echo "ERROR: Mattermost did not become healthy within 90s — check 'docker logs mattermost-ce'"; exit 1; \
		fi; \
		echo "  waiting... ($$i/30)"; sleep 3; \
	done
	@echo "Mattermost ready at $(MATTERMOST_E2E_URL)"

# Tear down the harness, removing named volumes (idempotent).
integration-mattermost-down:
	docker compose -f $(MATTERMOST_COMPOSE) down -v

# Full local run: boot, test (the suite seeds fixtures in TestMain), tear down.
integration-mattermost: integration-mattermost-up
	@echo "Running Mattermost integration tests..."
	MATTERMOST_E2E_URL=$(MATTERMOST_E2E_URL) \
	MATTERMOST_ADMIN_USER=$(MATTERMOST_ADMIN_USER) \
	MATTERMOST_ADMIN_PASSWORD=$(MATTERMOST_ADMIN_PASSWORD) \
		go test -tags integration ./tests/integration/mattermost/... -count=1 -timeout 300s -v
	$(MAKE) integration-mattermost-down

# Run cross-forge contract suite (TestParityContract_* + TestForgeContract_*)
# and print a per-method PASS/FAIL matrix. The matrix surfaces adapter+method
# pairs at a glance so a regression in either GitHub or GitLab adapters is
# attributed before reading the full test log.
test-parity:
	@go test -run 'TestParityContract|TestForgeContract' ./... -v -count=1 2>&1 | \
	  tee /tmp/parity-report.txt; \
	echo ""; \
	echo "=== Parity Pass/Fail Matrix ==="; \
	grep -E "^\s*--- (PASS|FAIL): " /tmp/parity-report.txt | \
	  sed 's/^[[:space:]]*--- //' | \
	  awk '{printf "%-8s %s\n", $$1, $$2}'

# Clean Go build artifacts
clean-go:
	rm -rf $(BIN_DIR)

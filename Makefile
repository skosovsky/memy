export GOWORK := off
MODULES := $(sort $(patsubst ./%,%,$(shell find . -type d \( -name '.*' ! -name '.' -o -name vendor \) -prune -o -type f -name go.mod -exec dirname {} \;)))

.PHONY: test test-integration test-e2e test-live cover bench fuzz
.PHONY: lint fix modules vuln release-abandon
.PHONY: release-patch release release-inspect release-resume release-finish

# Execute one profile at a time and preserve the first failing module's status.
test test-integration test-e2e test-live cover bench fuzz:
	@for module in $(MODULES); do \
		printf '\n[%s] %s\n' '$@' "$$module"; \
		code=0; (cd "$$module" && python3 "$(CURDIR)/scripts/profile.py" $(if $(filter test,$@),unit,$(patsubst test-%,%,$@))) || code=$$?; \
		printf '[%s] %s exit=%s\n' '$@' "$$module" "$$code"; \
		test "$$code" = 0 || exit "$$code"; \
	done

# Check formatting and lint without modifying files.
lint:
	@golangci-lint config verify
	@for module in $(MODULES); do \
		printf '\n[lint] %s\n' "$$module"; \
		(cd "$$module" && golangci-lint fmt --diff && golangci-lint run --allow-serial-runners ./...) || exit $$?; \
	done
	@bash scripts/check-exhaustive.sh

# Apply Go fixes, formatting and automatic lint fixes.
fix:
	@for module in $(MODULES); do \
		printf '\n[fix] %s\n' "$$module"; \
		(cd "$$module" && go fix ./... && golangci-lint fmt && golangci-lint run --fix ./...) || exit $$?; \
	done

# List all discovered modules used by tests and releases.
modules:
	@printf '%s\n' $(MODULES)

# Prepare and publish the next patch release after confirmation.
release-patch:
	@./scripts/release.sh patch "$$RELEASE_SOURCE"

# Prepare a breaking release; v2+ requires an import-path migration.
release:
	@./scripts/release.sh break "$$RELEASE_SOURCE"

# Inspect the saved release and remote refs.
release-inspect:
	@./scripts/release.sh inspect

# Resume the saved release without changing its version or candidate.
release-resume:
	@./scripts/release.sh resume

# Archive a successfully published and verified release.
release-finish:
	@./scripts/release.sh finish

release-abandon:
	@./scripts/release.sh abandon

vuln:
	@set -e; db=$${VULN_DB:-https://vuln.go.dev}; \
	info=$$(govulncheck -db "$$db" -version); printf '%s\n' "$$info"; \
	printf '%s\n' "$$info" | grep -Eq '^Scanner: govulncheck@v1[.]11[.]0$$'; \
	printf '%s\n' "$$info" | grep -Eq '^DB updated: [0-9]'; \
	for module in $(MODULES); do \
		printf '[vuln] %s\n' "$$module"; \
		(cd "$$module" && govulncheck -db "$$db" ./...) || exit $$?; \
	done

# Setup keeps installed tools out of the published modules.
ifneq ($(wildcard .tools/bin),)
export PATH := $(CURDIR)/.tools/bin:$(PATH)
endif

.PHONY: setup build vet fmt check run
setup:
	@bash scripts/setup.sh

build vet fmt:
	@set -e; for module in $(MODULES); do \
		printf '\n[%s] %s\n' '$@' "$$module"; \
		(cd "$$module" && $(if $(filter fmt,$@),golangci-lint fmt,go $@) ./...); \
	done

# Keep the fresh race and network-dependent profiles separate.
check:
	@$(MAKE) build
	@$(MAKE) vet
	@$(MAKE) lint
	@set -e; for module in $(MODULES); do \
		printf '\n[check] %s\n' "$$module"; \
		(cd "$$module" && go test -timeout=45m ./...); \
	done

.PHONY: act test-profiles
act:
	@bash scripts/act.sh

test-profiles:
	@bash scripts/consumer-profiles.sh

run:
	@go run ./examples/lifecycle

GO ?= go
GOFMT ?= $(patsubst %go,%gofmt,$(GO))

# VERSION is stamped into the teuet binary (internal/cli.Version, read by
# `teuet version`) so a downloaded release can report what it is without a Go
# toolchain. Override with `make cross VERSION=v0.2.0`; otherwise it comes
# from the nearest tag, falling back to "dev" outside a git checkout.
VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)
LDFLAGS = -ldflags "-X github.com/teuet/teuet/internal/cli.Version=$(VERSION)"

# teuet is a single static binary: pure Go (modernc SQLite), no CGO, so it
# cross-compiles cleanly. Every build target below sets CGO_ENABLED=0 and
# -trimpath so release artifacts are reproducible and dependency-free.
GO_BUILD = CGO_ENABLED=0 $(GO) build -trimpath
BIN = ./bin/teuet
CMD = ./cmd/teuet
PLATFORMS = linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
RELEASE_PLATFORMS = $(PLATFORMS) windows/amd64 windows/arm64
# Runtime adapter plugins (SPEC §12, plugins/runtime/README.md): a node needs
# one of these on disk to run real work; `teuet` alone cannot run a worker.
RUNTIMES = claude codex agy grok
# DIST is overridable so tests can cross-build into a throwaway directory
# instead of the repo's own (gitignored) ./dist.
DIST ?= dist

.PHONY: check
check:
	@files="$$($(GOFMT) -l .)" && if [ -n "$$files" ]; then printf 'Unformatted Go files\n%s\n' "$$files"; exit 1; fi
	$(GO) vet ./...
	$(GO) test ./...

.PHONY: size
size:
	@sh scripts/size.sh

.PHONY: build
build:
	$(GO_BUILD) $(LDFLAGS) -o $(BIN) $(CMD)

.PHONY: test
test:
	$(GO) test ./...

.PHONY: test-race
test-race: # the kernel package alone comes close to go test's default timeout of 10 minutes
	$(if $(PART),GO="$(GO)" sh scripts/test-part.sh $(PART),$(GO) test ./...) -race -timeout 20m

.PHONY: lint
lint:
	@files="$$($(GOFMT) -l .)" && if [ -n "$$files" ]; then printf 'Unformatted Go files\n%s\n' "$$files"; exit 1; fi
	$(GO) vet ./...

.PHONY: cross
cross:
	@rm -rf $(DIST) && mkdir -p $(DIST)
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; \
		out="$(DIST)/teuet-$$os-$$arch"; \
		echo "building $$out"; \
		GOOS=$$os GOARCH=$$arch $(GO_BUILD) $(LDFLAGS) -o "$$out" $(CMD) || exit 1; \
		for rt in $(RUNTIMES); do \
			rout="$(DIST)/teuet-runtime-$$rt-$$os-$$arch"; \
			echo "building $$rout"; \
			GOOS=$$os GOARCH=$$arch $(GO_BUILD) -o "$$rout" ./plugins/runtime/$$rt || exit 1; \
		done; \
	done
	@cd $(DIST) && sha256sum teuet-* > SHA256SUMS && echo "wrote $(DIST)/SHA256SUMS"

# release packages teuet and its runtime adapters into the archives downloaded
# by the installers. The flat binaries from cross are for the quick CI check.
.PHONY: release release-check release-archives
release: release-check release-archives

release-check:
	$(GO) test $(LDFLAGS) ./internal/cli -run '^TestUnmarkedContractsPinnedToRelease$$'

release-archives:
	@rm -rf $(DIST) && mkdir -p $(DIST)
	@set -e; \
	stage=$$(mktemp -d); \
	trap 'rm -rf "$$stage"' EXIT; \
	for p in $(RELEASE_PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; \
		suffix=; if [ "$$os" = windows ]; then suffix=.exe; fi; \
		files="teuet$$suffix"; \
		echo "building teuet $$os/$$arch"; \
		GOOS=$$os GOARCH=$$arch $(GO_BUILD) $(LDFLAGS) -o "$$stage/teuet$$suffix" $(CMD); \
		for rt in $(RUNTIMES); do \
			name="teuet-runtime-$$rt$$suffix"; \
			echo "building runtime $$rt $$os/$$arch"; \
			GOOS=$$os GOARCH=$$arch $(GO_BUILD) -o "$$stage/$$name" ./plugins/runtime/$$rt; \
			files="$$files $$name"; \
		done; \
		asset="teuet-$(VERSION)-$$os-$$arch"; \
		if [ "$$os" = windows ]; then \
			(cd "$$stage" && zip -q "$(abspath $(DIST))/$$asset.zip" $$files); \
			(cd "$(DIST)" && sha256sum "$$asset.zip") >> "$(DIST)/SHA256SUMS"; \
		fi; \
		asset="$$asset.tar.gz"; \
		tar -czf "$(DIST)/$$asset" -C "$$stage" $$files; \
		echo "packaged $$asset"; \
		(cd "$(DIST)" && sha256sum "$$asset") >> "$(DIST)/SHA256SUMS"; \
	done

.PHONY: help
help:
	@echo 'Targets:'
	@echo '  check      gofmt + go vet + go test (the gate)'
	@echo '  build      static binary (CGO_ENABLED=0 -trimpath) into ./bin/teuet'
	@echo '  test       go test ./...'
	@echo '  test-race  go test -race ./..., or one part of it, e.g. PART=2/4'
	@echo '  lint       gofmt -l + go vet ./...'
	@echo '  cross      teuet + runtime adapters ($(RUNTIMES)) for $(PLATFORMS) into ./dist + SHA256SUMS'
	@echo '  release    release tarballs and Windows installer ZIP archives'
	@echo '  size       production line counts per package'
	@echo 'Set GO= to pick a toolchain, e.g. make build GO="$$HOME/.local/go/bin/go".'
	@echo 'Set VERSION= to stamp a specific version, e.g. make cross VERSION=v0.2.0.'

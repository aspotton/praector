GO ?= go
DIST ?= dist
GOEXE := $(shell $(GO) env GOEXE)
HOST_BIN := $(DIST)/praector$(GOEXE)
LDFLAGS ?= -s -w

# Release version, read from the single source of truth (internal/praector/version.go).
# Recursively expanded, so it is only evaluated by the release targets below.
VERSION ?= $(shell awk -F'"' '/^const Version = / { print $$2; exit }' internal/praector/version.go)
DATE ?= $(shell date -u +%F)

# Release matrix; keep in sync with build-linux/build-windows/build-darwin.
PLATFORMS := linux:amd64 linux:arm64 darwin:amd64 darwin:arm64 windows:amd64 windows:arm64

# Release packaging output dir (under the gitignored $(DIST)).
PKG ?= $(DIST)/release
# Release-bump timestamp; override with DATE=YYYY-MM-DD for a reproducible header.
DATE ?= $(shell date -u +%F)

.PHONY: build build-all build-linux build-windows build-darwin install test test-go check smoke clean release-bump release-package

# Build the native executable for the current host OS/architecture.
build:
	@mkdir -p $(DIST)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(HOST_BIN) ./cmd/praector
	@echo "Built $(HOST_BIN)"

# Cross-build the release matrix. These targets do not require CGO/toolchains.
build-all: build-linux build-windows build-darwin

build-linux:
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/praector-linux-amd64 ./cmd/praector
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/praector-linux-arm64 ./cmd/praector

build-windows:
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/praector-windows-amd64.exe ./cmd/praector
	CGO_ENABLED=0 GOOS=windows GOARCH=arm64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/praector-windows-arm64.exe ./cmd/praector

build-darwin:
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/praector-darwin-amd64 ./cmd/praector
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/praector-darwin-arm64 ./cmd/praector

test: test-go

test-go:
	$(GO) test ./...

check:
	@test -z "$$($(GO)fmt -l cmd internal)" || { echo "gofmt required:"; $(GO)fmt -l cmd internal; exit 1; }
	$(GO) vet ./...
	$(GO) test ./...

# Native smoke checks. NOTE: these seven invocations and the CGO_ENABLED=0
# -trimpath -ldflags="$(LDFLAGS)" build flags are re-implemented by the
# macos/windows legs of .github/workflows/ci.yml (GNU make is not preinstalled
# on windows-latest). Edit both files together; keep them byte-equivalent.
smoke: build
	$(HOST_BIN) --version
	$(HOST_BIN) --help >/dev/null
	$(HOST_BIN) collection pr --help >/dev/null
	$(HOST_BIN) collection pr deliver --help >/dev/null
	$(HOST_BIN) task request --help >/dev/null
	$(HOST_BIN) profile list >/dev/null
	$(HOST_BIN) profile show implement >/dev/null
	@echo "Native smoke checks passed"

install: build
	@mkdir -p $(HOME)/.local/bin
	cp $(HOST_BIN) $(HOME)/.local/bin/praector$(GOEXE)
	@echo "Installed $(HOME)/.local/bin/praector$(GOEXE)"

clean:
	rm -rf $(DIST)

# ---------------------------------------------------------------------------
# Additive release targets (see docs/OPERATIONS.md "Cutting a release").
# These never modify the behavior of build/check/smoke/build-all above, and
# they are exported so the recipes read them from the shell environment rather
# than through Make variable expansion inside the command text (a hostile
# VERSION=... argument then cannot inject shell syntax into a recipe line).
# ---------------------------------------------------------------------------
export DIST PKG VERSION DATE

# Working-tree-only release bump: set the Version constant to VERSION=X.Y.Z and
# rename the current "## Unreleased" CHANGELOG header to
# "## [X.Y.Z] - YYYY-MM-DD" with a fresh empty "## Unreleased" above it.
# Never commits, tags, or touches go.mod. Exits nonzero on a malformed target,
# a missing "## Unreleased" header, a silent no-op, or zero files changed.
# A target equal to the current Version constant counts as a no-op only once its
# CHANGELOG section has also been renamed: on the FIRST release version.go
# already holds that version while its notes still sit under "## Unreleased", so
# there the rename is the real change and exactly one file moves.
release-bump:
	@set -eu; \
	target="$$VERSION"; \
	if ! printf '%s\n' "$$target" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$$'; then \
		echo "release-bump: VERSION='$$target' is not a clean X.Y.Z" >&2; exit 1; \
	fi; \
	for f in internal/praector/version.go CHANGELOG.md; do \
		test -f "$$f" || { echo "release-bump: $$f not found" >&2; exit 1; }; \
	done; \
	if awk -v v="$$target" 'index($$0, "const Version = \"" v "\"") == 1 { found = 1 } END { exit !found }' internal/praector/version.go \
	   && awk -v v="$$target" 'index($$0, "## [" v "] - ") == 1 { found = 1 } END { exit !found }' CHANGELOG.md; then \
		echo "release-bump: $$target is already fully applied (internal/praector/version.go holds it and CHANGELOG.md already has its '## [$$target]' section) — refusing a silent no-op" >&2; exit 1; \
	fi; \
	if ! awk '/^##[[:space:]]+Unreleased[[:space:]]*$$/ { found = 1 } END { exit !found }' CHANGELOG.md; then \
		echo "release-bump: CHANGELOG.md has no '## Unreleased' header to rename" >&2; exit 1; \
	fi; \
	tmp="$$(mktemp -d)"; trap 'rm -rf "$$tmp"' EXIT; \
	cp internal/praector/version.go "$$tmp/version.go.orig"; \
	cp CHANGELOG.md "$$tmp/changelog.orig"; \
	awk -F'"' -v OFS='"' -v v="$$target" '!done && /^const Version = / { $$2 = v; done = 1 } { print }' internal/praector/version.go > "$$tmp/version.go.new"; \
	mv "$$tmp/version.go.new" internal/praector/version.go; \
	awk -v v="$$target" -v d="$$DATE" '!done && /^##[[:space:]]+Unreleased[[:space:]]*$$/ { print "## Unreleased"; print ""; print "## [" v "] - " d; done = 1; next } { print }' CHANGELOG.md > "$$tmp/changelog.new"; \
	mv "$$tmp/changelog.new" CHANGELOG.md; \
	if ! awk -v v="$$target" 'index($$0, "const Version = \"" v "\"") == 1 { found = 1 } END { exit !found }' internal/praector/version.go; then \
		echo "release-bump: internal/praector/version.go was not rewritten" >&2; exit 1; \
	fi; \
	if ! awk -v v="$$target" 'index($$0, "## [" v "] - ") == 1 { found = 1 } END { exit !found }' CHANGELOG.md; then \
		echo "release-bump: CHANGELOG.md was not rewritten" >&2; exit 1; \
	fi; \
	if cmp -s "$$tmp/version.go.orig" internal/praector/version.go && cmp -s "$$tmp/changelog.orig" CHANGELOG.md; then \
		echo "release-bump: neither internal/praector/version.go nor CHANGELOG.md changed" >&2; exit 1; \
	fi; \
	echo "release-bump: $$target written to internal/praector/version.go + CHANGELOG.md (working tree only; nothing committed or tagged)"

# Build the six build-all binaries and wrap each with LICENSE and README.md
# into praector-<X.Y.Z>-<os>-<arch>.{tar.gz,zip} plus a SHA256SUMS.txt covering
# all six, under $(PKG) (inside the gitignored $(DIST)). Host tar/zip-or-7z and
# sha256sum only; no goreleaser/nfpm and no new repository dependency.
#
# Dolt sidecar (additive): the five dolt-available cells also bundle the pinned
# Dolt executable as bin/dolt (dolt.exe on windows-amd64) plus its license text
# as LICENSES.dolt. The single version tag and the five per-platform sha256
# digests come from DOLT_VERSION, so no path ever fetches Dolt "latest"; the
# download URL is built from the tag path (dolt-<os>-<arch>.(tar.gz|zip)). This
# step therefore needs network to github.com (public assets, no token). Only the
# dolt executable (dolt-<os>-<arch>/bin/dolt) and LICENSES enter the archive; the
# rest of the upstream tree is extracted to a temp cache and discarded. The
# windows-arm64 cell has no upstream asset and is left byte-identical, relying
# on the documented PATH fallback.
#
# Bump procedure: edit the `version=` tag in DOLT_VERSION, refresh the five
# sha256 digests from that release's assets, re-run `make release-package`.
release-package: build-all
	@set -eu; \
	target="$$VERSION"; \
	printf '%s\n' "$$target" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$$' || { \
		echo "release-package: VERSION='$$target' is not a clean X.Y.Z" >&2; exit 1; }; \
	for f in LICENSE README.md DOLT_VERSION; do \
		test -f "$$f" || { echo "release-package: $$f not found" >&2; exit 1; }; \
	done; \
	out="$$PKG"; \
	rm -rf "$$out"; mkdir -p "$$out"; \
	dtag=$$(grep -E '^[[:space:]]*version=' DOLT_VERSION | head -n1 | cut -d= -f2 | tr -d '[:space:]'); \
	test -n "$$dtag" || { echo "release-package: DOLT_VERSION has no version= line" >&2; exit 1; }; \
	cache="$$out/.dolt-cache"; rm -rf "$$cache"; mkdir -p "$$cache"; \
	for spec in $(PLATFORMS); do \
		os="$${spec%%:*}"; arch="$${spec##*:}"; \
		exe=""; case "$$os" in windows) exe=".exe";; esac; \
		src="$$DIST/praector-$$os-$$arch$$exe"; \
		test -f "$$src" || { echo "release-package: missing $$src (run make build-all)" >&2; exit 1; }; \
		dir="praector-$$target-$$os-$$arch"; \
		rm -rf "$$out/$$dir"; mkdir -p "$$out/$$dir"; \
		cp "$$src" "$$out/$$dir/praector$$exe"; \
		cp LICENSE README.md "$$out/$$dir/"; \
		case "$$os/$$arch" in \
		  windows/arm64) : ;; \
		  *) \
		    key="$$os-$$arch"; \
		    want=$$(grep -E "^$$key=" DOLT_VERSION | head -n1 | cut -d= -f2 | tr -d '[:space:]'); \
		    test -n "$$want" || { echo "release-package: no dolt sha256 pinned for $$key" >&2; exit 1; }; \
		    case "$$os" in windows) ext=zip;; *) ext=tar.gz;; esac; \
		    asset="dolt-$$key"; \
		    blob="$$cache/$$asset.$$ext"; \
		    url="https://github.com/dolthub/dolt/releases/download/$$dtag/$$asset.$$ext"; \
		    if command -v curl >/dev/null 2>&1; then curl -fL --retry 3 -sS -o "$$blob" "$$url"; \
		    elif command -v wget >/dev/null 2>&1; then wget -q -O "$$blob" "$$url"; \
		    else echo "release-package: neither curl nor wget available to fetch dolt $$dtag" >&2; exit 1; fi; \
		    if command -v sha256sum >/dev/null 2>&1; then got=$$(sha256sum "$$blob" | cut -d' ' -f1); else got=$$(shasum -a 256 "$$blob" | cut -d' ' -f1); fi; \
		    test "$$got" = "$$want" || { echo "release-package: dolt $$key sha256 mismatch (got $$got want $$want)" >&2; exit 1; }; \
		    x="$$cache/x-$$key"; rm -rf "$$x"; mkdir -p "$$x"; \
		    case "$$ext" in \
		      tar.gz) tar -xzf "$$blob" -C "$$x";; \
		      zip) if command -v unzip >/dev/null 2>&1; then unzip -q "$$blob" -d "$$x"; \
		           elif command -v 7z >/dev/null 2>&1; then 7z x -y -o"$$x" "$$blob" >/dev/null; \
		           elif command -v python3 >/dev/null 2>&1; then python3 -c 'import sys,zipfile; zipfile.ZipFile(sys.argv[1]).extractall(sys.argv[2])' "$$blob" "$$x"; \
		           else echo "release-package: no zip extractor (unzip/7z/python3) for $$key" >&2; exit 1; fi;; \
		    esac; \
		    test -f "$$x/$$asset/bin/dolt$$exe" || { echo "release-package: dolt $$key archive missing bin/dolt$$exe" >&2; exit 1; }; \
		    test -f "$$x/$$asset/LICENSES" || { echo "release-package: dolt $$key archive missing LICENSES" >&2; exit 1; }; \
		    mkdir -p "$$out/$$dir/bin"; \
		    cp "$$x/$$asset/bin/dolt$$exe" "$$out/$$dir/bin/dolt$$exe"; \
		    cp "$$x/$$asset/LICENSES" "$$out/$$dir/LICENSES.dolt"; \
		    chmod 0755 "$$out/$$dir/bin/dolt$$exe"; \
		    rm -rf "$$x"; \
		  ;; \
		esac; \
		( cd "$$out" && \
			if [ "$$os" = windows ]; then \
				rm -f "$$dir.zip"; \
				if command -v zip >/dev/null 2>&1; then zip -qrX "$$dir.zip" "$$dir"; \
				elif command -v 7z >/dev/null 2>&1; then 7z a -tzip "$$dir.zip" "$$dir" >/dev/null; \
				else echo "release-package: neither zip nor 7z is available for $$dir" >&2; exit 1; fi; \
			else \
				rm -f "$$dir.tar.gz"; tar -czf "$$dir.tar.gz" "$$dir"; \
			fi ); \
		rm -rf "$$out/$$dir"; \
	done; \
	rm -rf "$$cache"; \
	if command -v sha256sum >/dev/null 2>&1; then hasher="sha256sum"; else hasher="shasum -a 256"; fi; \
	( cd "$$out" && rm -f SHA256SUMS.txt && $$hasher praector-$$target-*.tar.gz praector-$$target-*.zip > SHA256SUMS.txt ); \
	echo "release-package: six archives + SHA256SUMS.txt written to $$out (five with a bin/dolt sidecar from $$dtag)"

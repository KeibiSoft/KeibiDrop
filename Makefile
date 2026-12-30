COMMIT  := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
VERSION := $(shell git describe --tags --abbrev=0 2>/dev/null || echo "0.1.0-beta")
# Tags carry the v prefix, nothing built from them does: one form from here on.
override VERSION := $(patsubst v%,%,$(VERSION))
LDFLAGS := -X github.com/KeibiSoft/KeibiDrop/pkg/logic/common.Version=$(VERSION) \
           -X github.com/KeibiSoft/KeibiDrop/pkg/logic/common.CommitHash=$(COMMIT)
DIST    := dist
GOARCH  := $(shell go env GOARCH)
GOOS    := $(shell go env GOOS)

# Every go command here runs the Go that go.mod names, as CI does (setup-go reads
# go.mod), so a newer or older local Go builds the same binaries. An explicit
# GOTOOLCHAIN wins: the release job sets local.
GO_MOD_VERSION := $(shell awk '/^go /{print $$2; exit}' go.mod)
export GOTOOLCHAIN ?= go$(GO_MOD_VERSION)

# ── Windows: CGO env for WinFSP (cgofuse requires its headers + lib) ──────────
# Uses the 8.3 short path to avoid spaces breaking the linker -L flag.
# LIBCLANG_PATH is needed by bindgen (Rust build.rs) to locate libclang.dll.
ifeq ($(GOOS),windows)
WINFSP_DIR := C:/PROGRA~2/WinFsp
export CPATH := $(WINFSP_DIR)/inc/fuse
export CGO_LDFLAGS := -L$(WINFSP_DIR)/lib
export LIBCLANG_PATH := C:/Program Files/LLVM/bin
EXE := .exe
endif

# ── Build ──────────────────────────────────────────────────

build-cli:
	go build -ldflags="$(LDFLAGS)" -o keibidrop-cli$(EXE) cmd/cli/keibidrop-cli.go

build-kd:
	go build -ldflags="$(LDFLAGS)" -o kd$(EXE) ./cmd/kd

# kdmcp is the MCP server an AI agent launches. One self-contained binary with
# no Go dependencies outside this module. Built with cgo like every other
# KeibiDrop binary, so it carries the FUSE mount, which is the reason an agent
# uses KeibiDrop instead of a copy tool.
# -trimpath keeps build paths out of the shipped binary.
build-kdmcp:
	go build -trimpath -ldflags="-s -w $(LDFLAGS)" -o kdmcp$(EXE) ./cmd/kdmcp

# kdlink is the agent mailbox KeibiDrop carries (cmd/kdlink/README.md). It links
# no engine and no cgo, so one plain build serves every platform.
build-kdlink:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.Version=$(VERSION)" -o kdlink$(EXE) ./cmd/kdlink

build-static-rust-bridge:
	go build -ldflags="$(LDFLAGS)" -buildmode=c-archive -o libkeibidrop.a ./rustbridge

build-rust: protoc build-static-rust-bridge
	cd rust && cargo build --release

# Windows needs the GNU toolchain for the Rust half. build-static-rust-bridge
# above produces a Go c-archive, and Go emits Windows objects for the MinGW
# linker, so MSVC link.exe rejects the .pdata unwind records inside go.o with
# LNK1223. Targeting x86_64-pc-windows-gnu hands the archive to the ld that
# produced it. The result is copied to the normal release path so
# package-windows and the signing step find it where they already look.
RUST_WINDOWS_TARGET := x86_64-pc-windows-gnu

build-rust-windows: protoc build-static-rust-bridge
	cd rust && cargo build --release --target $(RUST_WINDOWS_TARGET)
	mkdir -p rust/target/release
	cp rust/target/$(RUST_WINDOWS_TARGET)/release/keibidrop-rust.exe rust/target/release/keibidrop-rust.exe

# Windows 11's first-level Explorer entry, "Send with KeibiDrop": a COM DLL
# (rust/explorer-command), copied next to the window so the signing step
# signs it with the executables.
build-explorer-command:
	cd rust/explorer-command && cargo build --release --target $(RUST_WINDOWS_TARGET)
	mkdir -p rust/target/release
	cp rust/explorer-command/target/$(RUST_WINDOWS_TARGET)/release/keibidrop_explorer_command.dll rust/target/release/keibidrop_explorer_command.dll

# The sparse package that declares that entry (installer/windows/appx), for
# installer/windows/build.sh. MAKEAPPX is the Windows SDK's makeappx.exe. The
# package version is the app version in four numbers (0.6.0-beta.1 -> 0.6.0.0).
MAKEAPPX ?= makeappx.exe
APPX_VERSION = $(shell printf '%s' '$(VERSION)' | sed -E 's/^v?([0-9]+\.[0-9]+\.[0-9]+).*$$/\1.0/')

package-explorer-menu: $(DIST)
	rm -rf $(DIST)/explorer-menu
	mkdir -p $(DIST)/explorer-menu/Assets
	cp installer/windows/appx/Assets/*.png $(DIST)/explorer-menu/Assets/
	sed 's/$${VERSION}/$(APPX_VERSION)/' installer/windows/appx/AppxManifest.xml > $(DIST)/explorer-menu/AppxManifest.xml
	# Git Bash would rewrite /o, /d and /p as paths (as for ISCC in build.sh).
	MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*' "$(MAKEAPPX)" pack /o /d "$(DIST)/explorer-menu" /p "$(DIST)/keibidrop-explorer-menu.msix" /nv
	rm -rf $(DIST)/explorer-menu

build-all: build-rust build-cli build-kd build-kdmcp build-kdlink

# Cross-compile for macOS arm64 (from Intel) or x86_64 (from arm64)
# Usage: make cross-macos CROSS_ARCH=arm64   (from Intel Mac, target M1/M2)
#        make cross-macos CROSS_ARCH=amd64   (from M1/M2, target Intel)
CROSS_ARCH ?= arm64
CROSS_RUST_TARGET_arm64 := aarch64-apple-darwin
CROSS_RUST_TARGET_amd64 := x86_64-apple-darwin
CROSS_RUST_TARGET := $(CROSS_RUST_TARGET_$(CROSS_ARCH))

cross-macos:
	@echo "Cross-compiling for macOS $(CROSS_ARCH)..."
	# Go static lib for Rust FFI
	CGO_ENABLED=1 GOARCH=$(CROSS_ARCH) go build -ldflags="$(LDFLAGS)" -buildmode=c-archive -o libkeibidrop.a ./rustbridge
	# Rust UI
	rustup target add $(CROSS_RUST_TARGET) 2>/dev/null || true
	cd rust && cargo build --release --target $(CROSS_RUST_TARGET)
	# Go CLI binaries
	CGO_ENABLED=1 CGO_CFLAGS="-arch $(if $(filter arm64,$(CROSS_ARCH)),arm64,x86_64)" \
	  CGO_LDFLAGS="-arch $(if $(filter arm64,$(CROSS_ARCH)),arm64,x86_64)" \
	  GOARCH=$(CROSS_ARCH) go build -ldflags="$(LDFLAGS)" -o keibidrop-cli-$(CROSS_ARCH) cmd/cli/keibidrop-cli.go
	CGO_ENABLED=1 CGO_CFLAGS="-arch $(if $(filter arm64,$(CROSS_ARCH)),arm64,x86_64)" \
	  CGO_LDFLAGS="-arch $(if $(filter arm64,$(CROSS_ARCH)),arm64,x86_64)" \
	  GOARCH=$(CROSS_ARCH) go build -ldflags="$(LDFLAGS)" -o kd-$(CROSS_ARCH) ./cmd/kd
	@echo "Done. Binaries: keibidrop-cli-$(CROSS_ARCH), kd-$(CROSS_ARCH)"
	@echo "Rust UI: rust/target/$(CROSS_RUST_TARGET)/release/keibidrop-rust"

# Package cross-compiled DMG
cross-macos-dmg: cross-macos $(DIST)
	@echo "Packaging cross-compiled macOS .dmg for $(CROSS_ARCH)..."
	mkdir -p $(DIST)/dmg-cross/KeibiDrop.app/Contents/MacOS $(DIST)/dmg-cross/KeibiDrop.app/Contents/Resources
	cp rust/target/$(CROSS_RUST_TARGET)/release/keibidrop-rust $(DIST)/dmg-cross/KeibiDrop.app/Contents/MacOS/keibidrop
	cp keibidrop-cli-$(CROSS_ARCH) $(DIST)/dmg-cross/KeibiDrop.app/Contents/MacOS/keibidrop-cli
	cp kd-$(CROSS_ARCH) $(DIST)/dmg-cross/KeibiDrop.app/Contents/MacOS/kd
	cp assets/icons/keibidrop.icns $(DIST)/dmg-cross/KeibiDrop.app/Contents/Resources/keibidrop.icns
	sed 's/VERSION_PLACEHOLDER/$(VERSION)/g' assets/Info.plist.tmpl > $(DIST)/dmg-cross/KeibiDrop.app/Contents/Info.plist
	ln -s /Applications $(DIST)/dmg-cross/Applications
	hdiutil create -volname "KeibiDrop $(VERSION)" \
	  -srcfolder $(DIST)/dmg-cross -ov -format UDZO \
	  $(DIST)/keibidrop-$(VERSION)-darwin-$(CROSS_ARCH).dmg
	rm -rf $(DIST)/dmg-cross
	@echo "Created $(DIST)/keibidrop-$(VERSION)-darwin-$(CROSS_ARCH).dmg"

# ── Test & Lint ────────────────────────────────────────────

# Heavy throughput benchmarks (run them explicitly) and the slow git-clone
# integration are skipped in the default suite. Single source of truth: CI
# (.github/workflows/ci.yml) runs `make test`, so this list stays in sync.
TEST_SKIP := BlockSizeSweep|WorkerCountSweep|PullFileProfile|BaselineComparison|FUSEReadOverhead|FUSEWriteThroughput|TransferThroughputNetem|MeasureLatency|OpenCloseLatency|ChunkLatency|PullFileThroughput|EncryptedGRPC|TransferThroughput|SecureConnThroughput|RoundTripFUSETransfer|FUSEtoFUSE_GitClone

test:
	go test -v -count=1 -timeout 600s -skip '$(TEST_SKIP)' ./tests/...

# Deterministic concurrency-race guards under the race detector. Scoped to the
# in-process unit tests (no FUSE mount) across pkg/filesystem, pkg/session,
# pkg/logic/common and pkg/logic/service so it stays fast and cannot trip the
# unrelated cgofuse mount-teardown race that end-to-end FUSE tests hit under
# -race. Covers the Release async-notify race, the handle-reuse and
# prefetch-rename guards, the SecureConn double-close race, the
# onRekeyNeeded session-nil race, and the peer-path/read-size input guards.
# The timeout is per package: under -race the slowest packages take over two
# minutes on a fast desktop, so a small CI runner needs the 600 s.
test-race:
	go test -race -count=1 -timeout 600s ./pkg/filesystem/ ./pkg/session/ ./pkg/logic/common/ ./pkg/logic/service/ ./pkg/codec/

# Unit suites outside ./tests that no other lane runs (identity, service,
# crypto and the rest). Keychain suites skip without a keychain; the Nautilus
# extension's Python tests run in their own CI job, with keibifs.
test-pkgs:
	go test -count=1 -timeout 300s -skip '^TestNautilusExtension$$' ./pkg/identity/ ./pkg/logic/service/ ./pkg/crypto/ ./pkg/discovery/ ./internal/testkit/ ./cmd/kd/ ./internal/fp/ ./pkg/config/ ./pkg/sync-tracker/ ./pkg/feedback/ ./mobile/ ./cmd/kdmcp/ ./cmd/cli/ ./pkg/codec/ ./cmd/kdlink/ ./internal/kdlink/... ./internal/mcpfs/... ./internal/wallclock/ ./internal/seam/ ./pkg/tokens/ ./pkg/types/ ./pkg/transport/rtc/ ./rustbridge/ ./integrations/linux/ ./packaging/linux/

# Headless Slint UI tests: real ui.slint, no engine, no display. Needs
# libkeibidrop.a (make build-static-rust-bridge) for linking only.
test-ui:
	cd rust && cargo test --test ui -- --test-threads=1

# The transport bench harness lives behind -tags bench (not in release builds).
test-bench:
	go test -tags bench -count=1 -timeout 180s ./pkg/transport/

# ── Fleet: build + test across the whole REAL fleet (local Mac + Timisoara Linux +
# Singapore Windows) from ONE call. Encodes each env's quirks once (go PATH, source dir,
# buildvcs stamping, Windows cgo/WinFsp 8.3 short-path, PowerShell binding) so we stop
# stumbling on the same setup every time. Prints a loud per-host identity banner.
#   make fleet                    # unit suites on all three hosts
#   make fleet SCOPE=full         # + ./tests integration suite (needs FUSE per host)
#   make fleet WHERE=timisoara    # a single host
#   make fleet RUN=TestEnsurePeerScope   # filter by -run pattern
.PHONY: fleet
fleet:
	@KD_RUN='$(RUN)' bash fleet/run.sh '$(or $(WHERE),all)' '$(or $(SCOPE),unit)'

# Lint every kind of code the repo runs: Go, the shell scripts (errors only, so
# style notes do not block; about 6 s for 41 files) and the CI workflows.
lint: lint-go lint-shell lint-actions

lint-go:
	golangci-lint run ./...

lint-shell:
	git ls-files '*.sh' | xargs shellcheck -S error

lint-actions:
	actionlint

# Security for every ecosystem the release ships, each read from its lockfile,
# so nothing is built: gosec and govulncheck for the three Go modules, cargo audit
# for the two Rust lockfiles (a vulnerability fails, "unmaintained" is printed),
# npm audit for the Raycast extension (high and critical fail).
sec: sec-go sec-rust sec-js

sec-go:
	gosec -exclude-generated -exclude-dir=research_artefacts -conf .gosec.json ./...
	govulncheck ./...
	cd keibifs && govulncheck ./...
	cd scripts/wan/netbench && GOWORK=off govulncheck ./... # by its own go.sum, as in CI

sec-rust:
	cd rust && cargo audit
	cd rust/explorer-command && cargo audit

sec-js:
	cd integrations/raycast && npm audit --package-lock-only --audit-level=high

# ── Protobuf ──────────────────────────────────────────────

install-proto:
	go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2

# NOTE: the pkg/transport/proto pb files carry a //go:build bench first line;
# regeneration drops it, re-add after running this target.
protoc:
	PATH="$$PATH:$$(go env GOPATH)/bin" protoc \
	       --go_opt=module=github.com/KeibiSoft/KeibiDrop \
	       --go-grpc_opt=module=github.com/KeibiSoft/KeibiDrop \
	       --go_out=. --go-grpc_out=. \
	       keibidrop.proto \
	       pkg/transport/proto/bench.proto \
	       pkg/transport/proto/control/control.proto

# ── Rust helpers ──────────────────────────────────────────

# rust/build.rs writes rust/src/bindings.rs from libkeibidrop.h on every cargo
# build, with the bindgen that rust/Cargo.lock pins. This target runs that same
# generator, so it and build-rust always agree.
rust-bindings: build-static-rust-bridge
	cd rust && cargo check

slint-preview:
	slint-viewer rust/src/ui.slint

# ── Packaging ─────────────────────────────────────────────

$(DIST):
	mkdir -p $(DIST)

# Hardened runtime exceptions for every signed macOS binary. Without them the
# app cannot dlopen macFUSE's libfuse (another Team ID) on a Mac with SIP on,
# and the first teleport connect ends in SIGABRT. The file says why.
MACOS_ENTITLEMENTS := packaging/macos/KeibiDrop.entitlements

# macOS .dmg — .app bundle with Applications symlink (drag-to-install)
package-macos: $(DIST)
	@echo "Packaging macOS .dmg for $(GOARCH)..."
	mkdir -p $(DIST)/dmg-staging
	# Create .app bundle
	mkdir -p $(DIST)/dmg-staging/KeibiDrop.app/Contents/MacOS
	mkdir -p $(DIST)/dmg-staging/KeibiDrop.app/Contents/Resources
	cp rust/target/release/keibidrop-rust $(DIST)/dmg-staging/KeibiDrop.app/Contents/MacOS/keibidrop
	cp keibidrop-cli $(DIST)/dmg-staging/KeibiDrop.app/Contents/MacOS/
	cp kd $(DIST)/dmg-staging/KeibiDrop.app/Contents/MacOS/
	cp kdmcp $(DIST)/dmg-staging/KeibiDrop.app/Contents/MacOS/
	cp kdlink $(DIST)/dmg-staging/KeibiDrop.app/Contents/MacOS/
	cp assets/icons/keibidrop.icns $(DIST)/dmg-staging/KeibiDrop.app/Contents/Resources/keibidrop.icns
	sed 's/VERSION_PLACEHOLDER/$(VERSION)/g' assets/Info.plist.tmpl > $(DIST)/dmg-staging/KeibiDrop.app/Contents/Info.plist
	# The FSKit module ships inside the app when FSKIT_APPEX names one built and
	# signed for this arch (keibifs/fskit: make product). It keeps its own
	# entitlements and profile, so the app is signed from the inside out and
	# never with --deep, which would sign it again with the app's.
	@if [ -n "$(FSKIT_APPEX)" ]; then \
		mkdir -p $(DIST)/dmg-staging/KeibiDrop.app/Contents/Extensions; \
		cp -R "$(FSKIT_APPEX)" $(DIST)/dmg-staging/KeibiDrop.app/Contents/Extensions/KeibiDropFS.appex; \
	fi
	# Sign .app bundle if CODESIGN_IDENTITY is set
	@if [ -n "$(CODESIGN_IDENTITY)" ]; then \
		for b in keibidrop-cli kd kdmcp kdlink; do \
			codesign --force --options runtime --entitlements $(MACOS_ENTITLEMENTS) --sign "$(CODESIGN_IDENTITY)" --timestamp $(DIST)/dmg-staging/KeibiDrop.app/Contents/MacOS/$$b || exit 1; \
		done; \
		codesign --force --options runtime --entitlements $(MACOS_ENTITLEMENTS) --sign "$(CODESIGN_IDENTITY)" --timestamp $(DIST)/dmg-staging/KeibiDrop.app && \
		codesign --verify --deep --strict --verbose=2 $(DIST)/dmg-staging/KeibiDrop.app || exit 1; \
		echo "Signed KeibiDrop.app with $(CODESIGN_IDENTITY)"; \
	fi
	# Applications symlink for drag-to-install
	ln -s /Applications $(DIST)/dmg-staging/Applications
	hdiutil create -volname "KeibiDrop $(VERSION)" \
	  -srcfolder $(DIST)/dmg-staging \
	  -ov -format UDZO \
	  $(DIST)/keibidrop-$(VERSION)-darwin-$(GOARCH).dmg
	rm -rf $(DIST)/dmg-staging
	# Sign the .dmg too. Up to 0.5.0 only the app inside was signed, and the
	# image itself showed "code object is not signed at all".
	@if [ -n "$(CODESIGN_IDENTITY)" ]; then \
		codesign --force --sign "$(CODESIGN_IDENTITY)" --timestamp $(DIST)/keibidrop-$(VERSION)-darwin-$(GOARCH).dmg; \
		echo "Signed the .dmg with $(CODESIGN_IDENTITY)"; \
	fi
	@echo "Created $(DIST)/keibidrop-$(VERSION)-darwin-$(GOARCH).dmg"

# Linux .tar.gz — universal fallback
package-tar: $(DIST)
	@echo "Packaging .tar.gz for $(GOOS)-$(GOARCH)..."
	mkdir -p $(DIST)/tar-staging/keibidrop-$(VERSION)
	cp rust/target/release/keibidrop-rust $(DIST)/tar-staging/keibidrop-$(VERSION)/keibidrop
	cp keibidrop-cli $(DIST)/tar-staging/keibidrop-$(VERSION)/
	cp kd $(DIST)/tar-staging/keibidrop-$(VERSION)/
	cp kdmcp $(DIST)/tar-staging/keibidrop-$(VERSION)/
	cp kdlink $(DIST)/tar-staging/keibidrop-$(VERSION)/
	cp README.md LICENSE $(DIST)/tar-staging/keibidrop-$(VERSION)/
	cd $(DIST)/tar-staging && tar czf ../keibidrop-$(VERSION)-$(GOOS)-$(GOARCH).tar.gz keibidrop-$(VERSION)/
	rm -rf $(DIST)/tar-staging
	@echo "Created $(DIST)/keibidrop-$(VERSION)-$(GOOS)-$(GOARCH).tar.gz"

# Linux .deb — requires nfpm (go install github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.46.0)
package-deb: $(DIST)
	@echo "Packaging .deb for $(GOARCH)..."
	VERSION=$(VERSION) GOARCH=$(GOARCH) nfpm package -p deb -f nfpm.yaml -t $(DIST)/
	@echo "Created .deb in $(DIST)/"

# Windows .zip — contains kd.exe + keibidrop-cli.exe + keibidrop.exe + README + LICENSE
# The zip carries no WinFsp: it is the secondary download for people who want
# the bare files. The installer (installer/windows/build.sh) bundles WinFsp.
package-windows: $(DIST)
	@echo "Packaging Windows zip for $(GOARCH)..."
	mkdir -p $(DIST)/win-staging
	cp kd.exe $(DIST)/win-staging/ 2>/dev/null || cp kd $(DIST)/win-staging/kd.exe
	cp keibidrop-cli.exe $(DIST)/win-staging/ 2>/dev/null || cp keibidrop-cli $(DIST)/win-staging/keibidrop-cli.exe
	cp kdmcp.exe $(DIST)/win-staging/ 2>/dev/null || cp kdmcp $(DIST)/win-staging/kdmcp.exe
	cp kdlink.exe $(DIST)/win-staging/ 2>/dev/null || cp kdlink $(DIST)/win-staging/kdlink.exe
	cp rust/target/release/keibidrop-rust.exe $(DIST)/win-staging/keibidrop.exe 2>/dev/null || true
	cp README.md LICENSE LICENSING.md $(DIST)/win-staging/
ifeq ($(GOOS),windows)
	powershell.exe -Command "Compress-Archive -Path '$(DIST)/win-staging/*' -DestinationPath '$(DIST)/keibidrop-$(VERSION)-windows-$(GOARCH).zip' -Force"
else
	cd $(DIST)/win-staging && zip -r ../keibidrop-$(VERSION)-windows-$(GOARCH).zip .
endif
	rm -rf $(DIST)/win-staging
	@echo "Created $(DIST)/keibidrop-$(VERSION)-windows-$(GOARCH).zip"


# MCP bundle. kdmcp links cgofuse, so slices are built natively by the release
# matrix. macOS only: lipo joins the darwin slices.
#   make package-mcpb VERSION=x.y.z MCPB_DARWIN_ARM64=.. MCPB_DARWIN_AMD64=.. \
#     MCPB_WINDOWS=.. MCPB_LINUX=..
package-mcpb: $(DIST)
	@test -n "$(MCPB_DARWIN_ARM64)" || (echo "ERROR: set MCPB_DARWIN_ARM64" && exit 1)
	@test -n "$(MCPB_DARWIN_AMD64)" || (echo "ERROR: set MCPB_DARWIN_AMD64" && exit 1)
	@test -n "$(MCPB_WINDOWS)" || (echo "ERROR: set MCPB_WINDOWS" && exit 1)
	@test -n "$(MCPB_LINUX)" || (echo "ERROR: set MCPB_LINUX" && exit 1)
	@echo "Packaging .mcpb for $(VERSION)..."
	rm -rf $(DIST)/mcpb-staging
	mkdir -p $(DIST)/mcpb-staging/server
	lipo -create -output $(DIST)/mcpb-staging/server/kdmcp \
	  $(MCPB_DARWIN_ARM64) $(MCPB_DARWIN_AMD64)
	cp $(MCPB_WINDOWS) $(DIST)/mcpb-staging/server/kdmcp.exe
	cp $(MCPB_LINUX) $(DIST)/mcpb-staging/server/kdmcp-linux
	chmod +x $(DIST)/mcpb-staging/server/kdmcp $(DIST)/mcpb-staging/server/kdmcp.exe \
	  $(DIST)/mcpb-staging/server/kdmcp-linux
	sed 's/__VERSION__/$(VERSION)/' packaging/mcpb/manifest.json \
	  > $(DIST)/mcpb-staging/manifest.json
ifneq ($(CODESIGN_IDENTITY),)
	codesign --force --options runtime --entitlements $(MACOS_ENTITLEMENTS) --sign "$(CODESIGN_IDENTITY)" --timestamp \
	  $(DIST)/mcpb-staging/server/kdmcp
endif
	cd $(DIST)/mcpb-staging && zip -qrD ../keibidrop-mcp.mcpb manifest.json server
	rm -rf $(DIST)/mcpb-staging
	@echo "Created $(DIST)/keibidrop-mcp.mcpb"
	@shasum -a 256 $(DIST)/keibidrop-mcp.mcpb

# Serving-peer container image (docker/Dockerfile). Local single-arch build;
# the release workflow publishes the multi-arch image to GHCR on every tag.
IMAGE ?= ghcr.io/keibisoft/keibidrop
docker-image:
	docker build -f docker/Dockerfile -t $(IMAGE):$(VERSION) -t $(IMAGE):latest \
	  --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) .

# Chocolatey .nupkg — requires choco pack + package-windows first
# Choco requires semver without 'v' prefix (e.g. 0.1.1, not v0.1.1).

package-choco: $(DIST)
	@echo "Packaging Chocolatey .nupkg ($(VERSION))..."
	$(eval WIN_SETUP := $(DIST)/keibidrop-$(VERSION)-windows-$(GOARCH)-setup.exe)
	$(eval SHA256 := $(shell shasum -a 256 $(WIN_SETUP) 2>/dev/null | cut -d' ' -f1))
	@test -n "$(SHA256)" || (echo "ERROR: $(WIN_SETUP) not found — build it first: installer/windows/build.sh $(VERSION)" && exit 1)
	VERSION=$(VERSION) envsubst '$$VERSION' < choco/keibidrop.nuspec.tmpl > $(DIST)/keibidrop.nuspec
	mkdir -p $(DIST)/tools
	TAG=v$(VERSION) SEMVER=$(VERSION) SHA256=$(SHA256) envsubst '$$TAG$$SEMVER$$SHA256' < choco/tools/chocolateyinstall.ps1.tmpl > $(DIST)/tools/chocolateyinstall.ps1
	cp choco/tools/chocolateyuninstall.ps1 $(DIST)/tools/
	cd $(DIST) && choco pack keibidrop.nuspec || echo "choco pack failed"
	@echo "Created .nupkg in $(DIST)/ (SHA256=$(SHA256))"

# Generate SHA256 checksums for all release artifacts
checksums: $(DIST)
	cd $(DIST) && shasum -a 256 keibidrop-* > SHA256SUMS
	@echo "Created $(DIST)/SHA256SUMS"

# Local choco install/uninstall test — validates the package before pushing.
# Requires: make package-choco first. Runs elevated (UAC prompt).
# CHOCO_SOURCE is the Windows path of $(DIST), for example C:\src\KeibiDrop\dist.
CHOCO_SOURCE ?=
test-choco: package-choco
	@test -n "$(CHOCO_SOURCE)" || { echo "test-choco: set CHOCO_SOURCE to the Windows path of $(DIST)"; exit 1; }
	@echo "=== Testing Chocolatey package locally ==="
	@echo "Installing keibidrop from local nupkg..."
	powershell.exe -Command "Start-Process powershell.exe -Verb RunAs -Wait -ArgumentList \
	  '-NoProfile -Command \"choco install keibidrop -s $(CHOCO_SOURCE) -y --force 2>&1 | Tee-Object C:\\temp\\choco_test.log; \
	  Write-Host \\\"--- Verifying binaries ---\\\"; \
	  if (Get-Command keibidrop-cli.exe -ErrorAction SilentlyContinue) { keibidrop-cli.exe --version } else { Write-Host \\\"FAIL: keibidrop-cli.exe not in PATH\\\" }; \
	  Write-Host \\\"--- Uninstalling ---\\\"; \
	  choco uninstall keibidrop -y 2>&1 | Tee-Object -Append C:\\temp\\choco_test.log\"'"
	@echo "=== Test log at C:\\temp\\choco_test.log ==="
	@cat /c/temp/choco_test.log 2>/dev/null | tr -d '\0' || true

clean-dist:
	rm -rf $(DIST)

# ── Mobile ────────────────────────────────────────────────

MOBILE_REPO ?= ../KeibiDropMobile

# Mobile: pin GOTOOLCHAIN to go.mod's Go (gomobile needs >= 1.24), and add x/mobile to
# go.mod transiently (restored after) so the committed go.mod stays in sync with origin.
MOBILE_GOTOOLCHAIN ?= go$(GO_MOD_VERSION)
MOBILE_PREP = cp go.mod go.mod.bak && cp go.sum go.sum.bak && trap '[ -f go.mod.bak ] && mv -f go.mod.bak go.mod; [ -f go.sum.bak ] && mv -f go.sum.bak go.sum; :' EXIT INT TERM && GOTOOLCHAIN=$(MOBILE_GOTOOLCHAIN) go get -tool golang.org/x/mobile/cmd/gobind@$(MOBILE_PKG_VERSION)

# Install gomobile + gobind (run once, or when 'gomobile version' says it's out of date).
# x/mobile has no semver tags, so @latest drifts; pin the pseudo-version instead.
MOBILE_PKG_VERSION := v0.0.0-20260803200217-62cee1672c8e

mobile-tools:
	GOTOOLCHAIN=$(MOBILE_GOTOOLCHAIN) go install golang.org/x/mobile/cmd/gomobile@$(MOBILE_PKG_VERSION)
	GOTOOLCHAIN=$(MOBILE_GOTOOLCHAIN) go install golang.org/x/mobile/cmd/gobind@$(MOBILE_PKG_VERSION)

build-ios:
	@$(MOBILE_PREP) && \
	GOTOOLCHAIN=$(MOBILE_GOTOOLCHAIN) GOFLAGS="-mod=mod" \
	PATH="$$PATH:$$(go env GOPATH)/bin" \
	gomobile bind -target=ios -o KeibiDrop.xcframework ./mobile
	rm -rf ios/KeibiDrop/KeibiDrop.xcframework
	cp -r KeibiDrop.xcframework ios/KeibiDrop/KeibiDrop.xcframework

# Auto-detect SDK/NDK; override by exporting ANDROID_HOME / ANDROID_NDK_HOME.
ifeq ($(strip $(ANDROID_HOME)),)
ANDROID_HOME := $(firstword $(wildcard $(HOME)/Android/Sdk $(HOME)/Library/Android/sdk /usr/local/share/android-commandlinetools /opt/android-sdk))
endif
ifeq ($(strip $(ANDROID_NDK_HOME)),)
ANDROID_NDK_HOME := $(lastword $(sort $(wildcard $(ANDROID_HOME)/ndk/*)))
endif

build-android:
	@$(MOBILE_PREP) && \
	ANDROID_HOME=$(ANDROID_HOME) ANDROID_NDK_HOME=$(ANDROID_NDK_HOME) \
	GOTOOLCHAIN=$(MOBILE_GOTOOLCHAIN) GOFLAGS="-mod=mod" \
	PATH="$$PATH:$$(go env GOPATH)/bin" \
	gomobile bind -target=android -androidapi 28 -trimpath \
	  -ldflags "-s -w -X github.com/KeibiSoft/KeibiDrop/pkg/logic/common.Version=$(VERSION) -X github.com/KeibiSoft/KeibiDrop/pkg/logic/common.CommitHash=$(COMMIT) -extldflags '-Wl,-z,max-page-size=16384'" \
	  -o keibidrop.aar ./mobile

# Sync mobile app source + frameworks to the private KeibiDropMobile repo.
# Edit in KeibiDrop/ios and KeibiDrop/android, run this, commit in KeibiDropMobile.
sync-mobile:
	@echo "Syncing to $(MOBILE_REPO)..."
	rsync -av --delete --exclude='build/' --exclude='.DS_Store' ios/ $(MOBILE_REPO)/ios/
	rsync -av --delete --exclude='build/' --exclude='.DS_Store' android/ $(MOBILE_REPO)/android/
	@if [ -d KeibiDrop.xcframework ]; then \
		rsync -av --delete KeibiDrop.xcframework/ $(MOBILE_REPO)/ios/KeibiDrop/KeibiDrop.xcframework/; \
	fi
	@if [ -f keibidrop.aar ]; then \
		cp keibidrop.aar $(MOBILE_REPO)/keibidrop.aar; \
	fi
	@echo "Done. cd $(MOBILE_REPO) && git add -A && git commit"

SIM_ID ?= C415CC66-0845-4AA9-96CB-178CBC42A44F

# Build + run on iOS Simulator
run-ios-sim: build-ios
	rm -rf ios/build
	xcodebuild -project ios/KeibiDrop.xcodeproj -scheme KeibiDrop \
		-sdk iphonesimulator -destination 'platform=iOS Simulator,id=$(SIM_ID)' \
		-derivedDataPath ios/build build
	xcrun simctl boot $(SIM_ID) 2>/dev/null || true
	open -a Simulator
	xcrun simctl install $(SIM_ID) ios/build/Build/Products/Debug-iphonesimulator/KeibiDrop.app
	xcrun simctl launch $(SIM_ID) com.keibisoft.keibidrop

restart-ios:
	xcrun simctl launch --terminate-running-process booted com.keibisoft.keibidrop

# Build + run on Android device/emulator (requires Android SDK + device connected)
run-android: build-android
	cd android && JAVA_HOME="$(shell /usr/libexec/java_home -v 21 2>/dev/null || echo '/Applications/Android Studio.app/Contents/jbr/Contents/Home')" ./gradlew assembleDebug
	adb install android/app/build/outputs/apk/debug/app-debug.apk
	adb shell am start -n com.keibisoft.keibidrop/.MainActivity

restart-android:
	adb shell am force-stop com.keibisoft.keibidrop
	adb shell am start -n com.keibisoft.keibidrop/.MainActivity

clean: clean-dist
	rm -f keibidrop-cli keibidrop-cli.exe kd kd.exe libkeibidrop.a libkeibidrop.h
	rm -rf KeibiDrop.xcframework keibidrop.aar

# ── Run (dev) ─────────────────────────────────────────────
# Alice: ports 26001/26002    Bob: ports 26003/26004
# Relay: override with RELAY=http://localhost:54321 for local testing

RELAY   ?= https://keibidroprelay.keibisoft.com/
BRIDGE  ?= bridge.keibisoft.com:26600
SCRIPTS := scripts/dev

# On Windows, WinFSP requires drive letters for FUSE mount points.
# On Linux/macOS a subdirectory is fine.
ifeq ($(GOOS),windows)
ALICE_MOUNT ?= K:
BOB_MOUNT   ?= L:
else
ALICE_MOUNT ?= MountAlice
BOB_MOUNT   ?= MountBob
endif

# Rust UI (FUSE toggle is in the UI, no need for NO_FUSE env)
run-alice:
	KEIBIDROP_CONFIG_DIR=$(HOME)/.config/keibidrop-alice TO_MOUNT_PATH=$(ALICE_MOUNT) KEIBIDROP_RELAY=$(RELAY) BRIDGE_ADDR=$(BRIDGE) INBOUND_PORT=26001 OUTBOUND_PORT=26002 bash $(SCRIPTS)/example_run_rust_ui_nofuse.sh
# Alice as an app bundle (~/Applications/KeibiDrop-dev.app), so the Finder's
# "Send with KeibiDrop" and kd:// links reach her. Use it in place of run-alice:
# it builds, signs (Developer ID when that key is in the keychain), registers
# and starts her.
run-alice-app: build-rust
	KEIBIDROP_RELAY=$(RELAY) BRIDGE_ADDR=$(BRIDGE) CODESIGN_IDENTITY="$(CODESIGN_IDENTITY)" bash $(SCRIPTS)/alice_app.sh
	open $(HOME)/Applications/KeibiDrop-dev.app
run-bob:
	KEIBIDROP_CONFIG_DIR=$(HOME)/.config/keibidrop-bob TO_MOUNT_PATH=$(BOB_MOUNT) KEIBIDROP_RELAY=$(RELAY) BRIDGE_ADDR=$(BRIDGE) INBOUND_PORT=26003 OUTBOUND_PORT=26004 bash $(SCRIPTS)/example_run_rust_ui.sh

# Go CLI
run-cli-alice:
	KEIBIDROP_CONFIG_DIR=$(HOME)/.config/keibidrop-alice KEIBIDROP_RELAY=$(RELAY) INBOUND_PORT=26001 OUTBOUND_PORT=26002 bash $(SCRIPTS)/example_run_cli.sh
run-cli-bob:
	KEIBIDROP_CONFIG_DIR=$(HOME)/.config/keibidrop-bob KEIBIDROP_RELAY=$(RELAY) INBOUND_PORT=26003 OUTBOUND_PORT=26004 bash $(SCRIPTS)/example_run_peer_cli.sh

# kd daemon (agent, always no-FUSE)
run-kd-alice:
	KD_NO_FUSE=1 KD_RELAY=$(RELAY) KD_INBOUND_PORT=26001 KD_OUTBOUND_PORT=26002 bash $(SCRIPTS)/example_run_kd_alice.sh
run-kd-bob:
	KD_NO_FUSE=1 KD_RELAY=$(RELAY) KD_INBOUND_PORT=26003 KD_OUTBOUND_PORT=26004 bash $(SCRIPTS)/example_run_kd_bob.sh

# ── Bridge mode (for peers behind firewalls / NAT) ───────
# Both peers connect outbound to the bridge relay. No inbound ports needed.
# Default bridge: bridge.keibisoft.com:26600 (Timisoara)
# Override: make run-bridge-alice BRIDGE=your-server:26600

run-bridge-alice: build-kd
	KD_RELAY=https://keibidroprelay.keibisoft.com/ KD_BRIDGE=$(BRIDGE) \
	KD_NO_FUSE=1 KD_SAVE_PATH=SaveAlice KD_SOCKET=/tmp/kd-alice.sock \
	./kd start

run-bridge-bob: build-kd
	KD_RELAY=https://keibidroprelay.keibisoft.com/ KD_BRIDGE=$(BRIDGE) \
	KD_NO_FUSE=1 KD_SAVE_PATH=SaveBob KD_SOCKET=/tmp/kd-bob.sock \
	./kd start

run-bridge-alice-fuse: build-kd
	KD_RELAY=https://keibidroprelay.keibisoft.com/ KD_BRIDGE=$(BRIDGE) \
	KD_SAVE_PATH=SaveAlice KD_MOUNT_PATH=MountAlice KD_SOCKET=/tmp/kd-alice.sock \
	./kd start

run-bridge-bob-fuse: build-kd
	KD_RELAY=https://keibidroprelay.keibisoft.com/ KD_BRIDGE=$(BRIDGE) \
	KD_SAVE_PATH=SaveBob KD_MOUNT_PATH=MountBob KD_SOCKET=/tmp/kd-bob.sock \
	./kd start

# ── Help ──────────────────────────────────────────────────

help:
	@echo "Build:"
	@echo "  make build-cli              Build interactive CLI"
	@echo "  make build-kd               Build agent daemon"
	@echo "  make build-rust             Build Rust/Slint UI (includes protoc + Go static lib)"
	@echo "  make build-all              Build everything"
	@echo ""
	@echo "Run (dev):                    Alice=26001/26002  Bob=26003/26004"
	@echo "  make run-alice              Rust UI, Alice (FUSE toggle in UI)"
	@echo "  make run-alice-app          Rust UI, Alice as an app (Finder service, kd:// links)"
	@echo "  make run-bob                Rust UI, Bob   (FUSE toggle in UI)"
	@echo "  make run-cli-alice          Go CLI, Alice"
	@echo "  make run-cli-bob            Go CLI, Bob"
	@echo "  make run-kd-alice           kd daemon, Alice (local/direct)"
	@echo "  make run-kd-bob             kd daemon, Bob (local/direct)"
	@echo "  make run-bridge-alice       kd via bridge relay, Alice (no-FUSE)"
	@echo "  make run-bridge-bob         kd via bridge relay, Bob (no-FUSE)"
	@echo "  make run-bridge-alice-fuse  kd via bridge relay, Alice (FUSE)"
	@echo "  make run-bridge-bob-fuse    kd via bridge relay, Bob (FUSE)"
	@echo ""
	@echo "Test & Lint:"
	@echo "  make test                   Run all integration tests"
	@echo "  make lint                   Run golangci-lint"
	@echo "  make sec                    Run gosec security scanner"
	@echo ""
	@echo "Packaging:"
	@echo "  make package-macos          .dmg for macOS"
	@echo "  make package-tar            .tar.gz archive"
	@echo "  make package-deb            .deb package (needs nfpm)"
	@echo "  make package-windows        .zip for Windows"
	@echo "  make package-explorer-menu  Windows 11 Explorer menu package (needs MAKEAPPX)"
	@echo "  make package-choco          Chocolatey .nupkg"
	@echo "  make checksums              SHA256SUMS for dist/"
	@echo ""
	@echo "Mobile:"
	@echo "  make mobile-tools           Install gomobile + gobind (once)"
	@echo "  make build-ios              Build iOS framework (.xcframework)"
	@echo "  make build-android          Build Android library (.aar)"
	@echo "  make run-ios-sim            Build + run on iOS Simulator"
	@echo "  make run-android-emu        Build + run on Android emulator"
	@echo "  make sync-mobile            Sync ios/ android/ to KeibiDropMobile repo"
	@echo ""
	@echo "Other:"
	@echo "  make protoc                 Regenerate gRPC stubs"
	@echo "  make rust-bindings          Regenerate Rust FFI bindings"
	@echo "  make clean                  Remove build artifacts"

# ── WAN Testing (Mac <-> VPS) ─────────────────────────────────────────────────
wan-deploy: build-kd
	bash scripts/wan/deploy.sh

wan-clean:
	bash scripts/wan/clean.sh

wan-start:
	bash scripts/wan/start.sh

wan-benchmark:
	bash scripts/wan/benchmark.sh

wan-test: wan-clean wan-start wan-benchmark

# ── Android Dev Helpers ───────────────────────────────────────────────
# Push text from Mac clipboard to Android device clipboard + paste into focused field.
# Usage: make android-push-clip FP=<fingerprint>
# Tap peer code field on Android first, then run this.
android-push-clip:
	@if [ -z "$(FP)" ]; then echo "Usage: make android-push-clip FP=<fingerprint>"; exit 1; fi
	adb shell input text '$(FP)'

# Pull fingerprint from Android screen to Mac clipboard.
# Works by dumping the UI tree and finding the fingerprint-length text.
android-pull-clip:
	@adb shell uiautomator dump /sdcard/ui.xml >/dev/null 2>&1; \
	adb pull /sdcard/ui.xml /tmp/_kd_ui.xml >/dev/null 2>&1; \
	FP=$$(grep -o 'text="[^"]*"' /tmp/_kd_ui.xml | grep -E '[A-Za-z0-9_-]{60,}' | tail -1 | sed 's/text="//;s/"//'); \
	if [ -z "$$FP" ]; then echo "No fingerprint found on screen. Make sure the app is open."; exit 1; fi; \
	echo "$$FP" | tr -d '\n' | pbcopy; \
	echo "Pulled: $$FP"

# Deploy latest AAR + APK to connected Android device.
android-deploy: build-android
	cp keibidrop.aar ../KeibiDropMobile/keibidrop.aar
	JAVA_HOME=/usr/local/opt/openjdk@21/libexec/openjdk.jdk/Contents/Home \
	  cd ../KeibiDropMobile/android && ./gradlew assembleDebug
	adb install -r ../KeibiDropMobile/android/app/build/outputs/apk/debug/app-debug.apk
	adb shell am force-stop com.keibisoft.keibidrop
	adb shell am start -n com.keibisoft.keibidrop/.MainActivity

.PHONY: build-cli build-kd build-kdmcp build-kdlink build-static-rust-bridge build-rust build-rust-windows build-explorer-command package-explorer-menu build-all \
        test test-race lint sec install-proto protoc rust-bindings slint-preview \
        package-macos package-tar package-deb package-windows package-choco package-mcpb \
        checksums clean-dist clean \
        run-alice run-alice-app run-bob \
        run-cli-alice run-cli-bob \
        run-kd-alice run-kd-bob \
        run-bridge-alice run-bridge-bob run-bridge-alice-fuse run-bridge-bob-fuse \
        mobile-tools build-ios build-android run-ios-sim run-android-emu sync-mobile \
        wan-deploy wan-clean wan-start wan-benchmark wan-test help \
        android-push-clip android-pull-clip android-deploy \
        lint-go lint-shell lint-actions sec-go sec-rust sec-js

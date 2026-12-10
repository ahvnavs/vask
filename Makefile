SHELL := /bin/bash
.ONESHELL:
.SHELLFLAGS := -euo pipefail -c

ROOT_DIR := $(CURDIR)
CARGO_MANIFEST := $(ROOT_DIR)/runner/Cargo.toml
RUNNER_BIN := $(ROOT_DIR)/runner/target/debug/vask-runner
RUNNER_RELEASE_BIN := $(ROOT_DIR)/runner/target/release/vask-runner
PREFIX ?= $(HOME)/.local
BINDIR := $(PREFIX)/bin

VERSION ?= 0.7.3
GIT_DESCRIBE := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
BUILD_DATE := $(shell date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || echo dev)
VERSION_LDFLAGS := -X github.com/vask-ai/vask/internal/version.Version=$(VERSION) -X github.com/vask-ai/vask/internal/version.Commit=$(GIT_DESCRIBE) -X github.com/vask-ai/vask/internal/version.BuildDate=$(BUILD_DATE)

.PHONY: build build-release build-win-bridge install test lint verify demo clean

build:
	mkdir -p "$(ROOT_DIR)/bin"
	CGO_ENABLED=0 go -C go build ./...
	CGO_ENABLED=0 go -C go build -ldflags="$(VERSION_LDFLAGS)" -o "$(ROOT_DIR)/bin/vask" ./cmd/vask
	CGO_ENABLED=0 go -C go build -ldflags="$(VERSION_LDFLAGS)" -o "$(ROOT_DIR)/bin/vaskd" ./cmd/vaskd
	VASK_GIT_COMMIT="$(GIT_DESCRIBE)" cargo build --manifest-path "$(CARGO_MANIFEST)" --bin vask-runner

build-release:
	mkdir -p "$(ROOT_DIR)/bin"
	CGO_ENABLED=0 go -C go build -trimpath -ldflags="-s -w $(VERSION_LDFLAGS)" -o "$(ROOT_DIR)/bin/vask" ./cmd/vask
	CGO_ENABLED=0 go -C go build -trimpath -ldflags="-s -w $(VERSION_LDFLAGS)" -o "$(ROOT_DIR)/bin/vaskd" ./cmd/vaskd
	VASK_GIT_COMMIT="$(GIT_DESCRIBE)" cargo build --release --manifest-path "$(CARGO_MANIFEST)" --bin vask-runner

build-win-bridge:
	@mkdir -p "$(ROOT_DIR)/bin"
	@if command -v x86_64-w64-mingw32-gcc >/dev/null 2>&1 && rustup target list --installed 2>/dev/null | grep -qx 'x86_64-pc-windows-gnu'; then \
		cargo build --release --manifest-path "$(CARGO_MANIFEST)" --target x86_64-pc-windows-gnu --bin vask-win-bridge; \
		cp "$(ROOT_DIR)/runner/target/x86_64-pc-windows-gnu/release/vask-win-bridge.exe" "$(ROOT_DIR)/bin/vask-win-bridge.exe"; \
	elif command -v cargo-xwin >/dev/null 2>&1; then \
		cargo xwin build --release --manifest-path "$(CARGO_MANIFEST)" --target x86_64-pc-windows-msvc --bin vask-win-bridge; \
		cp "$(ROOT_DIR)/runner/target/x86_64-pc-windows-msvc/release/vask-win-bridge.exe" "$(ROOT_DIR)/bin/vask-win-bridge.exe"; \
	else \
		echo "Skipping build-win-bridge: neither x86_64-pc-windows-gnu (x86_64-w64-mingw32-gcc) nor cargo-xwin is installed."; \
	fi

install: build-release
	install -d "$(BINDIR)"
	install -m 0755 "$(ROOT_DIR)/bin/vask" "$(BINDIR)/vask"
	install -m 0755 "$(ROOT_DIR)/bin/vaskd" "$(BINDIR)/vaskd"
	install -m 0755 "$(RUNNER_RELEASE_BIN)" "$(BINDIR)/vask-runner"

lint:
	CGO_ENABLED=0 go -C go vet ./...
	@deps="$$(CGO_ENABLED=0 go -C go list -deps ./cmd/vaskd)"; \
	if printf '%s\n' "$$deps" | grep -qE 'charm\.land/(bubbletea|bubbles|lipgloss)/v2|internal/tui'; then \
		echo "ERROR: vaskd must never import TUI dependencies" >&2; \
		exit 1; \
	fi
	cargo fmt --check --manifest-path "$(CARGO_MANIFEST)"
	cargo clippy --manifest-path "$(CARGO_MANIFEST)" --all-targets -- -D warnings
	@if command -v x86_64-w64-mingw32-gcc >/dev/null 2>&1 && rustup target list --installed 2>/dev/null | grep -qx 'x86_64-pc-windows-gnu'; then \
		cargo clippy --manifest-path "$(CARGO_MANIFEST)" --target x86_64-pc-windows-gnu -p vask-win-bridge --all-targets -- -D warnings; \
	fi

test:
	VASK_GIT_COMMIT="$(GIT_DESCRIBE)" cargo build --manifest-path "$(CARGO_MANIFEST)" --bin vask-runner
	VASK_RUNNER_BIN="$(RUNNER_BIN)" CGO_ENABLED=0 go -C go test -count=1 -ldflags="$(VERSION_LDFLAGS)" -v ./...
	cargo test --manifest-path "$(CARGO_MANIFEST)"

verify: lint test build

demo:
	@command -v vhs >/dev/null 2>&1 || { \
		echo "Charm VHS is required to record docs/assets/demo.gif (install: https://github.com/charmbracelet/vhs)" >&2; \
		exit 1; \
	}
	vhs "$(ROOT_DIR)/docs/assets/demo.tape"

clean:
	rm -rf "$(ROOT_DIR)/bin"
	cargo clean --manifest-path "$(CARGO_MANIFEST)"

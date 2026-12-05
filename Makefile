SHELL := /bin/bash
.ONESHELL:
.SHELLFLAGS := -euo pipefail -c

ROOT_DIR := $(CURDIR)
CARGO_MANIFEST := $(ROOT_DIR)/runner/Cargo.toml
RUNNER_BIN := $(ROOT_DIR)/runner/target/debug/vask-runner
RUNNER_RELEASE_BIN := $(ROOT_DIR)/runner/target/release/vask-runner
PREFIX ?= $(HOME)/.local
BINDIR := $(PREFIX)/bin

.PHONY: build build-release install test lint verify clean

build:
	mkdir -p "$(ROOT_DIR)/bin"
	CGO_ENABLED=0 go -C go build ./...
	CGO_ENABLED=0 go -C go build -o "$(ROOT_DIR)/bin/vask" ./cmd/vask
	CGO_ENABLED=0 go -C go build -o "$(ROOT_DIR)/bin/vaskd" ./cmd/vaskd
	cargo build --manifest-path "$(CARGO_MANIFEST)" --bin vask-runner

build-release:
	mkdir -p "$(ROOT_DIR)/bin"
	CGO_ENABLED=0 go -C go build -trimpath -ldflags="-s -w" -o "$(ROOT_DIR)/bin/vask" ./cmd/vask
	CGO_ENABLED=0 go -C go build -trimpath -ldflags="-s -w" -o "$(ROOT_DIR)/bin/vaskd" ./cmd/vaskd
	cargo build --release --manifest-path "$(CARGO_MANIFEST)" --bin vask-runner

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

test:
	cargo build --manifest-path "$(CARGO_MANIFEST)" --bin vask-runner
	VASK_RUNNER_BIN="$(RUNNER_BIN)" CGO_ENABLED=0 go -C go test -v ./...
	cargo test --manifest-path "$(CARGO_MANIFEST)"

verify: lint test build

clean:
	rm -rf "$(ROOT_DIR)/bin"
	cargo clean --manifest-path "$(CARGO_MANIFEST)"

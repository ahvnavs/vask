#!/bin/sh
# vask public installer
# Usage: curl -fsSL https://ahvnavs.github.io/vask/install.sh | sh
# Environment overrides:
#   VASK_VERSION      - Release tag or semver (e.g. "v0.6.0" or "0.6.0"); defaults to latest release
#   VASK_INSTALL_DIR  - Target bin directory; defaults to "$HOME/.local/bin"
#   VASK_REPO         - GitHub repository "<owner>/<repo>"; defaults to "ahvnavs/vask"

set -eu

REPO="${VASK_REPO:-ahvnavs/vask}"
INSTALL_DIR="${VASK_INSTALL_DIR:-$HOME/.local/bin}"
REQUESTED_VERSION="${VASK_VERSION:-latest}"

log() {
    printf '[vask-install] %s\n' "$*"
}

warn() {
    printf '[vask-install] WARNING: %s\n' "$*" >&2
}

die() {
    printf '[vask-install] ERROR: %s\n' "$*" >&2
    exit 1
}

need_cmd() {
    command -v "$1" >/dev/null 2>&1 || die "required command not found: $1"
}

fetch_to_file() {
    url="$1"
    out="$2"
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL --retry 3 --retry-delay 1 -o "$out" "$url"
    elif command -v wget >/dev/null 2>&1; then
        wget -qO "$out" "$url"
    else
        die "either curl or wget is required to download release artifacts"
    fi
}

resolve_latest_tag() {
    latest_url="https://github.com/${REPO}/releases/latest"
    if command -v curl >/dev/null 2>&1; then
        effective="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$latest_url" || true)"
        tag="${effective##*/}"
        if [ -n "$tag" ] && [ "$tag" != "latest" ] && [ "$tag" != "releases" ]; then
            printf '%s\n' "$tag"
            return 0
        fi
        api_json="$(curl -fsSL -H 'Accept: application/vnd.github+json' "https://api.github.com/repos/${REPO}/releases/latest" || true)"
    elif command -v wget >/dev/null 2>&1; then
        api_json="$(wget -qO- "https://api.github.com/repos/${REPO}/releases/latest" || true)"
    else
        die "either curl or wget is required"
    fi

    tag="$(printf '%s\n' "${api_json:-}" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
    [ -n "$tag" ] || die "failed to resolve latest release tag for ${REPO}; set VASK_VERSION=v0.6.0 explicitly"
    printf '%s\n' "$tag"
}

sha256_file() {
    target="$1"
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$target" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$target" | awk '{print $1}'
    elif command -v openssl >/dev/null 2>&1; then
        openssl dgst -sha256 "$target" | awk '{print $NF}'
    else
        die "no SHA-256 tool found (need sha256sum, shasum, or openssl)"
    fi
}

detect_os() {
    os="$(uname -s)"
    case "$os" in
        Linux) printf 'linux\n' ;;
        *) die "unsupported operating system: ${os}. vask currently supports Linux and WSL2 (with Landlock + seccomp-bpf)." ;;
    esac
}

detect_arch() {
    arch="$(uname -m)"
    case "$arch" in
        x86_64|amd64) printf 'amd64\n' ;;
        aarch64|arm64) printf 'arm64\n' ;;
        *) die "unsupported CPU architecture: ${arch}. Supported architectures: amd64, arm64." ;;
    esac
}

is_wsl2() {
    if [ -r /proc/sys/kernel/osrelease ]; then
        case "$(cat /proc/sys/kernel/osrelease)" in
            *[Mm]icrosoft*|*WSL*) return 0 ;;
        esac
    fi
    if [ -r /proc/version ]; then
        case "$(cat /proc/version)" in
            *[Mm]icrosoft*|*WSL*) return 0 ;;
        esac
    fi
    return 1
}

main() {
    need_cmd uname
    need_cmd tar
    need_cmd awk
    need_cmd grep
    need_cmd sed
    need_cmd install

    os="$(detect_os)"
    arch="$(detect_arch)"

    if [ "$REQUESTED_VERSION" = "latest" ]; then
        tag="$(resolve_latest_tag)"
    else
        case "$REQUESTED_VERSION" in
            v*) tag="$REQUESTED_VERSION" ;;
            *) tag="v${REQUESTED_VERSION}" ;;
        esac
    fi
    version="${tag#v}"

    archive_name="vask_${version}_${os}_${arch}.tar.gz"
    base_url="https://github.com/${REPO}/releases/download/${tag}"
    archive_url="${base_url}/${archive_name}"
    sums_url="${base_url}/SHA256SUMS.txt"

    tmpdir="$(mktemp -d "${TMPDIR:-/tmp}/vask-install.XXXXXX")"
    cleanup() {
        rm -rf "$tmpdir"
    }
    trap cleanup EXIT INT TERM

    log "Installing vask ${tag} (${os}/${arch}) from ${REPO}"
    log "Downloading ${archive_name}..."
    fetch_to_file "$archive_url" "${tmpdir}/${archive_name}" || die "failed to download ${archive_url}"

    log "Downloading SHA256SUMS.txt..."
    fetch_to_file "$sums_url" "${tmpdir}/SHA256SUMS.txt" || die "failed to download ${sums_url}"

    expected_sum="$(awk -v file="$archive_name" '
        {
            f = $2
            sub(/^\*\//, "", f)
            sub(/^\.\//, "", f)
            sub(/^\*/, "", f)
            if (f == file) { print $1; exit }
        }
    ' "${tmpdir}/SHA256SUMS.txt")"
    [ -n "$expected_sum" ] || die "checksum entry for ${archive_name} not found in SHA256SUMS.txt"

    actual_sum="$(sha256_file "${tmpdir}/${archive_name}")"
    if [ "$actual_sum" != "$expected_sum" ]; then
        die "SHA-256 verification failed for ${archive_name} (expected ${expected_sum}, got ${actual_sum})"
    fi
    log "SHA-256 checksum verified."

    mkdir -p "${tmpdir}/extract"
    tar -xzf "${tmpdir}/${archive_name}" -C "${tmpdir}/extract"

    for bin in vask vaskd vask-runner; do
        [ -f "${tmpdir}/extract/${bin}" ] || die "release archive missing expected binary: ${bin}"
    done

    mkdir -p "$INSTALL_DIR"
    for bin in vask vaskd vask-runner; do
        install -m 0755 "${tmpdir}/extract/${bin}" "${INSTALL_DIR}/${bin}"
    done

    log "Installed vask, vaskd, and vask-runner to ${INSTALL_DIR}"

    if [ -x "${INSTALL_DIR}/vask" ]; then
        version_out="$("${INSTALL_DIR}/vask" --version 2>/dev/null || true)"
        [ -n "$version_out" ] && log "Verified binary: ${version_out}"
    fi

    if is_wsl2; then
        log "WSL2 environment detected."
        printf '\n  Optional Windows Desktop Bridge (UI Automation from WSL2):\n'
        printf '    Download vask-win-bridge_%s_windows_amd64.exe from %s/releases/tag/%s\n' "$version" "https://github.com/${REPO}" "$tag"
        printf '    and run: vask win-bridge install --binary /path/to/vask-win-bridge.exe\n'
    fi

    case ":${PATH:-}:" in
        *":${INSTALL_DIR}:"*) ;;
        *)
            warn "${INSTALL_DIR} is not currently in your PATH."
            printf '\n  Add it to your shell profile (~/.bashrc, ~/.zshrc, etc.):\n'
            printf '    export PATH="%s:$PATH"\n' "$INSTALL_DIR"
            ;;
    esac

    printf '\nNext steps:\n'
    printf '  1. vask          # Auto-detects API keys or local engines, or launches 10-second setup\n'
    printf '  2. vask init     # Explicitly configure a provider preset (Groq, Gemini, OpenRouter, OpenAI, Ollama, vLLM)\n'
    printf '  3. vask doctor   # Verify Landlock ABI, seccomp-bpf, vask-runner, and discovered models\n'
}

main "$@"

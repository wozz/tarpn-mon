#!/usr/bin/env bash
# Build multi-architecture static binaries and offline install tarballs for tarpn-threads.
#
# Outputs in dist/release/:
#   tarpn-threads.linux-arm32                (Raspberry Pi 32-bit OS, GOARM=6 -> Pi Zero/1/2/3/4)
#   tarpn-threads.linux-arm64                (Raspberry Pi 64-bit OS -> Pi 3/4/5)
#   tarpn-threads.linux-amd64                (x86_64 Linux)
#   tarpn-threads-<ver>-linux-<arch>.tar.gz  (Self-contained offline install bundle)
#   SHA256SUMS
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${1:-${VERSION:-$(git -C "$ROOT_DIR" describe --tags --always --dirty 2>/dev/null || echo "dev")}}"
OUT_DIR="${ROOT_DIR}/dist/release"

mkdir -p "$OUT_DIR"

build_arch() {
    local arch_label="$1" goos="$2" goarch="$3" goarm="${4:-}"
    local bin_name="tarpn-threads.linux-${arch_label}"
    local bin_path="${OUT_DIR}/${bin_name}"

    echo "==> Building ${bin_name} (version=${VERSION})"
    (
        cd "$ROOT_DIR"
        if [ -n "$goarm" ]; then
            CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" GOARM="$goarm" \
                go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o "$bin_path" ./cmd/tarpn-threads
        else
            CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
                go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o "$bin_path" ./cmd/tarpn-threads
        fi
    )
    chmod 0755 "$bin_path"

    # Assemble self-contained offline bundle (binary + installer + unit + sample configs).
    local stage_name="tarpn-threads-${VERSION}-linux-${arch_label}"
    local stage_dir="${OUT_DIR}/${stage_name}"
    rm -rf "$stage_dir"
    mkdir -p "$stage_dir"
    cp "$bin_path" "${stage_dir}/tarpn-threads"
    cp "${ROOT_DIR}/deploy/install.sh" "${stage_dir}/install.sh"
    cp "${ROOT_DIR}/deploy/uninstall.sh" "${stage_dir}/uninstall.sh"
    cp "${ROOT_DIR}/deploy/tarpn-threads.service" "${stage_dir}/tarpn-threads.service"
    cp "${ROOT_DIR}/deploy/config.stock.example.json" "${stage_dir}/config.stock.example.json"
    cp "${ROOT_DIR}/deploy/config.static.example.json" "${stage_dir}/config.static.example.json"
    chmod 0755 "${stage_dir}/tarpn-threads" "${stage_dir}/install.sh" "${stage_dir}/uninstall.sh"

    tar -C "$OUT_DIR" -czf "${OUT_DIR}/${stage_name}.tar.gz" "$stage_name"
    rm -rf "$stage_dir"
}

build_arch arm32 linux arm 6
build_arch arm64 linux arm64
build_arch amd64 linux amd64

(
    cd "$OUT_DIR"
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum tarpn-threads.linux-* tarpn-threads-*.tar.gz > SHA256SUMS
    else
        shasum -a 256 tarpn-threads.linux-* tarpn-threads-*.tar.gz > SHA256SUMS
    fi
)

echo ""
echo "Release artifacts written to ${OUT_DIR}:"
ls -lh "$OUT_DIR"

#!/usr/bin/env bash
# Bootstrapper hosted at the bucket root: https://static.gapkt.net/install-threads.sh
# Downloads and runs the latest tarpn-threads installer, forwarding all arguments.
#
# Usage:
#   curl -sSL https://static.gapkt.net/install-threads.sh | sudo bash
#   curl -sSL https://static.gapkt.net/install-threads.sh | sudo bash -s -- --peer WA2M-5
set -euo pipefail

BASE_URL="${TARPN_THREADS_BASE_URL:-https://static.gapkt.net}"
DEFAULT_VERSION="threads-v0.1.12"
VERSION="${TARPN_THREADS_VERSION:-${DEFAULT_VERSION}}"

# Respect --base-url / --version CLI flags while forwarding "$@" intact.
prev=""
for arg in "$@"; do
    case "$prev" in
        --base-url) BASE_URL="$arg" ;;
        --version)  VERSION="$arg" ;;
    esac
    prev="$arg"
done

BASE_URL="${BASE_URL%/}"
SCRIPT_URL="${BASE_URL}/${VERSION}/scripts/install-threads.sh"

tmp="$(mktemp /tmp/install-threads.XXXXXX.sh)"
trap 'rm -f "$tmp"' EXIT

if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$SCRIPT_URL" -o "$tmp"
elif command -v wget >/dev/null 2>&1; then
    wget -qO "$tmp" "$SCRIPT_URL"
else
    echo "Error: neither curl nor wget is installed" >&2
    exit 1
fi

chmod 0755 "$tmp"
TARPN_THREADS_BASE_URL="$BASE_URL" TARPN_THREADS_VERSION="$VERSION" bash "$tmp" "$@"

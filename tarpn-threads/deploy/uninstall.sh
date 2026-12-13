#!/usr/bin/env bash
# Cleanly remove tarpn-threads without disturbing TARPN or LinBPQ.
#
# Usage:
#   sudo ./uninstall.sh          # remove binary, service, and bridge shim (keep config & DB)
#   sudo ./uninstall.sh --purge  # also remove /etc/tarpn-threads and /var/lib/tarpn-threads
set -euo pipefail

PURGE=false
if [ "${1:-}" = "--purge" ]; then
    PURGE=true
fi

if [ "$(id -u)" -ne 0 ]; then
    echo "Error: please run as root (e.g. sudo $0)" >&2
    exit 1
fi

if command -v systemctl >/dev/null 2>&1; then
    systemctl disable --now tarpn-threads.service 2>/dev/null || true
    rm -f /etc/systemd/system/tarpn-threads.service
    systemctl daemon-reload
fi

rm -f /usr/local/bin/tarpn-threads

SHIM="/usr/tarpn/sbin/tchat"
if [ -f "$SHIM" ] && grep -q "tarpn-threads bridge shim" "$SHIM" 2>/dev/null; then
    rm -f "$SHIM"
    if [ -f "${SHIM}.orig" ]; then
        mv "${SHIM}.orig" "$SHIM"
        echo "Restored original ${SHIM} from ${SHIM}.orig"
    else
        echo "Removed bridge shim ${SHIM}"
    fi
fi

if [ "$PURGE" = true ]; then
    rm -rf /etc/tarpn-threads /var/lib/tarpn-threads
    echo "Purged /etc/tarpn-threads and /var/lib/tarpn-threads"
else
    echo "Left /etc/tarpn-threads and /var/lib/tarpn-threads in place (pass --purge to remove)."
fi

echo "tarpn-threads uninstalled."

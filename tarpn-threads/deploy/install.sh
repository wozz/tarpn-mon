#!/usr/bin/env bash
# Zero-overwrite drop-in installer for tarpn-threads on stock TARPN (and standalone LinBPQ) nodes.
#
# Never modifies bpq32.cfg, /etc/inetd.conf, /etc/services, /home/pi/node.ini, or TARPN scripts.
# On stock TARPN, installs a tiny bridge shim at /usr/tarpn/sbin/tchat (which stock TARPN's
# /etc/inetd.conf already points at and `tarpn update` never touches).
#
# Usage:
#   sudo ./install.sh [options]
#
# Options:
#   --binary PATH       Use a local tarpn-threads binary instead of downloading
#   --base-url URL      Release base URL (default: $TARPN_THREADS_BASE_URL)
#   --version VER       Release version directory (default: latest)
#   --peer CALL         Add an initial seed/static peer (may be repeated)
#   --static            Use static routing mode (disables auto-discovery & pruning)
#   --http-addr ADDR    Web UI bind address (default: :8514)
#   --user USER         Service user (default: auto-detect pi/tarpn/root)
#   --direct-tcp        Bind 127.0.0.1:63002 directly instead of using the xinetd Unix bridge
#   --help              Show this help
set -euo pipefail

BIN_SRC=""
BASE_URL="${TARPN_THREADS_BASE_URL:-https://tarpn-terminal.s3.us-east-1.amazonaws.com}"
VERSION="${TARPN_THREADS_VERSION:-latest}"
HTTP_ADDR=":8514"
STATIC_MODE=false
FORCE_DIRECT_TCP=false
SVC_USER=""
PEERS=()

while [ $# -gt 0 ]; do
    case "$1" in
        --binary)     BIN_SRC="$2"; shift 2 ;;
        --base-url)   BASE_URL="$2"; shift 2 ;;
        --version)    VERSION="$2"; shift 2 ;;
        --peer)       PEERS+=("$2"); shift 2 ;;
        --static)     STATIC_MODE=true; shift ;;
        --http-addr)  HTTP_ADDR="$2"; shift 2 ;;
        --user)       SVC_USER="$2"; shift 2 ;;
        --direct-tcp) FORCE_DIRECT_TCP=true; shift ;;
        -h|--help)
            sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'
            exit 0
            ;;
        *)
            echo "Unknown option: $1" >&2
            exit 1
            ;;
    esac
done

if [ "$(id -u)" -ne 0 ]; then
    echo "Error: please run as root (e.g. sudo $0)" >&2
    exit 1
fi

# Detect CPU architecture matching build-release.sh naming (arm32 / arm64 / amd64).
detect_arch() {
    local machine bits
    machine="$(uname -m)"
    bits="$(getconf LONG_BIT 2>/dev/null || echo 64)"
    case "$machine" in
        armv6l|armv7l) echo arm32 ;;
        aarch64|arm64) [ "$bits" = "32" ] && echo arm32 || echo arm64 ;;
        x86_64|amd64)  echo amd64 ;;
        *)             echo "unsupported:${machine}" ;;
    esac
}

ARCH="$(detect_arch)"
case "$ARCH" in
    unsupported:*)
        echo "Error: unsupported architecture ${ARCH#unsupported:}" >&2
        exit 1
        ;;
esac

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"

# Resolve service user (stock TARPN uses pi; tarpn-node uses tarpn).
if [ -z "$SVC_USER" ]; then
    if id pi >/dev/null 2>&1; then
        SVC_USER="pi"
    elif id tarpn >/dev/null 2>&1; then
        SVC_USER="tarpn"
    else
        SVC_USER="root"
    fi
fi
SVC_GROUP="$(id -gn "$SVC_USER")"

# Determine whether stock TARPN's xinetd manages port 63002 via /usr/tarpn/sbin/tchat.
USE_XINETD_BRIDGE=false
if [ "$FORCE_DIRECT_TCP" != true ] && [ -f /etc/inetd.conf ] && grep -Eq '^[[:space:]]*tchat[[:space:]]+stream' /etc/inetd.conf; then
    USE_XINETD_BRIDGE=true
fi

echo "==> Installing tarpn-threads (${ARCH}, user=${SVC_USER})"
if [ "$USE_XINETD_BRIDGE" = true ]; then
    echo "    Detected stock TARPN xinetd tchat entry in /etc/inetd.conf -> using zero-overwrite Unix bridge"
else
    echo "    No xinetd tchat entry detected -> binding 127.0.0.1:63002 directly"
fi

# Locate or download binary.
TMP_BIN=""
cleanup() {
    [ -n "$TMP_BIN" ] && rm -f "$TMP_BIN"
}
trap cleanup EXIT

if [ -n "$BIN_SRC" ]; then
    if [ ! -f "$BIN_SRC" ]; then
        echo "Error: --binary path not found: ${BIN_SRC}" >&2
        exit 1
    fi
elif [ -f "${SCRIPT_DIR}/tarpn-threads" ]; then
    BIN_SRC="${SCRIPT_DIR}/tarpn-threads"
elif [ -f "${SCRIPT_DIR}/tarpn-threads.linux-${ARCH}" ]; then
    BIN_SRC="${SCRIPT_DIR}/tarpn-threads.linux-${ARCH}"
else
    URL="${BASE_URL}/${VERSION}/tarpn-threads.linux-${ARCH}"
    echo "==> Downloading ${URL}"
    TMP_BIN="$(mktemp /tmp/tarpn-threads.XXXXXX)"
    if ! curl -fsSL "$URL" -o "$TMP_BIN"; then
        echo "Error: failed to download ${URL}" >&2
        echo "Tip: for offline installs, download the tarball or pass --binary /path/to/tarpn-threads" >&2
        exit 1
    fi
    BIN_SRC="$TMP_BIN"
fi

# Install binary atomically.
install -d -m 0755 /usr/local/bin
install -m 0755 "$BIN_SRC" /usr/local/bin/tarpn-threads.new
mv -f /usr/local/bin/tarpn-threads.new /usr/local/bin/tarpn-threads
echo "    Installed: $(/usr/local/bin/tarpn-threads --version 2>/dev/null || echo tarpn-threads)"

# Create config & state directories (all outside TARPN-managed paths).
install -d -m 0755 /etc/tarpn-threads
install -d -m 0755 -o "$SVC_USER" -g "$SVC_GROUP" /var/lib/tarpn-threads

# Install stock TARPN xinetd bridge shim at /usr/tarpn/sbin/tchat (untouched by `tarpn update`).
if [ "$USE_XINETD_BRIDGE" = true ]; then
    install -d -m 0755 /usr/tarpn/sbin
    SHIM="/usr/tarpn/sbin/tchat"
    if [ -f "$SHIM" ] && ! grep -q "tarpn-threads bridge shim" "$SHIM" 2>/dev/null; then
        cp -a "$SHIM" "${SHIM}.orig"
        echo "    Backed up previous ${SHIM} to ${SHIM}.orig"
    fi
    cat > "$SHIM" <<'EOF'
#!/bin/sh
# tarpn-threads bridge shim (survives `tarpn update` and `/etc/inetd.conf` rewrites)
exec /usr/local/bin/tarpn-threads bridge --socket /run/tarpn-threads/tchat.sock
EOF
    chmod 0755 "$SHIM"
    echo "    Installed bridge shim at ${SHIM}"
fi

# Generate /etc/tarpn-threads/config.json only if it does not already exist.
CONF="/etc/tarpn-threads/config.json"
if [ -f "$CONF" ]; then
    echo "    Preserving existing ${CONF}"
else
    MODE="auto"
    [ "$STATIC_MODE" = true ] && MODE="static"

    if [ "$USE_XINETD_BRIDGE" = true ]; then
        LISTEN_JSON='    "listen_unix": "/run/tarpn-threads/tchat.sock",'
    else
        LISTEN_JSON='    "listen_addr": "127.0.0.1:63002",'
    fi

    PEERS_JSON="[]"
    if [ "${#PEERS[@]}" -gt 0 ]; then
        PEERS_JSON="["
        first=true
        for p in "${PEERS[@]}"; do
            p_up="$(printf '%s' "$p" | tr '[:lower:]' '[:upper:]' | tr -d '[:space:]')"
            [ -z "$p_up" ] && continue
            if [ "$first" = true ]; then first=false; else PEERS_JSON="${PEERS_JSON},"; fi
            PEERS_JSON="${PEERS_JSON}
    {\"call\": \"${p_up}\", \"mode\": \"netrom\", \"command\": \"TCHAT\"}"
        done
        PEERS_JSON="${PEERS_JSON}
  ]"
    fi

    cat > "$CONF" <<EOF
{
  "db_path": "/var/lib/tarpn-threads/threads.db",
  "http_addr": "${HTTP_ADDR}",
  "linbpq": {
    "host": "127.0.0.1",
    "telnet_port": 8010,
    "monitor_port": 8011,
${LISTEN_JSON}
    "num_ports": 12
  },
  "peers": ${PEERS_JSON},
  "discovery": {
    "mode": "${MODE}",
    "discover_ssid": 5,
    "probe_direct_neighbors": true,
    "topology_interval_sec": 60,
    "negative_cache_sec": 86400
  }
}
EOF
    chmod 0644 "$CONF"
    echo "    Wrote ${CONF} (mode=${MODE}; callsign auto-read from /home/pi/node.ini or /etc/tarpn/node.conf)"
fi

# Install systemd service unit.
cat > /etc/systemd/system/tarpn-threads.service <<EOF
[Unit]
Description=TARPN Threads Store-and-Forward Packet Chat
After=network.target
Wants=network.target

[Service]
Type=simple
User=${SVC_USER}
Group=${SVC_GROUP}
RuntimeDirectory=tarpn-threads
RuntimeDirectoryMode=0755
StateDirectory=tarpn-threads
ExecStart=/usr/local/bin/tarpn-threads --config /etc/tarpn-threads/config.json
Restart=always
RestartSec=5

NoNewPrivileges=yes
PrivateTmp=yes

StandardOutput=journal
StandardError=journal
SyslogIdentifier=tarpn-threads

[Install]
WantedBy=multi-user.target
EOF

if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload
    systemctl enable tarpn-threads.service
    systemctl restart tarpn-threads.service
    echo ""
    echo "==> tarpn-threads is installed and running!"
    HOST_IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
    PORT="${HTTP_ADDR##*:}"
    echo "    Web UI:  http://${HOST_IP:-localhost}:${PORT}"
    echo "    Logs:    journalctl -u tarpn-threads -f"
    echo "    Config:  ${CONF}"
else
    echo ""
    echo "==> Binary and config installed (systemctl not present; start manually with:"
    echo "    /usr/local/bin/tarpn-threads --config ${CONF})"
fi

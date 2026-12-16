# TARPN Threads (`tarpn-threads`)

Store-and-forward, threaded packet chat designed for slow, intermittent 300–9600 baud TARPN amateur radio links.

* **Drop-in on BOTH stock TARPN nodes and `tarpn-node`** — zero `bpq32.cfg` edits on stock TARPN, leaves LinBPQ's built-in `CHAT` untouched, and survives `tarpn update` and `tarpn config`.
* **Store-and-forward** — network partitions never split chat; backlogs converge automatically when links heal using compact range-set anti-entropy, bounded by a **7-day RF sync horizon** (`sync.sync_max_age_sec`, default `604800`) and **since-install** default for brand-new nodes (`sync.initial_sync_lookback_sec`, default `0`) while keeping full local history on disk and always syncing latest display names & topology.
* **Minimal on-air traffic** — **0 bytes/sec idle RF traffic**, preset-dictionary DEFLATE + Base91 wire framing, loop/diamond deduplication, live-over-backlog priority.
* **Automatic peer discovery & least-hop overlay routing** (with an explicit **static routing mode** when operators prefer hand-edited peers).
* **Slack-style threading + multi-user/bot support** — one-level threads, specific-message `reply_to`, post-hoc thread titles, message editing, display names, dual timestamps (`delayed by`), `{ } Raw` message & `Raw Log` inspectors, active-threads sidebar & off-screen reply alerts, `@` mentions (including `WA2M-BOT` style handles), offline emoji picker, local color overrides, and an HTTP/WebSocket API. See [docs/HELP.md](docs/HELP.md) for the full user & operator guide.

---

## 1. Installing on a Stock TARPN Node (Zero Overwrite)

Stock TARPN already defines `APPLICATION 12,TCHAT,C 32 HOST 2 S` and maps `tchat` (TCP `63002`) in `/etc/inetd.conf` to `/usr/tarpn/sbin/tchat`, which `tarpn update` never overwrites.

`install.sh` installs `tarpn-threads` entirely in TARPN-untouched paths (`/usr/local/bin/tarpn-threads`, `/etc/tarpn-threads/config.json`, `/var/lib/tarpn-threads/threads.db`, `/etc/systemd/system/tarpn-threads.service`) and places a 2-line `bridge` shim at `/usr/tarpn/sbin/tchat` that relays `xinetd` into `/run/tarpn-threads/tchat.sock`. **Nothing in `bpq32.cfg`, `/etc/inetd.conf`, `/etc/services`, or `/home/pi/node.ini` is modified.**

### Option A — Offline Tarball Install (Recommended for RF-only / Air-Gapped Pis)
1. Build release bundles on your workstation:
   ```bash
   cd tarpn-threads
   bash deploy/build-release.sh v0.1.0
   ```
   This produces self-contained tarballs in `dist/release/`:
   * `tarpn-threads-v0.1.0-linux-arm32.tar.gz` — 32-bit Raspberry Pi OS (Pi Zero/1/2/3/4)
   * `tarpn-threads-v0.1.0-linux-arm64.tar.gz` — 64-bit Raspberry Pi OS (Pi 3/4/5)
   * `tarpn-threads-v0.1.0-linux-amd64.tar.gz` — x86_64 Linux

2. Copy the matching tarball to the Pi and run `install.sh`:
   ```bash
   tar -xzf tarpn-threads-v0.1.0-linux-arm64.tar.gz
   cd tarpn-threads-v0.1.0-linux-arm64
   sudo ./install.sh
   ```
   The installer auto-reads your callsign and operator login from `/home/pi/node.ini`, starts `tarpn-threads.service`, and prints the Web UI URL (`http://<pi-ip>:8514`).

### Option B — Online Install / Upgrade
```bash
curl -sSL https://static.gapkt.net/install-threads.sh | sudo bash
```
Re-running the same command upgrades the binary while preserving `/etc/tarpn-threads/config.json` and `/var/lib/tarpn-threads/threads.db`.

To pass options when piping to `bash`, use `-s --`:
```bash
curl -sSL https://static.gapkt.net/install-threads.sh | sudo bash -s -- --peer WA2M-2
```
Useful flags for `install.sh`:
* `--peer WA2M-2` — add a bootstrap/seed peer (repeatable)
* `--static` — disable auto-discovery/pruning and use hand-edited static peers only
* `--http-addr :8514` — change the Web UI port
* `--version threads-v0.1.7` — pin a specific release instead of `latest`
* `--binary /path/to/tarpn-threads` — use a locally built binary

### Uninstalling (Stock TARPN)
The online installer does not leave a local uninstall script on the Pi; run it directly from the release bucket (or from the unpacked offline tarball):
```bash
# Online — remove binary, systemd service, and /usr/tarpn/sbin/tchat bridge shim (keeps config & DB):
curl -sSL https://static.gapkt.net/latest/scripts/uninstall-threads.sh | sudo bash

# Online — full purge (also removes /etc/tarpn-threads and /var/lib/tarpn-threads):
curl -sSL https://static.gapkt.net/latest/scripts/uninstall-threads.sh | sudo bash -s -- --purge

# From an unpacked offline tarball:
sudo ./uninstall.sh
sudo ./uninstall.sh --purge
```

---

## 2. Installing on `tarpn-node` (With Routable `-5` SSID)

`tarpn-node` includes a first-class module at [tarpn-node/modules/tarpn-threads/](../tarpn-node/modules/tarpn-threads/).

1. Stage the binary (for offline installs, drop `dist/release/tarpn-threads.linux-<arch>` into `tarpn-node/bin/` or set `TARPN_THREADS_SOURCE=/path/to/binary` in `/etc/tarpn/tarpn.conf`).
2. Install the module and apply `bpq32.cfg`:
   ```bash
   sudo tarpnctl install tarpn-threads
   sudo tarpnctl apply
   ```
3. What this configures automatically:
   * Enables `tchat` in `NODE_COMMANDS` and sets `THREADS_ADVERTISE=true` in `/etc/tarpn/node.conf`.
   * Renders `APPLICATION 12,TCHAT,C 32 HOST 2 S,<OP>-5,TH<OP>,95` in `bpq32.cfg` (e.g. `WA2M-5` / `THWA2M`) so every node in the network — including stock TARPN nodes — can auto-discover your node in `NODES` with zero manual peer config.
   * Binds `127.0.0.1:63002` directly (no `xinetd` needed) and writes `/etc/tarpn/tarpn-threads.json`.
   * To save a `NODES` table slot on very large networks near `MAXNODES=100`, set `THREADS_ADVERTISE=false` in `/etc/tarpn/node.conf` and re-run `sudo tarpnctl apply`.

---

## 3. Bootstrapping & Routing Modes

### Automatic Mode (Default)
With `"discovery": { "mode": "auto" }` (the default when `peers` is empty):
1. **Zero-TX local discovery:** Reads local LinBPQ `R R` (direct RF links + live NPA port numbers) and `N` / `N <call>` (NetROM `NODES`) over local Telnet `:8010`.
2. **Routable `-5` discovery:** Automatically spots any `tarpn-node` advertising `-5` (e.g. `WA2M-5`) anywhere in `NODES` and connects directly (`C WA2M-5`, skipping the extra `TCHAT` RTT).
3. **Direct neighbor probing:** One-shot probes unknown 1-hop RF neighbors in `R R` for `TCHAT` (negative-caching non-Threads neighbors for 24h).
4. **In-band gossip & least-hop pruning:** Each node emits a tiny `KindNodeAnnounce` record once on boot (and only if its direct RF neighbors change). Every node runs a local stopped-BFS over the known RF graph:
   * Direct 1-hop Threads neighbors stay **active** over direct L2 (auto-tracking NPA port renumbering).
   * Multi-hop Threads peers behind another healthy Threads peer are demoted to **`standby (via <peer>)`**.
   * If a covering peer fails consecutively, standby links promote automatically for failover.
5. **All-stock early-adopter bridge:** If no node advertises `-5` yet and two stock nodes are separated by un-upgraded stock nodes, open **Peers / RF → `+ Add Peer`** on one side (autocomplete reads local `NODES` with 0 RF TX). The remote side auto-learns the caller on first connect.

### Static Routing Mode (Hand-Edited Config)
To turn off **all** automatic discovery, topology announcements, inbound auto-registration, and overlay pruning, set `"discovery": { "mode": "static" }` in `/etc/tarpn-threads/config.json` (see [deploy/config.static.example.json](deploy/config.static.example.json)):

```json
{
  "discovery": { "mode": "static" },
  "peers": [
    { "call": "NEIGHBOR1-2", "mode": "l2", "port": 1, "command": "TCHAT" },
    { "call": "WA2M-2", "dial_call": "WA2M-5", "direct_connect": true, "mode": "netrom" }
  ]
}
```
Note: If `discovery.mode` is omitted and `peers` is non-empty, `tarpn-threads` automatically defaults to `"static"` mode for backwards compatibility.

---

## 4. Hosting Multiple Users & Bots on One Node

A single node (`WA2M-2`) can host any number of human operators and bots with completely independent callsigns/handles (including non-numeric suffixes like `WA2M-BOT`), display names, Users-list entries, and `@mentions`:

```bash
# 1. Set the bot's display name (once at startup)
curl -X POST http://127.0.0.1:8514/api/control/name \
  -H 'Content-Type: application/json' \
  -d '{"author":"WA2M-BOT","name":"TARPN Bot"}'

# 2. Post a message or threaded reply as WA2M-BOT
curl -X POST http://127.0.0.1:8514/api/messages \
  -H 'Content-Type: application/json' \
  -d '{"author":"WA2M-BOT","body":"All links nominal!","thread_root":"WA2M-2:a1b2:1","reply_to":"WA2M-2:a1b2:1"}'
```

* Subscribe to real-time incoming messages via WebSocket at `ws://127.0.0.1:8514/ws` (filter `msg.kind === 0 && msg.author !== "WA2M-BOT"`).
* Because `tarpn-threads` is store-and-forward, check `msg.received_at - msg.created_at` in your bot if you want to ignore stale commands delivered after a partition heal.

---

## 5. Development & Docker Testnet

```bash
# Run all Go unit tests with race detector
go test -v -race ./...

# Build multi-arch release binaries & offline tarballs into dist/release/
bash deploy/build-release.sh v0.1.0

# Run the 7-node RF-simulated Docker testnet (300/1200/9600 baud + legacy node6 bridge + zero static peers)
CGO_ENABLED=0 GOOS=linux GOARCH=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/') \
  go build -o dist/tarpn-threads-linux-$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/') ./cmd/tarpn-threads
CGO_ENABLED=0 GOOS=linux GOARCH=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/') \
  go build -o dist/rfsim-linux-$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/') ./cmd/rfsim
cd docker-testnet && docker compose up -d --build
python3 -u run_tests.py
```

* Testnet Web UIs: `http://localhost:8511` (`node1`, 300b), `8512` (`node2`), `8513` (`node3`), `8514` (`node4`, 300b), `8515` (`node5`), `8517` (`node7`, advertising `TEST7-5` behind legacy `node6`).
* `rfsim` link metrics & cut/heal API: `http://localhost:9000/metrics`.

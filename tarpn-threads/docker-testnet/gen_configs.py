#!/usr/bin/env python3
"""Generate node1..node7 bpq32.cfg and threads.json for the 7-node RF-simulated testnet."""

import json
from pathlib import Path

BASE = Path(__file__).parent
RFSIM_IP = "172.22.0.100"

# Each node's RF ports: (portnum, local_udp, neighbor_call, rfsim_udp_port, baud)
NODE_PORTS = {
    1: [(1, 10093, "TEST2-1", 20102, 300)],
    2: [
        (1, 10093, "TEST1-1", 20201, 300),
        (2, 10094, "TEST3-1", 20203, 1200),
        (3, 10095, "TEST4-1", 20204, 300),
    ],
    3: [
        (1, 10093, "TEST2-1", 20302, 1200),
        (2, 10094, "TEST5-1", 20305, 9600),
    ],
    4: [
        (1, 10093, "TEST2-1", 20402, 300),
        (2, 10094, "TEST5-1", 20405, 1200),
    ],
    5: [
        (1, 10093, "TEST3-1", 20503, 9600),
        (2, 10094, "TEST4-1", 20504, 1200),
        (3, 10095, "TEST6-1", 20506, 1200),
    ],
    6: [
        (1, 10093, "TEST5-1", 20605, 1200),
        (2, 10094, "TEST7-1", 20607, 1200),
    ],
    7: [(1, 10093, "TEST6-1", 20706, 1200)],
}

# Active tarpn-threads nodes (node6 intentionally has no tarpn-threads -> legacy stock bridge!)
# ALL nodes start with ZERO static peers (discovery.mode = "auto"):
#   - node1..node5 use stock TARPN `APPLICATION 12,TCHAT,C 32 HOST 2 S` (no routable SSID)
#   - node7 (behind legacy node6) simulates tarpn-node advertising routable `TEST7-5` (`TH7`)
THREADS_NODES = {1, 2, 3, 4, 5, 7}
ADVERTISE_SSID_NODES = {7: ("TEST7-5", "TH7")}


def render_bpq(n: int) -> str:
    nodecall = f"TEST{n}-1"
    alias = f"NODE{n}"
    op = f"TEST{n}"
    lines = [
        f"; Node {n} ({nodecall}) - Stock TARPN-compatible bpq32.cfg (CMDPORT TCHAT, no NETROMPORT)",
        "SIMPLE",
        f"NODECALL={nodecall}",
        f"NODEALIAS={alias}",
        "LOCATOR=NONE",
        "NODEMAPSERVER=localhost",
        "CHATMAPSERVER=localhost",
        "OnlyVer2point0=1",
        "MINQUAL=50",
        "NODESINTERVAL=1",
        "IDINTERVAL=0",
        "BTINTERVAL=0",
        f"IDMSG: {nodecall} TARPN Threads Testnet",
        "***",
        f"CTEXT: Welcome to {alias} ({nodecall}) - type TCHAT",
        "***",
        "",
    ]

    route_lines = []
    for portnum, local_udp, nbr, rfsim_port, baud in NODE_PORTS[n]:
        paclen = 128 if baud <= 300 else 200
        maxframe = 1 if baud <= 300 else 4
        frack = 12000 if baud <= 300 else 5000
        resptime = 500
        retries = 6 if baud <= 300 else 10
        nbr_base = nbr.split("-")[0]
        lines += [
            "PORT",
            f"PORTNUM={portnum}",
            f"ID=RF link to {nbr} ({baud} baud)",
            "DRIVER=BPQAXIP",
            "QUALITY=200",
            f"MAXFRAME={maxframe}",
            f"FRACK={frack}",
            f"RESPTIME={resptime}",
            f"RETRIES={retries}",
            f"PACLEN={paclen}",
            "CONFIG",
            f"UDP {local_udp}",
            f"MAP {nbr_base} {RFSIM_IP} UDP {rfsim_port} B",
            "BROADCAST QST-0",
            "BROADCAST NODES-0",
            "DONTCHECKSOURCECALL",
            "ENDPORT",
            "",
        ]
        route_lines.append(f"{nbr},200,{portnum}")

    app_line = "APPLICATION 12,TCHAT,C 32 HOST 2 S"
    app_comment = "; Exact stock TARPN APPLICATION 12 line"
    if n in ADVERTISE_SSID_NODES:
        adv_call, adv_alias = ADVERTISE_SSID_NODES[n]
        app_line = f"APPLICATION 12,TCHAT,C 32 HOST 2 S,{adv_call},{adv_alias},95"
        app_comment = f"; tarpn-node routable SSID advertisement ({adv_call} / {adv_alias})"

    lines += [
        "; Stock TARPN PORT 32: Telnet (8010), FBB Monitor (8011), CMDPORT (63000..63004)",
        "PORT",
        "PORTNUM=32",
        "ID=Local Telnet",
        "DRIVER=Telnet",
        "CONFIG",
        "DisconnectOnClose=1",
        "CMDPORT 63000 63001 63002 63003 63004",
        "TCPPORT=8010",
        "FBBPORT=8011",
        "HTTPPORT=8080",
        f"LOGINPROMPT={op}:",
        "PASSWORDPROMPT=Password:",
        "MAXSESSIONS=20",
        f"USER={op},p,{op},,SYSOP",
        "ENDPORT",
        "",
        "ROUTES:",
        *route_lines,
        "***",
        "",
        app_comment,
        app_line,
        "",
    ]
    return "\n".join(lines)


def main():
    for n in range(1, 8):
        ndir = BASE / f"node{n}"
        ndir.mkdir(parents=True, exist_ok=True)
        (ndir / "bpq32.cfg").write_text(render_bpq(n))
        tpath = ndir / "threads.json"
        if n in THREADS_NODES:
            disc = {
                "mode": "auto",
                "discover_ssid": 5,
                "probe_direct_neighbors": True,
                "topology_interval_sec": 15,
                "negative_cache_sec": 3600,
                "unhealthy_after_fails": 3,
            }
            if n in ADVERTISE_SSID_NODES:
                adv_call, _ = ADVERTISE_SSID_NODES[n]
                disc["advertise_dial_call"] = adv_call
                disc["advertise_direct"] = True
            cfg = {
                "node_call": f"TEST{n}-1",
                "default_author": f"TEST{n}",
                "db_path": "/var/lib/tarpn-threads/threads.db",
                "http_addr": ":8514",
                "linbpq": {
                    "host": "127.0.0.1",
                    "telnet_port": 8010,
                    "monitor_port": 8011,
                    "listen_addr": "127.0.0.1:63002",
                    "user": f"TEST{n}",
                    "password": "p",
                    "num_ports": 6,
                },
                "peers": [],
                "discovery": disc,
                "sync": {
                    "linger_sec": 5,
                    "relay_coalesce_ms": 500,
                    "batch_pause_ms": 200,
                    "glare_delay_sec": 12,
                    "initial_backoff_sec": 8,
                    "max_backoff_sec": 30,
                    "read_timeout_sec": 60,
                    "live_window_sec": 1800,
                    "max_batch_msgs": 15,
                    "max_batch_bytes": 2048,
                    "sync_on_startup": True,
                },
            }
            tpath.write_text(json.dumps(cfg, indent=2) + "\n")
        elif tpath.exists():
            tpath.unlink()
    print("Generated zero-static-peer auto-discovery configs for node1..node7 (node6 = legacy bridge, node7 = TEST7-5)")


if __name__ == "__main__":
    main()

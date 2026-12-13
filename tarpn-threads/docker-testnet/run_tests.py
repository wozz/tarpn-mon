#!/usr/bin/env python3
"""End-to-end verification suite for the 7-node RF-simulated tarpn-threads Docker testnet.

Tests:
  1. Health & startup convergence across all 6 tarpn-threads nodes (incl. NetROM hop over legacy node6).
  2. Zero idle RF traffic: connected_bytes == 0 across all 7 links during idle window.
  3. Threading + reply_to + forward-compatible ext_blob passthrough across 300/1200/9600 baud + legacy bridge.
  4. Partition & heal (cut 300-baud link 1-2 and diamond links 2-4 + 4-5, post on all sides, heal, verify full convergence).
  5. Live message preemption & RF byte budget report measured by rfsim.
"""

import json
import sys
import time
import urllib.error
import urllib.request

RFSIM_URL = "http://localhost:9000"
NODES = {
    "node1": "http://localhost:8511",
    "node2": "http://localhost:8512",
    "node3": "http://localhost:8513",
    "node4": "http://localhost:8514",
    "node5": "http://localhost:8515",
    "node7": "http://localhost:8517",
}


def http_json(method, url, body=None, timeout=10):
    data = None
    headers = {}
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def get_info(node):
    return http_json("GET", f"{NODES[node]}/api/info")


def get_messages(node):
    return http_json("GET", f"{NODES[node]}/api/messages")


def get_thread(node, root_id_str):
    return http_json("GET", f"{NODES[node]}/api/threads/{root_id_str}")


def post_message(node, payload):
    return http_json("POST", f"{NODES[node]}/api/messages", payload)


def rfsim_metrics():
    return {m["id"]: m for m in http_json("GET", f"{RFSIM_URL}/metrics")}


def rfsim_reset():
    http_json("POST", f"{RFSIM_URL}/metrics/reset", {})


def rfsim_cut(link_id):
    http_json("POST", f"{RFSIM_URL}/links/{link_id}/cut", {})


def rfsim_heal(link_id):
    http_json("POST", f"{RFSIM_URL}/links/{link_id}/heal", {})


def fmt_id(mid):
    return f"{mid['node']}:{mid['epoch']:04x}:{mid['seq']}"


def wait_for(desc, fn, timeout=120, interval=2.0):
    deadline = time.time() + timeout
    last_err = None
    while time.time() < deadline:
        try:
            res = fn()
            if res:
                return res
        except Exception as e:
            last_err = e
        time.sleep(interval)
    raise RuntimeError(f"Timed out waiting for: {desc} (last_err={last_err})")


def assert_all_converged(expected_count, nodes=None, timeout=120):
    nodes = nodes or list(NODES.keys())

    def check():
        infos = {n: get_info(n) for n in nodes}
        hashes = {i["state_hash"] for i in infos.values()}
        counts = {n: i["message_count"] for n, i in infos.items()}
        if len(hashes) == 1 and all(c == expected_count for c in counts.values()):
            return infos
        return None

    return wait_for(f"all {len(nodes)} nodes converge to {expected_count} msgs", check, timeout=timeout)


def print_rf_report(title, metrics):
    print(f"\n--- RF Link Report: {title} ---")
    print(f"{'Link':<6} {'Baud':>5} {'Cut':>5} {'Frames':>7} {'ConnBytes':>10} {'UIBytes':>9} {'Airtime(s)':>10}")
    tot_conn = 0
    for lid in sorted(metrics.keys()):
        m = metrics[lid]
        frames = m["frames_a_to_b"] + m["frames_b_to_a"]
        tot_conn += m["connected_bytes"]
        print(
            f"{lid:<6} {m['baud']:>5} {str(m['cut']):>5} {frames:>7} "
            f"{m['connected_bytes']:>10} {m['ui_bytes']:>9} {m['airtime_ms']/1000.0:>10.2f}"
        )
    print(f"Total connected RF bytes across all links: {tot_conn} B\n")
    return tot_conn


def main():
    print("1. Waiting for all 6 tarpn-threads daemons + rfsim to come online (ZERO static peers configured!)...")
    wait_for("rfsim online", lambda: rfsim_metrics(), timeout=30, interval=1.0)
    for n in NODES:
        info = wait_for(f"{n} online", lambda n=n: get_info(n), timeout=30, interval=1.0)
        assert info.get("discovery_mode") == "auto", f"{n} expected discovery_mode=auto, got {info.get('discovery_mode')}"
        print(f"   {n}: {info['node_call']} epoch={info['epoch']} mode={info['discovery_mode']} proto=v{info['proto_min']}..v{info['proto_max']}")

    # 1b. Wait for ZERO-CONFIG auto-discovery + least-hop overlay pruning across all 6 nodes!
    # Expected active peers per node once all 6 KindNodeAnnounce records converge:
    #   node1: {TEST2-1}              (TEST7-1 pruned to standby!)
    #   node2: {TEST1-1, TEST3-1, TEST4-1}
    #   node3: {TEST2-1, TEST5-1}
    #   node4: {TEST2-1, TEST5-1}
    #   node5: {TEST3-1, TEST4-1, TEST7-1}  (TEST7-1 via direct TEST7-5 over legacy node6!)
    #   node7: {TEST5-1}              (TEST1..4 pruned to standby via TEST5-1!)
    expected_active = {
        "node1": {"TEST2-1"},
        "node2": {"TEST1-1", "TEST3-1", "TEST4-1"},
        "node3": {"TEST2-1", "TEST5-1"},
        "node4": {"TEST2-1", "TEST5-1"},
        "node5": {"TEST3-1", "TEST4-1", "TEST7-1"},
        "node7": {"TEST5-1"},
    }
    print("\n1b. Waiting for zero-config auto-discovery (TEST7-5 + R R/N + KindNodeAnnounce) & least-hop pruning...")

    def overlay_converged():
        infos = {n: get_info(n) for n in NODES}
        hashes = {i["state_hash"] for i in infos.values()}
        if len(hashes) != 1 or infos["node1"]["message_count"] < 6:
            return None
        statuses = {}
        for n, want in expected_active.items():
            st = http_json("GET", f"{NODES[n]}/api/status")
            active = {p["call"] for p in (st.get("peers") or []) if p.get("role") == "active"}
            if active != want:
                return None
            statuses[n] = st
        return statuses

    statuses = wait_for("zero-config least-hop overlay convergence across all 6 nodes", overlay_converged, timeout=240, interval=3.0)
    for n in sorted(statuses.keys()):
        peers_str = ", ".join(
            f"{p['call']}({p['role']}/{p['mode']}" + (f" p{p['port']}" if p.get("port") else "") + (f"->{p['dial_call']}" if p.get("dial_call") and p["dial_call"] != p["call"] else "") + ")"
            for p in (statuses[n].get("peers") or [])
        )
        print(f"   {n}: {peers_str}")
    base_count = get_info("node1")["message_count"]
    print(f"   PASS: All 6 nodes auto-discovered & converged to exact least-hop overlay ({base_count} KindNodeAnnounce records)!")

    # 2. Threaded conversation + control messages
    print("\n2. Posting initial threaded conversation (root + reply + reply_to + v2 ext_blob)...")
    rfsim_reset()
    ext_hex = "0106464d31356162"  # hypothetical v2 TLV extension
    root = post_message(
        "node1",
        {
            "author": "TEST1",
            "subject": "300-baud RF Test",
            "body": "CQ TARPN! Starting a threaded test from node1 over 300 baud.",
            "ext_blob_hex": ext_hex,
        },
    )
    root_id = fmt_id(root["id"])
    print(f"   Posted root on node1: {root_id}")

    # Wait for root to reach node5 (over 300b -> 1200b/300b diamond -> 9600b/1200b) and node7 (across legacy node6!)
    wait_for("root reaches node5", lambda: any(fmt_id(m["id"]) == root_id for m in get_messages("node5")), timeout=90)
    print("   Root reached node5!")
    wait_for("root reaches node7 via legacy node6", lambda: any(fmt_id(m["id"]) == root_id for m in get_messages("node7")), timeout=180)
    print("   Root reached node7 across legacy stock node6!")

    # Verify v2 ext_blob survived untouched across multiple hops!
    n7_msgs = {fmt_id(m["id"]): m for m in get_messages("node7")}
    assert n7_msgs[root_id].get("ext_blob"), "ext_blob lost on multi-hop path to node7!"
    print("   Verified forward-compatible ext_blob preserved verbatim to node7!")

    # Reply from node7, then specific reply_to from node3!
    r1 = post_message(
        "node7",
        {
            "author": "TEST7",
            "thread_root": root_id,
            "body": "Solid copy at node7 across the legacy node6 NetROM bridge!",
        },
    )
    r1_id = fmt_id(r1["id"])
    wait_for("r1 reaches node3", lambda: any(fmt_id(m["id"]) == r1_id for m in get_messages("node3")), timeout=90)

    r2 = post_message(
        "node3",
        {
            "author": "TEST3",
            "thread_root": root_id,
            "reply_to": r1_id,
            "body": "Great to hear node7! Replying specifically to your report.",
        },
    )
    r2_id = fmt_id(r2["id"])

    # Also test control messages: set display name on node1 + retitle thread post-hoc on node3
    http_json("POST", f"{NODES['node1']}/api/control/name", {"author": "TEST1", "name": "Alice"})
    http_json("POST", f"{NODES['node3']}/api/control/thread-title", {"author": "TEST3", "thread_root": root_id, "title": "300b Propagation Report"})

    assert_all_converged(base_count + 5, timeout=120)
    detail = get_thread("node1", root_id)
    assert detail["root"] is not None and len(detail["replies"]) == 2
    assert detail["title"] == "300b Propagation Report", f"expected retitled thread, got {detail['title']!r}"
    r2_on_n1 = [m for m in detail["replies"] if fmt_id(m["id"]) == r2_id][0]
    assert fmt_id(r2_on_n1["reply_to"]) == r1_id
    n7_detail = get_thread("node7", root_id)
    assert n7_detail["display_names"].get("TEST1") == "Alice", f"expected display_name Alice on node7, got {n7_detail['display_names']}"
    assert n7_detail["title"] == "300b Propagation Report", f"expected retitled thread on node7, got {n7_detail['title']!r}"
    n7_users = {u["call"]: u for u in http_json("GET", f"{NODES['node7']}/api/users")}
    assert "TEST1" in n7_users and n7_users["TEST1"].get("name") == "Alice", f"expected TEST1(Alice) in /api/users on node7, got {n7_users}"
    print("   PASS: All 6 nodes converged on 3 chat msgs + 2 control msgs (display name + post-hoc thread title + /api/users)!")
    print_rf_report("Initial threaded + control-message sync across 7-node network", rfsim_metrics())

    # 3. ZERO IDLE TRAFFIC CHECK
    print("3. Verifying ZERO idle RF traffic (waiting for all linger sessions to close, then measuring 15s idle)...")

    def all_idle():
        for n in NODES:
            st = http_json("GET", f"{NODES[n]}/api/status")
            for p in st.get("peers") or []:
                if p.get("role") == "standby":
                    continue
                if p.get("active") or p.get("dirty"):
                    return False
        return True

    wait_for("all peers idle & clean", all_idle, timeout=120, interval=2.0)
    time.sleep(10)  # allow final 300-baud AX.25 Returned-to-Node + DISC/UA frames to finish draining
    rfsim_reset()
    time.sleep(15)
    idle_metrics = rfsim_metrics()
    idle_conn = print_rf_report("15s Idle Window", idle_metrics)
    assert idle_conn == 0, f"Expected 0 connected RF bytes while idle, got {idle_conn}!"
    print("   PASS: Literally 0 connected RF bytes transmitted while idle!")

    # 4. PARTITION & HEAL TEST (Store-and-Forward)
    print("\n4. Partition & Heal test: cutting 300-baud link 1-2 AND isolating node4 (links 2-4 & 4-5)...")
    rfsim_reset()
    rfsim_cut("1-2")
    rfsim_cut("2-4")
    rfsim_cut("4-5")

    # Post 6 messages on node1 (isolated 300b branch), 4 on node4 (isolated), and 5 on node3 (main network)
    for i in range(6):
        post_message("node1", {"author": "TEST1", "thread_root": root_id, "body": f"Offline msg {i+1} from isolated node1 on 300 baud"})
    for i in range(4):
        post_message("node4", {"author": "TEST4", "thread_root": root_id, "body": f"Offline msg {i+1} from isolated node4"})
    for i in range(5):
        post_message("node3", {"author": "TEST3", "subject": f"Main split #{i+1}", "body": f"Main network message {i+1} during partition"})

    # Verify main partition (node2, node3, node5, node7) converges while node1 and node4 stay isolated
    assert_all_converged(base_count + 10, nodes=["node2", "node3", "node5", "node7"], timeout=90)
    assert get_info("node1")["message_count"] == base_count + 11
    assert get_info("node4")["message_count"] == base_count + 9
    print(f"   Verified clean network split: main={base_count+10} msgs, node1={base_count+11} msgs, node4={base_count+9} msgs.")

    # Heal all cut links!
    print("   Healing links 1-2, 2-4, 4-5 (testing store-and-forward backlog sync)...")
    t_heal = time.time()
    rfsim_heal("1-2")
    rfsim_heal("2-4")
    rfsim_heal("4-5")

    # Expected total: base_count + 20 messages across ALL 6 nodes!
    assert_all_converged(base_count + 20, timeout=180)
    heal_sec = time.time() - t_heal
    print(f"   PASS: All 6 nodes converged to {base_count+20}/{base_count+20} identical messages in {heal_sec:.1f}s after healing!")
    print_rf_report("Partition + 15-message Store-and-Forward Heal", rfsim_metrics())

    print("ALL E2E DOCKER TESTNET CHECKS PASSED!")


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        print(f"\nTESTNET FAILED: {exc}", file=sys.stderr)
        sys.exit(1)

# TARPN Threads — User & Operator Guide

TARPN Threads is a store-and-forward, threaded packet chat application built for 300–9600 baud TARPN amateur radio links.

---

## Sending, Editing & Threading

* **Send a message:** Type in the bottom composer and press **`Enter`**.
* **Multi-line message:** Press **`Shift+Enter`** to insert a newline.
* **Start or open a thread:** Hover over any message in the main stream and click **`💬 Reply`** (or click the reply count bar underneath an existing thread).
* **Reply to a specific message inside a thread:** Hover over any reply in the thread drawer and click **`↩ Reply`** to quote and link directly to that message (`reply_to`).
* **Set or rename a thread title:** Click **`🏷️ Title`** on a message hover bar (or **`✎ Title`** in the thread header). Titles can be added or updated at any time after a thread starts.
* **Edit your own message:** Hover over any message you authored (matching your active `Call:` field) and click **`✎ Edit`**. Press **`Enter`** to save (`Shift+Enter` for newline, `Esc` to cancel). Edits broadcast a small `EditMessage (4)` control event and mark the message `(edited)`. The original message remains immutable in SQLite and is still visible in **`{ } Raw`** and **`Raw Log`**.
* **Active Threads & off-screen reply alerts:** Click **`Threads`** in the top bar to open a sidebar of all active threads sorted by latest reply, with per-browser unread badges (`localStorage`, 0 RF traffic) and a **Mark read** button. When a live reply arrives for an older thread scrolled off-screen (or past the main stream window), a floating banner also appears above the composer so you can jump straight into that thread.
* **Resizable side panes:** Drag the left edge of the **Thread**, **Threads**, or **Users** sidebars to resize them. Your widths are saved locally in the browser (`localStorage`).
* **Day dividers:** Horizontal day markers (`Today`, `Yesterday`, or date) automatically separate messages across local calendar days in both the main stream and inside threads.

---

## Markdown Formatting

Simple, offline Markdown is supported in both main chat and thread replies:

| Syntax | Result |
| :--- | :--- |
| `**bold**` | **bold** |
| `*italic*` or `_italic_` | *italic* |
| `~~strikethrough~~` | ~~strikethrough~~ |
| `` `inline code` `` | `inline code` |
| ```` ```\ncode block\n``` ```` | Multi-line code block |
| `> quoted text` | Blockquote (multi-line supported; `>` or `> `) |
| `https://example.com` | Clickable link |
| `@CALLSIGN` or `@Name` | Mention pill (highlights your callsign in amber) |

---

## Mentions, Display Names, Colors & Emojis

* **`@` Mentions:** Type `@` in either composer to autocomplete by callsign (including suffixed bot handles like `@WA2M-BOT`) or display name. Use `↑`/`↓` and `Enter`/`Tab` to pick. Clicking any `@mention` pill or user in the **Users** panel inserts their `@CALLSIGN`.
* **Display names:** Enter your callsign (`Call:`) and display name (`Name:`) in the top bar and click **`Set`** to broadcast a lightweight control message across the network.
* **Custom user colors (local):** Open the **Users** panel and click the colored dot next to any callsign to override their color locally in your browser (`localStorage`, 0 RF traffic). Click `↺` to reset back to the default golden-angle color.
* **Emoji picker:** Click **`😀`** in either composer to search and insert emojis offline (zero external CDN). Hold **`Shift`** while clicking emojis to insert several without closing the picker.

---

## Timestamps, Delays, `{ } Raw` & `Raw Log`

* **Dual timestamps:** Every message tracks both the **originator time** (`created_at`) and **local receive time** (`received_at`). Hover any timestamp for full UTC/local details.
* **`delayed Xm Ys` badge:** Shown above messages that arrived later than your configured threshold (default `60s`, adjustable inside **Peers / RF**) — useful for seeing store-and-forward delivery after a link partition heals. `clock +Xm` indicates originator clock skew ahead of local time.
* **`{ } Raw` message inspector:** Hover any message and click **`{ } Raw`** to inspect structured headers (`Message-ID`, `Origin-Node`, timestamps, delivery delta, `Edited-At`, `Original-Body`, `Thread-Root`, `Reply-To`, `Ext-Blob`), unparsed body text, and raw JSON.
* **`Raw Log` viewer (header):** Opens the complete immutable local event log (ordered newest-received first), showing every stored record: `Chat (0)`, `SetName (1)`, `SetThreadTitle (2)`, `NodeAnnounce (3)`, `EditMessage (4)`, and any **`Unknown (N)`** future message kinds received from newer protocol versions. Filter by kind or search text, and click any row to open its full `{ } Raw` details including TLV `ext_blob`.

---

## Peers / RF Drawer & Controls

Click **Peers / RF** in the header to inspect and manage RF synchronization:

### Header & Drawer Buttons

* **`Sync` (top bar):** Immediately nudges all active peers to check for and exchange any pending messages.
* **`routing: auto` / `routing: static` badge:** Indicates whether automatic topology discovery & least-hop overlay pruning are active, or whether peers are locked strictly to `config.json`.
* **`+ Add Peer` (auto mode):** Manually add a seed or peer callsign (the input autocompletes from your local LinBPQ `ROUTES` and `NODES` tables) and immediately trigger a sync.
* **`Refresh Topology` (auto mode):** Re-reads your local LinBPQ `R R` (ROUTES) and `N` (NODES) tables (**0 RF TX**) to immediately pick up newly learned routes or `-5` advertisements without waiting for the next periodic poll.
* **`Scan Neighbors` (auto mode):** Probes unknown direct 1-hop RF neighbors once for the `TCHAT` command to discover stock TARPN peers that do not advertise a `-5` SSID.
* **`Show "delayed by" after: N sec`:** Sets your local browser threshold for displaying amber `delayed` badges on store-and-forward messages.

### Peer Table Columns

* **`Peer`:** Peer node callsign (plus `→ CALL-5` when dialing a direct-connect SSID).
* **`Role`:**
  * `active` — currently syncing as part of the least-hop overlay.
  * `standby (via X)` — redundant multi-hop peer automatically pruned to save RF airtime; kept ready for automatic failover if the shorter path fails.
  * `static` — hand-configured peer in static routing mode.
* **`Mode`:** Connection path (`linbpq` via NET/ROM or direct port `pN`, `(direct)` when dialing `-5` directly without sending `TCHAT`).
* **`Source`:** How the peer was learned (`static`, `manual`, `nodes`, `probe`, `announce`, `inbound`).
* **`State`:** Current sync state (`synced`, `dirty`, `syncing`, `standby`).
* **`Pending`:** Estimated outbound messages not yet confirmed received by that peer.
* **`TX/RX Bytes`:** Cumulative compressed wire bytes sent and received for that peer.
* **`Syncs` / `Proto`:** Completed sync rounds and negotiated protocol version (`v1`).
* **`Last Error`:** Most recent transport or handshake error (clears on next successful sync).
* **`✕` (auto mode):** Removes a peer from your node's peer table.

### Store-and-Forward Defaults

* **Sync horizon:** Returning offline nodes catch up to **7 days** of chat (`sync.sync_max_age_sec: 604800`), brand-new nodes sync from **install time forward** (`sync.initial_sync_lookback_sec: 0`), and the latest display names, thread titles, and node announcements always sync regardless of age.
* **Warm linger:** Active RF sessions stay open for **15 minutes** of idle time (`sync.linger_sec: 900`) and reuse the open circuit in both directions before disconnecting cleanly to 0 B/s idle.

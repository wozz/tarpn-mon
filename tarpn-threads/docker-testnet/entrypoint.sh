#!/bin/sh
set -e

cp /opt/linbpq/config/bpq32.cfg /opt/linbpq/bpq32.cfg

# Start LinBPQ in background
/opt/linbpq/linbpq >/var/log/linbpq.log 2>&1 &
BPQ_PID=$!

# Wait briefly for LinBPQ telnet port 8010 to come up
sleep 2

# If threads.json exists for this node, start tarpn-threads alongside LinBPQ.
# (node6 intentionally omits threads.json to act as an unmodified legacy TARPN bridge!)
if [ -f /opt/linbpq/config/threads.json ]; then
    /usr/local/bin/tarpn-threads --config /opt/linbpq/config/threads.json --debug &
    THREADS_PID=$!
    wait "$THREADS_PID" "$BPQ_PID"
else
    wait "$BPQ_PID"
fi

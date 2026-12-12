#!/usr/bin/env bash
# Bridge Podman network -> Windows Clash (mirrored localhost).
# Listen 10.89.0.1:17897 -> 127.0.0.1:7897
set -euo pipefail
LISTEN_IP="${ONGRID_CLASH_BRIDGE_IP:-10.89.0.1}"
LISTEN_PORT="${ONGRID_CLASH_BRIDGE_PORT:-17897}"
FORWARD_HOST="${ONGRID_CLASH_FORWARD_HOST:-127.0.0.1}"
FORWARD_PORT="${ONGRID_CLASH_FORWARD_PORT:-7897}"
PIDFILE=/tmp/ongrid-clash-bridge.pid
LOG=/tmp/ongrid-clash-bridge.log
PY=/tmp/ongrid-clash-bridge.py

if [[ -f "$PIDFILE" ]]; then
  kill "$(cat "$PIDFILE")" 2>/dev/null || true
  rm -f "$PIDFILE"
fi
pkill -f ongrid-clash-bridge.py 2>/dev/null || true

cat >"$PY" <<'PY'
import os, socket, threading, sys

LISTEN_HOST = os.environ["LISTEN_HOST"]
LISTEN_PORT = int(os.environ["LISTEN_PORT"])
FORWARD_HOST = os.environ["FORWARD_HOST"]
FORWARD_PORT = int(os.environ["FORWARD_PORT"])

def uni(src, dst):
    try:
        while True:
            data = src.recv(65536)
            if not data:
                break
            dst.sendall(data)
    except OSError:
        pass
    finally:
        try: dst.shutdown(socket.SHUT_WR)
        except OSError: pass

def handle(client):
    remote = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        remote.settimeout(10)
        remote.connect((FORWARD_HOST, FORWARD_PORT))
        remote.settimeout(None)
        client.settimeout(None)
        t1 = threading.Thread(target=uni, args=(client, remote), daemon=True)
        t2 = threading.Thread(target=uni, args=(remote, client), daemon=True)
        t1.start(); t2.start(); t1.join(); t2.join()
    except OSError as e:
        print("forward error:", e, flush=True)
    finally:
        try: client.close()
        except OSError: pass
        try: remote.close()
        except OSError: pass

srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind((LISTEN_HOST, LISTEN_PORT))
srv.listen(128)
print(f"READY clash-bridge {LISTEN_HOST}:{LISTEN_PORT} -> {FORWARD_HOST}:{FORWARD_PORT}", flush=True)
while True:
    c, _ = srv.accept()
    threading.Thread(target=handle, args=(c,), daemon=True).start()
PY

export LISTEN_HOST="$LISTEN_IP" LISTEN_PORT="$LISTEN_PORT" FORWARD_HOST="$FORWARD_HOST" FORWARD_PORT="$FORWARD_PORT"
nohup python3 "$PY" >"$LOG" 2>&1 &
echo $! >"$PIDFILE"
sleep 0.4
cat "$LOG"
if ! kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
  echo "clash bridge failed" >&2
  exit 1
fi
curl -sS -m 10 -x "http://${LISTEN_IP}:${LISTEN_PORT}" -o /dev/null -w 'probe_github=%{http_code}\n' https://github.com/

#!/usr/bin/env bash
set -euo pipefail
echo "=== ping gateway / host ==="
ping -c 1 -W 1 172.27.128.1 || true
ping -c 1 -W 1 192.168.0.1 || true
echo "=== ping target ==="
ping -c 2 -W 2 10.251.20.218 || true
echo "=== TCP probes ==="
for p in 22 80 443 8080 3306; do
  if timeout 2 bash -c "echo >/dev/tcp/10.251.20.218/$p" 2>/dev/null; then
    echo "TCP $p open"
  else
    echo "TCP $p closed/filtered"
  fi
done
echo "=== default route ==="
ip -4 route

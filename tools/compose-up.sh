#!/usr/bin/env bash
set -euo pipefail
cd /mnt/d/ongrid

# Optional Clash proxy from Windows host (WSL gateway / mirrored)
if curl -sI -m 1 -x http://172.27.128.1:7897 http://127.0.0.1 >/dev/null 2>&1; then
  export http_proxy=http://172.27.128.1:7897 https_proxy=http://172.27.128.1:7897
elif curl -sI -m 1 -x http://127.0.0.1:7897 http://127.0.0.1 >/dev/null 2>&1; then
  export http_proxy=http://127.0.0.1:7897 https_proxy=http://127.0.0.1:7897
fi
export HTTP_PROXY="${http_proxy:-}" HTTPS_PROXY="${https_proxy:-}"
export no_proxy=localhost,127.0.0.1

# Ensure compose provider exists
if ! command -v docker-compose >/dev/null 2>&1; then
  if [[ -x /usr/local/lib/docker/cli-plugins/docker-compose ]]; then
    ln -sf /usr/local/lib/docker/cli-plugins/docker-compose /usr/local/bin/docker-compose || true
  elif [[ -x /tmp/docker-compose ]]; then
    cp /tmp/docker-compose /usr/local/bin/docker-compose
    mkdir -p /usr/local/lib/docker/cli-plugins
    cp /tmp/docker-compose /usr/local/lib/docker/cli-plugins/docker-compose
  fi
fi

# Ensure TLS certs for nginx
if [[ ! -f deploy/certs/tls.crt || ! -f deploy/certs/tls.key ]]; then
  mkdir -p deploy/certs
  if command -v openssl >/dev/null 2>&1; then
    openssl req -x509 -nodes -days 365 -newkey rsa:2048 \
      -keyout deploy/certs/tls.key -out deploy/certs/tls.crt \
      -subj '/CN=ongrid' -addext 'subjectAltName=DNS:ongrid,DNS:localhost,IP:127.0.0.1'
  else
    podman run --rm -v /mnt/d/ongrid/deploy/certs:/certs alpine/openssl req -x509 -nodes -days 365 -newkey rsa:2048 \
      -keyout /certs/tls.key -out /certs/tls.crt \
      -subj '/CN=ongrid' -addext 'subjectAltName=DNS:ongrid,DNS:localhost,IP:127.0.0.1'
  fi
  chmod 600 deploy/certs/tls.key || true
fi

# Tag short names if CNB images exist
podman image exists docker.cnb.cool/ongridio/ongrid:v0.22.5 && podman tag docker.cnb.cool/ongridio/ongrid:v0.22.5 ongrid:v0.22.5 || true
podman image exists docker.cnb.cool/ongridio/ongrid/ongrid-web:v0.22.5 && podman tag docker.cnb.cool/ongridio/ongrid/ongrid-web:v0.22.5 ongrid-web:v0.22.5 || true
podman image exists docker.cnb.cool/ongridio/ongrid/pyroscope:1.21.1 && podman tag docker.cnb.cool/ongridio/ongrid/pyroscope:1.21.1 grafana/pyroscope:1.21.1 || true
podman image exists docker.cnb.cool/ongridio/ongrid/opentelemetry-collector-contrib:0.157.0 && podman tag docker.cnb.cool/ongridio/ongrid/opentelemetry-collector-contrib:0.157.0 otel/opentelemetry-collector-contrib:0.157.0 || true

echo "=== compose up ==="
podman compose \
  -f deploy/docker-compose.yml \
  -f deploy/docker-compose.override.yml \
  --env-file deploy/.env \
  up -d --no-build --pull never

echo "=== ps ==="
podman ps --format 'table {{.Names}}\t{{.Status}}\t{{.Ports}}'
echo "=== health ==="
sleep 3
curl -sk https://127.0.0.1/healthz || curl -sk http://127.0.0.1/healthz || true
echo

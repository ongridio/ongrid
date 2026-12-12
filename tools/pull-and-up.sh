#!/usr/bin/env bash
set -euo pipefail
PROXY="${PROXY:-http://172.27.128.1:7897}"
export http_proxy="$PROXY" https_proxy="$PROXY" HTTP_PROXY="$PROXY" HTTPS_PROXY="$PROXY"
export no_proxy=localhost,127.0.0.1

cd /mnt/d/ongrid

images=(
  docker.cnb.cool/ongridio/ongrid/mysql:8.0
  docker.cnb.cool/ongridio/ongrid:v0.22.5
  docker.cnb.cool/ongridio/ongrid/ongrid-web:v0.22.5
  docker.cnb.cool/ongridio/ongrid/frontier:1.2.6
  docker.cnb.cool/ongridio/ongrid/prometheus:v2.54.0
  docker.cnb.cool/ongridio/ongrid/loki:3.4.0
  docker.cnb.cool/ongridio/ongrid/tempo:2.10.0
  docker.cnb.cool/ongridio/ongrid/searxng:latest
  docker.cnb.cool/ongridio/ongrid/qdrant:v1.11.3
  docker.cnb.cool/ongridio/ongrid/grafana-oss:11.1.4
  docker.cnb.cool/ongridio/ongrid/pyroscope:1.21.1
  docker.cnb.cool/ongridio/ongrid/opentelemetry-collector-contrib:0.157.0
)

for img in "${images[@]}"; do
  echo "PULL $img"
  podman pull "$img"
done

podman tag docker.cnb.cool/ongridio/ongrid:v0.22.5 ongrid:v0.22.5 || true
podman tag docker.cnb.cool/ongridio/ongrid/ongrid-web:v0.22.5 ongrid-web:v0.22.5 || true
podman tag docker.cnb.cool/ongridio/ongrid/pyroscope:1.21.1 grafana/pyroscope:1.21.1 || true
podman tag docker.cnb.cool/ongridio/ongrid/opentelemetry-collector-contrib:0.157.0 otel/opentelemetry-collector-contrib:0.157.0 || true

echo "=== compose up ==="
podman compose \
  -f deploy/docker-compose.yml \
  -f deploy/docker-compose.override.yml \
  --env-file deploy/.env \
  up -d --no-build --pull never

echo "=== ps ==="
podman ps --format 'table {{.Names}}\t{{.Status}}\t{{.Ports}}'

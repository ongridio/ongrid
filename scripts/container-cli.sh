#!/usr/bin/env bash
# Resolve compose CLI for scripts. Prefers CONTAINER_CLI (podman/docker).
set -euo pipefail
CONTAINER_CLI="${CONTAINER_CLI:-}"
if [[ -z "$CONTAINER_CLI" ]]; then
  if command -v podman >/dev/null 2>&1; then CONTAINER_CLI=podman
  elif command -v docker >/dev/null 2>&1; then CONTAINER_CLI=docker
  else echo "no podman/docker" >&2; exit 1; fi
fi
export CONTAINER_CLI
compose_cmd() {
  if [[ "$CONTAINER_CLI" == "podman" ]] && ! podman compose version >/dev/null 2>&1 && command -v podman-compose >/dev/null 2>&1; then
    podman-compose "$@"
  else
    "$CONTAINER_CLI" compose "$@"
  fi
}

# Ongrid + Podman

This tree prefers **Podman** over Docker for running the Manager compose stack.

## Why

Upstream Ongrid documents Docker Compose only. This fork keeps the same
compose YAML and CNB image refs (`docker.cnb.cool/...`), but routes all
install / upgrade / uninstall / `make compose-*` / local image builds
through a shared runtime helper that **selects Podman first**.

## Prerequisites

- Podman 4.1+ with `podman compose version` **or** `podman-compose`
- Linux (recommended for production install scripts), or Windows/macOS with
  a running Podman Machine
- Access to `docker.cnb.cool` (image pulls) and `cnb.cool` (edge assets)

Windows:

```powershell
podman machine init
podman machine start
podman --version
podman compose version
```

## Install (server)

Same as upstream, from a release/package tree:

```bash
# Force Podman explicitly (default when podman is on PATH)
export CONTAINER_ENGINE=podman
sudo -E ./install.sh
```

Useful overrides:

| Variable | Meaning |
|---|---|
| `CONTAINER_ENGINE=podman` | Prefer / require Podman |
| `CONTAINER_ENGINE=docker` | Fall back to Docker Engine |
| `ONGRID_HOST_GATEWAY=<ip>` | Bridge IP if `host-gateway` is rejected |

Day-2 ops (replace `podman` with whatever `install.sh` printed):

```bash
cd /opt/ongrid
sudo podman compose --env-file .env ps
sudo podman compose --env-file .env logs -f ongrid
sudo podman compose --env-file .env restart ongrid
```

## Local development

```bash
cp deploy/.env.example deploy/.env
make compose-up          # uses podman when available
make compose-down
make docker              # builds via $(CONTAINER_CLI) (podman/docker)
```

## What changed vs upstream

- `deploy/install/container-runtime.sh` — engine detection, compose wrapper,
  Podman-first auto-install, `host-gateway` / bridge detection for Podman
- `install.sh` / `upgrade.sh` / `uninstall.sh` / `data-permissions.sh` —
  call `ongrid_compose` / `$CONTAINER_CLI` instead of hard-coded `docker`
- `Makefile` — `CONTAINER_CLI` defaults to `podman` when present

Image registry hostnames still contain the word `docker` (`docker.cnb.cool`);
that is a registry DNS name, not a Docker Engine dependency.

## Known gaps

- Release `docker buildx` / multi-arch publish targets are still Docker-oriented;
  local single-arch `podman build` is enough for most source edits.
- Rootless Podman + published host ports below 1024 may need rootful Podman
  or higher `ONGRID_HTTP_PORT` values in `.env`.
- SELinux `:Z` bind-mount quirks are uncommon in this compose file (mostly
  `:ro`); if a volume fails to mount, add `:Z` via
  `docker-compose.override.yml`.

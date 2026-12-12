#!/usr/bin/env bash
# Shared container runtime detection for Ongrid install/upgrade/uninstall.
# Prefers Podman; falls back to Docker. Override with CONTAINER_ENGINE=podman|docker.

# shellcheck shell=bash

ongrid_container_runtime_loaded=1

ongrid_detect_distro_family() {
    local id="" id_like=""
    if [[ -r /etc/os-release ]]; then
        # shellcheck disable=SC1091
        id=$(. /etc/os-release && printf '%s' "${ID:-}")
        id_like=$(. /etc/os-release && printf '%s' "${ID_LIKE:-}")
    fi
    local probe="${id} ${id_like}"
    case " ${probe} " in
        *" debian "*|*" ubuntu "*) echo "debian"; return ;;
        *" rhel "*|*" fedora "*|*" centos "*|*" rocky "*|*" almalinux "*) echo "rhel"; return ;;
    esac
    echo "unknown"
}

ongrid_engine_reachable() {
    local cli="${1:-${CONTAINER_CLI:-}}"
    [[ -n "$cli" ]] || return 1
    "$cli" info >/dev/null 2>&1
}

ongrid_compose_available() {
    local cli="${1:-${CONTAINER_CLI:-}}"
    [[ -n "$cli" ]] || return 1
    if "$cli" compose version >/dev/null 2>&1; then
        return 0
    fi
    # Older Podman installs may ship the external podman-compose binary.
    if [[ "$cli" == "podman" ]] && command -v podman-compose >/dev/null 2>&1; then
        return 0
    fi
    return 1
}

ongrid_compose() {
    if [[ "${CONTAINER_CLI:-}" == "podman" ]] && ! podman compose version >/dev/null 2>&1 \
        && command -v podman-compose >/dev/null 2>&1; then
        podman-compose "$@"
        return
    fi
    "${CONTAINER_CLI:?CONTAINER_CLI unset}" compose "$@"
}

ongrid_auto_install_podman() {
    local family
    family=$(ongrid_detect_distro_family)
    log_info "attempting podman auto-install (distro family: ${family})"
    case "$family" in
        debian)
            DEBIAN_FRONTEND=noninteractive apt-get update -y || true
            DEBIAN_FRONTEND=noninteractive apt-get install -y podman || true
            # Compose plugin / helper — best effort; not all distros ship the same package name.
            DEBIAN_FRONTEND=noninteractive apt-get install -y podman-compose || \
                DEBIAN_FRONTEND=noninteractive apt-get install -y docker-compose-v2 || true
            ;;
        rhel)
            dnf install -y podman || yum install -y podman || true
            dnf install -y podman-compose || yum install -y podman-compose || true
            ;;
        *)
            log_error "unsupported distro family for podman auto-install: ${family}"
            log_error "install podman manually: https://podman.io/getting-started/installation"
            return 1
            ;;
    esac
    systemctl enable --now podman.socket 2>/dev/null || true
    return 0
}

ongrid_auto_install_docker() {
    local family
    family=$(ongrid_detect_distro_family)
    log_info "attempting docker auto-install (distro family: ${family})"

    if curl -sSf --max-time 5 -o /dev/null https://get.docker.com 2>/dev/null; then
        log_info "fetching https://get.docker.com | sh"
        if curl -fsSL https://get.docker.com | sh; then
            systemctl enable --now docker 2>/dev/null || true
            return 0
        fi
        log_warn "get.docker.com installer failed; trying distro packages"
    else
        log_warn "get.docker.com unreachable (CN network?); falling back to distro packages"
    fi

    case "$family" in
        debian)
            DEBIAN_FRONTEND=noninteractive apt-get update -y || true
            DEBIAN_FRONTEND=noninteractive apt-get install -y docker.io docker-compose-v2 || \
                DEBIAN_FRONTEND=noninteractive apt-get install -y docker.io docker-compose-plugin || true
            ;;
        rhel)
            dnf install -y docker docker-compose-plugin || \
                yum install -y docker docker-compose-plugin || true
            ;;
        *)
            log_error "unsupported distro family for docker auto-install: ${family}"
            return 1
            ;;
    esac
    systemctl enable --now docker 2>/dev/null || true
    return 0
}

ongrid_pick_engine() {
    local prefer="${CONTAINER_ENGINE:-}"
    prefer=$(printf '%s' "$prefer" | tr '[:upper:]' '[:lower:]')

    if [[ "$prefer" == "podman" || "$prefer" == "docker" ]]; then
        if command -v "$prefer" >/dev/null 2>&1; then
            printf '%s' "$prefer"
            return 0
        fi
        log_warn "CONTAINER_ENGINE=${prefer} requested but CLI not found"
    fi

    # Default preference: podman first (this fork's target runtime).
    if command -v podman >/dev/null 2>&1; then
        printf '%s' "podman"
        return 0
    fi
    if command -v docker >/dev/null 2>&1; then
        printf '%s' "docker"
        return 0
    fi
    return 1
}

ongrid_init_container_runtime() {
    local engine=""
    local allow_auto="${1:-1}"

    if engine=$(ongrid_pick_engine); then
        :
    elif [[ "$allow_auto" == "1" ]]; then
        log_warn "no container engine found; attempting podman auto-install"
        ongrid_auto_install_podman || true
        if ! engine=$(ongrid_pick_engine); then
            log_warn "podman unavailable; attempting docker auto-install"
            ongrid_auto_install_docker || true
            engine=$(ongrid_pick_engine) || true
        fi
    fi

    if [[ -z "${engine:-}" ]]; then
        log_error "no container engine available (need podman or docker)"
        log_error "install Podman: https://podman.io/getting-started/installation"
        log_error "or set CONTAINER_ENGINE=docker after installing Docker Engine 24+"
        return 1
    fi

    CONTAINER_ENGINE="$engine"
    CONTAINER_CLI="$engine"
    export CONTAINER_ENGINE CONTAINER_CLI

    if ! ongrid_engine_reachable "$CONTAINER_CLI"; then
        if [[ "$CONTAINER_CLI" == "podman" ]]; then
            log_warn "podman info failed; trying to start podman.socket"
            systemctl enable --now podman.socket 2>/dev/null || true
            # Rootless tip — do not fail hard on socket alone; re-check.
        fi
        if ! ongrid_engine_reachable "$CONTAINER_CLI"; then
            log_error "${CONTAINER_CLI} is not reachable (daemon/machine not running, or permission denied)"
            if [[ "$CONTAINER_CLI" == "podman" ]]; then
                log_error "Linux: systemctl --user enable --now podman.socket   (rootless)"
                log_error "      or: systemctl enable --now podman.socket       (rootful)"
                log_error "Windows/macOS: start Podman Machine (podman machine start)"
            else
                log_error "start docker: systemctl enable --now docker"
            fi
            return 1
        fi
    fi

    if ! ongrid_compose_available "$CONTAINER_CLI"; then
        log_error "${CONTAINER_CLI} compose is not available"
        if [[ "$CONTAINER_CLI" == "podman" ]]; then
            log_error "install a compose helper, e.g. apt/dnf install podman-compose"
            log_error "or ensure 'podman compose version' works (Podman 4.1+)"
        else
            log_error "need Docker Compose v2 ('docker compose' subcommand)"
        fi
        return 1
    fi

    log_info "container runtime: ${CONTAINER_ENGINE} ($(${CONTAINER_CLI} --version 2>/dev/null | head -n 1))"
    return 0
}

ongrid_supports_host_gateway() {
    local version major minor
    if [[ "${CONTAINER_ENGINE:-}" == "podman" ]]; then
        # Podman 4.0+ accepts host-gateway for --add-host / compose extra_hosts.
        version=$(podman version --format '{{.Client.Version}}' 2>/dev/null || podman version -f '{{.Version}}' 2>/dev/null || true)
        version=${version%%-*}
        version=${version%%+*}
        IFS=. read -r major minor _ <<<"$version"
        [[ "$major" =~ ^[0-9]+$ && "$minor" =~ ^[0-9]+$ ]] || return 1
        (( major > 4 || (major == 4 && minor >= 0) ))
        return
    fi

    version=$(docker version --format '{{.Server.Version}}' 2>/dev/null || true)
    version=${version%%-*}
    version=${version%%+*}
    IFS=. read -r major minor _ <<<"$version"
    [[ "$major" =~ ^[0-9]+$ && "$minor" =~ ^[0-9]+$ ]] || return 1
    (( major > 20 || (major == 20 && minor >= 10) ))
}

ongrid_detect_bridge_gateway() {
    local gateway=""
    if [[ "${CONTAINER_ENGINE:-}" == "podman" ]]; then
        gateway=$("$CONTAINER_CLI" network inspect podman --format '{{(index .IPAM.Config 0).Gateway}}' 2>/dev/null | head -n 1 || true)
        if [[ -z "$gateway" ]]; then
            gateway=$("$CONTAINER_CLI" network inspect bridge --format '{{(index .IPAM.Config 0).Gateway}}' 2>/dev/null | head -n 1 || true)
        fi
        if [[ -z "$gateway" ]] && command -v ip >/dev/null 2>&1; then
            gateway=$(ip -4 addr show podman0 2>/dev/null | sed -n -E 's/.*inet ([0-9.]+)\/.*/\1/p' | head -n 1 || true)
        fi
    else
        gateway=$("$CONTAINER_CLI" network inspect bridge --format '{{(index .IPAM.Config 0).Gateway}}' 2>/dev/null | head -n 1 || true)
        if [[ -z "$gateway" ]] && command -v ip >/dev/null 2>&1; then
            gateway=$(ip -4 addr show docker0 2>/dev/null | sed -n -E 's/.*inet ([0-9.]+)\/.*/\1/p' | head -n 1 || true)
        fi
    fi
    printf '%s' "$gateway"
}

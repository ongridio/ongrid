#!/usr/bin/env python3
"""Windows TCP relay: 127.0.0.1:2222 -> corp Git SSH (default 10.32.43.2:22)."""
from __future__ import annotations

import os
import socket
import threading

LISTEN = (
    os.environ.get("ONGRID_SSH_RELAY_LISTEN_HOST", "127.0.0.1"),
    int(os.environ.get("ONGRID_SSH_RELAY_LISTEN_PORT", "2222")),
)
FORWARD = (
    os.environ.get("ONGRID_SSH_RELAY_FORWARD_HOST", "10.32.43.2"),
    int(os.environ.get("ONGRID_SSH_RELAY_FORWARD_PORT", "22")),
)


def pipe(src: socket.socket, dst: socket.socket) -> None:
    try:
        while True:
            data = src.recv(65536)
            if not data:
                break
            dst.sendall(data)
    except OSError:
        pass
    finally:
        try:
            dst.shutdown(socket.SHUT_WR)
        except OSError:
            pass


def handle(client: socket.socket) -> None:
    remote = socket.socket()
    try:
        remote.settimeout(10)
        remote.connect(FORWARD)
        remote.settimeout(None)
        client.settimeout(None)
        threading.Thread(target=pipe, args=(client, remote), daemon=True).start()
        pipe(remote, client)
    except Exception as exc:  # noqa: BLE001
        print("err", exc, flush=True)
    finally:
        for sock in (client, remote):
            try:
                sock.close()
            except OSError:
                pass


def main() -> None:
    server = socket.socket()
    server.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    server.bind(LISTEN)
    server.listen(64)
    print("READY ssh-relay", LISTEN, "->", FORWARD, flush=True)
    while True:
        client, _ = server.accept()
        threading.Thread(target=handle, args=(client,), daemon=True).start()


if __name__ == "__main__":
    main()

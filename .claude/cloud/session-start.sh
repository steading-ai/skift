#!/usr/bin/env bash
# SessionStart hook. Serves podman's API for this session: a cloud microVM has
# no systemd to socket-activate it, and a service started by setup.sh would not
# outlive the build. Root's own socket is where `podman compose` looks; the
# /run/user/<uid> link is where the specs' testcontainers harness looks. Does
# nothing outside Claude Code on the web, or without podman.
set -euo pipefail

[ "${CLAUDE_CODE_REMOTE:-}" = true ] && command -v podman > /dev/null || exit 0
pgrep -f 'podman system service' > /dev/null && exit 0

sock="$(podman info --format '{{.Host.RemoteSocket.Path}}')"
user_sock="/run/user/$(id -u)/podman/podman.sock"
mkdir -p "$(dirname "$sock")" "$(dirname "$user_sock")"
rm -f "$sock"
ln -sf "$sock" "$user_sock"
setsid nohup podman system service --time=0 "unix://$sock" > /dev/null 2>&1 &

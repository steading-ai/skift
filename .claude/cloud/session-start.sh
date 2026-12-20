#!/usr/bin/env bash
# SessionStart hook for Claude Code on the web. Does nothing anywhere else.
#
# 1. Puts mise and this repo's pinned tools on the PATH of the session's shell
#    commands. A fresh machine has no shell setup that activates mise, so
#    without this `hk`, `go` and the rest are not found.
# 2. Starts Docker's daemon and points the session at it, as CI does with
#    DOCKER_HOST. A cloud microVM has no systemd, so nothing starts a container
#    engine, and Ubuntu's podman 4.9 cannot stand in: it runs no healthchecks
#    without systemd timers, and its API reports published ports late, which
#    fails testcontainers-rs. podman stays installed because `podman compose`
#    hands DOCKER_HOST to docker-compose.
set -euo pipefail

[ "${CLAUDE_CODE_REMOTE:-}" = true ] || exit 0

export PATH="$HOME/.local/bin:$PATH"
if [ -n "${CLAUDE_ENV_FILE:-}" ] && command -v mise > /dev/null; then
  tool_paths="$(cd "${CLAUDE_PROJECT_DIR:-.}" && mise bin-paths 2> /dev/null | paste -sd: -)" || true
  echo "export PATH=\"\$HOME/.local/bin:${tool_paths:+$tool_paths:}\$PATH\"" >> "$CLAUDE_ENV_FILE"
fi

command -v dockerd > /dev/null || exit 0

# Wait inside the hook's own timeout (settings.json), so a daemon that never
# comes up is reported here instead of by the hook being killed.
if ! docker info > /dev/null 2>&1; then
  setsid nohup dockerd > /dev/null 2>&1 &
  while [ "$SECONDS" -lt 45 ]; do
    docker info > /dev/null 2>&1 && break
    sleep 1
  done
fi

if docker info > /dev/null 2>&1; then
  # Later commands in the session read it from here.
  if [ -n "${CLAUDE_ENV_FILE:-}" ]; then
    echo "export DOCKER_HOST=unix:///var/run/docker.sock" >> "$CLAUDE_ENV_FILE"
  fi
else
  echo "Docker did not start within 45 seconds, so specs that need containers will fail. Start it with dockerd, then set DOCKER_HOST=unix:///var/run/docker.sock."
fi

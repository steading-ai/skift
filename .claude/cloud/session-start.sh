#!/usr/bin/env bash
# SessionStart hook. Starts Docker's daemon and points this session at it,
# as CI does with DOCKER_HOST. A cloud microVM has no systemd, so nothing
# starts a container engine for us, and Ubuntu's podman 4.9 cannot stand in:
# it runs no healthchecks without systemd timers, and its API reports
# published ports late, which fails testcontainers-rs. podman stays installed
# because `podman compose` hands DOCKER_HOST to docker-compose. Does nothing
# outside Claude Code on the web, or without Docker.
set -euo pipefail

[ "${CLAUDE_CODE_REMOTE:-}" = true ] && command -v dockerd > /dev/null || exit 0

if ! docker info > /dev/null 2>&1; then
  setsid nohup dockerd > /dev/null 2>&1 &
  for _ in $(seq 30); do
    docker info > /dev/null 2>&1 && break
    sleep 1
  done
fi

# Later commands in the session read it from here.
if [ -n "${CLAUDE_ENV_FILE:-}" ]; then
  echo "export DOCKER_HOST=unix:///var/run/docker.sock" >> "$CLAUDE_ENV_FILE"
fi

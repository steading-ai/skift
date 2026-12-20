#!/usr/bin/env bash
# Prepares a Claude Code cloud session to work in this repo: podman, then the
# tools mise.toml pins. The Steading cloud environment's setup script runs this
# as root in a fresh microVM. Safe to rerun.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

# A cloud checkout carries no tags, and the packaging specs resolve v0.4.0 and friends.
git fetch --tags --quiet origin

if ! command -v podman > /dev/null; then
  apt-get update -qq
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq podman
fi

# Stand alone: bootstrap mise when nothing else (the dotfiles install, say) has.
export PATH="$HOME/.local/bin:$PATH"
if ! command -v mise > /dev/null; then
  installer="$(mktemp)"
  curl -fsSL https://mise.run -o "$installer"
  (
    export MISE_VERSION=v2026.12.13 MISE_INSTALL_FROM_GITHUB=1
    sh "$installer"
  )
  rm -f "$installer"
fi

# Neither this install nor any later mise command in the session may rewrite the
# committed mise.lock (mise adds platform notes to it), so turn that off for good.
mise settings set lockfile false
mise trust --quiet
mise install

# Docker Hub answers anonymous pulls from a cloud machine's shared address with
# 429 now and then. Fetch what the tests need from Google's mirror of Hub's
# images and tag it as the Hub name, so the tests find it locally. Best effort:
# a miss falls back to pulling from Hub.
if command -v dockerd > /dev/null; then
  if ! docker info > /dev/null 2>&1; then
    setsid nohup dockerd > /dev/null 2>&1 &
    dockerd_pid=$!
    for _ in $(seq 30); do
      docker info > /dev/null 2>&1 && break
      sleep 1
    done
  fi
  mirror_pull() { # <name the tests use> <mirror reference>
    docker pull -q "$2" > /dev/null && docker tag "$2" "$1" || echo "setup: could not mirror $1"
  }
  # By digest, read from the pin the specs use, so the bytes are the ones they name.
  pinned="$(grep -o 'docker.io/library/postgres:[^"]*@sha256:[0-9a-f]*' internal/testsupport/postgres.go | head -1)"
  mirror_pull "${pinned%@*}" "mirror.gcr.io/library/postgres@${pinned#*@}"
  # testcontainers-go's cleanup sidecar, at the version its module pins.
  mirror_pull docker.io/testcontainers/ryuk:0.14.0 mirror.gcr.io/testcontainers/ryuk:0.14.0
  # Stop only the daemon started above, and wait for it, so the session's hook
  # does not find it half shut down.
  if [ -n "${dockerd_pid:-}" ]; then
    kill "$dockerd_pid"
    wait "$dockerd_pid" || true
  fi
fi

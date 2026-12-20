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

# Installing must not rewrite the committed mise.lock (mise adds platform notes to it).
export MISE_LOCKFILE=false
mise trust --quiet
mise install

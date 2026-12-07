#!/usr/bin/env bash
# Read-only; no Docker context changes, no install, no service start.
set -eu
if [ "$(uname -s)" != Darwin ]; then printf '%s\n' 'BLOCKED_LOCAL: this preflight is for macOS'; exit 2; fi
uname -a
sysctl -n hw.ncpu hw.memsize
sw_vers
df -h .
for cmd in git go node pnpm python3; do
  if command -v "$cmd" >/dev/null 2>&1; then "$cmd" --version 2>/dev/null || "$cmd" version; else printf 'MISSING: %s\n' "$cmd"; fi
done
if command -v docker >/dev/null 2>&1; then
  docker --version
  docker context show
  docker context inspect --format '{{json .Endpoints.docker.Host}}' "$(docker context show)"
  printf 'DOCKER_HOST=%s\n' "${DOCKER_HOST:-<unset>}"
  printf '%s\n' 'VERIFY LOCAL unix socket ownership/context before any daemon request; TCP/SSH or uncertain endpoints forbidden.'
fi
if command -v orb >/dev/null 2>&1; then orb --version || true; fi
printf '%s\n' 'Preflight inventory only. No product test executed.'

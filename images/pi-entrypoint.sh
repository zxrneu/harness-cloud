#!/usr/bin/env bash
set -euo pipefail

# Pi Agent cloud guest entrypoint for dsh-cloud.
# Initializes the per-tenant persistent /home/dsh layout (strict 0700 perms for Pi Roam),
# merges admin-managed LLM providers into ~/.pi/agent/models.json and Pi Roam models.json,
# then execs the lightweight pi-cloud-shim (:3080) which lazy-starts @agegr/pi-web and Pi Roam.

export HOME="${HOME:-/home/dsh}"
export PI_CODING_AGENT_DIR="${PI_CODING_AGENT_DIR:-${HOME}/.pi/agent}"
export XDG_CONFIG_HOME="${XDG_CONFIG_HOME:-${HOME}/.config}"
export XDG_DATA_HOME="${XDG_DATA_HOME:-${HOME}/.local/share}"
export XDG_STATE_HOME="${XDG_STATE_HOME:-${HOME}/.local/state}"
export XDG_CACHE_HOME="${XDG_CACHE_HOME:-${HOME}/.cache}"

DEFAULT_WORKSPACE="${PI_CLOUD_WORKSPACE_DIR:-${HOME}/workspaces/default}"
SHIM_ROOT="${DSH_CLOUD_PI_SHIM_ROOT:-/opt/dsh-cloud/pi-guest-shim}"

mkdir -p \
  "${PI_CODING_AGENT_DIR}" \
  "${XDG_CONFIG_HOME}/pi/server/default" \
  "${XDG_DATA_HOME}/pi" \
  "${XDG_STATE_HOME}/pi" \
  "${XDG_CACHE_HOME}/pi" \
  "${DEFAULT_WORKSPACE}"

# Pi Roam refuses to start if its config or plugin roots are group- or world-writable.
chmod 0700 \
  "${HOME}/.pi" \
  "${PI_CODING_AGENT_DIR}" \
  "${XDG_CONFIG_HOME}" \
  "${XDG_CONFIG_HOME}/pi" \
  "${XDG_CONFIG_HOME}/pi/server" \
  "${XDG_CONFIG_HOME}/pi/server/default" \
  "${XDG_DATA_HOME}/pi" \
  "${XDG_STATE_HOME}/pi" \
  "${XDG_CACHE_HOME}/pi" 2>/dev/null || true

# Merge admin-managed LLM providers (with "$DEEPSEEK_API_KEY" env interpolation) while preserving user BYOK entries.
if [[ -f "${SHIM_ROOT}/merge-models.mjs" ]]; then
  node "${SHIM_ROOT}/merge-models.mjs"
fi

export DSH_CLOUD_BIND_HOST="${DSH_CLOUD_BIND_HOST:-0.0.0.0}"
export DSH_CLOUD_BIND_PORT="${DSH_CLOUD_BIND_PORT:-3080}"
export PI_CLOUD_WORKSPACE_DIR="${DEFAULT_WORKSPACE}"

cd "${DEFAULT_WORKSPACE}"
exec node "${SHIM_ROOT}/server.mjs" "$@"

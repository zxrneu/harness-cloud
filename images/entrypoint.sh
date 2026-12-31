#!/usr/bin/env bash
set -euo pipefail

# Standard DSH cloud guest entrypoint.
# Initializes the per-tenant persistent /home/harness and shared /workspace layout on first boot,
# then execs unmodified `dsh web`.

export HOME="${HOME:-/home/harness}"
export DSH_HOME="${DSH_HOME:-${HOME}/.dsh}"
DEFAULT_WORKSPACE="${DSH_CLOUD_DEFAULT_WORKSPACE:-/workspace/default}"
DSH_ROOT="${DSH_CLOUD_APP_ROOT:-/opt/dsh}"
DSH_CLOUD_ROOT="${DSH_CLOUD_ROOT:-/opt/dsh-cloud}"
CLOUD_PATCH="${DSH_CLOUD_PATCH:-${DSH_CLOUD_ROOT}/images/cloud-guest.patch.yml}"

mkdir -p "${DSH_HOME}" "${DEFAULT_WORKSPACE}"

# Ensure the experimental @deepseek-ai/dsh-cloud-guest package is resolvable inside the user's
# web profile without modifying apps/cli dependencies (preserves default-product isolation).
PROFILE_SCOPE_DIR="${DSH_HOME}/profiles/web/node_modules/@deepseek-ai"
CLOUD_GUEST_LINK="${PROFILE_SCOPE_DIR}/dsh-cloud-guest"
CLOUD_GUEST_SRC="${DSH_CLOUD_ROOT}/guest-plugin"
if [[ -d "${CLOUD_GUEST_SRC}" ]]; then
  if [[ ! -L "${CLOUD_GUEST_LINK}" && ! -e "${CLOUD_GUEST_LINK}" ]] || [[ -L "${CLOUD_GUEST_LINK}" && ! -e "${CLOUD_GUEST_LINK}" ]]; then
    mkdir -p "${PROFILE_SCOPE_DIR}"
    ln -sfn "${CLOUD_GUEST_SRC}" "${CLOUD_GUEST_LINK}"
  fi
fi

BROWSER_BRIDGE_LINK="${PROFILE_SCOPE_DIR}/dsh-browser-bridge"
BROWSER_BRIDGE_SRC="${DSH_CLOUD_ROOT}/dsh-browser-bridge/plugin"
if [[ -d "${BROWSER_BRIDGE_SRC}" ]]; then
  if [[ ! -L "${BROWSER_BRIDGE_LINK}" && ! -e "${BROWSER_BRIDGE_LINK}" ]] || [[ -L "${BROWSER_BRIDGE_LINK}" && ! -e "${BROWSER_BRIDGE_LINK}" ]]; then
    mkdir -p "${PROFILE_SCOPE_DIR}"
    ln -sfn "${BROWSER_BRIDGE_SRC}" "${BROWSER_BRIDGE_LINK}"
  fi
else
  export DSH_CLOUD_BROWSER_BRIDGE_DISABLED=1
fi

SANDBOX_REMOTE_LINK="${PROFILE_SCOPE_DIR}/dsh-sandbox-remote"
SANDBOX_REMOTE_SRC="${DSH_CLOUD_ROOT}/packages/sandbox-remote"
if [[ -d "${SANDBOX_REMOTE_SRC}" ]]; then
  if [[ ! -L "${SANDBOX_REMOTE_LINK}" && ! -e "${SANDBOX_REMOTE_LINK}" ]] || [[ -L "${SANDBOX_REMOTE_LINK}" && ! -e "${SANDBOX_REMOTE_LINK}" ]]; then
    mkdir -p "${PROFILE_SCOPE_DIR}"
    ln -sfn "${SANDBOX_REMOTE_SRC}" "${SANDBOX_REMOTE_LINK}"
  fi
fi

BIND_HOST="${DSH_CLOUD_BIND_HOST:-$(hostname -i 2>/dev/null | awk '{for(i=1;i<=NF;i++) if ($i ~ /^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/) {print $i; exit}}')}"
if [[ -z "${BIND_HOST}" || "${BIND_HOST}" == "0.0.0.0" || "${BIND_HOST}" == "::" || "${BIND_HOST}" == "127.0.0.1" ]]; then
  if command -v ip >/dev/null 2>&1; then
    GLOBAL_IP="$(ip -4 -o addr show scope global 2>/dev/null | awk 'NR==1 {split($4, a, "/"); print a[1]}')"
    if [[ -n "${GLOBAL_IP}" ]]; then
      BIND_HOST="${GLOBAL_IP}"
    fi
  fi
fi
if [[ -z "${BIND_HOST}" || "${BIND_HOST}" == "0.0.0.0" || "${BIND_HOST}" == "::" ]]; then
  BIND_HOST="127.0.0.1"
fi
BIND_PORT="${DSH_CLOUD_BIND_PORT:-3080}"

ARGS=()
if [[ "${DSH_CLOUD_NODE_MAX_OLD_SPACE_MB:-}" =~ ^[1-9][0-9]*$ ]]; then
  ARGS+=("--max-old-space-size=${DSH_CLOUD_NODE_MAX_OLD_SPACE_MB}")
fi
ARGS+=(
  "${DSH_ROOT}/apps/cli/lib/bin.js"
  --profile web
  --patch "${CLOUD_PATCH}"
)

if [[ -n "${DSH_SANDBOX_BROKER_URL:-}" && -n "${DSH_CLOUD_SLIM_PATCH:-}" && -f "${DSH_CLOUD_SLIM_PATCH}" ]]; then
  ARGS+=(--patch "${DSH_CLOUD_SLIM_PATCH}")
fi

if [[ -n "${DSH_CLOUD_LLM_PATCH:-}" && -f "${DSH_CLOUD_LLM_PATCH}" ]]; then
  ARGS+=(--patch "${DSH_CLOUD_LLM_PATCH}")
fi

ARGS+=(
  --no-open
  --host "${BIND_HOST}"
  --port "${BIND_PORT}"
)

if [[ -n "${DSH_CLOUD_PUBLIC_URL:-}" ]]; then
  ARGS+=(--public-url "${DSH_CLOUD_PUBLIC_URL}")
fi

if [[ -n "${DSH_CLOUD_TRUSTED_HOST:-}" ]]; then
  IFS=',' read -r -a _TRUSTED_HOSTS <<< "${DSH_CLOUD_TRUSTED_HOST}"
  for _TH in "${_TRUSTED_HOSTS[@]}"; do
    _TH="${_TH#"${_TH%%[![:space:]]*}"}"
    _TH="${_TH%"${_TH##*[![:space:]]}"}"
    if [[ -n "${_TH}" ]]; then
      ARGS+=(--trusted-host "${_TH}")
    fi
  done
  unset _TRUSTED_HOSTS _TH
fi

export DSH_CLOUD_GUEST_ENTRY="${DSH_CLOUD_GUEST_ENTRY:-${DSH_CLOUD_ROOT}/guest-plugin/lib/index.js}"

# Scrub launch-only helper variables so child shells and model tools stay clean.
unset DSH_CLOUD_BIND_HOST DSH_CLOUD_BIND_PORT DSH_CLOUD_PUBLIC_URL DSH_CLOUD_TRUSTED_HOST DSH_CLOUD_LLM_PATCH DSH_CLOUD_NODE_MAX_OLD_SPACE_MB

cd "${DEFAULT_WORKSPACE}"
exec node "${ARGS[@]}" "$@"

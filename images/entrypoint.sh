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
DSH_PROFILE="${DSH_CLOUD_PROFILE:-web}"
CLOUD_PATCH="${DSH_CLOUD_PATCH:-${DSH_CLOUD_ROOT}/images/cloud-guest.patch.yml}"

mkdir -p "${DSH_HOME}" "${DEFAULT_WORKSPACE}"

# Ensure the experimental @deepseek-ai/dsh-cloud-guest package is resolvable inside the user's
# active profile without modifying apps/cli dependencies (preserves default-product isolation).
PROFILE_SCOPE_DIR="${DSH_HOME}/profiles/${DSH_PROFILE}/node_modules/@deepseek-ai"
CLOUD_GUEST_LINK="${PROFILE_SCOPE_DIR}/dsh-cloud-guest"
CLOUD_GUEST_SRC="${DSH_CLOUD_ROOT}/guest-plugin"
if [[ -d "${CLOUD_GUEST_SRC}" ]]; then
  if [[ ! -L "${CLOUD_GUEST_LINK}" && ! -e "${CLOUD_GUEST_LINK}" ]] || [[ -L "${CLOUD_GUEST_LINK}" && ! -e "${CLOUD_GUEST_LINK}" ]]; then
    mkdir -p "${PROFILE_SCOPE_DIR}"
    ln -sfn "${CLOUD_GUEST_SRC}" "${CLOUD_GUEST_LINK}"
  fi
fi

if [[ "${DSH_PROFILE}" == "superagent" ]]; then
  mkdir -p "${DSH_SUPERAGENT_STATE_DIR:-${DSH_HOME}/superagent-state}" \
    "${HOME}/.local/bin" "${HOME}/.config/gh-agent" "${HOME}/.config/glab-agent" "${HOME}/.lark-cli-dsh-superagent"
  if [[ ! -f "${HOME}/.local/bin/gh-agent" ]]; then
    printf '#!/bin/sh\nexport GH_CONFIG_DIR="$HOME/.config/gh-agent"\nexec gh "$@"\n' > "${HOME}/.local/bin/gh-agent"
    chmod 0755 "${HOME}/.local/bin/gh-agent"
  fi
  if [[ ! -f "${HOME}/.local/bin/glab-agent" ]]; then
    printf '#!/bin/sh\nexport GLAB_CONFIG_DIR="$HOME/.config/glab-agent"\nexec glab "$@"\n' > "${HOME}/.local/bin/glab-agent"
    chmod 0755 "${HOME}/.local/bin/glab-agent"
  fi
  if [[ ! -f "${HOME}/.local/bin/lark-bot" ]]; then
    printf '#!/bin/sh\nexport LARKSUITE_CLI_CONFIG_DIR="$HOME/.lark-cli-dsh-superagent"\nexec lark-cli "$@"\n' > "${HOME}/.local/bin/lark-bot"
    chmod 0755 "${HOME}/.local/bin/lark-bot"
  fi
  export DSH_SUPERAGENT_LARK_BOT_DIR="${DSH_SUPERAGENT_LARK_BOT_DIR:-${HOME}/.lark-cli-dsh-superagent}"
  export DSH_SUPERAGENT_FEISHU_CONNECTOR_DIR="${DSH_SUPERAGENT_FEISHU_CONNECTOR_DIR:-${HOME}/.lark-cli}"
  PROFILE_DIR="${DSH_HOME}/profiles/${DSH_PROFILE}"
  # Bootstrap isolated superagent profile from default web template on first boot when missing.
  if [[ ! -f "${PROFILE_DIR}/package.json" ]]; then
    if ! node "${DSH_ROOT}/apps/cli/lib/bin.js" superagent --from-default-profile web --dump-config >/dev/null 2>&1; then
      echo "[entrypoint] warning: dsh superagent profile bootstrap command failed; initializing fallback package.json" >&2
    fi
  fi
  SUPERAGENT_SRC="${DSH_CLOUD_SUPERAGENT_SRC:-${DSH_CLOUD_ROOT}/dsh-superagent}"
  if [[ -d "${SUPERAGENT_SRC}" && -f "${SUPERAGENT_SRC}/package.json" ]]; then
    node -e '
      const fs = require("node:fs");
      const path = require("node:path");
      const [profileDir, superagentSrc, dshRoot] = process.argv.slice(1);
      const pluginPkg = JSON.parse(fs.readFileSync(path.join(superagentSrc, "package.json"), "utf8"));
      const pkgName = pluginPkg.name || "dsh-superagent";
      const pkgVersion = pluginPkg.version || "";
      const linkPath = path.join(profileDir, "node_modules", pkgName);
      fs.mkdirSync(path.dirname(linkPath), { recursive: true });
      try { fs.rmSync(linkPath, { recursive: true, force: true }); } catch {}
      fs.symlinkSync(superagentSrc, linkPath);

      const dshScope = path.join(dshRoot, "node_modules", "@deepseek-ai");
      const bundleScope = path.join(superagentSrc, "node_modules", "@deepseek-ai");
      if (fs.existsSync(dshScope) && !fs.existsSync(bundleScope)) {
        try {
          fs.mkdirSync(path.dirname(bundleScope), { recursive: true });
          fs.symlinkSync(dshScope, bundleScope);
        } catch {}
      }

      const profilePkgPath = path.join(profileDir, "package.json");
      let profilePkg = { name: "dsh-profile-superagent", private: true };
      if (fs.existsSync(profilePkgPath)) {
        try { profilePkg = JSON.parse(fs.readFileSync(profilePkgPath, "utf8")) || profilePkg; } catch {}
      }
      profilePkg.dependencies = profilePkg.dependencies || {};
      profilePkg.dependencies[pkgName] = "link:" + superagentSrc;
      profilePkg.dsh = profilePkg.dsh || {};
      profilePkg.dsh.profile = profilePkg.dsh.profile || {};
      const bundles = Array.isArray(profilePkg.dsh.profile.bundles) ? profilePkg.dsh.profile.bundles : [];
      if (!bundles.includes(pkgName)) bundles.push(pkgName);
      profilePkg.dsh.profile.bundles = bundles;
      fs.mkdirSync(profileDir, { recursive: true });
      fs.writeFileSync(profilePkgPath, JSON.stringify(profilePkg, null, 2) + "\n");

      const cliPkgPath = path.join(dshRoot, "apps", "cli", "package.json");
      if (pkgVersion && fs.existsSync(cliPkgPath)) {
        const runtimeVersion = JSON.parse(fs.readFileSync(cliPkgPath, "utf8")).version;
        if (runtimeVersion) {
          const compatPath = path.join(profileDir, "compatibility.json");
          let compat = {};
          if (fs.existsSync(compatPath)) {
            try { compat = JSON.parse(fs.readFileSync(compatPath, "utf8")) || {}; } catch {}
          }
          const key = `${pkgName}@${pkgVersion}`;
          const list = Array.isArray(compat[key]) ? compat[key] : [];
          if (!list.includes(runtimeVersion)) {
            list.push(runtimeVersion);
            compat[key] = list;
            fs.writeFileSync(compatPath, JSON.stringify(compat, null, 2) + "\n");
          }
        }
      }
    ' "${PROFILE_DIR}" "${SUPERAGENT_SRC}" "${DSH_ROOT}"
  else
    export DSH_CLOUD_SUPERAGENT_DISABLED=1
  fi
fi

PROFILE_NODE_MODULES="${DSH_HOME}/profiles/${DSH_PROFILE}/node_modules"
BROWSER_BRIDGE_LINK="${PROFILE_NODE_MODULES}/dsh-browser-bridge"
BROWSER_BRIDGE_SRC="${DSH_CLOUD_ROOT}/dsh-browser-bridge"
if [[ -L "${PROFILE_SCOPE_DIR}/dsh-browser-bridge" ]]; then
  rm -f "${PROFILE_SCOPE_DIR}/dsh-browser-bridge"
fi
if [[ "${DSH_CLOUD_BROWSER_BRIDGE_DISABLED:-0}" != "1" && -f "${BROWSER_BRIDGE_SRC}/package.json" ]]; then
  if [[ ! -L "${BROWSER_BRIDGE_LINK}" && ! -e "${BROWSER_BRIDGE_LINK}" ]] || [[ -L "${BROWSER_BRIDGE_LINK}" && ! -e "${BROWSER_BRIDGE_LINK}" ]]; then
    mkdir -p "${PROFILE_NODE_MODULES}"
    ln -sfn "${BROWSER_BRIDGE_SRC}" "${BROWSER_BRIDGE_LINK}"
  fi
else
  export DSH_CLOUD_BROWSER_BRIDGE_DISABLED=1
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
  --profile "${DSH_PROFILE}"
  --patch "${CLOUD_PATCH}"
)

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
unset DSH_CLOUD_BIND_HOST DSH_CLOUD_BIND_PORT DSH_CLOUD_PUBLIC_URL DSH_CLOUD_TRUSTED_HOST DSH_CLOUD_LLM_PATCH DSH_CLOUD_NODE_MAX_OLD_SPACE_MB DSH_CLOUD_PROFILE DSH_CLOUD_SUPERAGENT_SRC

cd "${DEFAULT_WORKSPACE}"
exec node "${ARGS[@]}" "$@"

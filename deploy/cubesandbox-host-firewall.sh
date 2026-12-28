#!/usr/bin/env bash
set -euo pipefail

# Host iptables egress guardrail for CubeSandbox nodes (e.g. 192.168.110.20) when cube-egress is stopped.
# Isolates the sandbox CIDR (default 10.100.0.0/18) so tenant MicroVMs can:
#   - reach dsh-cloud's host LLM proxy (e.g. 192.168.110.20:18091 or cross-host LAN IP:18091)
#   - resolve DNS (port 53)
#   - access the public Internet
# while BLOCKING access to:
#   - host management ports (CubeAPI :13000, WebUI :12088, CubeOps :3010, Gitea :3000, MySQL :3306, Redis :6379, MinIO :19000)
#   - East-West tenant traffic inside 10.100.0.0/18
#   - RFC1918 private LAN ranges (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16) and link-local/IMDS (169.254.0.0/16)
#
# Usage:
#   sudo ./deploy/cubesandbox-host-firewall.sh --apply
#   sudo LLM_PROXY_IP=192.168.110.50 LLM_PROXY_PORT=18091 ./deploy/cubesandbox-host-firewall.sh --apply
#   sudo ./deploy/cubesandbox-host-firewall.sh --status
#   sudo ./deploy/cubesandbox-host-firewall.sh --remove

SANDBOX_CIDR="${SANDBOX_CIDR:-10.100.0.0/18}"
SANDBOX_CIDR6="${SANDBOX_CIDR6:-}"
LLM_PROXY_IP="${LLM_PROXY_IP:-192.168.110.20}"
LLM_PROXY_PORT="${LLM_PROXY_PORT:-18091}"
DNS_IP="${DNS_IP:-169.254.254.53}"
EXTRA_ALLOW_CIDR="${EXTRA_ALLOW_CIDR:-}" # optional e.g. outbound corporate HTTP proxy IP/32:port handled via EXTRA_ALLOW_IP/PORT
EXTRA_ALLOW_IP="${EXTRA_ALLOW_IP:-}"
EXTRA_ALLOW_PORT="${EXTRA_ALLOW_PORT:-}"

INPUT_CHAIN="DSH_CUBE_INPUT"
FWD_CHAIN="DSH_CUBE_FORWARD"
INPUT_CHAIN6="DSH_CUBE_INPUT6"
FWD_CHAIN6="DSH_CUBE_FORWARD6"

require_root() {
  if [[ "${EUID}" -ne 0 ]]; then
    echo "ERROR: please run as root (sudo)." >&2
    exit 1
  fi
}

is_ipv4() {
  local ip="$1"
  [[ "${ip}" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || return 1
  local IFS='.'
  local -a octets
  read -r -a octets <<< "${ip}"
  for o in "${octets[@]}"; do
    (( 10#${o} <= 255 )) || return 1
  done
}

is_ipv4_cidr() {
  local cidr="$1"
  local ip="${cidr%/*}"
  local prefix="${cidr#*/}"
  [[ "${cidr}" == */* && "${prefix}" =~ ^[0-9]{1,2}$ ]] || return 1
  is_ipv4 "${ip}" || return 1
  (( 10#${prefix} >= 0 && 10#${prefix} <= 32 ))
}

is_port() {
  local p="$1"
  [[ "${p}" =~ ^[0-9]+$ ]] && (( 10#${p} >= 1 && 10#${p} <= 65535 ))
}

validate_inputs() {
  if ! is_ipv4_cidr "${SANDBOX_CIDR}"; then
    echo "ERROR: invalid SANDBOX_CIDR=${SANDBOX_CIDR}" >&2
    exit 1
  fi
  if ! is_ipv4 "${LLM_PROXY_IP}"; then
    echo "ERROR: invalid LLM_PROXY_IP=${LLM_PROXY_IP}" >&2
    exit 1
  fi
  if ! is_port "${LLM_PROXY_PORT}"; then
    echo "ERROR: invalid LLM_PROXY_PORT=${LLM_PROXY_PORT}" >&2
    exit 1
  fi
  if ! is_ipv4 "${DNS_IP}"; then
    echo "ERROR: invalid DNS_IP=${DNS_IP}" >&2
    exit 1
  fi
  if [[ -n "${EXTRA_ALLOW_IP}" || -n "${EXTRA_ALLOW_PORT}" ]]; then
    if ! is_ipv4 "${EXTRA_ALLOW_IP}" || ! is_port "${EXTRA_ALLOW_PORT}"; then
      echo "ERROR: EXTRA_ALLOW_IP and EXTRA_ALLOW_PORT must both be valid when set" >&2
      exit 1
    fi
  fi
  if [[ -n "${EXTRA_ALLOW_CIDR}" ]] && ! is_ipv4_cidr "${EXTRA_ALLOW_CIDR}"; then
    echo "ERROR: invalid EXTRA_ALLOW_CIDR=${EXTRA_ALLOW_CIDR}" >&2
    exit 1
  fi
  if [[ -n "${SANDBOX_CIDR6}" ]] && [[ ! "${SANDBOX_CIDR6}" =~ ^[0-9a-fA-F:]+/[0-9]{1,3}$ ]]; then
    echo "ERROR: invalid SANDBOX_CIDR6=${SANDBOX_CIDR6}" >&2
    exit 1
  fi
}

detach_jump() {
  local parent="$1"
  local child="$2"
  while iptables -C "${parent}" -s "${SANDBOX_CIDR}" -j "${child}" 2>/dev/null; do
    iptables -D "${parent}" -s "${SANDBOX_CIDR}" -j "${child}"
  done
}

detach_jump6() {
  local parent="$1"
  local child="$2"
  local cidr6="$3"
  command -v ip6tables >/dev/null 2>&1 || return 0
  while ip6tables -C "${parent}" -s "${cidr6}" -j "${child}" 2>/dev/null; do
    ip6tables -D "${parent}" -s "${cidr6}" -j "${child}"
  done
}

remove_rules() {
  validate_inputs
  detach_jump INPUT "${INPUT_CHAIN}"
  detach_jump FORWARD "${FWD_CHAIN}"
  iptables -F "${INPUT_CHAIN}" 2>/dev/null || true
  iptables -X "${INPUT_CHAIN}" 2>/dev/null || true
  iptables -F "${FWD_CHAIN}" 2>/dev/null || true
  iptables -X "${FWD_CHAIN}" 2>/dev/null || true

  if command -v ip6tables >/dev/null 2>&1; then
    if [[ -n "${SANDBOX_CIDR6}" ]]; then
      detach_jump6 INPUT "${INPUT_CHAIN6}" "${SANDBOX_CIDR6}"
      detach_jump6 FORWARD "${FWD_CHAIN6}" "${SANDBOX_CIDR6}"
    fi
    ip6tables -F "${INPUT_CHAIN6}" 2>/dev/null || true
    ip6tables -X "${INPUT_CHAIN6}" 2>/dev/null || true
    ip6tables -F "${FWD_CHAIN6}" 2>/dev/null || true
    ip6tables -X "${FWD_CHAIN6}" 2>/dev/null || true
  fi
  echo "Removed ${INPUT_CHAIN} and ${FWD_CHAIN} rules for ${SANDBOX_CIDR}."
}

apply_rules() {
  validate_inputs

  # Build and load custom chains atomically via iptables-restore --noflush so existing jump
  # rules never encounter a fail-open flush/rebuild window.
  local rules=""
  rules+="*filter"$'\n'
  rules+=":${INPUT_CHAIN} - [0:0]"$'\n'
  rules+=":${FWD_CHAIN} - [0:0]"$'\n'

  # ---- INPUT chain (sandbox -> host services) ----
  rules+="-A ${INPUT_CHAIN} -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN"$'\n'
  rules+="-A ${INPUT_CHAIN} -p tcp -d ${LLM_PROXY_IP}/32 --dport ${LLM_PROXY_PORT} -j ACCEPT"$'\n'
  rules+="-A ${INPUT_CHAIN} -p udp --dport 53 -j ACCEPT"$'\n'
  rules+="-A ${INPUT_CHAIN} -p tcp --dport 53 -j ACCEPT"$'\n'
  if [[ -n "${EXTRA_ALLOW_IP}" && -n "${EXTRA_ALLOW_PORT}" ]]; then
    rules+="-A ${INPUT_CHAIN} -p tcp -d ${EXTRA_ALLOW_IP}/32 --dport ${EXTRA_ALLOW_PORT} -j ACCEPT"$'\n'
  fi
  # Drop all other direct host access from sandboxes (CubeAPI 13000, WebUI 12088, DBs...)
  rules+="-A ${INPUT_CHAIN} -j DROP"$'\n'

  # ---- FORWARD chain (sandbox -> LAN / other tenants / public Internet) ----
  rules+="-A ${FWD_CHAIN} -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN"$'\n'
  rules+="-A ${FWD_CHAIN} -p tcp -d ${LLM_PROXY_IP}/32 --dport ${LLM_PROXY_PORT} -j ACCEPT"$'\n'
  rules+="-A ${FWD_CHAIN} -p udp -d ${DNS_IP}/32 --dport 53 -j ACCEPT"$'\n'
  rules+="-A ${FWD_CHAIN} -p tcp -d ${DNS_IP}/32 --dport 53 -j ACCEPT"$'\n'
  if [[ -n "${EXTRA_ALLOW_IP}" && -n "${EXTRA_ALLOW_PORT}" ]]; then
    rules+="-A ${FWD_CHAIN} -p tcp -d ${EXTRA_ALLOW_IP}/32 --dport ${EXTRA_ALLOW_PORT} -j ACCEPT"$'\n'
  fi
  if [[ -n "${EXTRA_ALLOW_CIDR}" ]]; then
    rules+="-A ${FWD_CHAIN} -d ${EXTRA_ALLOW_CIDR} -j ACCEPT"$'\n'
  fi
  # Block tenant East-West, RFC1918 LAN, CGNAT, loopback, link-local/IMDS, multicast, and reserved ranges
  rules+="-A ${FWD_CHAIN} -d 0.0.0.0/8 -j DROP"$'\n'
  rules+="-A ${FWD_CHAIN} -d 10.0.0.0/8 -j DROP"$'\n'
  rules+="-A ${FWD_CHAIN} -d 100.64.0.0/10 -j DROP"$'\n'
  rules+="-A ${FWD_CHAIN} -d 127.0.0.0/8 -j DROP"$'\n'
  rules+="-A ${FWD_CHAIN} -d 169.254.0.0/16 -j DROP"$'\n'
  rules+="-A ${FWD_CHAIN} -d 172.16.0.0/12 -j DROP"$'\n'
  rules+="-A ${FWD_CHAIN} -d 192.168.0.0/16 -j DROP"$'\n'
  rules+="-A ${FWD_CHAIN} -d 224.0.0.0/4 -j DROP"$'\n'
  rules+="-A ${FWD_CHAIN} -d 240.0.0.0/4 -j DROP"$'\n'
  # Permit remaining public Internet egress
  rules+="-A ${FWD_CHAIN} -j RETURN"$'\n'
  rules+="COMMIT"$'\n'

  printf '%s' "${rules}" | iptables-restore --noflush

  # Ensure top-of-chain jump rules exist once without removing existing protection mid-apply.
  if ! iptables -C INPUT -s "${SANDBOX_CIDR}" -j "${INPUT_CHAIN}" 2>/dev/null; then
    iptables -I INPUT 1 -s "${SANDBOX_CIDR}" -j "${INPUT_CHAIN}"
  fi
  if ! iptables -C FORWARD -s "${SANDBOX_CIDR}" -j "${FWD_CHAIN}" 2>/dev/null; then
    iptables -I FORWARD 1 -s "${SANDBOX_CIDR}" -j "${FWD_CHAIN}"
  fi

  # Optional IPv6 sandbox isolation: drop all sandbox-originated IPv6 traffic so dual-stack
  # hosts cannot bypass IPv4 egress rules.
  if [[ -n "${SANDBOX_CIDR6}" ]] && command -v ip6tables-restore >/dev/null 2>&1; then
    local rules6=""
    rules6+="*filter"$'\n'
    rules6+=":${INPUT_CHAIN6} - [0:0]"$'\n'
    rules6+=":${FWD_CHAIN6} - [0:0]"$'\n'
    rules6+="-A ${INPUT_CHAIN6} -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN"$'\n'
    rules6+="-A ${INPUT_CHAIN6} -j DROP"$'\n'
    rules6+="-A ${FWD_CHAIN6} -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN"$'\n'
    rules6+="-A ${FWD_CHAIN6} -j DROP"$'\n'
    rules6+="COMMIT"$'\n'
    printf '%s' "${rules6}" | ip6tables-restore --noflush
    if ! ip6tables -C INPUT -s "${SANDBOX_CIDR6}" -j "${INPUT_CHAIN6}" 2>/dev/null; then
      ip6tables -I INPUT 1 -s "${SANDBOX_CIDR6}" -j "${INPUT_CHAIN6}"
    fi
    if ! ip6tables -C FORWARD -s "${SANDBOX_CIDR6}" -j "${FWD_CHAIN6}" 2>/dev/null; then
      ip6tables -I FORWARD 1 -s "${SANDBOX_CIDR6}" -j "${FWD_CHAIN6}"
    fi
  fi

  echo "Applied CubeSandbox egress isolation for ${SANDBOX_CIDR} (LLM proxy allowed: ${LLM_PROXY_IP}:${LLM_PROXY_PORT})."
}

show_status() {
  echo "=== INPUT jumps ==="
  iptables -S INPUT | grep "${INPUT_CHAIN}" || echo "(none)"
  echo "=== ${INPUT_CHAIN} ==="
  iptables -L "${INPUT_CHAIN}" -n -v --line-numbers 2>/dev/null || echo "(chain not present)"
  echo "=== FORWARD jumps ==="
  iptables -S FORWARD | grep "${FWD_CHAIN}" || echo "(none)"
  echo "=== ${FWD_CHAIN} ==="
  iptables -L "${FWD_CHAIN}" -n -v --line-numbers 2>/dev/null || echo "(chain not present)"
  if command -v ip6tables >/dev/null 2>&1 && [[ -n "${SANDBOX_CIDR6}" ]]; then
    echo "=== IPv6 ${INPUT_CHAIN6} / ${FWD_CHAIN6} ==="
    ip6tables -L "${INPUT_CHAIN6}" -n -v --line-numbers 2>/dev/null || echo "(chain not present)"
    ip6tables -L "${FWD_CHAIN6}" -n -v --line-numbers 2>/dev/null || echo "(chain not present)"
  fi
}

ACTION="${1:---status}"
case "${ACTION}" in
  --apply)
    require_root
    apply_rules
    ;;
  --remove)
    require_root
    remove_rules
    ;;
  --status)
    require_root
    show_status
    ;;
  *)
    echo "Usage: $0 [--apply|--status|--remove]" >&2
    exit 1
    ;;
esac

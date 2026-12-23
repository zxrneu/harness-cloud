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
LLM_PROXY_IP="${LLM_PROXY_IP:-192.168.110.20}"
LLM_PROXY_PORT="${LLM_PROXY_PORT:-18091}"
DNS_IP="${DNS_IP:-169.254.254.53}"
EXTRA_ALLOW_CIDR="${EXTRA_ALLOW_CIDR:-}" # optional e.g. outbound corporate HTTP proxy IP/32:port handled via EXTRA_ALLOW_IP/PORT
EXTRA_ALLOW_IP="${EXTRA_ALLOW_IP:-}"
EXTRA_ALLOW_PORT="${EXTRA_ALLOW_PORT:-}"

INPUT_CHAIN="DSH_CUBE_INPUT"
FWD_CHAIN="DSH_CUBE_FORWARD"

require_root() {
  if [[ "${EUID}" -ne 0 ]]; then
    echo "ERROR: please run as root (sudo)." >&2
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

remove_rules() {
  detach_jump INPUT "${INPUT_CHAIN}"
  detach_jump FORWARD "${FWD_CHAIN}"
  iptables -F "${INPUT_CHAIN}" 2>/dev/null || true
  iptables -X "${INPUT_CHAIN}" 2>/dev/null || true
  iptables -F "${FWD_CHAIN}" 2>/dev/null || true
  iptables -X "${FWD_CHAIN}" 2>/dev/null || true
  echo "Removed ${INPUT_CHAIN} and ${FWD_CHAIN} rules for ${SANDBOX_CIDR}."
}

apply_rules() {
  # Clean existing chains idempotently before rebuilding.
  detach_jump INPUT "${INPUT_CHAIN}"
  detach_jump FORWARD "${FWD_CHAIN}"

  iptables -N "${INPUT_CHAIN}" 2>/dev/null || iptables -F "${INPUT_CHAIN}"
  iptables -N "${FWD_CHAIN}" 2>/dev/null || iptables -F "${FWD_CHAIN}"

  # ---- INPUT chain (sandbox -> host services on 192.168.110.20) ----
  iptables -A "${INPUT_CHAIN}" -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
  # Allow sandbox -> co-located dsh-cloud LLM proxy
  iptables -A "${INPUT_CHAIN}" -p tcp -d "${LLM_PROXY_IP}" --dport "${LLM_PROXY_PORT}" -j ACCEPT
  # Allow sandbox -> host DNS (CoreDNS / systemd-resolved)
  iptables -A "${INPUT_CHAIN}" -p udp --dport 53 -j ACCEPT
  iptables -A "${INPUT_CHAIN}" -p tcp --dport 53 -j ACCEPT
  # Optional extra host proxy endpoint
  if [[ -n "${EXTRA_ALLOW_IP}" && -n "${EXTRA_ALLOW_PORT}" ]]; then
    iptables -A "${INPUT_CHAIN}" -p tcp -d "${EXTRA_ALLOW_IP}" --dport "${EXTRA_ALLOW_PORT}" -j ACCEPT
  fi
  # Drop all other direct host access from sandboxes (CubeAPI 13000, WebUI 12088, CubeOps 3010, Gitea 3000, DBs...)
  iptables -A "${INPUT_CHAIN}" -j DROP

  # ---- FORWARD chain (sandbox -> LAN / other tenants / public Internet) ----
  iptables -A "${FWD_CHAIN}" -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
  # Allow cross-host dsh-cloud LLM proxy (when LLM_PROXY_IP is on LAN)
  iptables -A "${FWD_CHAIN}" -p tcp -d "${LLM_PROXY_IP}" --dport "${LLM_PROXY_PORT}" -j ACCEPT
  # Allow DNS to dedicated CubeSandbox CoreDNS IP if routed via FORWARD
  iptables -A "${FWD_CHAIN}" -p udp -d "${DNS_IP}" --dport 53 -j ACCEPT
  iptables -A "${FWD_CHAIN}" -p tcp -d "${DNS_IP}" --dport 53 -j ACCEPT
  if [[ -n "${EXTRA_ALLOW_IP}" && -n "${EXTRA_ALLOW_PORT}" ]]; then
    iptables -A "${FWD_CHAIN}" -p tcp -d "${EXTRA_ALLOW_IP}" --dport "${EXTRA_ALLOW_PORT}" -j ACCEPT
  fi
  if [[ -n "${EXTRA_ALLOW_CIDR}" ]]; then
    iptables -A "${FWD_CHAIN}" -d "${EXTRA_ALLOW_CIDR}" -j ACCEPT
  fi
  # Block tenant East-West, RFC1918 LAN, loopback, and cloud metadata / link-local
  iptables -A "${FWD_CHAIN}" -d 10.0.0.0/8 -j DROP
  iptables -A "${FWD_CHAIN}" -d 172.16.0.0/12 -j DROP
  iptables -A "${FWD_CHAIN}" -d 192.168.0.0/16 -j DROP
  iptables -A "${FWD_CHAIN}" -d 169.254.0.0/16 -j DROP
  iptables -A "${FWD_CHAIN}" -d 127.0.0.0/8 -j DROP
  # Permit remaining public Internet egress
  iptables -A "${FWD_CHAIN}" -j RETURN

  # Insert at top of INPUT and FORWARD so rules evaluate ahead of generic ACCEPT rules.
  iptables -I INPUT 1 -s "${SANDBOX_CIDR}" -j "${INPUT_CHAIN}"
  iptables -I FORWARD 1 -s "${SANDBOX_CIDR}" -j "${FWD_CHAIN}"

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

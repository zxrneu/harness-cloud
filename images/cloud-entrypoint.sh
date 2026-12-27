#!/bin/sh
set -eu

# Pass help/version queries straight through without requiring a mounted host socket.
for arg in "$@"; do
  case "${arg}" in
    -h|--help|-help)
      exec /usr/local/bin/harness-cloud "$@"
      ;;
  esac
done

driver="${HARNESS_CLOUD_DRIVER:-${DSH_CLOUD_DRIVER:-podman}}"
prev=""
for arg in "$@"; do
  if [ "${prev}" = "--driver" ] || [ "${prev}" = "-driver" ]; then
    driver="${arg}"
    prev=""
    continue
  fi
  case "${arg}" in
    --driver=*) driver="${arg#--driver=}" ;;
    -driver=*) driver="${arg#-driver=}" ;;
    --driver|-driver) prev="${arg}" ;;
  esac
done

if [ "${driver}" = "podman" ]; then
  # Under --userns=keep-id with a host UID absent from /etc/passwd, Podman sets HOME=/ which is not writable;
  # podman-remote/docker CLI need a writable HOME / XDG_CONFIG_HOME to store transient client state.
  if [ -z "${HOME:-}" ] || [ "${HOME}" = "/" ] || [ ! -w "${HOME}" ]; then
    export HOME="/tmp/harness-cloud-home"
    export XDG_CONFIG_HOME="/tmp/harness-cloud-home/.config"
    mkdir -p "${XDG_CONFIG_HOME}"
  fi

  podman_bin="${HARNESS_CLOUD_PODMAN_BIN:-${DSH_CLOUD_PODMAN_BIN:-}}"
  if [ -n "${CONTAINER_HOST:-}" ] && [ -z "${podman_bin}" ]; then
    if command -v podman-remote >/dev/null 2>&1; then
      export HARNESS_CLOUD_PODMAN_BIN="podman-remote"
      podman_bin="podman-remote"
    fi
  fi

  if [ -z "${podman_bin}" ] && [ -z "${CONTAINER_HOST:-}" ]; then
    uid="$(id -u)"
    if [ -S "/run/user/${uid}/podman/podman.sock" ]; then
      export CONTAINER_HOST="unix:///run/user/${uid}/podman/podman.sock"
      export HARNESS_CLOUD_PODMAN_BIN="podman-remote"
    elif [ -S "/run/user/1000/podman/podman.sock" ]; then
      export CONTAINER_HOST="unix:///run/user/1000/podman/podman.sock"
      export HARNESS_CLOUD_PODMAN_BIN="podman-remote"
    elif [ -S "/run/podman/podman.sock" ]; then
      export CONTAINER_HOST="unix:///run/podman/podman.sock"
      export HARNESS_CLOUD_PODMAN_BIN="podman-remote"
    elif [ -S "/var/run/docker.sock" ]; then
      export HARNESS_CLOUD_PODMAN_BIN="docker"
    else
      cat >&2 <<'EOF'
harness-cloud-entrypoint: no host container engine socket detected.
Mount one of:
  - Rootless Podman socket: -v "/run/user/$(id -u)/podman/podman.sock:/run/podman/podman.sock"
    (enable on Linux host: systemctl --user enable --now podman.socket && sudo loginctl enable-linger "$USER")
  - Rootful Podman socket:  -v /run/podman/podman.sock:/run/podman/podman.sock
  - Docker socket:          -v /var/run/docker.sock:/var/run/docker.sock
On SELinux-enforcing hosts (Fedora/RHEL/macOS Podman Machine), also pass: --security-opt label=disable
Or explicitly set CONTAINER_HOST / HARNESS_CLOUD_PODMAN_BIN.
EOF
      exit 1
    fi
  fi
fi

exec /usr/local/bin/harness-cloud "$@"

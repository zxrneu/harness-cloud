#!/usr/bin/env bash
set -euo pipefail

# Phase 2 Firecracker rootfs exporter: converts the same harness-cloud OCI image into a read-only ext4
# root filesystem image paired with a minimal PID-1 guest init mounting /dev/vdb -> /home/harness (and
# optional /dev/vdc -> /workspace) and forwarding virtio-vsock port 3080 to the guest DSH Web listener.
#
# Usage (on a Linux host with podman and e2fsprogs):
#   ./cloud/images/build-firecracker-rootfs.sh <oci-image-tag> <output-rootfs.ext4> [size-mb]

IMAGE_TAG="${1:?usage: build-firecracker-rootfs.sh <oci-image-tag> <output-rootfs.ext4> [size-mb]}"
OUTPUT_IMG="${2:?usage: build-firecracker-rootfs.sh <oci-image-tag> <output-rootfs.ext4> [size-mb]}"
SIZE_MB="${3:-2048}"

if [[ "$(uname -s)" != "Linux" ]]; then
  echo "error: build-firecracker-rootfs.sh requires a Linux host with mkfs.ext4" >&2
  exit 1
fi

WORK_DIR="$(mktemp -d)"
cleanup() {
  if [[ -n "${CONTAINER_ID:-}" ]]; then
    podman rm -f "${CONTAINER_ID}" >/dev/null 2>&1 || true
  fi
  rm -rf "${WORK_DIR}"
}
trap cleanup EXIT

ROOTFS_DIR="${WORK_DIR}/rootfs"
mkdir -p "${ROOTFS_DIR}"

CONTAINER_ID="$(podman create "${IMAGE_TAG}" /bin/true)"
podman export "${CONTAINER_ID}" | tar -C "${ROOTFS_DIR}" -xf -

cat > "${ROOTFS_DIR}/sbin/dsh-init" <<'EOF'
#!/bin/sh
set -eu
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev
mkdir -p /dev/pts /run/dsh-cloud /home/harness /workspace/default
mount -t devpts devpts /dev/pts
mount -t tmpfs tmpfs /run
mkdir -p /run/dsh-cloud
if [ -b /dev/vdb ]; then
  mount -t ext4 -o noatime /dev/vdb /home/harness
fi
if [ -b /dev/vdc ]; then
  mount -t ext4 -o noatime /dev/vdc /workspace
fi
mkdir -p /workspace/default
chown 1000:1000 /home/harness /workspace /workspace/default /run/dsh-cloud
# Phase 2: guest agent reads per-boot secret & env over virtio-vsock control channel,
# forwards vsock:3080 <-> 127.0.0.1:3080, and execs /usr/local/bin/dsh-cloud-entrypoint as uid 1000.
exec su -s /bin/bash harness -c "/usr/local/bin/dsh-cloud-entrypoint"
EOF
chmod 0755 "${ROOTFS_DIR}/sbin/dsh-init"

truncate -s "${SIZE_MB}M" "${OUTPUT_IMG}"
mkfs.ext4 -d "${ROOTFS_DIR}" -F "${OUTPUT_IMG}"
echo "Built Firecracker ext4 rootfs: ${OUTPUT_IMG} (${SIZE_MB} MiB)"

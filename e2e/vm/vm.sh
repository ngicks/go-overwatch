#!/usr/bin/env bash
# e2e/vm — KVM test-fixture VM for privileged/real-filesystem verification
# (M0 spikes, later the e2e suite). Ubuntu cloud image + cloud-init NoCloud.
#
# Usage:
#   ./vm.sh up          boot the VM (creates qcow2 overlay + seed on first run)
#   ./vm.sh ssh [CMD]   ssh into the VM (interactive or run CMD)
#   ./vm.sh scp SRC...  copy files into the VM home dir
#   ./vm.sh provision   install fs tooling + create ext4/XFS/ZFS mounts
#   ./vm.sh status      show VM state
#   ./vm.sh down        shut the VM down
#   ./vm.sh destroy     down + delete overlay (next `up` is a pristine boot)
#
# Config (env):
#   BASE_IMAGE  base cloud image, read-only qcow2 backing file
#               (default: ~/blobs/os-image/ubuntu-24.04-server-cloudimg-amd64.img)
#   SSH_PORT    host port forwarded to guest :22   (default 2222)
#   SEED_PORT   host port serving the NoCloud seed (default 8923)
#   VM_MEM      guest memory in MiB                (default 4096)
#   VM_CPUS     guest vCPUs                        (default 4)
#
# Notes:
# - The base image is never written; all guest writes go to run/disk.qcow2.
# - The NoCloud seed is served over HTTP (slirp host = 10.0.2.2) because
#   qemu's vvfat driver delivered corrupted (all-NUL) file contents here.
# - Sandbox quirk: slirp UDP DNS forwarding is broken in the restricted
#   environment; `up` injects host-resolved /etc/hosts entries for the apt
#   mirrors so `provision` works. TCP egress through slirp is fine.
set -eu
cd "$(dirname "$0")"

BASE_IMAGE=${BASE_IMAGE:-"$HOME/blobs/os-image/ubuntu-24.04-server-cloudimg-amd64.img"}
SSH_PORT=${SSH_PORT:-2222}
SEED_PORT=${SEED_PORT:-8923}
VM_MEM=${VM_MEM:-4096}
VM_CPUS=${VM_CPUS:-4}

RUN=run
DISK=$RUN/disk.qcow2
KEY=$RUN/id_ed25519
SSH_OPTS=(-i "$KEY" -p "$SSH_PORT" -o StrictHostKeyChecking=no
          -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR)

vm_pid() { [ -f $RUN/vm.pid ] && cat $RUN/vm.pid 2>/dev/null || true; }
vm_alive() { local p; p=$(vm_pid); [ -n "$p" ] && [ -d "/proc/$p" ]; }
do_ssh() { ssh "${SSH_OPTS[@]}" ubuntu@127.0.0.1 "$@"; }

cmd_up() {
  vm_alive && { echo "already running (pid $(vm_pid))"; return 0; }
  [ -r "$BASE_IMAGE" ] || { echo "base image not found: $BASE_IMAGE" >&2; exit 1; }
  mkdir -p $RUN/seed

  [ -f "$KEY" ] || ssh-keygen -t ed25519 -N '' -f "$KEY" -q
  printf 'instance-id: overwatch-e2e-vm\nlocal-hostname: overwatch-vm\n' > $RUN/seed/meta-data
  cat > $RUN/seed/user-data <<EOF
#cloud-config
users:
  - name: ubuntu
    shell: /bin/bash
    sudo: ALL=(ALL) NOPASSWD:ALL
    lock_passwd: false
    ssh_authorized_keys:
      - $(cat "$KEY.pub")
EOF

  [ -f $DISK ] || qemu-img create -q -f qcow2 -b "$BASE_IMAGE" -F qcow2 $DISK 32G

  if ! curl -sf "http://127.0.0.1:$SEED_PORT/meta-data" >/dev/null; then
    (cd $RUN/seed && nohup python3 -m http.server "$SEED_PORT" --bind 127.0.0.1 \
      >/dev/null 2>&1 & echo $! > ../seed-server.pid)
  fi

  qemu-system-x86_64 \
    -accel kvm -cpu host -smp "$VM_CPUS" -m "$VM_MEM" \
    -display none -daemonize -pidfile $RUN/vm.pid \
    -serial file:$RUN/serial.log \
    -qmp unix:$RUN/qmp.sock,server,nowait \
    -smbios "type=1,serial=ds=nocloud;s=http://10.0.2.2:$SEED_PORT/" \
    -drive id=os,file=$DISK,if=none \
    -device virtio-blk-pci,drive=os,bootindex=0 \
    -netdev "user,id=n0,hostfwd=tcp:127.0.0.1:$SSH_PORT-:22" \
    -device virtio-net-pci,netdev=n0

  echo "waiting for ssh (cloud-init first boot takes ~40s) ..."
  for _ in $(seq 1 60); do
    do_ssh -o ConnectTimeout=3 true 2>/dev/null && break
    sleep 5
  done
  do_ssh true || { echo "ssh did not come up; see $RUN/serial.log" >&2; exit 1; }

  # Work around broken slirp DNS: pin apt mirrors with host-resolved IPs.
  python3 - <<'PY' | do_ssh 'sudo tee -a /etc/hosts >/dev/null'
import socket
for h in ("archive.ubuntu.com", "security.ubuntu.com"):
    print(socket.gethostbyname(h), h)
PY
  echo "up: ssh -i $KEY -p $SSH_PORT ubuntu@127.0.0.1"
}

cmd_provision() {
  do_ssh 'sudo DEBIAN_FRONTEND=noninteractive apt-get -qq update &&
          sudo DEBIAN_FRONTEND=noninteractive apt-get -qq install -y \
            xfsprogs zfsutils-linux "linux-modules-extra-$(uname -r)"' \
    > /dev/null
  do_ssh 'sudo bash -s' < guest-fs-setup.sh
}

cmd_status() {
  if vm_alive; then
    echo "running (pid $(vm_pid), ssh port $SSH_PORT)"
    do_ssh -o ConnectTimeout=3 'uname -r; df -hT /mnt/ext4 /mnt/xfs /mnt/zfs 2>/dev/null' 2>/dev/null || echo "(ssh not reachable)"
  else
    echo "not running"
  fi
}

cmd_down() {
  if vm_alive; then
    do_ssh 'sudo poweroff' 2>/dev/null || true
    for _ in $(seq 1 20); do vm_alive || break; sleep 1; done
    vm_alive && kill "$(vm_pid)"
  fi
  [ -f $RUN/seed-server.pid ] && kill "$(cat $RUN/seed-server.pid)" 2>/dev/null || true
  rm -f $RUN/vm.pid $RUN/seed-server.pid $RUN/qmp.sock
  echo "down"
}

case "${1:-}" in
  up) cmd_up ;;
  ssh) shift; do_ssh "$@" ;;
  scp) shift; scp -i "$KEY" -P "$SSH_PORT" -o StrictHostKeyChecking=no \
         -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR "$@" ubuntu@127.0.0.1: ;;
  provision) cmd_provision ;;
  status) cmd_status ;;
  down) cmd_down ;;
  destroy) cmd_down; rm -rf $RUN; echo "destroyed" ;;
  *) sed -n '2,16p' "$0"; exit 1 ;;
esac

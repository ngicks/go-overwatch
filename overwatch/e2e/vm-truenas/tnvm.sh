#!/usr/bin/env bash
# e2e/vm-truenas — boot the TrueNAS SCALE installer ISO under qemu/KVM and drop
# into the live-environment root shell, for privileged fanotify / real-OpenZFS
# verification the host sandbox cannot do.
#
# Why a separate harness from e2e/vm (Ubuntu cloud image): TrueNAS ships an
# *installer* ISO (Debian live, no cloud-init, no sshd in the live env). We boot
# the live kernel directly on a serial console and drive the installer's
# "Shell" menu item. The live kernel + OpenZFS module are identical to an
# installed system, so a file-backed/disk zpool here reproduces TrueNAS's exact
# fanotify behaviour without a full install.
#
# Usage:
#   ./tnvm.sh up                 boot ISO -> live root shell (~30s)
#   ./tnvm.sh sh "<cmd>" [secs]  run a command in the guest, print its output
#   ./tnvm.sh push FILE...       copy files into the guest /tmp (via http)
#   ./tnvm.sh zpool [pool dev mnt] create a test zpool+dataset (def: tank /dev/vda /mnt/zfs)
#   ./tnvm.sh key RAW:\x1b[B      send a raw key sequence to the console
#   ./tnvm.sh console            tail the serial console log
#   ./tnvm.sh down               power off + stop helpers
#   ./tnvm.sh destroy            down + delete the run/ overlay (pristine next up)
#
# Config (env):
#   BASE_ISO   installer ISO (default ~/blobs/os-image/TrueNAS-SCALE-25.10.4.iso)
#   HTTP_PORT  host port serving run/ to the guest as 10.0.2.2 (default 8088)
#   VM_MEM     guest MiB (default 8192)   VM_CPUS  vCPUs (default 4)
#   DISK_SIZE  target disk (default 20G; used by `zpool` and any install)
#
# Prereqs: /dev/kvm, qemu-system-x86_64, python3, and an ISO extractor
# (7z / 7za / bsdtar) to pull the live kernel+initrd out of the ISO.
set -eu
# Resolve the script's own directory (symlinks included) and anchor ALL paths
# to it. Everything the harness writes lives under $DIR/run/ (gitignored); using
# relative paths would let pid files, sockets, logs, the extracted kernel/initrd
# and the disk overlay leak out of the gitignored dir when run from another cwd.
DIR=$(cd "$(dirname "$0")" && pwd -P)

BASE_ISO=${BASE_ISO:-"$HOME/blobs/os-image/TrueNAS-SCALE-25.10.4.iso"}
HTTP_PORT=${HTTP_PORT:-8088}
VM_MEM=${VM_MEM:-8192}
VM_CPUS=${VM_CPUS:-4}
DISK_SIZE=${DISK_SIZE:-20G}

RUN=$DIR/run
DISK=$RUN/disk.qcow2
LOG=$RUN/console.log

vm_pid()   { [ -f $RUN/vm.pid ] && cat $RUN/vm.pid 2>/dev/null || true; }
vm_alive() { local p; p=$(vm_pid); [ -n "$p" ] && [ -d "/proc/$p" ]; }
say()      { printf '%s\n' "$*" >&2; }

# strip ANSI/control noise from captured console output
clean() { tr -d '\000' | sed -E 's/\x1b\[[0-9;?]*[a-zA-Z]//g; s/\x1b[()][AB0]//g; s/\x1b[=>]//g; s/\r//g'; }

# wait until PATTERN appears in the console log (or timeout secs)
wait_for() {
  local pat=$1 secs=${2:-60} i=0
  while [ "$i" -lt "$((secs * 2))" ]; do
    if tr -d '\000' < $LOG 2>/dev/null | grep -qF "$pat"; then return 0; fi
    sleep 0.5; i=$((i + 1))
  done
  return 1
}

# send a control line to the console bridge FIFO
send() { printf '%s\n' "$1" > $RUN/ctl; }

extract_boot() {
  [ -f $RUN/vmlinuz ] && [ -f $RUN/initrd.img ] && return 0
  say "extracting live kernel/initrd from $BASE_ISO ..."
  if command -v 7z >/dev/null;      then 7z   x -y -o"$RUN" "$BASE_ISO" vmlinuz initrd.img >/dev/null
  elif command -v 7za >/dev/null;   then 7za  x -y -o"$RUN" "$BASE_ISO" vmlinuz initrd.img >/dev/null
  elif command -v bsdtar >/dev/null; then bsdtar -x -f "$BASE_ISO" -C "$RUN" vmlinuz initrd.img
  else say "ERROR: need 7z, 7za, or bsdtar to extract the ISO"; exit 1; fi
  [ -f $RUN/vmlinuz ] && [ -f $RUN/initrd.img ]
}

start_helpers() {
  if ! curl -sf "http://127.0.0.1:$HTTP_PORT/" >/dev/null 2>&1; then
    nohup python3 "$DIR/httpd.py" "$RUN" "$HTTP_PORT" >/dev/null 2>&1 &
    echo $! > "$RUN/httpd.pid"
  fi
  if [ ! -f "$RUN/con.pid" ] || ! [ -d "/proc/$(cat "$RUN/con.pid" 2>/dev/null)" ]; then
    nohup python3 "$DIR/con.py" "$RUN" >/dev/null 2>&1 &
    echo $! > "$RUN/con.pid"
  fi
}

cmd_up() {
  vm_alive && { say "already running (pid $(vm_pid))"; return 0; }
  [ -r "$BASE_ISO" ] || { say "base ISO not found: $BASE_ISO"; exit 1; }
  [ -w /dev/kvm ]    || { say "/dev/kvm not writable"; exit 1; }
  mkdir -p $RUN
  : > $LOG
  extract_boot
  [ -f $DISK ] || qemu-img create -q -f qcow2 $DISK "$DISK_SIZE"

  qemu-system-x86_64 \
    -accel kvm -cpu host -smp "$VM_CPUS" -m "$VM_MEM" \
    -display none -daemonize -pidfile $RUN/vm.pid \
    -chardev socket,id=con,path=$RUN/console.sock,server=on,wait=off \
    -serial chardev:con \
    -qmp unix:$RUN/qmp.sock,server,nowait \
    -kernel $RUN/vmlinuz -initrd $RUN/initrd.img \
    -append "boot=live toram=filesystem.squashfs console=ttyS0,115200n8" \
    -drive id=cd,file="$BASE_ISO",if=none,media=cdrom,readonly=on \
    -device ide-cd,drive=cd \
    -drive id=os,file=$DISK,if=none \
    -device virtio-blk-pci,drive=os \
    -netdev user,id=n0 -device virtio-net-pci,netdev=n0

  start_helpers
  say "booting (live squashfs to RAM) ..."
  wait_for "Console Setup" 90 || { say "installer menu never appeared; see $LOG"; exit 1; }
  # main menu: item 1 Install/Upgrade (highlighted) -> Down -> item 2 Shell -> Enter
  send 'RAW:\x1b[B'; sleep 1; send 'RAW:\r'
  wait_for "root@truenas-installer" 30 || { say "shell prompt never appeared; see $LOG"; exit 1; }
  say "up: live root shell ready. Try: ./tnvm.sh sh 'zfs version'"
}

cmd_sh() {
  vm_alive || { say "not running"; exit 1; }
  local cmd=$1 secs=${2:-3} before
  before=$(wc -c < $LOG 2>/dev/null || echo 0)
  send "$cmd"
  sleep "$secs"
  tail -c +"$((before + 1))" $LOG 2>/dev/null | clean
}

cmd_push() {
  vm_alive || { say "not running"; exit 1; }
  local names=""
  for f in "$@"; do
    cp -f "$f" "$RUN/$(basename "$f")"
    names="$names $(basename "$f")"
  done
  for n in $names; do
    cmd_sh "curl -s -o /tmp/$n http://10.0.2.2:$HTTP_PORT/$n && chmod +x /tmp/$n && echo pushed:/tmp/$n" 6
  done
}

cmd_zpool() {
  local pool=${1:-tank} dev=${2:-/dev/vda} mnt=${3:-/mnt/zfs}
  cmd_sh "zpool destroy $pool 2>/dev/null; zpool create -f -m /mnt/$pool $pool $dev && \
          zfs create -o mountpoint=$mnt $pool/data && chmod 777 $mnt && \
          echo POOL_OK && zfs list -o name,mountpoint" 8
}

cmd_down() {
  if vm_alive; then
    send 'RAW:\x1b[B'  # nudge out of any menu, best effort
    cmd_sh "poweroff" 1 >/dev/null 2>&1 || true
    for _ in $(seq 1 20); do vm_alive || break; sleep 1; done
    vm_alive && kill "$(vm_pid)" 2>/dev/null || true
  fi
  for p in con.pid httpd.pid; do
    [ -f "$RUN/$p" ] && kill "$(cat "$RUN/$p")" 2>/dev/null || true
  done
  rm -f $RUN/vm.pid $RUN/con.pid $RUN/httpd.pid $RUN/qmp.sock $RUN/console.sock $RUN/ctl
  say "down"
}

case "${1:-}" in
  up)      cmd_up ;;
  sh)      shift; cmd_sh "$@" ;;
  push)    shift; cmd_push "$@" ;;
  zpool)   shift; cmd_zpool "$@" ;;
  key)     shift; send "$1" ;;
  console) tail -f $LOG | clean ;;
  status)  vm_alive && say "running (pid $(vm_pid))" || say "not running" ;;
  down)    cmd_down ;;
  destroy) cmd_down; rm -rf $RUN; say "destroyed" ;;
  *)       sed -n '14,33p' "$0"; exit 1 ;;
esac

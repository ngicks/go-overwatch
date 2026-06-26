#!/usr/bin/env bash
# Runs INSIDE the guest (as root, via `vm.sh provision`). Creates the three
# target filesystems the overwatch verification matrix needs:
#   /mnt/ext4  - loopback ext4
#   /mnt/xfs   - loopback XFS
#   /mnt/zfs   - file-backed ZFS pool (dataset spikepool/data)
set -eu

mkdir -p /srv/fsimg /mnt/ext4 /mnt/xfs

if ! mountpoint -q /mnt/ext4; then
  [ -f /srv/fsimg/ext4.img ] || truncate -s 6G /srv/fsimg/ext4.img
  mkfs.ext4 -q -F /srv/fsimg/ext4.img
  mount -o loop /srv/fsimg/ext4.img /mnt/ext4
fi

if ! mountpoint -q /mnt/xfs; then
  [ -f /srv/fsimg/xfs.img ] || truncate -s 6G /srv/fsimg/xfs.img
  mkfs.xfs -q -f /srv/fsimg/xfs.img
  mount -o loop /srv/fsimg/xfs.img /mnt/xfs
fi

if ! zpool list spikepool >/dev/null 2>&1; then
  modprobe zfs
  [ -f /srv/fsimg/zfs.img ] || truncate -s 6G /srv/fsimg/zfs.img
  zpool create -f spikepool "$(realpath /srv/fsimg/zfs.img)"
  zfs create -o mountpoint=/mnt/zfs spikepool/data
fi

chmod 777 /mnt/ext4 /mnt/xfs /mnt/zfs
df -hT /mnt/ext4 /mnt/xfs /mnt/zfs
echo FS_SETUP_OK

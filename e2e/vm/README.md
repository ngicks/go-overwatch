# e2e/vm — KVM verification VM

Test fixture: boots an Ubuntu 24.04 cloud image under qemu/KVM and prepares
real ext4 / XFS / ZFS filesystems inside it, for the privileged verification
the host sandbox cannot do (fanotify `FAN_MARK_FILESYSTEM` needs
`CAP_SYS_ADMIN`; mkfs/mount/zpool need a real kernel to itself).

## Prerequisites

- `/dev/kvm` available, `qemu-system-x86_64` on PATH.
- Base image in the read-only image store (download it yourself; the store is
  not writable from the sandbox):

  ```
  ~/blobs/os-image/ubuntu-24.04-server-cloudimg-amd64.img
  # from https://cloud-images.ubuntu.com/releases/noble/release/ubuntu-24.04-server-cloudimg-amd64.img
  # verify against .../SHA256SUMS
  ```

  A *cloud image* (pre-installed qcow2 + cloud-init), not an installer ISO —
  it boots straight to an ssh-able system in ~40 s with no install step.
  Override with `BASE_IMAGE=...` to test another distro/kernel.

## Usage

```sh
./vm.sh up          # boot; first boot ~40s (cloud-init)
./vm.sh provision   # apt install fs tooling; create /mnt/{ext4,xfs,zfs}
./vm.sh ssh         # interactive shell (or: ./vm.sh ssh 'uname -r')
./vm.sh scp FILE    # copy into guest $HOME
./vm.sh down        # poweroff
./vm.sh destroy     # poweroff + delete overlay -> next up is pristine
```

All guest writes land in the qcow2 overlay `run/disk.qcow2` (gitignored);
the base image is opened read-only as its backing file.

## Typical spike run

```sh
(cd ../../spike/getdents && CGO_ENABLED=0 go build -o /tmp/spike-getdents .)
./vm.sh scp /tmp/spike-getdents
./vm.sh ssh 'sudo SPIKE_SCRATCH=/mnt/xfs/scratch ./spike-getdents'
```

## Environment quirks (this sandbox)

- The NoCloud seed is served over HTTP (`10.0.2.2:8923`) instead of a vvfat
  seed disk: qemu 11's vvfat delivered all-NUL file contents to the guest.
- slirp UDP DNS forwarding is broken here; `vm.sh up` pins host-resolved
  `/etc/hosts` entries for the apt mirrors. Guest TCP egress works.

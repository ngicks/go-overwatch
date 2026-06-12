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

## Running the privileged e2e suite (e2e/overwatch)

Build the test binary and the CLI **statically** — the suite links grpc/proto
code whose default build is dynamic, and the guest may not have the host's
libc/ELF interpreter (a dynamic binary fails with a misleading
`sudo: unable to execute ...: No such file or directory`):

```sh
# from the repo root
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o e2e/vm/run/e2e-overwatch.test ./e2e/overwatch
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o e2e/vm/run/overwatch ./cmd/overwatch
cd e2e/vm
./vm.sh scp run/e2e-overwatch.test run/overwatch
./vm.sh ssh -- 'sudo OVERWATCH_E2E=1 OVERWATCH_BINARY=$HOME/overwatch \
    ./e2e-overwatch.test -test.v -test.timeout 15m'
```

Notes:

- `OVERWATCH_E2E_ROOTS` defaults to `/mnt/ext4,/mnt/xfs,/mnt/zfs` (what
  `provision` creates). Missing roots are skipped with a log line.
- `OVERWATCH_E2E_BIGDIR_ENTRIES` (default 100000) shrinks the big-directory
  scan-coverage test for quick iterations, e.g. `=5000`.
- `OVERWATCH_BINARY` enables the CLI jsonl smoke tests; omit to skip them.
- TestOverflow temporarily lowers `/proc/sys/fs/fanotify/max_queued_events`
  (restored via t.Cleanup) to force `FAN_Q_OVERFLOW` deterministically — this
  is why the suite wants real root, not just CAP_SYS_ADMIN.
- Full suite wall-clock: ~1.5 min (dominated by the 100k-entry dir creation).

## Environment quirks (this sandbox)

- The NoCloud seed is served over HTTP (`10.0.2.2:8923`) instead of a vvfat
  seed disk: qemu 11's vvfat delivered all-NUL file contents to the guest.
- slirp UDP DNS forwarding is broken here; `vm.sh up` pins host-resolved
  `/etc/hosts` entries for the apt mirrors. Guest TCP egress works.

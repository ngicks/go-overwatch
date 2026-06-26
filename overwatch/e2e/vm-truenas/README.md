# e2e/vm-truenas — TrueNAS SCALE verification VM

Boots the **TrueNAS SCALE installer ISO** under qemu/KVM and drops into the
live-environment **root shell**, for privileged fanotify / real-OpenZFS
verification the host sandbox cannot do (`FAN_MARK_FILESYSTEM` needs
`CAP_SYS_ADMIN`; `zpool` needs a real kernel with the ZFS module).

This is the sibling of [`e2e/vm`](../vm), which uses an Ubuntu cloud image.
TrueNAS ships an *installer* ISO (Debian live, no cloud-init, **no sshd** in the
live env), so this harness boots the live kernel directly on a **serial console**
and drives the installer's **"Shell"** menu item. The live kernel + OpenZFS
module are identical to an installed system, so a zpool created here reproduces
TrueNAS's exact fanotify behaviour **without a full disk install**.

It was built to investigate "`overwatch watch` reports no events on TrueNAS".
The conclusion: `FAN_REPORT_DFID_NAME` works fine on ZFS 2.3.x — the real bug
was a read-loop deadline in `internal/fanotify/listener.go` that killed the
event pump after the first idle gap. See `spike/fanotify-matrix` for the probe
that produced the per-filesystem record matrix.

## Prerequisites

- `/dev/kvm` writable, `qemu-system-x86_64` on PATH, `python3`, and an ISO
  extractor (`7z`, `7za`, or `bsdtar`) to pull the live kernel+initrd.
- The installer ISO in the image store (download it yourself; not committed):

  ```
  ~/blobs/os-image/TrueNAS-SCALE-25.10.4.iso
  # https://www.truenas.com/download-truenas-community-edition/
  # verify against the published .sha256
  ```

  Override with `BASE_ISO=/path/to/TrueNAS-SCALE-XX.iso`.

All guest writes / extracted boot files / logs land in `run/` (gitignored).

## Usage

```sh
./tnvm.sh up                  # boot ISO -> live root shell (~30s)
./tnvm.sh sh "zfs version"    # run a command in the guest, print its output
./tnvm.sh sh "lsblk -dn -o NAME,SIZE"
./tnvm.sh zpool               # create test pool 'tank' on /dev/vda, dataset -> /mnt/zfs
./tnvm.sh push /path/to/bin   # copy a host file into the guest /tmp (chmod +x)
./tnvm.sh console             # follow the serial console (Ctrl-C to detach)
./tnvm.sh down                # power off + stop helpers
./tnvm.sh destroy             # down + delete run/ (next up is pristine)
```

`sh` captures the console output produced in the few seconds after the command;
pass a longer window as the 2nd arg for slow commands, e.g.
`./tnvm.sh sh "long-thing" 30`. For long-running jobs, redirect to a file in the
guest and poll it: `./tnvm.sh sh 'job > /tmp/out 2>&1 &'` then
`./tnvm.sh sh 'tail /tmp/out'`.

## Run the fanotify record-matrix probe on real ZFS

```sh
# build the probe (its own nested module) statically, then push + run
(cd ../../spike/fanotify-matrix && CGO_ENABLED=0 go build -o /tmp/fanotify-matrix .)
./tnvm.sh up
./tnvm.sh zpool
./tnvm.sh push /tmp/fanotify-matrix
for m in dfid_name fid dfid_name_target; do
  ./tnvm.sh sh "/tmp/fanotify-matrix $m /mnt/zfs" 8
done
```

## Reproduce the read-loop bug / run the e2e suite against ZFS

```sh
# from the repo root: build static (grpc/proto default to dynamic linking)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /tmp/overwatch ./cmd/overwatch
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o /tmp/e2e.test ./e2e/overwatch
cd e2e/vm-truenas
./tnvm.sh up && ./tnvm.sh zpool
./tnvm.sh push /tmp/overwatch /tmp/e2e.test

# the read-loop bug: idle, then touch -> with the fix you get events
# (the live env has no pkill; use the job's PID, and a quote-free grep pattern)
./tnvm.sh sh 'rm -f /tmp/ow.out; /tmp/overwatch watch --root /mnt/zfs >/tmp/ow.out 2>&1 & OW=$!;
              sleep 1; touch /mnt/zfs/a /mnt/zfs/b; sleep 0.5; kill $OW;
              echo events=$(grep -c EVENT_KIND /tmp/ow.out)' 6

# full e2e suite on real ZFS (we are already root in the live env)
./tnvm.sh sh 'OVERWATCH_E2E=1 OVERWATCH_BINARY=/tmp/overwatch \
    OVERWATCH_E2E_ROOTS=/mnt/zfs OVERWATCH_E2E_BIGDIR_ENTRIES=5000 \
    /tmp/e2e.test -test.v -test.timeout 10m > /tmp/e2e.log 2>&1 &'
./tnvm.sh sh 'grep -cE FAIL /tmp/e2e.log; tail -1 /tmp/e2e.log' 5
```

## How it works / sandbox notes

- **Direct kernel boot.** `up` extracts `/vmlinuz` + `/initrd.img` from the ISO
  and boots them with `-append "boot=live toram=filesystem.squashfs
  console=ttyS0,115200n8"`, attaching the ISO as a cdrom so live-boot finds the
  squashfs. This forces the serial console deterministically; driving the ISO's
  GRUB over serial was unreliable (it defaults to the VGA entry).
- **Console bridge.** `con.py` is the single client of qemu's `-serial` unix
  socket: it logs everything to `run/console.log` and sends keystrokes written
  to the `run/ctl` FIFO. `up` navigates the menu with Down+Enter to reach Shell.
- **No sshd in the live env**, so file transfer is guest→host: `httpd.py` serves
  `run/` and the guest `curl`s `http://10.0.2.2:<port>/...` over slirp.
- **Disks:** `/dev/vda` is the blank target disk (`DISK_SIZE`); `zpool` builds a
  pool on it. The ISO is `/dev/sr0`.
- For a *full* installed TrueNAS instead of the live shell, the installer also
  exposes a JSON-RPC `install` API (nginx `:80` → `/ws`); see
  `github.com/truenas/truenas-installer`. Not needed for fanotify testing.

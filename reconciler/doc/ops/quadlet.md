# Running overwatch-reconciler with Podman Quadlet

[Quadlet](https://docs.podman.io/en/latest/markdown/podman-systemd.unit.5.html)
runs Podman containers as systemd services. This deploys the reconciler **and**
its PostgreSQL state store as containers, while the `overwatch` daemon keeps
running on the host (it needs `CAP_SYS_ADMIN` + fanotify on the real
filesystem). The reconciler reaches the daemon through the host's Unix socket,
bind-mounted into the container.

Files in [`quadlet/`](./quadlet/):

| File | Generates | Role |
|---|---|---|
| `overwatch.network` | `overwatch-network.service` | private bridge for reconciler ↔ DB |
| `overwatch-postgres.volume` | `overwatch-postgres-volume.service` | PostgreSQL data |
| `overwatch-postgres.container` | `overwatch-postgres.service` | the state-store DB |
| `overwatch-reconciler.build` | `overwatch-reconciler-build.service` | builds the image from [`../../Containerfile`](../../Containerfile) |
| `overwatch-reconciler.container` | `overwatch-reconciler.service` | the reconciler |

These are **rootful** system units (Podman maps container root to host root, so
the container can read the daemon's `0660` socket). For rootless, see
[Rootless](#rootless) below.

---

## 1. Secrets

The DB password and the reconciler's DSN come from Podman secrets, never inline:

```sh
printf 'CHANGEME' | sudo podman secret create overwatch-pg-password -

printf 'postgres://overwatch:CHANGEME@overwatch-postgres:5432/overwatch?sslmode=disable' \
  | sudo podman secret create overwatch-reconciler-dsn -
```

The DSN host `overwatch-postgres` is the DB container's name on the shared
network. Keep the password in both secrets in sync.

## 2. Source checkout (for the build unit)

`overwatch-reconciler.build` builds the image from the repo. Clone it where the
unit's `SetWorkingDirectory` points (edit the path to taste):

```sh
sudo git clone https://github.com/ngicks/go-overwatch /opt/src/go-overwatch
```

The Containerfile builds from the repo root because the reconciler module
depends on `../overwatch` via a `replace` directive. If you'd rather pre-build
and push, drop the `.build` unit and set
`Image=registry.example.com/overwatch-reconciler:TAG` in the `.container`.

## 3. Install and start

```sh
sudo cp quadlet/* /etc/containers/systemd/
sudo systemctl daemon-reload
# Starting the reconciler pulls in the network, volume, build, and DB via
# the dependencies declared in the units.
sudo systemctl start overwatch-reconciler.service

systemctl status overwatch-postgres.service overwatch-reconciler.service
```

Quadlet regenerates the service units from `/etc/containers/systemd/` on every
`daemon-reload`; edit the `.container`/`.network`/`.volume` files, never the
generated `.service` units.

---

## Host socket access

The daemon creates `/run/overwatch/<instance>/` at mode `0750` (group
`overwatch`) with the socket at `0660`. The `.container` bind-mounts it
read-only with `:ro,z`:

```ini
Volume=/run/overwatch/default:/run/overwatch/default:ro,z
```

`z` (shared SELinux relabel) is correct here; `Z` (private) would relabel the
directory so the host daemon could no longer access its own socket. Change
`default` in both the mount and `Exec=run --instance default` to match your
daemon's instance name.

## Rootless

For a rootless deployment (units in `~/.config/containers/systemd/`,
`systemctl --user`), the container UID is mapped and will not read a
root-owned `0660` socket. Either run the daemon as the same user, or add the
host `overwatch` group's GID into the container and ensure the socket is group-
readable:

```ini
# in overwatch-reconciler.container, [Container]
GroupAdd=keep-groups
```

and run the reconciler's host user inside the `overwatch` group. Validate with
`podman exec overwatch-reconciler ls -l /run/overwatch/default/`.

---

## Notes

- **Ordering / readiness.** `overwatch-reconciler.service` is ordered after
  `overwatch-postgres.service` and the host `overwatch.service`. PostgreSQL
  carries a `pg_isready` healthcheck; until the DB accepts connections the
  reconciler exits and `Restart=on-failure` retries.
- **Restart safety.** On reconnect the reconciler receives `STREAM_START` and
  re-scans every root — no state is lost across restarts of either side.
- **Schema.** `pg.Open` applies the embedded schema on startup, so the DB needs
  no manual migration step.

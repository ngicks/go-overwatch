# Running overwatch-reconciler under systemd (binary)

This deploys the `overwatch-reconciler` binary as a plain systemd service
alongside an `overwatch` daemon running on the same host. For a containerized
deployment (reconciler + PostgreSQL as Podman Quadlets) see
[quadlet.md](./quadlet.md).

The reconciler is a **consumer**: it needs no elevated privileges. It needs only
(1) read access to the daemon's Unix socket and (2) network access to
PostgreSQL. Unlike the daemon, a restart is always safe — the reconciler
re-`Scan`s on the `STREAM_START` gap marker and rebuilds state.

---

## 1. Service account and socket access

```sh
# A dedicated, unprivileged account for the reconciler.
sudo useradd --system --no-create-home --shell /usr/sbin/nologin overwatch-reconciler

# Grant it read access to the daemon's socket directory. The daemon creates
# /run/overwatch/<instance>/ at mode 0750 owned by the `overwatch` group, so
# group membership is enough — no broadened permissions on the socket.
sudo usermod -aG overwatch overwatch-reconciler
```

The unit declares `SupplementaryGroups=overwatch` so the process picks up that
group at start.

## 2. PostgreSQL DSN (secret)

Keep the DSN out of the unit and out of any world-readable config:

```sh
sudo install -d -m 0750 -o root -g overwatch-reconciler /etc/overwatch-reconciler
sudo tee /etc/overwatch-reconciler/env >/dev/null <<'EOF'
OVERWATCH_RECONCILER_POSTGRES_DSN=postgres://overwatch:CHANGEME@127.0.0.1:5432/overwatch?sslmode=disable
EOF
sudo chmod 0640 /etc/overwatch-reconciler/env
sudo chown root:overwatch-reconciler /etc/overwatch-reconciler/env
```

`OVERWATCH_RECONCILER_POSTGRES_DSN` overrides `postgres_dsn` from the config
file (precedence is `defaults < file < env < flags`).

## 3. Config file (non-secret settings)

```sh
sudo tee /etc/overwatch-reconciler/config.json >/dev/null <<'EOF'
{
  "instance": "default",
  "roots": []
}
EOF
```

`instance` selects which daemon socket to dial
(`/run/overwatch/<instance>/<instance>.sock`); set `socket` instead for an
explicit path. Leave `roots` empty to discover the watched roots from the
daemon's `Status`. See [`config.go`](../../config.go) for the full schema.

## 4. Install the unit

```sh
sudo install -m 0755 overwatch-reconciler /usr/local/bin/overwatch-reconciler
sudo cp overwatch-reconciler.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now overwatch-reconciler
sudo systemctl status overwatch-reconciler
```

---

## PostgreSQL ordering

If PostgreSQL runs on the **same host** under systemd, add a local DB ordering
to the unit (drop-in is cleanest):

```sh
sudo systemctl edit overwatch-reconciler
```

```ini
[Unit]
After=postgresql.service
Wants=postgresql.service
```

For a **remote** DB the shipped `After=network-online.target` is enough; the DB
not yet being reachable simply makes the first run fail and `Restart=on-failure`
retries.

---

## Notes

- **No `sd_notify`.** The unit uses `Type=simple`; the process is "ready" as
  soon as it forks.
- **Restart is safe.** On reconnect the reconciler receives `STREAM_START` and
  re-scans every root, so missed events during downtime are recovered.
- **Hardening.** The unit drops all capabilities and restricts address families
  to `AF_UNIX` + `AF_INET`/`AF_INET6`. Adjust `RestrictAddressFamilies` if your
  DSN uses a Unix socket to a local PostgreSQL (`AF_UNIX` already covers it).

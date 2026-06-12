# Running overwatch under systemd

`overwatch` does not implement the systemd `sd_notify` protocol, so the unit
uses `Type=simple`.  The process is considered ready as soon as it is forked.
In practice the gRPC socket becomes available within milliseconds of start.

On restart, the server emits a `STREAM_START` gap marker to all subscribers.
**Clients must call `Scan` on all watched roots after reconnecting.**

---

## Variant A — root (simple, lowest friction)

```ini
# /etc/systemd/system/overwatch.service
[Unit]
Description=overwatch filesystem watcher daemon
Documentation=https://github.com/ngicks/go-overwatch
After=local-fs.target

[Service]
Type=simple
ExecStart=/usr/local/bin/overwatch server serve --config /etc/overwatch/config.json
Restart=on-failure
RestartSec=5s

# Runtime directory — the daemon creates /run/overwatch/<instance>/ itself
# at mode 0750 on startup.  RuntimeDirectory= ensures it is cleaned up
# on service stop.
RuntimeDirectory=overwatch
RuntimeDirectoryMode=0755

[Install]
WantedBy=multi-user.target
```

---

## Variant B — non-root user with ambient capabilities (hardened)

Running as a dedicated non-root user reduces the blast radius of any
vulnerability.  `AmbientCapabilities` grants `CAP_SYS_ADMIN` to the process
without file capabilities or `sudo`.

```sh
# Create the service account once
sudo useradd --system --no-create-home --shell /usr/sbin/nologin overwatch
```

```ini
# /etc/systemd/system/overwatch.service
[Unit]
Description=overwatch filesystem watcher daemon
Documentation=https://github.com/ngicks/go-overwatch
After=local-fs.target

[Service]
Type=simple
User=overwatch
Group=overwatch

ExecStart=/usr/local/bin/overwatch server serve --config /etc/overwatch/config.json
Restart=on-failure
RestartSec=5s

# Drop all capabilities except CAP_SYS_ADMIN.
CapabilityBoundingSet=CAP_SYS_ADMIN
AmbientCapabilities=CAP_SYS_ADMIN

# Runtime directory owned by the service user.
RuntimeDirectory=overwatch
RuntimeDirectoryMode=0755

# Optional hardening.  CAUTION: ProtectHome=yes makes /home, /root and
# /run/user invisible to the daemon — drop it (or use ProtectHome=read-only)
# if any configured watch root lives under those paths.  ProtectSystem=strict
# is read-only-fs, which is fine: watching only needs read access.
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
ReadWritePaths=/run/overwatch

[Install]
WantedBy=multi-user.target
```

Enable and start:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now overwatch
sudo systemctl status overwatch
```

---

## Socket directory ownership and access control

`ServeGRPC` creates `/run/overwatch/<instance>/` (mode `0750`) and the socket
file at `0660` on startup.  The directory and socket are owned by the user the
daemon runs as.

To grant a consumer process access to the socket, add its user to the
`overwatch` group (or whatever group owns the instance directory):

```sh
sudo usermod -aG overwatch myapp-user
```

When running with `RuntimeDirectory=overwatch`, systemd will remove the
directory on `systemctl stop`, so the socket is cleaned up automatically.

---

## Config file

Place the config at `/etc/overwatch/config.json`.  Minimal example:

```json
{
  "instance": "default",
  "watch": [
    { "root": "/srv/data" }
  ]
}
```

See the [README configuration section](../../README.md#configuration) for the
full schema and all environment variable overrides.

---

## Notes

- `overwatch` has **no sd\_notify support**.  Do not set `Type=notify`.
- On `Restart=on-failure`, the daemon emits `STREAM_START` on reconnect.
  Clients must call `Scan` to reconcile any missed events.
- If `RuntimeDirectory=overwatch` conflicts with another unit, set
  `RuntimeDirectoryPreserve=yes` or manage the directory manually.

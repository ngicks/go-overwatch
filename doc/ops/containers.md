# Consuming overwatch events from containers

The canonical way to give a containerised consumer access to `overwatch` is to
bind-mount the per-instance directory — which contains the Unix socket — into
the container.  No TCP exposure is needed for same-host containers.

---

## Unix socket via bind-mount (recommended)

### How access control works

`ServeGRPC` creates `/run/overwatch/<instance>/` with mode `0750` and the
socket file at mode `0660`, both owned by the user running the daemon.  Access
is controlled by directory/socket ownership and group membership: add the
container's UID or a shared group to the instance group on the host.

```sh
# Create an access group (once)
sudo groupadd overwatch-consumers

# Add the container's host UID to the group
sudo usermod -aG overwatch-consumers <host-uid-for-container-process>

# Grant the group access to the instance directory and socket
sudo chown root:overwatch-consumers /run/overwatch/default
sudo chmod 0750 /run/overwatch/default
```

### Podman example

```sh
podman run --rm -it \
  -v /run/overwatch/default:/run/overwatch/default:ro \
  myapp:latest \
  overwatch client --socket /run/overwatch/default/default.sock events
```

The `:ro` mount option prevents the container from deleting the socket.

### Docker example

```sh
docker run --rm -it \
  -v /run/overwatch/default:/run/overwatch/default:ro \
  myapp:latest \
  overwatch client --socket /run/overwatch/default/default.sock events
```

### SELinux / `:z` label note

On SELinux-enforcing hosts (Fedora, RHEL, CentOS Stream), bind-mounting host
directories into containers requires a compatible SELinux label.  Podman
supports relabelling via mount suffixes:

```sh
# :z — shared relabel (multiple containers may read the same mount)
-v /run/overwatch/default:/run/overwatch/default:ro,z
```

Do **not** use `:Z` (private relabel) on a directory shared between the host
daemon and multiple containers; `:Z` restricts access to a single container
and will break the daemon's access to its own socket directory.

---

## TCP listen (alternative for remote consumers)

When consumers run on different hosts, or when bind-mounting sockets is not
feasible, enable TCP:

```json
{
  "instance": "default",
  "listen": {
    "tcp": "127.0.0.1:9090"
  },
  "watch": [{ "root": "/srv/data" }]
}
```

`overwatch` serves gRPC on the TCP address when `listen.tcp` is non-empty.
**There is no authentication on the TCP listener.**  Restrict it to loopback
or a trusted private network — do not expose it on a public interface without
an external mTLS proxy or network policy.

Note: the `overwatch client` CLI only dials Unix sockets (via `--socket` or
`--instance`); it does not currently accept a TCP address.  The TCP listener
is intended for custom gRPC clients built from the proto definition at
`pkg/api/schema/proto/overwatch/v1/overwatch.proto` (server reflection is
enabled, so `grpcurl` also works).

---

## Choosing the right approach

| Scenario | Recommended method |
|---|---|
| Consumer container on same host | Bind-mount Unix socket |
| Multiple containers, same host | Bind-mount with `:z` (SELinux) or shared group |
| Consumer on a different host | TCP listen (trusted network only) |
| Kubernetes pod on same node | `hostPath` volume to `/run/overwatch/<instance>/` |

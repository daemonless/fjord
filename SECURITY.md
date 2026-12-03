# Security Policy & Threat Model

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for security vulnerabilities.

Email security reports directly to **daemonless@daemonless.io** with:
- Affected `fjord` version, operating system (FreeBSD or Linux), and engine (`podman` or `appjail`).
- Reproduction steps or proof-of-concept request/configuration.
- Network topology (`FJORD_LISTEN`, `FJORD_TRUSTED_PROXY`, `FJORD_AUTH`) if relevant.

We aim to acknowledge reports within 48 hours and coordinate a fix and release note credit before public disclosure. Supported security fixes target the latest stable release line (`0.4.x` / `0.5.x`).

---

## Threat Model & Host Authority (`uid 0`)

`fjordd` is a single-host container and jail management daemon that runs as **`root` (`uid 0`)**. On FreeBSD and Linux, provisioning VNET jails, creating and rolling back ZFS child datasets, loading `pf` firewall anchors, running caged DHCP wire probes, and driving rootful `podman.sock` and `appjail` require root privileges.

Because any signed-in administrator can edit `compose.yaml` (bind-mounting host directories or joining host networks) and open interactive container or jail shells, **an authenticated `fjord` session is equivalent to root on that host**. `fjord` is designed for single-administrator homelabs, appliances, and private infrastructure, not untrusted multi-tenant shared hosting.

---

## Built-In Defenses

Even on a private LAN, `fjordd` assumes the operator's browser visits untrusted websites and that unauthenticated LAN peers may probe port `3567`:

- **Root-claimed first boot (`setup-code` & `fjordd passwd`)**: A fresh instance with no account writes a random one-time claim code to `/var/db/fjord/setup-code` (`0600`, readable only by `root`). Nobody on the LAN can claim the web UI without first reading that file as `root` on the host, or pre-creating the account headless via `fjordd passwd --password-stdin`.
- **Hashed credentials & non-replayable session storage (`auth.json`)**: Passwords are hashed with **bcrypt (cost 12)** inside `/var/db/fjord/auth.json` (`0600`, updated atomically with `flock` + `fsync`). Browser sessions use 32-byte cryptographic tokens where only the **SHA-256 digest** is stored on disk, so reading `auth.json` from a backup never exposes live session cookies. Resetting credentials via `fjordd passwd` invalidates all sessions immediately.
- **Brute-force & CPU exhaustion limits**: After 5 failed sign-in or setup-code attempts from a client address (grouping IPv6 addresses by `/64` prefix), wait times double up to 5 minutes, and global concurrent password hashes are capped at 8 to prevent bcrypt CPU exhaustion. Recent failed sign-ins and logins from unseen addresses are recorded in **Settings → Account**.
- **CSRF, DNS-rebinding & WebSocket origin guards**:
  - Session cookies (`fjord_session`) set `HttpOnly`, `SameSite=Strict`, `Path=/`, and `Secure` (over TLS or trusted HTTPS proxies).
  - State-changing HTTP endpoints and interactive WebSocket shell upgrades enforce same-origin checks (`Sec-Fetch-Site`, `Origin` explicitly rejecting `"null"` opaque origins, and `Referer`), capped at an 8 MiB request body limit.
  - Requests carrying unrecognized `Host` headers are rejected unless listed in `FJORD_ALLOWED_HOSTS`, blocking browser DNS-rebinding attacks against LAN instances.
- **Stack-bounded `exec` & install capability gates**: WebSocket shell (`exec`) upgrades verify that the target container or jail belongs to the requested stack. Catalog installs block privileged flags (`privileged`, `cap_add`, `devices`, `pid: host`, `allow.mlock`, and non-App-Data host bind mounts) behind explicit operator approval.
- **Filesystem, ZFS & log hygiene**:
  - `fjordd` builds with `CGO_ENABLED=0` as a pure-Go static binary.
  - Host directory ownership setup uses Go's directory-scoped `os.Root` (`O_RESOLVE_BENEATH` / `openat2`) and `os.Lchown` so symlinks planted inside container data directories cannot traverse onto the host filesystem.
  - ZFS dataset names and snapshot metadata strip control characters and reject leading `-` flags.
  - Failed deployment and update excerpts in **History** automatically redact inline URL credentials, `Authorization` headers, and declared secret variables.
  - Local `fjord` CLI commands communicate over a `0600` root-only Unix domain socket (`/var/db/fjord/fjordd.sock`) without exposing loopback HTTP tokens.

---

## Transport Security & Recommended Deployments

By design, `fjordd` does not embed TLS certificate management and listens in plain HTTP on `:3567` by default. On plain HTTP, passwords and session cookies cross the network unencrypted.

**Never expose port `3567` directly to the public internet or an untrusted network.** Use one of the three supported patterns below:

### 1. HTTPS Reverse Proxy (Recommended on LANs)

Place `daemonless/reverse-proxy`, Caddy, or Traefik in front of `fjordd`, bind `fjordd` to loopback (or the host's container-bridge IP), trust the proxy for `X-Forwarded-For` / `X-Forwarded-Proto`, and declare the proxy's hostname:

```sh
# FreeBSD (/etc/rc.conf via sysrc) - proxy on the same host (host networking)
sysrc fjordd_env="FJORD_LISTEN=127.0.0.1:3567 FJORD_TRUSTED_PROXY=127.0.0.1 FJORD_ALLOWED_HOSTS=fjord.apps.lan"
service fjordd restart
```

*(If the reverse proxy runs inside a bridge or VNET container/jail, bind `FJORD_LISTEN=<host-bridge-ip>:3567` or restrict port `3567` in `pf`/`firewalld`/`ufw`, and set `FJORD_TRUSTED_PROXY=<proxy-ip-or-cidr>` so `fjordd` marks cookies `Secure` and logs real client addresses.)*

### 2. Loopback + SSH Tunnel or Private Mesh (`Tailscale` / `WireGuard`)

Bind `fjordd` strictly to loopback (`FJORD_LISTEN=127.0.0.1:3567`) or your private Tailscale/WireGuard interface IP and connect over an encrypted tunnel:

```sh
ssh -L 3567:127.0.0.1:3567 root@host
# Then open http://localhost:3567
```

### 3. External Authentication Proxy (`Authelia`, `Authentik`, `Pocket ID`)

When an authenticating reverse proxy enforces MFA/SSO in front of `fjord`, you may set `FJORD_AUTH=none`. As a safety invariant, **`fjordd` refuses to start with `FJORD_AUTH=none`** unless either:
1. `FJORD_LISTEN` is bound strictly to loopback (`127.0.0.1` or `::1`), or
2. `FJORD_TRUSTED_PROXY` explicitly lists the proxy's IP address or CIDR, causing `fjordd` to reject (`403`) all direct connections from any other source.

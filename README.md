# Smart Mobile Proxy Daemon (`mobile-proxy-daemon`)

A lightweight, self-healing Go orchestrator for running a multi-modem 4G LTE proxy pool on Linux (such as a **Raspberry Pi 4**) using **Huawei HiLink USB modems**, **HAProxy**, **3proxy**, and Linux policy-based routing.

> **Companion Technical Article:** [Self-Healing Mobile Proxy Farm with Raspberry Pi & Go](https://tohfaakib.com/self-healing-mobile-proxy-farm-with-raspberry-pi-go/)

---

## Why This Exists

Running multiple USB LTE modems on a single Linux host introduces several practical networking problems:

1. **Routing ambiguity & IP leaks** — Without per-modem Linux policy-based routing (PBR), outbound traffic defaults to the host's primary interface instead of the intended LTE modem.
2. **Disruptive IP rotation** — Rebooting a modem to request a fresh carrier IP takes ~40–45 seconds; naive setups drop active requests or route traffic to rebooting modems.
3. **USB re-enumeration & DHCP drift** — After a modem reboots, its interface must be brought back up, assigned a DHCP lease, and mapped back into routing tables and 3proxy without disrupting other modems.
4. **Idle churn** — Rotating modems on a blind timer wastes power and stresses USB hardware when no traffic is flowing.

`mobile-proxy-daemon` coordinates HAProxy, 3proxy, Linux routing tables, and Huawei's HiLink XML API into a single lightweight binary suitable for resource-constrained ARM64/ARMv7/x86_64 Linux devices.

---

## Legitimate Use Cases & Responsible Use

### Legitimate Use Cases
- **Authorized web data collection & monitoring** — Price monitoring, availability checks, and QA against targets where you have authorization.
- **Mobile network & carrier testing** — Verifying how web applications, CDNs, and APIs behave over real cellular CGNAT connections.
- **Connectivity & reliability research** — Studying multi-homed LTE failover, policy-based routing, and self-healing edge infrastructure.
- **Self-hosted networking infrastructure** — Operating your own private mobile egress nodes rather than relying on opaque third-party proxy networks.

### Responsible Use
You are solely responsible for how you deploy and use this software. Only operate this daemon on hardware, SIM cards, and networks you own or are explicitly authorized to manage. Always comply with applicable laws, privacy regulations, your mobile carrier's terms of service, and the terms of service of any destination websites or APIs. **Never expose an unauthenticated proxy to the public internet.**

---

## Architecture

```mermaid
flowchart TD
    Client["Client (HTTP / HTTPS / SOCKS)"] --> HAProxy["HAProxy (TCP round-robin)\nDefault: 127.0.0.1:41234"]
    HAProxy --> P1["3proxy :8081\n-e 192.168.11.100"]
    HAProxy --> P2["3proxy :8082\n-e 192.168.12.100"]
    HAProxy --> P3["3proxy :8083\n-e 192.168.13.100"]

    P1 --> M1["Huawei Modem 1 (eth1)\nTable: modem1 -> LTE"]
    P2 --> M2["Huawei Modem 2 (eth2)\nTable: modem2 -> LTE"]
    P3 --> M3["Huawei Modem 3 (eth3)\nTable: modem3 -> LTE"]

    Daemon["Go Daemon (mobile-proxy-daemon)\nControl API: 127.0.0.1:5000"]
    Daemon -. "Admin Socket\n(show stat, maint/ready, add/remove)" .-> HAProxy
    Daemon -. "Atomic 3proxy.cfg +\nsystemctl restart" .-> P1
    Daemon -. "Huawei HiLink XML API +\nip route/rule + dhclient" .-> M1
```

### How Rotation Works

1. **Traffic-aware FIFO scheduler** polls HAProxy's Unix admin socket every 3 seconds. Only modems that actually served new sessions are enqueued.
2. **One rotation at a time** — When a slot is free, the daemon puts the target modem into HAProxy `maint` mode (only if at least one other modem is `ONLINE`).
3. **Huawei HiLink reboot** — Fetches a session cookie and CSRF token from `/api/webserver/SesTokInfo`, then posts `<Control>1</Control>` to `/api/device/control`.
4. **Boot & LTE wait** — Waits 15s for hardware power-down, polls for the modem web UI (running `dhclient -1` on USB interfaces missing an IP), then polls `/api/monitoring/status` until `ConnectionStatus == 901` (LTE connected).
5. **Network & 3proxy recovery** — Rebuilds the modem's Linux policy route (`ip route replace ... table <name>` and idempotent `ip rule add`) and updates `/etc/3proxy/3proxy.cfg` only if the local IP changed.
6. **Safe failure handling** — If rotation fails, the modem is marked `OFFLINE` (with `last_error` recorded) and **kept in HAProxy maintenance mode** until recovery succeeds.

---

## Hardware & Software Compatibility

### Hardware Validation Status
| Component | Status | Notes |
|---|---|---|
| Raspberry Pi 4 (4GB, Raspberry Pi OS 64-bit) | **Tested on original v0.1; v0.2-beta hardware re-validation pending** | Primary target hardware |
| Huawei E3372h (HiLink mode) | **Tested on original v0.1; v0.2-beta hardware re-validation pending** | Appears as USB ethernet (`eth1`/`eth2`/`eth3`), not serial |
| Powered USB 3.0 Hub | **Required** | Pi 4 USB ports supply 1.2A total; each LTE modem can spike to ~0.9A |

> **Verification scope:** All `v0.2.0-beta.1` refactoring, security fixes, rotation failure handling, and concurrency safety have been verified via automated unit, mock, and `-race` tests in GitHub Actions CI. Physical Raspberry Pi 4 + Huawei E3372h re-validation of the updated release is still pending.

### Expected to Work / Experimental (Not Yet Hardware-Verified)
- Other Huawei HiLink USB modems exposing `/api/webserver/SesTokInfo`, `/api/device/control`, and `/api/monitoring/status` (e.g., E3131, E3531, E8372).
- Other ARM64/ARMv7/x86_64 Linux hosts running systemd, HAProxy 2.4+, 3proxy, `iproute2`, and `dhclient`.
- USB interface names matching `eth1+`, `usb0+`, or `enx<mac>`.

> **Multi-modem prerequisite:** Every Huawei HiLink modem ships with the same default subnet (`192.168.8.1`). Before plugging multiple modems into the same Pi, assign each modem a unique subnet (e.g., `192.168.11.1`, `192.168.12.1`, `192.168.13.1`) using the companion [MobileProxy](https://github.com/tohfaakib/MobileProxy) utility.

---

## Installation & Configuration

### 1. Install System Dependencies (on the Pi)

```bash
sudo apt update
sudo apt install -y haproxy 3proxy isc-dhcp-client iproute2
```

### 2. Prevent NetworkManager from Managing USB Modem Interfaces

```bash
sudo tee /etc/NetworkManager/conf.d/99-unmanaged-modems.conf >/dev/null <<'EOF'
[keyfile]
unmanaged-devices=interface-name:eth1;interface-name:eth2;interface-name:eth3;interface-name:eth4;interface-name:eth5
EOF
sudo systemctl restart NetworkManager
```

### 3. Add Routing Tables in `/etc/iproute2/rt_tables`

```text
100     modem1
101     modem2
102     modem3
```

### 4. Build (or Cross-Compile) the Daemon

```bash
# Build for Raspberry Pi 4 (ARM64) from any machine with Go 1.26+
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o proxy-rotator .
```

### 5. Configure `config.json` and `.env`

Copy the provided templates to `/opt/mobile-proxy-daemon/`:

```bash
sudo mkdir -p /opt/mobile-proxy-daemon
sudo cp proxy-rotator /opt/mobile-proxy-daemon/
sudo cp config.example.json /opt/mobile-proxy-daemon/config.json
sudo cp .env.example /opt/mobile-proxy-daemon/.env
sudo chmod 600 /opt/mobile-proxy-daemon/config.json /opt/mobile-proxy-daemon/.env
```

Edit `config.json` (modem subnets, ports, and `proxy_users`) and `.env` (`API_SECRET_KEY`), then validate before starting:

```bash
/opt/mobile-proxy-daemon/proxy-rotator -config /opt/mobile-proxy-daemon/config.json -validate-config
```

### 6. Install System Configs & Start Services

```bash
sudo cp system-configs/haproxy.cfg /etc/haproxy/haproxy.cfg
sudo cp system-configs/3proxy.cfg /etc/3proxy/3proxy.cfg
sudo cp system-configs/proxy-rotator.service /etc/systemd/system/proxy-rotator.service

sudo systemctl daemon-reload
sudo systemctl enable --now haproxy 3proxy proxy-rotator
```

---

## Security Defaults

| Surface | Default | Notes |
|---|---|---|
| Control API bind | `127.0.0.1:5000` | Override via `API_BIND_ADDR` / `API_PORT` in `.env` |
| Control API auth | **Fail closed (`503`)** if `API_SECRET_KEY` is unset | Uses constant-time `Authorization: Bearer <token>` comparison. Set `ALLOW_UNAUTHENTICATED_API=true` only for local dev. |
| HAProxy proxy bind | `127.0.0.1:41234` | Configure `haproxy_bind_addr` in `config.json`. Only expose on LAN/VPN after enabling `proxy_users`. |
| 3proxy authentication | Configurable via `proxy_users` | When `proxy_users` is set, writes `auth strong` and sets `0600` file permissions. |

---

## API Reference

Base URL: `http://127.0.0.1:5000`

| Method & Path | Auth | Description |
|---|---|---|
| `GET /healthz` | No | Liveness & online modem summary (`200 OK`) |
| `GET /api/modems` (alias: `GET /api/status`) | No | Real-time JSON snapshot of all modems (including `status`, `local_ip`, `last_error`) |
| `POST /api/modems` | Bearer | Dynamically add a validated modem to the pool, HAProxy, and `config.json` |
| `DELETE /api/modems/{id}` | Bearer | Drain & disable in HAProxy, remove from pool, update `config.json` & `3proxy.cfg` |
| `POST /api/modems/{id}/rotate` (legacy: `GET /api/rotate?id=<id>`) | Bearer | Trigger immediate IP rotation (`202 Accepted`) |
| `POST /api/modems/{id}/recover` (legacy: `GET /api/recover?id=<id>`) | Bearer | Rebuild routing & 3proxy without rebooting hardware, and clear HAProxy maintenance |
| `POST /api/modems/{id}/rotation/enable` | Bearer | Enable automatic rotation for one modem |
| `POST /api/modems/{id}/rotation/disable` | Bearer | Disable automatic rotation for one modem |
| `POST /api/rotation/enable` | Bearer | Enable automatic rotation for all modems |
| `POST /api/rotation/disable` | Bearer | Disable automatic rotation for all modems |

---

## Development & Testing

Automated tests run without root privileges or physical modems using mocked Huawei HiLink HTTP servers, a local Unix socket server for HAProxy, and mock command runners:

```bash
go test -v -race -cover ./...
go vet ./...
```

---

## Troubleshooting

- **Modem stuck `OFFLINE` after rotation:** Inspect `last_error` in `GET /api/modems` and check `journalctl -u proxy-rotator -n 50`. Once the USB/LTE issue is resolved, call `POST /api/modems/<id>/recover` to rebuild routing and return it to HAProxy.
- **`503 Service Unavailable` on mutating API calls:** Set `API_SECRET_KEY` in `.env` and restart `proxy-rotator`.
- **Modem not reachable at gateway IP:** Verify the interface has a DHCP lease (`ip -4 -o addr show`) and that each modem was configured on a unique subnet.
- **USB bus instability / random disconnects:** Use a powered USB hub rated for at least 1A per attached LTE modem.

---

## Known Limitations & Roadmap

### Known Limitations
- Targets Huawei HiLink USB modems (XML HTTP API); serial AT-command / QMI / MBIM modems are not yet supported.
- Requires Linux with `iproute2`, `dhclient`, HAProxy, 3proxy, and `systemd`.
- `rotation_interval_minutes` in `config.json` is currently reserved for future time-based rotation; the scheduler is traffic-driven.

### Roadmap
- Optional time-based max-IP-age rotation using `rotation_interval_minutes`.
- Periodic background health probe for `OFFLINE` modems with exponential backoff auto-recovery.
- Prometheus `/metrics` endpoint for rotation latency, failure counts, and per-modem session totals.
- Pluggable modem driver interface to support QMI/MBIM/AT-command modems.

---

## Related Projects

- **[MobileProxy](https://github.com/tohfaakib/MobileProxy)** (Python) — Companion CLI utility for assigning unique LAN DHCP subnets (`192.168.<x>.1`) to Huawei HiLink USB modems before connecting them to `mobile-proxy-daemon`.
- **[Technical Article](https://tohfaakib.com/self-healing-mobile-proxy-farm-with-raspberry-pi-go/)** — Deep dive into the hardware setup, CGNAT, policy-based routing, and architecture behind this project.

---

## License

Licensed under the [MIT License](LICENSE).

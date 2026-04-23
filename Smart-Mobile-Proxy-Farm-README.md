# Smart Mobile Proxy Farm

## Overview
This project is a self-healing, load-balanced, and highly concurrent mobile proxy farm built on a Raspberry Pi. It orchestrates multiple Huawei 4G LTE modems (using SIMs) to provide a dynamic, rotating IP pool for large-scale web scraping. 

The architecture bypasses the limitations of standard Linux network managers by using a custom Golang daemon to handle safe, staggered hardware reboots, surgical routing table injections, and real-time smart polling.

---

## 🏗️ System Architecture

The farm consists of three primary layers:

1. **HAProxy (The Router):** Listens on port `41234` and silently balances incoming web traffic across all available modems. It actively health-checks the proxy ports and instantly drops any modem that goes offline, ensuring zero downtime.
2. **3proxy (The Tunnels):** Lightweight, independent proxy server instances running on local ports (e.g., `8081`, `8082`, `8083`). Each port is strictly bound to a specific modem's routing table to prevent IP leaks.
3. **Golang Smart Daemon (The Engine):** A background `.service` that manages hardware states, executes IP rotations via Huawei's XML API, and dynamically maps Linux `eth` interfaces.

---

## 🔌 API Endpoints

The Golang daemon exposes an HTTP API (default port `5000`) to control and monitor the proxy farm. Sensitive endpoints are protected by an `Authorization: Bearer <API_SECRET_KEY>` header.

### 1. `GET /api/status`
* **Purpose:** Returns the real-time health and state of all modems in the pool.
* **Auth Required:** No
* **Response:** JSON array containing the `id`, `gateway_ip`, and `status` (`ONLINE` or `ROTATING`) for each mapped modem.

### 2. `GET /api/rotate?id=<modem_id>`
* **Purpose:** The primary IP rotation trigger. It sends a cryptographically signed XML reboot command to the Huawei internal web server, waits for the physical hardware to power down, and uses "Smart Polling" to instantly grab the new connection when the LTE radio locks onto a tower. Once connected, it surgically updates the Linux routing tables and restarts `3proxy`.
* **Auth Required:** Yes (Bearer Token)
* **Usage:** Called by your external web scrapers when they hit a CAPTCHA or IP ban.

### 3. `GET /api/recover?id=<modem_id>`
* **Purpose:** The "Jumpstart" endpoint. Skips the Huawei reboot command entirely. Used exclusively when a modem has been physically unplugged and plugged back in (Hot-Plugging), or if the hardware is stuck in a "zombie" state. It forces the Linux kernel to wake up the USB `eth` interface, binds a local IP, and rebuilds the routing tables.
* **Auth Required:** Yes (Bearer Token)

---

## 📂 File Structure & Purposes

### 1. The Engine Workspace (e.g., `/home/tohfaakib/proxy-rotator/`)
* **`main.go`**: The core Golang source code. It houses the HTTP server, the Huawei XML communication logic, the Smart Polling routines, and the global System Lock (`sync.Mutex`) to prevent race conditions.
* **`proxy-rotator`**: The compiled ARM64 Linux executable binary generated from `main.go`. This is the actual program running in the background.
* **`config.json`**: The stateless hardware map. Contains a JSON array linking physical modems (e.g., `modem1`) to their unique Huawei Gateway IPs (e.g., `192.168.69.1`), routing table names, and local `3proxy` ports.
* **`.env`**: The secrets file. Stores the `API_PORT` and the `API_SECRET_KEY` to secure the rotation endpoints from unauthorized access.

### 2. The OS Configuration (Linux System Files)
* **`/etc/3proxy/3proxy.cfg`**: The dynamic proxy configuration. It dictates which local ports (8081, 8082) map to which external Banglalink IPs. **Note:** The Go daemon actively edits this file via `sed` during every rotation.
* **`/etc/haproxy/haproxy.cfg`**: The load balancer configuration. It bundles the individual `3proxy` ports into a single master port (`41234`) and defines the health-check intervals.
* **`/etc/systemd/system/proxy-rotator.service`**: The system manager file. It tells the Raspberry Pi OS to automatically run the `proxy-rotator` binary on system boot. It includes a mandatory `sleep 30` pre-start delay to allow the USB bus to physically power on before the Go daemon starts polling the modems.

---

## ✅ System Features & Optimizations

* **Network Leak Prevention:** Custom routing rules (`ip route` and `ip rule`) force specific traffic out of specific USB ports, guaranteeing the Raspberry Pi's native home IP is never leaked to the target website.
* **Pre-Flight Network Wakeup:** On boot, the daemon aggressively runs a `dhclient` loop to guarantee local IPs (e.g., `192.168.69.100`) are established over the USB bus before firing any API commands.
* **Staggered Hardware Boot:** To prevent the LTE modems from surging and browning out the Pi's 1.2 Amp USB power limit, the daemon staggers boot commands by 15-20 seconds.
* **Smart Polling:** Hardware sleeps are dynamic. The daemon waits a mandatory 15s for physical power-down, then HTTP polls the modem's internal web server. Total rotation downtime is optimized to the physical hardware limit (~41 seconds per rotation).
* **Race-Condition Proof:** A global `sync.Mutex` lock ensures that if multiple concurrent rotation requests hit the API simultaneously, they gracefully form a single-file line when editing the Linux routing files, preventing corruption.

### Block modem to return response for request from internet (public ip) - Making the network manager unaware of the modem interfaces
sudo bash -c 'cat <<EOF > /etc/NetworkManager/conf.d/99-unmanaged-modems.conf
[keyfile]
unmanaged-devices=interface-name:eth1;interface-name:eth2;interface-name:eth3;interface-name:eth4;interface-name:eth5
EOF'

sudo systemctl restart NetworkManager

---

## 🚀 Immediate Next Step
* **Implement Proxy Authentication:** Secure the `3proxy.cfg` file with Username/Password credentials to prevent unauthorized external access to the HAProxy pool.

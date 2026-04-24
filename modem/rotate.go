package modem

import (
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"time"

	"proxy-rotator/haproxy"
)

// Rotate reboots the modem via Huawei API, waits for it to come back online,
// then rebuilds its routing tables and updates 3proxy.
func (m *Modem) Rotate(pool *Pool) {
	m.mu.Lock()
	if m.status == StatusRotating {
		m.mu.Unlock()
		return
	}
	m.status = StatusRotating
	m.mu.Unlock()

	// Only set HAProxy maintenance if other backends are online to absorb traffic.
	// During startup all modems rotate simultaneously — setting all to maint would
	// leave HAProxy with zero backends and cause every request to fail.
	var inMaintenance bool
	for _, other := range pool.All() {
		if other.ID != m.ID && other.GetStatus() == StatusOnline {
			if err := haproxy.SetMaintenance(m.ID, true); err != nil {
				log.Printf("[%s] HAProxy maintenance set failed (continuing): %v", m.ID, err)
			} else {
				inMaintenance = true
			}
			break
		}
	}

	success := false
	defer func() {
		m.mu.Lock()
		if success {
			m.status = StatusOnline
			m.lastRotatedAt = time.Now()
		} else {
			m.status = StatusOffline
		}
		m.mu.Unlock()
		if inMaintenance {
			haproxy.SetMaintenance(m.ID, false) //nolint:errcheck
		}
	}()

	sessionID, token, err := fetchTokens(m.GatewayIP)
	if err != nil {
		log.Printf("[%s] Token fetch failed: %v", m.ID, err)
		return
	}

	if err := sendRebootCommand(m.GatewayIP, sessionID, token); err != nil {
		log.Printf("[%s] Reboot command failed: %v", m.ID, err)
		return
	}

	if err := m.waitForBoot(); err != nil {
		log.Printf("[%s] Boot wait failed: %v", m.ID, err)
		return
	}

	if err := m.waitForLTE(); err != nil {
		log.Printf("[%s] LTE connect wait failed: %v", m.ID, err)
		return
	}

	if err := m.recoverNetwork(); err != nil {
		log.Printf("[%s] Network recovery failed: %v", m.ID, err)
		return
	}

	if err := pool.Regenerate3Proxy(); err != nil {
		log.Printf("[%s] 3proxy update failed: %v", m.ID, err)
		return
	}

	if inMaintenance {
		if err := haproxy.SetMaintenance(m.ID, false); err != nil {
			log.Printf("[%s] HAProxy ready set failed: %v", m.ID, err)
		}
	}

	success = true
	log.Printf("[%s] Rotation complete.", m.ID)
}

// Recover skips the modem reboot and jumps straight to network recovery.
// Used for hot-plug events or when a modem is stuck in a zombie state.
func (m *Modem) Recover(pool *Pool) error {
	log.Printf("[%s] Running network recovery (no reboot)...", m.ID)
	if err := m.recoverNetwork(); err != nil {
		return err
	}
	if err := pool.Regenerate3Proxy(); err != nil {
		return err
	}
	m.mu.Lock()
	m.status = StatusOnline
	m.mu.Unlock()
	log.Printf("[%s] Recovery complete.", m.ID)
	return nil
}

func (m *Modem) waitForBoot() error {
	log.Printf("[%s] Waiting 15s for hardware to power down...", m.ID)
	time.Sleep(15 * time.Second)

	log.Printf("[%s] Polling modem web server...", m.ID)
	deadline := time.Now().Add(60 * time.Second)

	// Run dhclient on all USB interfaces each poll cycle — this is what gives the Pi
	// an IP in the modem's subnet after the modem reboots. Without it the gateway
	// is unreachable even after the modem boots successfully.
	wakeScript := `
		for iface in $(ip -o link show | awk -F': ' '{print $2}' | grep -E "^eth[1-9]"); do
			ip link set dev "$iface" up 2>/dev/null
			if ! ip addr show dev "$iface" | grep -q 'inet '; then
				dhclient -v "$iface" 2>/dev/null
			fi
		done
	`

	for time.Now().Before(deadline) {
		exec.Command("bash", "-c", wakeScript).Run()

		resp, err := httpClient.Get(fmt.Sprintf("http://%s/", m.GatewayIP))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				log.Printf("[%s] Modem web server UP. Waiting 5s for LTE lock...", m.ID)
				time.Sleep(5 * time.Second)
				return nil
			}
		}
		time.Sleep(3 * time.Second)
	}

	return fmt.Errorf("modem did not come back within 60s")
}

// waitForLTE polls the Huawei monitoring API until the modem reports LTE connected (status 902).
func (m *Modem) waitForLTE() error {
	log.Printf("[%s] Waiting for LTE connection...", m.ID)
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		connected, err := checkLTEConnected(m.GatewayIP)
		if err == nil && connected {
			log.Printf("[%s] LTE connected.", m.ID)
			return nil
		}
		time.Sleep(3 * time.Second)
	}
	return fmt.Errorf("modem did not connect to LTE within 60s")
}

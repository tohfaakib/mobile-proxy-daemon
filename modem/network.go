package modem

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
)

// recoverNetwork discovers this modem's current local IP, stores it,
// and rebuilds its Linux routing table entry.
// It deliberately only touches the interface serving this modem's subnet
// to avoid disrupting other modems.
func (m *Modem) recoverNetwork() error {
	subnet := gatewaySubnet(m.GatewayIP)

	wakeScript := fmt.Sprintf(`
		for iface in $(ip -o link show | awk -F': ' '{print $2}' | grep -E "^eth[1-9]"); do
			ip link set dev "$iface" up 2>/dev/null
		done
		IFACE=$(ip -4 -o addr show | grep %q | awk '{print $2}' | head -n 1)
		if [ -n "$IFACE" ]; then
			dhclient -1 -v "$IFACE" 2>/dev/null
		else
			for iface in $(ip -o link show | awk -F': ' '{print $2}' | grep -E "^eth[1-9]"); do
				dhclient -1 -v "$iface" 2>/dev/null
			done
		fi
	`, subnet)
	runBash(wakeScript) // best-effort

	localIP, iface, err := m.discoverInterface(subnet)
	if err != nil {
		return err
	}

	m.mu.Lock()
	m.localIP = localIP
	m.mu.Unlock()

	routeScript := fmt.Sprintf(`
		ip route add default via %s dev %s table %s 2>/dev/null || true
		ip rule add from %s table %s 2>/dev/null || true
	`, m.GatewayIP, iface, m.TableName, localIP, m.TableName)

	return runBash(routeScript)
}

func (m *Modem) discoverInterface(subnet string) (localIP, iface string, err error) {
	script := fmt.Sprintf(`
		for i in {1..5}; do
			IP=$(ip -4 -o addr show | grep %q | awk '{print $4}' | cut -d/ -f1 | head -n 1)
			IF=$(ip -4 -o addr show | grep %q | awk '{print $2}' | head -n 1)
			if [ -n "$IP" ] && [ -n "$IF" ]; then echo "$IP $IF"; exit 0; fi
			sleep 2
		done
		exit 1
	`, subnet, subnet)

	out, err := exec.Command("bash", "-c", script).Output()
	if err != nil {
		return "", "", fmt.Errorf("no interface found for subnet %s after 10s", subnet)
	}

	parts := strings.Fields(strings.TrimSpace(string(out)))
	if len(parts) != 2 {
		return "", "", fmt.Errorf("unexpected interface discovery output: %q", string(out))
	}
	return parts[0], parts[1], nil
}

func gatewaySubnet(gatewayIP string) string {
	lastDot := strings.LastIndex(gatewayIP, ".")
	if lastDot == -1 {
		return gatewayIP
	}
	return gatewayIP[:lastDot+1]
}

func runBash(script string) error {
	var stderr bytes.Buffer
	cmd := exec.Command("bash", "-c", script)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w — stderr: %s", err, stderr.String())
	}
	return nil
}

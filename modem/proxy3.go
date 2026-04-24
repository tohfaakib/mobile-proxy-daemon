package modem

import (
	"bytes"
	"fmt"
	"os"
	"text/template"
)

const proxyConfigPath = "/etc/3proxy/3proxy.cfg"

// proxyConfigTmpl is the full 3proxy config generated from live modem state.
// Auth section is intentionally left as a placeholder — the website integration
// will replace "auth none / allow *" with per-user credential blocks.
const proxyConfigTmpl = `nserver 8.8.8.8
nserver 1.1.1.1
timeouts 1 5 30 60 180 1800 15 60
flush

# AUTH: replace the two lines below with per-user credentials once the website is integrated.
# Example:
#   auth strong
#   users alice:CL:s3cr3t bob:CL:p4ss
#   allow alice
#   allow bob
auth none
allow *

{{range .}}proxy -n -p{{.LocalPort}} -i127.0.0.1 -e{{.LocalIP}}
{{end}}`

type proxyEntry struct {
	LocalPort int
	LocalIP   string
}

// Regenerate3ProxyConfig rewrites /etc/3proxy/3proxy.cfg from the current pool
// state (only modems with a known local IP) and restarts 3proxy.
func Regenerate3ProxyConfig(modems []*Modem) error {
	var entries []proxyEntry
	for _, m := range modems {
		ip := m.GetLocalIP()
		if ip != "" {
			entries = append(entries, proxyEntry{LocalPort: m.LocalPort, LocalIP: ip})
		}
	}

	if len(entries) == 0 {
		return fmt.Errorf("no modems with a known local IP — skipping 3proxy update")
	}

	tmpl, err := template.New("3proxy").Parse(proxyConfigTmpl)
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, entries); err != nil {
		return err
	}

	// Skip restart if config is identical — the Pi's IPs on modem subnets are
	// stable across rotations (DHCP renews same lease), so this is the common case.
	if existing, err := os.ReadFile(proxyConfigPath); err == nil && bytes.Equal(existing, buf.Bytes()) {
		return nil
	}

	if err := os.WriteFile(proxyConfigPath, buf.Bytes(), 0644); err != nil {
		return fmt.Errorf("writing 3proxy config: %w", err)
	}

	return runBash("systemctl restart 3proxy")
}

package modem

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"proxy-rotator/config"
)

const DefaultProxyConfigPath = "/etc/3proxy/3proxy.cfg"

// ProxyManager manages 3proxy configuration generation and reloads.
type ProxyManager interface {
	Regenerate(ctx context.Context, modems []*Modem) error
}

// ThreeProxyManager writes 3proxy.cfg and restarts 3proxy when the config changes.
type ThreeProxyManager struct {
	ConfigPath string
	Users      []config.ProxyUser
	RestartFn  func(ctx context.Context) error
}

// NewThreeProxyManager returns a production ThreeProxyManager.
func NewThreeProxyManager(users []config.ProxyUser) *ThreeProxyManager {
	copied := make([]config.ProxyUser, len(users))
	copy(copied, users)
	return &ThreeProxyManager{
		ConfigPath: DefaultProxyConfigPath,
		Users:      copied,
		RestartFn:  defaultRestart3Proxy,
	}
}

func defaultRestart3Proxy(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "restart", "3proxy").CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl restart 3proxy: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

const proxyConfigTmpl = `nserver 8.8.8.8
nserver 1.1.1.1
timeouts 1 5 30 60 180 1800 15 60
flush
{{if .Users}}
auth strong
users{{range .Users}} {{.Username}}:CL:{{.Password}}{{end}}
{{range .Users}}allow {{.Username}}
{{end}}{{else}}
auth none
allow *
{{end}}
{{range .Entries}}proxy -n -p{{.LocalPort}} -i127.0.0.1 -e{{.LocalIP}}
{{end}}`

type proxyEntry struct {
	LocalPort int
	LocalIP   string
}

type proxyTemplateData struct {
	Users   []config.ProxyUser
	Entries []proxyEntry
}

// Render builds the 3proxy.cfg bytes for the given modems.
func (pm *ThreeProxyManager) Render(modems []*Modem) ([]byte, error) {
	var entries []proxyEntry
	for _, m := range modems {
		ip := m.GetLocalIP()
		if ip != "" {
			entries = append(entries, proxyEntry{LocalPort: m.LocalPort, LocalIP: ip})
		}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no modems with a known local IP — skipping 3proxy update")
	}

	tmpl, err := template.New("3proxy").Parse(proxyConfigTmpl)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	err = tmpl.Execute(&buf, proxyTemplateData{
		Users:   pm.Users,
		Entries: entries,
	})
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Regenerate atomically rewrites 3proxy.cfg from the current pool state
// and restarts 3proxy only if the file content changed.
func (pm *ThreeProxyManager) Regenerate(ctx context.Context, modems []*Modem) error {
	rendered, err := pm.Render(modems)
	if err != nil {
		return err
	}

	cfgPath := pm.ConfigPath
	if cfgPath == "" {
		cfgPath = DefaultProxyConfigPath
	}

	// Skip restart if config is identical — the Pi's IPs on modem subnets are
	// stable across rotations (DHCP renews same lease), so this is the common case.
	if existing, err := os.ReadFile(cfgPath); err == nil && bytes.Equal(existing, rendered) {
		return nil
	}

	perm := os.FileMode(0644)
	if len(pm.Users) > 0 {
		perm = 0600
	}

	dir := filepath.Dir(cfgPath)
	tmp, err := os.CreateTemp(dir, ".3proxy-*.cfg.tmp")
	if err != nil {
		return fmt.Errorf("creating temp 3proxy config: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(rendered); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, cfgPath); err != nil {
		return fmt.Errorf("writing 3proxy config: %w", err)
	}
	cleanup = false

	restart := pm.RestartFn
	if restart == nil {
		restart = defaultRestart3Proxy
	}
	return restart(ctx)
}

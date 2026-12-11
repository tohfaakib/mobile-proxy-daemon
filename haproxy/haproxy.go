package haproxy

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"
)

const (
	DefaultSocketPath  = "/run/haproxy/admin.sock"
	DefaultConfigPath  = "/etc/haproxy/haproxy.cfg"
	DefaultBackendName = "proxy_nodes"
	DefaultBindAddr    = "127.0.0.1:41234"
	DefaultTimeout     = 5 * time.Second
)

var safeServerIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)

// ServerStats holds the session counters for one HAProxy backend server.
type ServerStats struct {
	TotalSessions   int64
	CurrentSessions int64
}

// ModemEntry is the minimal info haproxy needs to manage a backend server.
type ModemEntry struct {
	ID        string
	LocalPort int
}

// Controller defines the HAProxy operations used by the daemon.
type Controller interface {
	GetStats() (map[string]ServerStats, error)
	AddServer(id string, port int) error
	SetMaintenance(id string, maint bool) error
	RemoveServer(id string) error
	UpdateConfig(modems []ModemEntry) error
}

// Client talks to HAProxy over its Unix admin socket and manages haproxy.cfg.
type Client struct {
	SocketPath  string
	ConfigPath  string
	BackendName string
	BindAddr    string
	Timeout     time.Duration
	ReloadFn    func(ctx context.Context) error
}

// NewClient returns a Client configured with safe production defaults.
func NewClient(bindAddr string) *Client {
	if strings.TrimSpace(bindAddr) == "" {
		bindAddr = DefaultBindAddr
	}
	return &Client{
		SocketPath:  DefaultSocketPath,
		ConfigPath:  DefaultConfigPath,
		BackendName: DefaultBackendName,
		BindAddr:    bindAddr,
		Timeout:     DefaultTimeout,
		ReloadFn:    defaultReload,
	}
}

func defaultReload(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "reload", "haproxy").CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl reload haproxy: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (c *Client) timeout() time.Duration {
	if c.Timeout <= 0 {
		return DefaultTimeout
	}
	return c.Timeout
}

func (c *Client) backend() string {
	if c.BackendName == "" {
		return DefaultBackendName
	}
	return c.BackendName
}

func validateServerID(id string) error {
	if !safeServerIDRe.MatchString(id) {
		return fmt.Errorf("invalid HAProxy server id %q", id)
	}
	return nil
}

// sendCommand sends a single command to the HAProxy Unix stats socket with deadlines.
func (c *Client) sendCommand(cmd string) (string, error) {
	timeout := c.timeout()
	conn, err := net.DialTimeout("unix", c.SocketPath, timeout)
	if err != nil {
		return "", fmt.Errorf("HAProxy socket (%s): %w", c.SocketPath, err)
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return "", fmt.Errorf("setting HAProxy socket deadline: %w", err)
	}

	if _, err := fmt.Fprintf(conn, "%s\n", cmd); err != nil {
		return "", fmt.Errorf("writing HAProxy command: %w", err)
	}

	var buf bytes.Buffer
	if _, err := buf.ReadFrom(conn); err != nil {
		return "", fmt.Errorf("reading HAProxy response: %w", err)
	}
	return buf.String(), nil
}

// GetStats returns per-server session counters keyed by server name (e.g. "modem1").
func (c *Client) GetStats() (map[string]ServerStats, error) {
	output, err := c.sendCommand("show stat")
	if err != nil {
		return nil, err
	}
	return ParseStatsCSV(output, c.backend())
}

// ParseStatsCSV parses the CSV returned by HAProxy's "show stat" command.
func ParseStatsCSV(output, backendName string) (map[string]ServerStats, error) {
	// HAProxy prefixes the CSV header with "# " — strip it.
	output = strings.TrimPrefix(output, "# ")
	r := csv.NewReader(strings.NewReader(output))
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("parsing HAProxy stats CSV: %w", err)
	}
	if len(rows) < 2 {
		return nil, fmt.Errorf("parsing HAProxy stats CSV: insufficient rows (%d)", len(rows))
	}

	colIdx := func(name string) int {
		for i, h := range rows[0] {
			if h == name {
				return i
			}
		}
		return -1
	}

	pxCol, svCol := colIdx("pxname"), colIdx("svname")
	stotCol, scurCol := colIdx("stot"), colIdx("scur")
	if pxCol < 0 || svCol < 0 || stotCol < 0 {
		return nil, fmt.Errorf("unexpected HAProxy stats format")
	}

	stats := make(map[string]ServerStats)
	for _, row := range rows[1:] {
		if len(row) <= stotCol || len(row) <= pxCol || len(row) <= svCol {
			continue
		}
		if row[pxCol] != backendName || row[svCol] == "BACKEND" || row[svCol] == "FRONTEND" {
			continue
		}
		stot, _ := strconv.ParseInt(row[stotCol], 10, 64)
		var scur int64
		if scurCol >= 0 && len(row) > scurCol {
			scur, _ = strconv.ParseInt(row[scurCol], 10, 64)
		}
		stats[row[svCol]] = ServerStats{TotalSessions: stot, CurrentSessions: scur}
	}
	return stats, nil
}

// checkSocketReply inspects HAProxy runtime API text output for known error phrases.
func checkSocketReply(cmd, reply string) error {
	trimmed := strings.TrimSpace(reply)
	if trimmed == "" {
		return nil
	}
	lower := strings.ToLower(trimmed)
	for _, indicator := range []string{"no such", "unknown", "error", "invalid", "permission denied", "not allowed", "already exists"} {
		if strings.Contains(lower, indicator) {
			return fmt.Errorf("HAProxy rejected %q: %s", cmd, trimmed)
		}
	}
	return nil
}

// AddServer registers a new modem in the HAProxy backend at runtime (no reload needed).
func (c *Client) AddServer(id string, port int) error {
	if err := validateServerID(id); err != nil {
		return err
	}
	if port < 1024 || port > 65535 {
		return fmt.Errorf("invalid HAProxy server port %d", port)
	}
	cmds := []string{
		fmt.Sprintf("add server %s/%s 127.0.0.1:%d", c.backend(), id, port),
		fmt.Sprintf("set server %s/%s state ready", c.backend(), id),
		fmt.Sprintf("enable health %s/%s", c.backend(), id),
	}
	for _, cmd := range cmds {
		reply, err := c.sendCommand(cmd)
		if err != nil {
			return fmt.Errorf("HAProxy add server: %w", err)
		}
		if err := checkSocketReply(cmd, reply); err != nil {
			return err
		}
	}
	return nil
}

// SetMaintenance puts a server in or out of HAProxy maintenance mode instantly.
// In maintenance HAProxy stops routing traffic there — eliminates 502s during rotation.
func (c *Client) SetMaintenance(id string, maint bool) error {
	if err := validateServerID(id); err != nil {
		return err
	}
	state := "ready"
	if maint {
		state = "maint"
	}
	cmd := fmt.Sprintf("set server %s/%s state %s", c.backend(), id, state)
	reply, err := c.sendCommand(cmd)
	if err != nil {
		return err
	}
	return checkSocketReply(cmd, reply)
}

// RemoveServer drains and disables a modem from the HAProxy backend at runtime.
func (c *Client) RemoveServer(id string) error {
	if err := validateServerID(id); err != nil {
		return err
	}
	cmds := []string{
		fmt.Sprintf("set server %s/%s state drain", c.backend(), id),
		fmt.Sprintf("disable server %s/%s", c.backend(), id),
	}
	for _, cmd := range cmds {
		reply, err := c.sendCommand(cmd)
		if err != nil {
			return fmt.Errorf("HAProxy remove server: %w", err)
		}
		if err := checkSocketReply(cmd, reply); err != nil {
			return err
		}
	}
	return nil
}

const configTmpl = `global
	log /dev/log	local0
	log /dev/log	local1 notice
	chroot /var/lib/haproxy
	stats socket /run/haproxy/admin.sock mode 660 level admin
	stats timeout 30s
	user haproxy
	group haproxy
	daemon

	ca-base /etc/ssl/certs
	crt-base /etc/ssl/private
	ssl-default-bind-ciphers ECDHE-ECDSA-AES128-GCM-SHA256:ECDHE-RSA-AES128-GCM-SHA256:ECDHE-ECDSA-AES256-GCM-SHA384:ECDHE-RSA-AES256-GCM-SHA384:ECDHE-ECDSA-CHACHA20-POLY1305:ECDHE-RSA-CHACHA20-POLY1305:DHE-RSA-AES128-GCM-SHA256:DHE-RSA-AES256-GCM-SHA384
	ssl-default-bind-ciphersuites TLS_AES_128_GCM_SHA256:TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256
	ssl-default-bind-options ssl-min-ver TLSv1.2 no-tls-tickets

defaults
	log	global
	mode	http
	option	httplog
	option	dontlognull
	timeout connect 5000
	timeout client  50000
	timeout server  50000
	errorfile 400 /etc/haproxy/errors/400.http
	errorfile 403 /etc/haproxy/errors/403.http
	errorfile 408 /etc/haproxy/errors/408.http
	errorfile 500 /etc/haproxy/errors/500.http
	errorfile 502 /etc/haproxy/errors/502.http
	errorfile 503 /etc/haproxy/errors/503.http
	errorfile 504 /etc/haproxy/errors/504.http

frontend proxy_pool
	bind {{.BindAddr}}
	mode tcp
	default_backend {{.BackendName}}

backend {{.BackendName}}
	mode tcp
	balance roundrobin
{{- range .Modems}}
	server {{.ID}} 127.0.0.1:{{.LocalPort}} check
{{- end}}
`

type configData struct {
	BindAddr    string
	BackendName string
	Modems      []ModemEntry
}

// RenderConfig renders haproxy.cfg for the given modem entries.
func (c *Client) RenderConfig(modems []ModemEntry) ([]byte, error) {
	for _, m := range modems {
		if err := validateServerID(m.ID); err != nil {
			return nil, err
		}
		if m.LocalPort < 1024 || m.LocalPort > 65535 {
			return nil, fmt.Errorf("invalid local port %d for modem %q", m.LocalPort, m.ID)
		}
	}
	bindAddr := strings.TrimSpace(c.BindAddr)
	if bindAddr == "" {
		bindAddr = DefaultBindAddr
	}
	tmpl, err := template.New("haproxy").Parse(configTmpl)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	err = tmpl.Execute(&buf, configData{
		BindAddr:    bindAddr,
		BackendName: c.backend(),
		Modems:      modems,
	})
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// UpdateConfig atomically regenerates haproxy.cfg and triggers a graceful reload.
func (c *Client) UpdateConfig(modems []ModemEntry) error {
	rendered, err := c.RenderConfig(modems)
	if err != nil {
		return err
	}
	cfgPath := c.ConfigPath
	if cfgPath == "" {
		cfgPath = DefaultConfigPath
	}

	dir := filepath.Dir(cfgPath)
	tmp, err := os.CreateTemp(dir, ".haproxy-*.cfg.tmp")
	if err != nil {
		return fmt.Errorf("creating temp haproxy config: %w", err)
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
	if err := tmp.Chmod(0644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, cfgPath); err != nil {
		return fmt.Errorf("writing haproxy config: %w", err)
	}
	cleanup = false

	reload := c.ReloadFn
	if reload == nil {
		reload = defaultReload
	}
	return reload(context.Background())
}

// Package-level helpers using the default client for backward compatibility.
var defaultClient = NewClient(DefaultBindAddr)

func GetStats() (map[string]ServerStats, error)  { return defaultClient.GetStats() }
func AddServer(id string, port int) error        { return defaultClient.AddServer(id, port) }
func SetMaintenance(id string, maint bool) error { return defaultClient.SetMaintenance(id, maint) }
func RemoveServer(id string) error               { return defaultClient.RemoveServer(id) }
func UpdateConfig(modems []ModemEntry) error     { return defaultClient.UpdateConfig(modems) }

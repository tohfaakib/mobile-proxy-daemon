package haproxy

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"text/template"
)

const (
	socketPath  = "/run/haproxy/admin.sock"
	configPath  = "/etc/haproxy/haproxy.cfg"
	backendName = "proxy_nodes"
)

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

// sendCommand sends a single command to the HAProxy Unix stats socket.
func sendCommand(cmd string) (string, error) {
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		return "", fmt.Errorf("HAProxy socket: %w", err)
	}
	defer conn.Close()

	fmt.Fprintf(conn, "%s\n", cmd)

	var buf bytes.Buffer
	if _, err := buf.ReadFrom(conn); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// GetStats returns per-server session counters keyed by server name (e.g. "modem1").
func GetStats() (map[string]ServerStats, error) {
	output, err := sendCommand("show stat")
	if err != nil {
		return nil, err
	}

	// HAProxy prefixes the CSV header with "# " — strip it.
	output = strings.TrimPrefix(output, "# ")
	r := csv.NewReader(strings.NewReader(output))
	rows, err := r.ReadAll()
	if err != nil || len(rows) < 2 {
		return nil, fmt.Errorf("parsing HAProxy stats CSV: %w", err)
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
		if len(row) <= stotCol {
			continue
		}
		if row[pxCol] != backendName || row[svCol] == "BACKEND" {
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

// AddServer registers a new modem in the HAProxy backend at runtime (no reload needed).
func AddServer(id string, port int) error {
	cmds := []string{
		fmt.Sprintf("add server %s/%s 127.0.0.1:%d", backendName, id, port),
		fmt.Sprintf("set server %s/%s state ready", backendName, id),
		fmt.Sprintf("enable health %s/%s", backendName, id),
	}
	for _, cmd := range cmds {
		if _, err := sendCommand(cmd); err != nil {
			return fmt.Errorf("HAProxy add server: %w", err)
		}
	}
	return nil
}

// SetMaintenance puts a server in or out of HAProxy maintenance mode instantly.
// In maintenance HAProxy stops routing traffic there — eliminates 502s during rotation.
func SetMaintenance(id string, maint bool) error {
	state := "ready"
	if maint {
		state = "maint"
	}
	_, err := sendCommand(fmt.Sprintf("set server %s/%s state %s", backendName, id, state))
	return err
}

// RemoveServer drains and disables a modem from the HAProxy backend at runtime.
func RemoveServer(id string) error {
	cmds := []string{
		fmt.Sprintf("set server %s/%s state drain", backendName, id),
		fmt.Sprintf("disable server %s/%s", backendName, id),
	}
	for _, cmd := range cmds {
		if _, err := sendCommand(cmd); err != nil {
			return fmt.Errorf("HAProxy remove server: %w", err)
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
	bind *:41234
	mode tcp
	default_backend proxy_nodes

backend proxy_nodes
	mode tcp
	balance roundrobin
{{- range .}}
	server {{.ID}} 127.0.0.1:{{.LocalPort}} check
{{- end}}
`

// UpdateConfig regenerates haproxy.cfg and does a graceful reload.
// Existing connections are preserved during the reload.
func UpdateConfig(modems []ModemEntry) error {
	tmpl, err := template.New("haproxy").Parse(configTmpl)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, modems); err != nil {
		return err
	}
	if err := os.WriteFile(configPath, buf.Bytes(), 0644); err != nil {
		return fmt.Errorf("writing haproxy config: %w", err)
	}
	return exec.Command("systemctl", "reload", "haproxy").Run()
}

package haproxy

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseStatsCSV(t *testing.T) {
	sample := `# pxname,svname,qcur,qmax,scur,smax,slim,stot,bin,bout
proxy_pool,FRONTEND,,,0,0,2000,10,0,0
proxy_nodes,modem1,0,0,2,5,,42,100,200
proxy_nodes,modem2,0,0,0,3,,15,50,60
proxy_nodes,BACKEND,0,0,2,5,200,57,150,260
other_backend,server1,0,0,1,1,,99,0,0
`
	stats, err := ParseStatsCSV(sample, "proxy_nodes")
	if err != nil {
		t.Fatalf("ParseStatsCSV failed: %v", err)
	}
	if len(stats) != 2 {
		t.Fatalf("expected 2 servers, got %d (%+v)", len(stats), stats)
	}
	if stats["modem1"].TotalSessions != 42 || stats["modem1"].CurrentSessions != 2 {
		t.Fatalf("unexpected modem1 stats: %+v", stats["modem1"])
	}
	if stats["modem2"].TotalSessions != 15 || stats["modem2"].CurrentSessions != 0 {
		t.Fatalf("unexpected modem2 stats: %+v", stats["modem2"])
	}
}

func TestUnixSocketCommands(t *testing.T) {
	// Use /tmp for short Unix socket path on macOS (104-char limit).
	dir, err := os.MkdirTemp("/tmp", "haproxy-sock-*")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(dir)

	sockPath := filepath.Join(dir, "admin.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen unix failed: %v", err)
	}
	defer ln.Close()

	var received []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			cmd := strings.TrimSpace(line)
			received = append(received, cmd)

			switch {
			case cmd == "show stat":
				_, _ = conn.Write([]byte("# pxname,svname,scur,stot\nproxy_nodes,modem1,1,7\n"))
			case strings.Contains(cmd, "badmodem"):
				_, _ = conn.Write([]byte("No such server.\n"))
			default:
				_, _ = conn.Write([]byte("\n"))
			}
			_ = conn.Close()
		}
	}()

	client := &Client{
		SocketPath:  sockPath,
		BackendName: "proxy_nodes",
		Timeout:     2 * time.Second,
	}

	stats, err := client.GetStats()
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	if stats["modem1"].TotalSessions != 7 {
		t.Fatalf("expected 7 sessions, got %+v", stats["modem1"])
	}

	if err := client.SetMaintenance("modem1", true); err != nil {
		t.Fatalf("SetMaintenance(true) failed: %v", err)
	}
	if err := client.SetMaintenance("badmodem", true); err == nil {
		t.Fatalf("expected HAProxy 'No such server' error, got nil")
	}
	if err := client.AddServer("modem2", 8082); err != nil {
		t.Fatalf("AddServer failed: %v", err)
	}
	if err := client.RemoveServer("modem2"); err != nil {
		t.Fatalf("RemoveServer failed: %v", err)
	}

	// Reject command injection in server ID
	if err := client.SetMaintenance("modem1\nshow info", true); err == nil {
		t.Fatalf("expected error for newline injection in server ID")
	}

	_ = ln.Close()
	<-done
}

func TestUpdateConfigAtomic(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "haproxy.cfg")
	reloaded := false

	client := &Client{
		ConfigPath:  cfgPath,
		BackendName: "proxy_nodes",
		BindAddr:    "127.0.0.1:41234",
		ReloadFn: func(ctx context.Context) error {
			reloaded = true
			return nil
		},
	}

	err := client.UpdateConfig([]ModemEntry{
		{ID: "modem1", LocalPort: 8081},
		{ID: "modem2", LocalPort: 8082},
	})
	if err != nil {
		t.Fatalf("UpdateConfig failed: %v", err)
	}
	if !reloaded {
		t.Fatalf("expected ReloadFn to be called")
	}

	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "bind 127.0.0.1:41234") {
		t.Fatalf("expected localhost bind in haproxy.cfg, got:\n%s", content)
	}
	if !strings.Contains(content, "server modem1 127.0.0.1:8081 check") {
		t.Fatalf("missing modem1 entry in haproxy.cfg")
	}
}

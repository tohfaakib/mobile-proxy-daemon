package modem

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"proxy-rotator/config"
	"proxy-rotator/haproxy"
)

// --- Mocks ---

type mockHAProxy struct {
	mu          sync.Mutex
	maintCalls  []string
	maintStates map[string]bool
}

func newMockHAProxy() *mockHAProxy {
	return &mockHAProxy{maintStates: make(map[string]bool)}
}

func (m *mockHAProxy) GetStats() (map[string]haproxy.ServerStats, error) { return nil, nil }
func (m *mockHAProxy) AddServer(id string, port int) error               { return nil }
func (m *mockHAProxy) RemoveServer(id string) error                      { return nil }
func (m *mockHAProxy) UpdateConfig(modems []haproxy.ModemEntry) error    { return nil }
func (m *mockHAProxy) SetMaintenance(id string, maint bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := "ready"
	if maint {
		state = "maint"
	}
	m.maintCalls = append(m.maintCalls, id+":"+state)
	m.maintStates[id] = maint
	return nil
}

type mockHuawei struct {
	fetchErr   error
	rebootErr  error
	webUp      bool
	lteUp      bool
	lteErr     error
	rebootHits int
}

func (m *mockHuawei) FetchTokens(ctx context.Context, gatewayIP string) (string, string, error) {
	if m.fetchErr != nil {
		return "", "", m.fetchErr
	}
	return "SESS123", "TOK456", nil
}
func (m *mockHuawei) SendRebootCommand(ctx context.Context, gatewayIP, sessionID, token string) error {
	m.rebootHits++
	return m.rebootErr
}
func (m *mockHuawei) CheckWebUp(ctx context.Context, gatewayIP string) (bool, error) {
	return m.webUp, nil
}
func (m *mockHuawei) CheckLTEConnected(ctx context.Context, gatewayIP string) (bool, error) {
	return m.lteUp, m.lteErr
}

type mockNetwork struct {
	localIP    string
	recoverErr error
}

func (m *mockNetwork) WakeAllInterfaces(ctx context.Context) error     { return nil }
func (m *mockNetwork) WakeMissingInterfaces(ctx context.Context) error { return nil }
func (m *mockNetwork) RecoverInterface(ctx context.Context, gatewayIP, tableName string) (string, error) {
	if m.recoverErr != nil {
		return "", m.recoverErr
	}
	return m.localIP, nil
}

type mockProxy3 struct {
	calls int
	err   error
}

func (m *mockProxy3) Regenerate(ctx context.Context, modems []*Modem) error {
	m.calls++
	return m.err
}

func fastTimings() Timings {
	return Timings{
		PowerDownWait: 1 * time.Millisecond,
		BootTimeout:   50 * time.Millisecond,
		LTETimeout:    50 * time.Millisecond,
		PollInterval:  5 * time.Millisecond,
	}
}

// --- Huawei HTTP Client Tests ---

func TestHuaweiHTTPClientSuccessAndErrors(t *testing.T) {
	var rebootShouldError bool
	var lteStatus string = "901"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/webserver/SesTokInfo":
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><response><SesInfo>SessionID=abc123</SesInfo><TokInfo>tok999</TokInfo></response>`))
		case "/api/monitoring/status":
			if r.Header.Get("Cookie") != "SessionID=abc123" || r.Header.Get("__RequestVerificationToken") != "tok999" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><response><ConnectionStatus>` + lteStatus + `</ConnectionStatus></response>`))
		case "/api/device/control":
			if rebootShouldError {
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><error><code>125002</code></error>`))
				return
			}
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><response>OK</response>`))
		case "/":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	hostPort := u.Host
	client := &HTTPHuaweiClient{Client: srv.Client()}
	ctx := context.Background()

	sess, tok, err := client.FetchTokens(ctx, hostPort)
	if err != nil {
		t.Fatalf("FetchTokens failed: %v", err)
	}
	if sess != "abc123" || tok != "tok999" {
		t.Fatalf("unexpected tokens: sess=%q tok=%q", sess, tok)
	}

	up, err := client.CheckWebUp(ctx, hostPort)
	if err != nil || !up {
		t.Fatalf("expected web up, got up=%v err=%v", up, err)
	}

	connected, err := client.CheckLTEConnected(ctx, hostPort)
	if err != nil || !connected {
		t.Fatalf("expected LTE connected (901), got connected=%v err=%v", connected, err)
	}

	lteStatus = "902"
	connected, err = client.CheckLTEConnected(ctx, hostPort)
	if err != nil || connected {
		t.Fatalf("expected LTE disconnected (902), got connected=%v err=%v", connected, err)
	}

	if err := client.SendRebootCommand(ctx, hostPort, sess, tok); err != nil {
		t.Fatalf("SendRebootCommand failed: %v", err)
	}

	// Verify Huawei XML <error> on HTTP 200 is caught as an error
	rebootShouldError = true
	if err := client.SendRebootCommand(ctx, hostPort, sess, tok); err == nil || !strings.Contains(err.Error(), "125002") {
		t.Fatalf("expected error code 125002, got %v", err)
	}
}

// --- Network Parsing Tests ---

func TestNetworkParsers(t *testing.T) {
	linkOut := `1: lo: <LOOPBACK,UP> mtu 65536
2: eth0: <BROADCAST,UP> mtu 1500
3: eth1: <BROADCAST,UP> mtu 1500
4: usb0@if5: <BROADCAST,UP> mtu 1500
5: enx0c5b8f279a64: <BROADCAST,UP> mtu 1500
`
	ifaces := ParseUSBInterfaces(linkOut)
	if len(ifaces) != 3 || ifaces[0] != "eth1" || ifaces[1] != "usb0" || ifaces[2] != "enx0c5b8f279a64" {
		t.Fatalf("unexpected USB interfaces: %v", ifaces)
	}

	addrOut := `2: eth0    inet 192.168.1.50/24 brd 192.168.1.255 scope global eth0
3: eth1    inet 192.168.69.100/24 brd 192.168.69.255 scope global eth1
`
	ip, iface, ok := FindInterfaceBySubnet(addrOut, "192.168.69.")
	if !ok || ip != "192.168.69.100" || iface != "eth1" {
		t.Fatalf("unexpected FindInterfaceBySubnet: ip=%q iface=%q ok=%v", ip, iface, ok)
	}

	ruleOut := `0:	from all lookup local
32765:	from 192.168.69.100 lookup modem1
32766:	from all lookup main
`
	if !HasRule(ruleOut, "192.168.69.100", "modem1") {
		t.Fatalf("expected HasRule to find existing rule")
	}
	if HasRule(ruleOut, "192.168.69.101", "modem1") {
		t.Fatalf("expected HasRule to return false for missing IP")
	}
}

// --- 3proxy Config Tests ---

func TestThreeProxyManagerAuthAndIdempotency(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "3proxy.cfg")
	restarts := 0

	pm := &ThreeProxyManager{
		ConfigPath: cfgPath,
		Users:      []config.ProxyUser{{Username: "alice", Password: "secret"}},
		RestartFn: func(ctx context.Context) error {
			restarts++
			return nil
		},
	}

	m1 := New("modem1", "192.168.11.1", "modem1", 8081)
	m1.SetLocalIP("192.168.11.100")

	if err := pm.Regenerate(context.Background(), []*Modem{m1}); err != nil {
		t.Fatalf("first Regenerate failed: %v", err)
	}
	if restarts != 1 {
		t.Fatalf("expected 1 restart, got %d", restarts)
	}

	// Second call with identical state must skip restart
	if err := pm.Regenerate(context.Background(), []*Modem{m1}); err != nil {
		t.Fatalf("second Regenerate failed: %v", err)
	}
	if restarts != 1 {
		t.Fatalf("expected restart to be skipped when config unchanged, got %d", restarts)
	}

	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("expected 0600 permissions for authenticated 3proxy.cfg, got %o", info.Mode().Perm())
	}

	data, _ := os.ReadFile(cfgPath)
	content := string(data)
	if !strings.Contains(content, "auth strong") || !strings.Contains(content, "users alice:CL:secret") || !strings.Contains(content, "allow alice") {
		t.Fatalf("expected auth strong directives in 3proxy.cfg:\n%s", content)
	}
}

// --- Rotation & Recovery State Machine Tests ---

func TestRotateSuccessCallsMaintenanceOnceEachWay(t *testing.T) {
	hp := newMockHAProxy()
	hw := &mockHuawei{webUp: true, lteUp: true}
	netMgr := &mockNetwork{localIP: "192.168.11.100"}
	p3 := &mockProxy3{}

	pool := NewPoolWithDeps(Dependencies{
		HAProxy: hp,
		Huawei:  hw,
		Network: netMgr,
		Proxy3:  p3,
		Timings: fastTimings(),
	})

	m1 := New("modem1", "192.168.11.1", "modem1", 8081)
	m2 := New("modem2", "192.168.12.1", "modem2", 8082)
	pool.Add(m1)
	pool.Add(m2)

	if err := m1.Rotate(context.Background(), pool); err != nil {
		t.Fatalf("Rotate failed: %v", err)
	}
	if m1.GetStatus() != StatusOnline {
		t.Fatalf("expected ONLINE, got %s", m1.GetStatus())
	}
	if m1.GetLocalIP() != "192.168.11.100" {
		t.Fatalf("expected localIP 192.168.11.100, got %q", m1.GetLocalIP())
	}
	if len(hp.maintCalls) != 2 || hp.maintCalls[0] != "modem1:maint" || hp.maintCalls[1] != "modem1:ready" {
		t.Fatalf("expected exactly [modem1:maint, modem1:ready], got %v", hp.maintCalls)
	}
}

func TestRotateFailureKeepsModemInMaintenance(t *testing.T) {
	hp := newMockHAProxy()
	hw := &mockHuawei{webUp: true, lteUp: false, lteErr: errors.New("no signal")}
	netMgr := &mockNetwork{localIP: "192.168.11.100"}
	p3 := &mockProxy3{}

	pool := NewPoolWithDeps(Dependencies{
		HAProxy: hp,
		Huawei:  hw,
		Network: netMgr,
		Proxy3:  p3,
		Timings: fastTimings(),
	})

	m1 := New("modem1", "192.168.11.1", "modem1", 8081)
	m2 := New("modem2", "192.168.12.1", "modem2", 8082)
	pool.Add(m1)
	pool.Add(m2)

	if err := m1.Rotate(context.Background(), pool); err == nil {
		t.Fatalf("expected Rotate to fail when LTE never connects")
	}
	if m1.GetStatus() != StatusOffline {
		t.Fatalf("expected OFFLINE after failed rotation, got %s", m1.GetStatus())
	}
	if m1.GetLastError() == "" {
		t.Fatalf("expected non-empty lastError on failed rotation")
	}
	if !hp.maintStates["modem1"] {
		t.Fatalf("CRITICAL REGRESSION: failed modem must stay in HAProxy maintenance mode, calls=%v", hp.maintCalls)
	}

	// Recover should bring it back ONLINE and clear maintenance
	if err := m1.Recover(context.Background(), pool); err != nil {
		t.Fatalf("Recover failed: %v", err)
	}
	if m1.GetStatus() != StatusOnline || m1.GetLastError() != "" {
		t.Fatalf("expected ONLINE with cleared error after Recover, got status=%s err=%q", m1.GetStatus(), m1.GetLastError())
	}
	if hp.maintStates["modem1"] {
		t.Fatalf("expected HAProxy maintenance cleared after Recover")
	}
}

func TestRotateSingleModemSkipsMaintenance(t *testing.T) {
	hp := newMockHAProxy()
	hw := &mockHuawei{webUp: true, lteUp: true}
	pool := NewPoolWithDeps(Dependencies{
		HAProxy: hp,
		Huawei:  hw,
		Network: &mockNetwork{localIP: "192.168.11.100"},
		Proxy3:  &mockProxy3{},
		Timings: fastTimings(),
	})
	m1 := New("modem1", "192.168.11.1", "modem1", 8081)
	pool.Add(m1)

	if err := m1.Rotate(context.Background(), pool); err != nil {
		t.Fatalf("Rotate failed: %v", err)
	}
	if len(hp.maintCalls) != 0 {
		t.Fatalf("expected no maintenance calls when only 1 modem exists, got %v", hp.maintCalls)
	}
}

func TestLinuxNetworkManagerRecoverInterfaceNoShell(t *testing.T) {
	var commands []string
	nm := &LinuxNetworkManager{
		CmdTimeout: time.Second,
		PollDelay:  time.Millisecond,
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cmd := name + " " + strings.Join(args, " ")
			commands = append(commands, cmd)
			switch {
			case name == "ip" && len(args) >= 3 && args[0] == "-o" && args[1] == "link":
				return []byte("2: eth0: <UP>\n3: eth1: <UP>\n"), nil
			case name == "ip" && len(args) >= 3 && args[0] == "-4" && args[2] == "addr":
				return []byte("3: eth1    inet 192.168.69.100/24 brd 192.168.69.255 scope global eth1\n"), nil
			case name == "ip" && len(args) >= 2 && args[0] == "rule" && args[1] == "show":
				return []byte("0:\tfrom all lookup local\n"), nil
			default:
				return nil, nil
			}
		},
	}

	ip, err := nm.RecoverInterface(context.Background(), "192.168.69.1", "modem1")
	if err != nil {
		t.Fatalf("RecoverInterface failed: %v", err)
	}
	if ip != "192.168.69.100" {
		t.Fatalf("expected 192.168.69.100, got %q", ip)
	}

	joined := strings.Join(commands, "\n")
	if strings.Contains(joined, "bash") {
		t.Fatalf("expected zero bash invocations, got:\n%s", joined)
	}
	if !strings.Contains(joined, "ip route replace default via 192.168.69.1 dev eth1 table modem1") {
		t.Fatalf("expected ip route replace command, got:\n%s", joined)
	}
	if !strings.Contains(joined, "ip rule add from 192.168.69.100 table modem1") {
		t.Fatalf("expected ip rule add command, got:\n%s", joined)
	}
}

func TestRotateHonorsContextCancellation(t *testing.T) {
	hp := newMockHAProxy()
	hw := &mockHuawei{webUp: false, lteUp: false}
	pool := NewPoolWithDeps(Dependencies{
		HAProxy: hp,
		Huawei:  hw,
		Network: &mockNetwork{localIP: "192.168.11.100"},
		Proxy3:  &mockProxy3{},
		Timings: Timings{
			PowerDownWait: 5 * time.Second,
			BootTimeout:   5 * time.Second,
			LTETimeout:    5 * time.Second,
			PollInterval:  10 * time.Millisecond,
		},
	})
	m1 := New("modem1", "192.168.11.1", "modem1", 8081)
	pool.Add(m1)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	err := m1.Rotate(ctx, pool)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}

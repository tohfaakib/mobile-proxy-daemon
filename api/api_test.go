package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"proxy-rotator/config"
	"proxy-rotator/haproxy"
	"proxy-rotator/modem"
)

type stubHAProxy struct {
	mu      sync.Mutex
	added   []string
	removed []string
	updates int
}

func (s *stubHAProxy) GetStats() (map[string]haproxy.ServerStats, error) { return nil, nil }
func (s *stubHAProxy) SetMaintenance(id string, maint bool) error        { return nil }
func (s *stubHAProxy) AddServer(id string, port int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.added = append(s.added, id)
	return nil
}
func (s *stubHAProxy) RemoveServer(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removed = append(s.removed, id)
	return nil
}
func (s *stubHAProxy) UpdateConfig(modems []haproxy.ModemEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updates++
	return nil
}

type stubNetwork struct{}

func (stubNetwork) WakeAllInterfaces(ctx context.Context) error     { return nil }
func (stubNetwork) WakeMissingInterfaces(ctx context.Context) error { return nil }
func (stubNetwork) RecoverInterface(ctx context.Context, gatewayIP, tableName string) (string, error) {
	return "192.168.11.100", nil
}

type stubProxy3 struct{}

func (stubProxy3) Regenerate(ctx context.Context, modems []*modem.Modem) error { return nil }

func newTestServer(t *testing.T, auth AuthConfig) (http.Handler, *modem.Pool, *stubHAProxy) {
	t.Helper()
	hp := &stubHAProxy{}
	pool := modem.NewPoolWithDeps(modem.Dependencies{
		HAProxy: hp,
		Network: stubNetwork{},
		Proxy3:  stubProxy3{},
	})
	pool.Add(modem.New("modem1", "192.168.11.1", "modem1", 8081))

	cfg := &config.Config{
		IdleTimeoutMinutes: 5,
		Modems: []*config.ModemConfig{
			{ID: "modem1", GatewayIP: "192.168.11.1", TableName: "modem1", LocalPort: 8081},
		},
	}
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	var wg sync.WaitGroup
	srv := NewServer(context.Background(), pool, cfg, cfgPath, hp, auth, &wg)
	t.Cleanup(func() { wg.Wait() })
	return srv, pool, hp
}

func TestAuthFailClosedWhenSecretUnset(t *testing.T) {
	srv, _, _ := newTestServer(t, AuthConfig{})

	// Health check works without auth
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got %d", rec.Code)
	}

	// Mutating endpoint must return 503 when API_SECRET_KEY is not set
	req = httptest.NewRequest(http.MethodPost, "/api/rotation/disable", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when API_SECRET_KEY unset, got %d", rec.Code)
	}
}

func TestBearerAuthAndModemCRUD(t *testing.T) {
	srv, pool, hp := newTestServer(t, AuthConfig{SecretKey: "super-secret"})

	// Missing bearer token -> 401
	req := httptest.NewRequest(http.MethodPost, "/api/rotation/disable", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	// Wrong bearer token -> 401
	req = httptest.NewRequest(http.MethodPost, "/api/rotation/disable", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong token, got %d", rec.Code)
	}

	// Valid bearer token -> 200
	req = httptest.NewRequest(http.MethodPost, "/api/rotation/disable", nil)
	req.Header.Set("Authorization", "Bearer super-secret")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid token, got %d", rec.Code)
	}
	m1, _ := pool.Get("modem1")
	if m1.GetAutoRotate() {
		t.Fatalf("expected autoRotate=false after disable")
	}

	// Reject shell injection in POST /api/modems
	badBody := `{"id":"modem2;id","gateway_ip":"192.168.12.1","table_name":"modem2","local_port":8082}`
	req = httptest.NewRequest(http.MethodPost, "/api/modems", bytes.NewBufferString(badBody))
	req.Header.Set("Authorization", "Bearer super-secret")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for injection modem id, got %d", rec.Code)
	}

	// Reject duplicate port -> 409
	dupPortBody := `{"id":"modem2","gateway_ip":"192.168.12.1","table_name":"modem2","local_port":8081}`
	req = httptest.NewRequest(http.MethodPost, "/api/modems", bytes.NewBufferString(dupPortBody))
	req.Header.Set("Authorization", "Bearer super-secret")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate port, got %d", rec.Code)
	}

	// Valid add -> 201
	goodBody := `{"id":"modem2","gateway_ip":"192.168.12.1","table_name":"modem2","local_port":8082}`
	req = httptest.NewRequest(http.MethodPost, "/api/modems", bytes.NewBufferString(goodBody))
	req.Header.Set("Authorization", "Bearer super-secret")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for valid add, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Verify list returns 2 modems
	req = httptest.NewRequest(http.MethodGet, "/api/modems", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var snaps []modem.Snapshot
	if err := json.NewDecoder(rec.Body).Decode(&snaps); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if len(snaps) != 2 {
		t.Fatalf("expected 2 modems, got %d", len(snaps))
	}

	// Delete modem2 -> 204
	req = httptest.NewRequest(http.MethodDelete, "/api/modems/modem2", nil)
	req.Header.Set("Authorization", "Bearer super-secret")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 on delete, got %d", rec.Code)
	}
	if pool.Count() != 1 || len(hp.added) != 1 || len(hp.removed) != 1 {
		t.Fatalf("unexpected pool/haproxy state after delete")
	}
}

func TestConcurrentModemAPIAccess(t *testing.T) {
	srv, _, _ := newTestServer(t, AuthConfig{SecretKey: "secret"})
	var wg sync.WaitGroup

	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/modems", nil)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent GET /api/modems returned %d", rec.Code)
			}

			req2 := httptest.NewRequest(http.MethodPost, "/api/rotation/enable", nil)
			req2.Header.Set("Authorization", "Bearer secret")
			rec2 := httptest.NewRecorder()
			srv.ServeHTTP(rec2, req2)
			if rec2.Code != http.StatusOK {
				t.Errorf("concurrent POST /api/rotation/enable returned %d", rec2.Code)
			}
		}(i)
	}
	wg.Wait()
}

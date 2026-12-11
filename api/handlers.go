package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"

	"proxy-rotator/config"
	"proxy-rotator/haproxy"
	"proxy-rotator/modem"
)

const maxRequestBodyBytes = 1 << 20 // 1 MiB

type handler struct {
	ctx        context.Context
	pool       *modem.Pool
	cfg        *config.Config
	cfgMu      sync.Mutex
	configPath string
	haproxy    haproxy.Controller
	auth       AuthConfig
	wg         *sync.WaitGroup
}

func (h *handler) spawn(fn func()) {
	if h.wg != nil {
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			fn()
		}()
		return
	}
	go fn()
}

// --- Health check ---

func (h *handler) healthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":        "ok",
		"modems_total":  h.pool.Count(),
		"modems_online": h.pool.OnlineCount(),
	})
}

// --- Modem listing ---

func (h *handler) listModems(w http.ResponseWriter, r *http.Request) {
	snaps := make([]modem.Snapshot, 0, h.pool.Count())
	for _, m := range h.pool.All() {
		snaps = append(snaps, m.Snap())
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(snaps)
}

// --- Rotation control ---

func (h *handler) rotateModem(w http.ResponseWriter, r *http.Request) {
	if !h.requireAuth(w, r) {
		return
	}
	m, ok := h.resolveModem(w, r.PathValue("id"))
	if !ok {
		return
	}
	h.spawn(func() {
		_ = m.Rotate(h.ctx, h.pool)
	})
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte("rotation triggered"))
}

func (h *handler) recoverModem(w http.ResponseWriter, r *http.Request) {
	if !h.requireAuth(w, r) {
		return
	}
	m, ok := h.resolveModem(w, r.PathValue("id"))
	if !ok {
		return
	}
	h.spawn(func() {
		if err := m.Recover(h.ctx, h.pool); err != nil {
			slog.Error("modem recover failed", "modem", m.ID, "error", err)
		}
	})
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte("recovery triggered"))
}

// --- Auto-rotation switches ---

func (h *handler) enableModemRotation(w http.ResponseWriter, r *http.Request) {
	if !h.requireAuth(w, r) {
		return
	}
	m, ok := h.resolveModem(w, r.PathValue("id"))
	if !ok {
		return
	}
	m.SetAutoRotate(true)
	_, _ = w.Write([]byte("auto-rotation enabled for " + m.ID))
}

func (h *handler) disableModemRotation(w http.ResponseWriter, r *http.Request) {
	if !h.requireAuth(w, r) {
		return
	}
	m, ok := h.resolveModem(w, r.PathValue("id"))
	if !ok {
		return
	}
	m.SetAutoRotate(false)
	_, _ = w.Write([]byte("auto-rotation disabled for " + m.ID))
}

func (h *handler) enableAllRotation(w http.ResponseWriter, r *http.Request) {
	if !h.requireAuth(w, r) {
		return
	}
	for _, m := range h.pool.All() {
		m.SetAutoRotate(true)
	}
	_, _ = w.Write([]byte("auto-rotation enabled for all modems"))
}

func (h *handler) disableAllRotation(w http.ResponseWriter, r *http.Request) {
	if !h.requireAuth(w, r) {
		return
	}
	for _, m := range h.pool.All() {
		m.SetAutoRotate(false)
	}
	_, _ = w.Write([]byte("auto-rotation disabled for all modems"))
}

// --- Dynamic modem management ---

func (h *handler) addModem(w http.ResponseWriter, r *http.Request) {
	if !h.requireAuth(w, r) {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var mc config.ModemConfig
	if err := json.NewDecoder(r.Body).Decode(&mc); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if err := mc.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := h.pool.Get(mc.ID); err == nil {
		http.Error(w, "modem id already exists", http.StatusConflict)
		return
	}
	if h.pool.HasPort(mc.LocalPort) {
		http.Error(w, "local_port already in use by another modem", http.StatusConflict)
		return
	}
	if h.pool.HasGateway(mc.GatewayIP) {
		http.Error(w, "gateway_ip already in use by another modem", http.StatusConflict)
		return
	}
	if h.pool.HasTable(mc.TableName) {
		http.Error(w, "table_name already in use by another modem", http.StatusConflict)
		return
	}

	m := modem.New(mc.ID, mc.GatewayIP, mc.TableName, mc.LocalPort)
	h.pool.Add(m)

	// Register with HAProxy immediately — it starts health-checking right away.
	if err := h.haproxy.AddServer(mc.ID, mc.LocalPort); err != nil {
		slog.Warn("HAProxy add server failed", "modem", mc.ID, "error", err)
	}

	h.saveConfig()

	// Trigger recovery so routing tables and 3proxy are set up for this modem.
	h.spawn(func() {
		if err := m.Recover(h.ctx, h.pool); err != nil {
			slog.Error("initial modem recovery failed", "modem", m.ID, "error", err)
		}
	})

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(m.Snap())
}

func (h *handler) removeModem(w http.ResponseWriter, r *http.Request) {
	if !h.requireAuth(w, r) {
		return
	}

	id := r.PathValue("id")
	if _, err := h.pool.Get(id); err != nil {
		http.Error(w, "modem not found", http.StatusNotFound)
		return
	}

	// Drain from HAProxy before removing so active connections finish gracefully.
	if err := h.haproxy.RemoveServer(id); err != nil {
		slog.Warn("HAProxy remove server failed", "modem", id, "error", err)
	}

	_ = h.pool.Remove(id)
	h.saveConfig()

	if err := h.pool.Regenerate3Proxy(h.ctx); err != nil {
		slog.Warn("3proxy update after remove failed", "modem", id, "error", err)
	}

	w.WriteHeader(http.StatusNoContent)
}

// --- Legacy endpoints (backward compatibility) ---

func (h *handler) legacyRotate(w http.ResponseWriter, r *http.Request) {
	if !h.requireAuth(w, r) {
		return
	}
	m, ok := h.resolveModem(w, r.URL.Query().Get("id"))
	if !ok {
		return
	}
	h.spawn(func() {
		_ = m.Rotate(h.ctx, h.pool)
	})
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte("rotation triggered for " + m.ID))
}

func (h *handler) legacyRecover(w http.ResponseWriter, r *http.Request) {
	if !h.requireAuth(w, r) {
		return
	}
	m, ok := h.resolveModem(w, r.URL.Query().Get("id"))
	if !ok {
		return
	}
	h.spawn(func() {
		if err := m.Recover(h.ctx, h.pool); err != nil {
			slog.Error("modem recover failed", "modem", m.ID, "error", err)
		}
	})
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte("recovery triggered for " + m.ID))
}

// --- Helpers ---

func (h *handler) resolveModem(w http.ResponseWriter, id string) (*modem.Modem, bool) {
	if id == "" {
		http.Error(w, "modem id required", http.StatusBadRequest)
		return nil, false
	}
	m, err := h.pool.Get(id)
	if err != nil {
		http.Error(w, "modem not found", http.StatusNotFound)
		return nil, false
	}
	return m, true
}

// saveConfig persists the current pool state to config.json and regenerates haproxy.cfg.
func (h *handler) saveConfig() {
	h.cfgMu.Lock()
	defer h.cfgMu.Unlock()

	all := h.pool.All()

	h.cfg.Modems = make([]*config.ModemConfig, len(all))
	haproxyEntries := make([]haproxy.ModemEntry, len(all))
	for i, m := range all {
		snap := m.Snap()
		h.cfg.Modems[i] = &config.ModemConfig{
			ID:        snap.ID,
			GatewayIP: snap.GatewayIP,
			TableName: snap.TableName,
			LocalPort: snap.LocalPort,
		}
		haproxyEntries[i] = haproxy.ModemEntry{ID: snap.ID, LocalPort: snap.LocalPort}
	}

	if err := config.Save(h.configPath, h.cfg); err != nil {
		slog.Error("config save failed", "path", h.configPath, "error", err)
	}

	// Regenerate and soft-reload haproxy.cfg so the change survives HAProxy restarts.
	if err := h.haproxy.UpdateConfig(haproxyEntries); err != nil {
		slog.Error("HAProxy config update failed", "error", err)
	}
}

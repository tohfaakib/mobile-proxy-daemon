package api

import (
	"encoding/json"
	"log"
	"net/http"

	"proxy-rotator/config"
	"proxy-rotator/haproxy"
	"proxy-rotator/modem"
)

type handler struct {
	pool       *modem.Pool
	cfg        *config.Config
	configPath string
}

// --- Modem listing ---

func (h *handler) listModems(w http.ResponseWriter, r *http.Request) {
	snaps := make([]modem.Snapshot, 0, h.pool.Count())
	for _, m := range h.pool.All() {
		snaps = append(snaps, m.Snap())
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(snaps)
}

// --- Rotation control ---

func (h *handler) rotateModem(w http.ResponseWriter, r *http.Request) {
	if !authOK(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	m, ok := h.resolveModem(w, r.PathValue("id"))
	if !ok {
		return
	}
	go m.Rotate(h.pool)
	w.WriteHeader(http.StatusAccepted)
	w.Write([]byte("rotation triggered"))
}

func (h *handler) recoverModem(w http.ResponseWriter, r *http.Request) {
	if !authOK(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	m, ok := h.resolveModem(w, r.PathValue("id"))
	if !ok {
		return
	}
	go func() {
		if err := m.Recover(h.pool); err != nil {
			log.Printf("[%s] recover failed: %v", m.ID, err)
		}
	}()
	w.WriteHeader(http.StatusAccepted)
	w.Write([]byte("recovery triggered"))
}

// --- Auto-rotation switches ---

func (h *handler) enableModemRotation(w http.ResponseWriter, r *http.Request) {
	if !authOK(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	m, ok := h.resolveModem(w, r.PathValue("id"))
	if !ok {
		return
	}
	m.SetAutoRotate(true)
	w.Write([]byte("auto-rotation enabled for " + m.ID))
}

func (h *handler) disableModemRotation(w http.ResponseWriter, r *http.Request) {
	if !authOK(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	m, ok := h.resolveModem(w, r.PathValue("id"))
	if !ok {
		return
	}
	m.SetAutoRotate(false)
	w.Write([]byte("auto-rotation disabled for " + m.ID))
}

func (h *handler) enableAllRotation(w http.ResponseWriter, r *http.Request) {
	if !authOK(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	for _, m := range h.pool.All() {
		m.SetAutoRotate(true)
	}
	w.Write([]byte("auto-rotation enabled for all modems"))
}

func (h *handler) disableAllRotation(w http.ResponseWriter, r *http.Request) {
	if !authOK(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	for _, m := range h.pool.All() {
		m.SetAutoRotate(false)
	}
	w.Write([]byte("auto-rotation disabled for all modems"))
}

// --- Dynamic modem management ---

func (h *handler) addModem(w http.ResponseWriter, r *http.Request) {
	if !authOK(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var mc config.ModemConfig
	if err := json.NewDecoder(r.Body).Decode(&mc); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if mc.ID == "" || mc.GatewayIP == "" || mc.TableName == "" || mc.LocalPort == 0 {
		http.Error(w, "id, gateway_ip, table_name, and local_port are required", http.StatusBadRequest)
		return
	}
	if _, err := h.pool.Get(mc.ID); err == nil {
		http.Error(w, "modem id already exists", http.StatusConflict)
		return
	}

	m := modem.New(mc.ID, mc.GatewayIP, mc.TableName, mc.LocalPort)
	h.pool.Add(m)

	// Register with HAProxy immediately — it starts health-checking right away.
	if err := haproxy.AddServer(mc.ID, mc.LocalPort); err != nil {
		log.Printf("[api] HAProxy add server failed: %v", err)
	}

	h.saveConfig()

	// Trigger recovery so routing tables and 3proxy are set up for this modem.
	go func() {
		if err := m.Recover(h.pool); err != nil {
			log.Printf("[%s] initial recovery failed: %v", m.ID, err)
		}
	}()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(m.Snap())
}

func (h *handler) removeModem(w http.ResponseWriter, r *http.Request) {
	if !authOK(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	id := r.PathValue("id")
	if _, err := h.pool.Get(id); err != nil {
		http.Error(w, "modem not found", http.StatusNotFound)
		return
	}

	// Drain from HAProxy before removing so active connections finish gracefully.
	if err := haproxy.RemoveServer(id); err != nil {
		log.Printf("[api] HAProxy remove server failed: %v", err)
	}

	h.pool.Remove(id)
	h.saveConfig()

	if err := h.pool.Regenerate3Proxy(); err != nil {
		log.Printf("[api] 3proxy update after remove failed: %v", err)
	}

	w.WriteHeader(http.StatusNoContent)
}

// --- Legacy endpoints (backward compatibility) ---

func (h *handler) legacyRotate(w http.ResponseWriter, r *http.Request) {
	if !authOK(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	m, ok := h.resolveModem(w, r.URL.Query().Get("id"))
	if !ok {
		return
	}
	go m.Rotate(h.pool)
	w.WriteHeader(http.StatusAccepted)
	w.Write([]byte("rotation triggered for " + m.ID))
}

func (h *handler) legacyRecover(w http.ResponseWriter, r *http.Request) {
	if !authOK(r) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	m, ok := h.resolveModem(w, r.URL.Query().Get("id"))
	if !ok {
		return
	}
	go func() {
		if err := m.Recover(h.pool); err != nil {
			log.Printf("[%s] recover failed: %v", m.ID, err)
		}
	}()
	w.WriteHeader(http.StatusAccepted)
	w.Write([]byte("recovery triggered for " + m.ID))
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
		log.Printf("[api] config save failed: %v", err)
	}

	// Regenerate and soft-reload haproxy.cfg so the change survives HAProxy restarts.
	if err := haproxy.UpdateConfig(haproxyEntries); err != nil {
		log.Printf("[api] HAProxy config update failed: %v", err)
	}
}

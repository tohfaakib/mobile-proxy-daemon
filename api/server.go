package api

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"
	"sync"

	"proxy-rotator/config"
	"proxy-rotator/haproxy"
	"proxy-rotator/modem"
)

// AuthConfig controls bearer token authentication for mutating API endpoints.
type AuthConfig struct {
	SecretKey            string
	AllowUnauthenticated bool
}

// NewServer wires all HTTP routes and returns the handler.
// If wg is non-nil, background rotate/recover goroutines are tracked in it for graceful shutdown.
func NewServer(
	ctx context.Context,
	pool *modem.Pool,
	cfg *config.Config,
	configPath string,
	haproxyCtrl haproxy.Controller,
	authCfg AuthConfig,
	wg *sync.WaitGroup,
) http.Handler {
	if ctx == nil {
		ctx = context.Background()
	}
	if haproxyCtrl == nil {
		haproxyCtrl = haproxy.NewClient(cfg.EffectiveHAProxyBindAddr())
	}

	h := &handler{
		ctx:        ctx,
		pool:       pool,
		cfg:        cfg,
		configPath: configPath,
		haproxy:    haproxyCtrl,
		auth:       authCfg,
		wg:         wg,
	}
	mux := http.NewServeMux()

	// Health check (unauthenticated)
	mux.HandleFunc("GET /healthz", h.healthz)

	// REST API
	mux.HandleFunc("GET /api/modems", h.listModems)
	mux.HandleFunc("POST /api/modems", h.addModem)
	mux.HandleFunc("DELETE /api/modems/{id}", h.removeModem)
	mux.HandleFunc("POST /api/modems/{id}/rotate", h.rotateModem)
	mux.HandleFunc("POST /api/modems/{id}/recover", h.recoverModem)
	mux.HandleFunc("POST /api/modems/{id}/rotation/enable", h.enableModemRotation)
	mux.HandleFunc("POST /api/modems/{id}/rotation/disable", h.disableModemRotation)
	mux.HandleFunc("POST /api/rotation/enable", h.enableAllRotation)
	mux.HandleFunc("POST /api/rotation/disable", h.disableAllRotation)

	// Legacy endpoints — kept for backward compatibility with existing scrapers
	mux.HandleFunc("GET /api/status", h.listModems)
	mux.HandleFunc("GET /api/rotate", h.legacyRotate)
	mux.HandleFunc("GET /api/recover", h.legacyRecover)

	return mux
}

func (h *handler) requireAuth(w http.ResponseWriter, r *http.Request) bool {
	if h.auth.SecretKey == "" {
		if h.auth.AllowUnauthenticated {
			return true
		}
		http.Error(w, "API_SECRET_KEY is not configured; set API_SECRET_KEY or ALLOW_UNAUTHENTICATED_API=true", http.StatusServiceUnavailable)
		return false
	}

	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return false
	}
	token := header[len(prefix):]
	if subtle.ConstantTimeCompare([]byte(token), []byte(h.auth.SecretKey)) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

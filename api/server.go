package api

import (
	"net/http"
	"os"

	"proxy-rotator/config"
	"proxy-rotator/modem"
)

// NewServer wires all HTTP routes and returns the handler.
func NewServer(pool *modem.Pool, cfg *config.Config, configPath string) http.Handler {
	h := &handler{pool: pool, cfg: cfg, configPath: configPath}
	mux := http.NewServeMux()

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

func authOK(r *http.Request) bool {
	key := os.Getenv("API_SECRET_KEY")
	if key == "" {
		return true
	}
	return r.Header.Get("Authorization") == "Bearer "+key
}

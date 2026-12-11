package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"proxy-rotator/api"
	"proxy-rotator/config"
	"proxy-rotator/haproxy"
	"proxy-rotator/modem"
	"proxy-rotator/scheduler"
)

func main() {
	configPath := flag.String("config", "config.json", "Path to daemon JSON configuration file")
	envPath := flag.String("env", ".env", "Path to optional .env file")
	validateOnly := flag.Bool("validate-config", false, "Validate config file and exit")
	flag.Parse()

	slog.Info("starting mobile-proxy-daemon", "config", *configPath)

	if err := godotenv.Load(*envPath); err != nil {
		slog.Info("no .env file loaded; using system environment", "env_path", *envPath)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		slog.Error("failed to load configuration", "path", *configPath, "error", err)
		os.Exit(1)
	}

	if *validateOnly {
		slog.Info("configuration is valid", "modems", len(cfg.Modems), "haproxy_bind", cfg.EffectiveHAProxyBindAddr())
		return
	}

	apiBindAddr := strings.TrimSpace(os.Getenv("API_BIND_ADDR"))
	if apiBindAddr == "" {
		apiBindAddr = "127.0.0.1"
	}
	apiPort := strings.TrimSpace(os.Getenv("API_PORT"))
	if apiPort == "" {
		apiPort = "5000"
	}
	listenAddr := net.JoinHostPort(apiBindAddr, apiPort)

	authCfg := api.AuthConfig{
		SecretKey:            os.Getenv("API_SECRET_KEY"),
		AllowUnauthenticated: strings.EqualFold(os.Getenv("ALLOW_UNAUTHENTICATED_API"), "true"),
	}
	if authCfg.SecretKey == "" {
		if authCfg.AllowUnauthenticated {
			slog.Warn("ALLOW_UNAUTHENTICATED_API=true is enabled; mutating API endpoints have NO authentication")
		} else {
			slog.Warn("API_SECRET_KEY is not set; mutating API endpoints will return 503 until configured")
		}
	}

	haproxyBind := cfg.EffectiveHAProxyBindAddr()
	if !strings.HasPrefix(haproxyBind, "127.0.0.1:") && !strings.HasPrefix(haproxyBind, "localhost:") && len(cfg.ProxyUsers) == 0 {
		slog.Warn("HAProxy is bound to a non-loopback address without proxy_users configured; proxy traffic will be unauthenticated",
			"haproxy_bind_addr", haproxyBind)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	haproxyClient := haproxy.NewClient(haproxyBind)
	netMgr := modem.NewLinuxNetworkManager()
	proxyMgr := modem.NewThreeProxyManager(cfg.ProxyUsers)

	pool := modem.NewPoolWithDeps(modem.Dependencies{
		HAProxy: haproxyClient,
		Huawei:  modem.NewHuaweiClient(),
		Network: netMgr,
		Proxy3:  proxyMgr,
	})
	for _, mc := range cfg.Modems {
		pool.Add(modem.New(mc.ID, mc.GatewayIP, mc.TableName, mc.LocalPort))
	}
	slog.Info("loaded modems", "count", pool.Count())

	// Pre-flight: bring up all USB ethernet interfaces before sending any commands.
	slog.Info("pre-flight: waking USB interfaces")
	if err := netMgr.WakeAllInterfaces(ctx); err != nil {
		slog.Warn("pre-flight interface wake returned error (continuing)", "error", err)
	}

	slog.Info("waiting 5s for IP assignment")
	select {
	case <-ctx.Done():
		slog.Info("shutdown requested during pre-flight")
		return
	case <-time.After(5 * time.Second):
	}

	var wg sync.WaitGroup

	// Staggered startup rotation — 15s apart to stay within USB power budget.
	// Always rotate on startup: the Huawei reboot command is what triggers
	// the modem to connect to LTE. Without it modems stay in blinking state.
	for i, m := range pool.All() {
		wg.Add(1)
		go func(m *modem.Modem, delay time.Duration) {
			defer wg.Done()
			if delay > 0 {
				slog.Info("staggered boot delay", "modem", m.ID, "delay", delay)
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
			}
			_ = m.Rotate(ctx, pool)
		}(m, time.Duration(i)*15*time.Second)
	}

	// Escalator-style scheduler: only rotates modems that have active traffic.
	sched := scheduler.New(pool, haproxyClient, cfg.IdleTimeout())
	wg.Add(1)
	go func() {
		defer wg.Done()
		sched.Run(ctx)
	}()

	httpHandler := api.NewServer(ctx, pool, cfg, *configPath, haproxyClient, authCfg, &wg)
	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           httpHandler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("API listening", "addr", listenAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("HTTP server error: %w", err)
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		slog.Info("shutdown signal received; draining HTTP server and background workers")
	case err := <-errCh:
		if err != nil {
			slog.Error("fatal server error", "error", err)
			stop()
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		slog.Error("HTTP server shutdown error", "error", err)
	}

	wg.Wait()
	slog.Info("mobile-proxy-daemon stopped cleanly")
}

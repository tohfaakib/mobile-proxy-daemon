package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validConfig() *Config {
	return &Config{
		RotationIntervalMinutes: 30,
		IdleTimeoutMinutes:      5,
		HAProxyBindAddr:         "127.0.0.1:41234",
		ProxyUsers: []ProxyUser{
			{Username: "alice", Password: "secret"},
		},
		Modems: []*ModemConfig{
			{ID: "modem1", GatewayIP: "192.168.11.1", TableName: "modem1", LocalPort: 8081},
			{ID: "modem2", GatewayIP: "192.168.12.1", TableName: "modem2", LocalPort: 8082},
		},
	}
}

func TestConfigDefaults(t *testing.T) {
	cfg := &Config{}
	if got := cfg.RotationInterval(); got != 30*time.Minute {
		t.Fatalf("expected 30m default RotationInterval, got %v", got)
	}
	if got := cfg.IdleTimeout(); got != 5*time.Minute {
		t.Fatalf("expected 5m default IdleTimeout, got %v", got)
	}
	if got := cfg.EffectiveHAProxyBindAddr(); got != "127.0.0.1:41234" {
		t.Fatalf("expected 127.0.0.1:41234 default HAProxyBindAddr, got %q", got)
	}
}

func TestConfigValidation(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("expected valid config to pass, got %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{
			name:   "shell injection in modem id",
			mutate: func(c *Config) { c.Modems[0].ID = "modem1;rm -rf /" },
			want:   "invalid modem id",
		},
		{
			name:   "shell injection in table name",
			mutate: func(c *Config) { c.Modems[0].TableName = "modem1$(id)" },
			want:   "invalid table_name",
		},
		{
			name:   "invalid gateway ip",
			mutate: func(c *Config) { c.Modems[0].GatewayIP = "not-an-ip" },
			want:   "invalid IPv4 gateway_ip",
		},
		{
			name:   "ipv6 gateway rejected",
			mutate: func(c *Config) { c.Modems[0].GatewayIP = "::1" },
			want:   "invalid IPv4 gateway_ip",
		},
		{
			name:   "privileged port rejected",
			mutate: func(c *Config) { c.Modems[0].LocalPort = 80 },
			want:   "out of valid unprivileged range",
		},
		{
			name:   "duplicate modem id",
			mutate: func(c *Config) { c.Modems[1].ID = "modem1" },
			want:   "duplicate modem id",
		},
		{
			name:   "duplicate port",
			mutate: func(c *Config) { c.Modems[1].LocalPort = 8081 },
			want:   "duplicate local_port",
		},
		{
			name:   "duplicate gateway",
			mutate: func(c *Config) { c.Modems[1].GatewayIP = "192.168.11.1" },
			want:   "duplicate gateway_ip",
		},
		{
			name:   "duplicate table",
			mutate: func(c *Config) { c.Modems[1].TableName = "modem1" },
			want:   "duplicate table_name",
		},
		{
			name:   "proxy password newline injection",
			mutate: func(c *Config) { c.ProxyUsers[0].Password = "pass\nallow *" },
			want:   "must not contain whitespace",
		},
		{
			name:   "proxy password colon injection",
			mutate: func(c *Config) { c.ProxyUsers[0].Password = "a:b" },
			want:   "must not contain whitespace or ':'",
		},
		{
			name:   "invalid haproxy bind addr",
			mutate: func(c *Config) { c.HAProxyBindAddr = "invalid-addr" },
			want:   "invalid haproxy_bind_addr",
		},
		{
			name:   "negative idle timeout",
			mutate: func(c *Config) { c.IdleTimeoutMinutes = -1 },
			want:   "idle_timeout_minutes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig()
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %q", tc.want, err.Error())
			}
		})
	}
}

func TestSaveAndLoadAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	cfg := validConfig()
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("expected 0600 permissions when proxy_users present, got %o", perm)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(loaded.Modems) != 2 || loaded.Modems[0].ID != "modem1" {
		t.Fatalf("unexpected loaded modems: %+v", loaded.Modems)
	}
}

package config

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var safeIdentifierRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)

// ProxyUser represents a single 3proxy username/password credential pair.
type ProxyUser struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Validate checks that a ProxyUser contains no characters that could corrupt
// or inject directives into 3proxy.cfg.
func (u ProxyUser) Validate() error {
	if !safeIdentifierRe.MatchString(u.Username) {
		return fmt.Errorf("invalid proxy username %q: must match %s", u.Username, safeIdentifierRe.String())
	}
	if u.Password == "" {
		return fmt.Errorf("proxy user %q: password must not be empty", u.Username)
	}
	if strings.ContainsAny(u.Password, " \t\r\n:") {
		return fmt.Errorf("proxy user %q: password must not contain whitespace or ':'", u.Username)
	}
	return nil
}

// ModemConfig holds the persistent hardware and networking configuration for a modem.
type ModemConfig struct {
	ID        string `json:"id"`
	GatewayIP string `json:"gateway_ip"`
	TableName string `json:"table_name"`
	LocalPort int    `json:"local_port"`
}

// Validate checks that all modem fields are present, well-formed, and safe to
// pass to system networking commands and HAProxy/3proxy templates.
func (m *ModemConfig) Validate() error {
	if m == nil {
		return fmt.Errorf("modem entry must not be nil")
	}
	if !safeIdentifierRe.MatchString(m.ID) {
		return fmt.Errorf("invalid modem id %q: must match %s", m.ID, safeIdentifierRe.String())
	}
	ip := net.ParseIP(m.GatewayIP)
	if ip == nil || ip.To4() == nil {
		return fmt.Errorf("modem %q: invalid IPv4 gateway_ip %q", m.ID, m.GatewayIP)
	}
	if !safeIdentifierRe.MatchString(m.TableName) {
		return fmt.Errorf("modem %q: invalid table_name %q: must match %s", m.ID, m.TableName, safeIdentifierRe.String())
	}
	if m.LocalPort < 1024 || m.LocalPort > 65535 {
		return fmt.Errorf("modem %q: local_port %d out of valid unprivileged range (1024-65535)", m.ID, m.LocalPort)
	}
	return nil
}

// Config is the top-level daemon configuration loaded from config.json.
type Config struct {
	RotationIntervalMinutes int            `json:"rotation_interval_minutes"`
	IdleTimeoutMinutes      int            `json:"idle_timeout_minutes"`
	HAProxyBindAddr         string         `json:"haproxy_bind_addr,omitempty"`
	ProxyUsers              []ProxyUser    `json:"proxy_users,omitempty"`
	Modems                  []*ModemConfig `json:"modems"`
}

// RotationInterval returns the configured rotation interval or the 30-minute default.
func (c *Config) RotationInterval() time.Duration {
	if c.RotationIntervalMinutes <= 0 {
		return 30 * time.Minute
	}
	return time.Duration(c.RotationIntervalMinutes) * time.Minute
}

// IdleTimeout returns the configured queue idle timeout or the 5-minute default.
func (c *Config) IdleTimeout() time.Duration {
	if c.IdleTimeoutMinutes <= 0 {
		return 5 * time.Minute
	}
	return time.Duration(c.IdleTimeoutMinutes) * time.Minute
}

// EffectiveHAProxyBindAddr returns the configured HAProxy bind address or the
// safe localhost default ("127.0.0.1:41234").
func (c *Config) EffectiveHAProxyBindAddr() string {
	if strings.TrimSpace(c.HAProxyBindAddr) == "" {
		return "127.0.0.1:41234"
	}
	return strings.TrimSpace(c.HAProxyBindAddr)
}

// Validate checks the entire configuration for safety and uniqueness invariants.
func (c *Config) Validate() error {
	if c.RotationIntervalMinutes < 0 {
		return fmt.Errorf("rotation_interval_minutes must be >= 0")
	}
	if c.IdleTimeoutMinutes < 0 {
		return fmt.Errorf("idle_timeout_minutes must be >= 0")
	}
	if c.HAProxyBindAddr != "" {
		if strings.ContainsAny(c.HAProxyBindAddr, " \t\r\n") {
			return fmt.Errorf("invalid haproxy_bind_addr %q: must not contain whitespace", c.HAProxyBindAddr)
		}
		if _, _, err := net.SplitHostPort(c.HAProxyBindAddr); err != nil {
			return fmt.Errorf("invalid haproxy_bind_addr %q: %w", c.HAProxyBindAddr, err)
		}
	}

	seenUsers := make(map[string]struct{}, len(c.ProxyUsers))
	for _, u := range c.ProxyUsers {
		if err := u.Validate(); err != nil {
			return err
		}
		if _, exists := seenUsers[u.Username]; exists {
			return fmt.Errorf("duplicate proxy username %q", u.Username)
		}
		seenUsers[u.Username] = struct{}{}
	}

	seenIDs := make(map[string]struct{}, len(c.Modems))
	seenPorts := make(map[int]string, len(c.Modems))
	seenGateways := make(map[string]string, len(c.Modems))
	seenTables := make(map[string]string, len(c.Modems))

	for _, m := range c.Modems {
		if err := m.Validate(); err != nil {
			return err
		}
		if _, exists := seenIDs[m.ID]; exists {
			return fmt.Errorf("duplicate modem id %q", m.ID)
		}
		seenIDs[m.ID] = struct{}{}

		if other, exists := seenPorts[m.LocalPort]; exists {
			return fmt.Errorf("duplicate local_port %d used by %q and %q", m.LocalPort, other, m.ID)
		}
		seenPorts[m.LocalPort] = m.ID

		if other, exists := seenGateways[m.GatewayIP]; exists {
			return fmt.Errorf("duplicate gateway_ip %q used by %q and %q", m.GatewayIP, other, m.ID)
		}
		seenGateways[m.GatewayIP] = m.ID

		if other, exists := seenTables[m.TableName]; exists {
			return fmt.Errorf("duplicate table_name %q used by %q and %q", m.TableName, other, m.ID)
		}
		seenTables[m.TableName] = m.ID
	}

	return nil
}

// Load reads, parses, and validates config.json from filePath.
func Load(filePath string) (*Config, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", filePath, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validating %s: %w", filePath, err)
	}
	return &cfg, nil
}

// Save atomically writes cfg to filePath with owner-only permissions when proxy
// credentials are present (0600) or 0644 otherwise.
func Save(filePath string, cfg *Config) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("refusing to save invalid config: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	perm := os.FileMode(0644)
	if len(cfg.ProxyUsers) > 0 {
		perm = 0600
	}

	dir := filepath.Dir(filePath)
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp config file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpPath, filePath); err != nil {
		return fmt.Errorf("renaming temp config file: %w", err)
	}
	cleanup = false
	return nil
}

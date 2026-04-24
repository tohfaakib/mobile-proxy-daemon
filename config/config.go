package config

import (
	"encoding/json"
	"os"
	"time"
)

type ModemConfig struct {
	ID        string `json:"id"`
	GatewayIP string `json:"gateway_ip"`
	TableName string `json:"table_name"`
	LocalPort int    `json:"local_port"`
}

type Config struct {
	RotationIntervalMinutes int            `json:"rotation_interval_minutes"`
	IdleTimeoutMinutes      int            `json:"idle_timeout_minutes"`
	Modems                  []*ModemConfig `json:"modems"`
}

func (c *Config) RotationInterval() time.Duration {
	if c.RotationIntervalMinutes <= 0 {
		return 30 * time.Minute
	}
	return time.Duration(c.RotationIntervalMinutes) * time.Minute
}

func (c *Config) IdleTimeout() time.Duration {
	if c.IdleTimeoutMinutes <= 0 {
		return 5 * time.Minute
	}
	return time.Duration(c.IdleTimeoutMinutes) * time.Minute
}

func Load(filePath string) (*Config, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func Save(filePath string, cfg *Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filePath, data, 0644)
}

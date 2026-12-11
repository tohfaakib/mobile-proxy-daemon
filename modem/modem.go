package modem

import (
	"sync"
	"time"
)

type Status string

const (
	StatusOnline   Status = "ONLINE"
	StatusOffline  Status = "OFFLINE"
	StatusRotating Status = "ROTATING"
)

type Modem struct {
	ID        string
	GatewayIP string
	TableName string
	LocalPort int

	status        Status
	localIP       string
	autoRotate    bool
	lastRotatedAt time.Time
	lastError     string

	mu sync.Mutex
}

// Snapshot is a lock-safe point-in-time copy of modem state for API responses.
type Snapshot struct {
	ID            string    `json:"id"`
	GatewayIP     string    `json:"gateway_ip"`
	TableName     string    `json:"table_name"`
	LocalPort     int       `json:"local_port"`
	Status        Status    `json:"status"`
	LocalIP       string    `json:"local_ip"`
	AutoRotate    bool      `json:"auto_rotate"`
	LastRotatedAt time.Time `json:"last_rotated_at"`
	LastError     string    `json:"last_error,omitempty"`
}

func New(id, gatewayIP, tableName string, localPort int) *Modem {
	return &Modem{
		ID:         id,
		GatewayIP:  gatewayIP,
		TableName:  tableName,
		LocalPort:  localPort,
		status:     StatusOnline,
		autoRotate: true,
	}
}

func (m *Modem) Snap() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Snapshot{
		ID:            m.ID,
		GatewayIP:     m.GatewayIP,
		TableName:     m.TableName,
		LocalPort:     m.LocalPort,
		Status:        m.status,
		LocalIP:       m.localIP,
		AutoRotate:    m.autoRotate,
		LastRotatedAt: m.lastRotatedAt,
		LastError:     m.lastError,
	}
}

func (m *Modem) GetStatus() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *Modem) IsRotating() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status == StatusRotating
}

func (m *Modem) SetAutoRotate(enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.autoRotate = enabled
}

func (m *Modem) GetAutoRotate() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.autoRotate
}

func (m *Modem) GetLastRotatedAt() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastRotatedAt
}

func (m *Modem) GetLocalIP() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.localIP
}

func (m *Modem) GetLastError() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastError
}

func (m *Modem) SetLocalIP(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.localIP = ip
}

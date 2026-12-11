package modem

import (
	"context"
	"fmt"
	"sync"
	"time"

	"proxy-rotator/haproxy"
)

// Timings controls rotation wait/poll durations. Zero values fall back to production defaults.
type Timings struct {
	PowerDownWait time.Duration
	BootTimeout   time.Duration
	LTETimeout    time.Duration
	PollInterval  time.Duration
}

func (t Timings) powerDownWait() time.Duration {
	if t.PowerDownWait > 0 {
		return t.PowerDownWait
	}
	return 15 * time.Second
}

func (t Timings) bootTimeout() time.Duration {
	if t.BootTimeout > 0 {
		return t.BootTimeout
	}
	return 60 * time.Second
}

func (t Timings) lteTimeout() time.Duration {
	if t.LTETimeout > 0 {
		return t.LTETimeout
	}
	return 60 * time.Second
}

func (t Timings) pollInterval() time.Duration {
	if t.PollInterval > 0 {
		return t.PollInterval
	}
	return 3 * time.Second
}

// Dependencies bundles external system collaborators for Pool.
type Dependencies struct {
	HAProxy haproxy.Controller
	Huawei  HuaweiClient
	Network NetworkManager
	Proxy3  ProxyManager
	Timings Timings
}

type Pool struct {
	modems   []*Modem
	mu       sync.RWMutex
	proxy3Mu sync.Mutex // serialises 3proxy config writes across concurrent rotations
	deps     Dependencies
}

// NewPool creates a Pool wired with production system dependencies.
func NewPool() *Pool {
	return NewPoolWithDeps(Dependencies{
		HAProxy: haproxy.NewClient(haproxy.DefaultBindAddr),
		Huawei:  NewHuaweiClient(),
		Network: NewLinuxNetworkManager(),
		Proxy3:  NewThreeProxyManager(nil),
	})
}

// NewPoolWithDeps creates a Pool with custom dependencies (used by main and tests).
func NewPoolWithDeps(deps Dependencies) *Pool {
	if deps.HAProxy == nil {
		deps.HAProxy = haproxy.NewClient(haproxy.DefaultBindAddr)
	}
	if deps.Huawei == nil {
		deps.Huawei = NewHuaweiClient()
	}
	if deps.Network == nil {
		deps.Network = NewLinuxNetworkManager()
	}
	if deps.Proxy3 == nil {
		deps.Proxy3 = NewThreeProxyManager(nil)
	}
	return &Pool{deps: deps}
}

func (p *Pool) Add(m *Modem) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.modems = append(p.modems, m)
}

func (p *Pool) Remove(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, m := range p.modems {
		if m.ID == id {
			p.modems = append(p.modems[:i], p.modems[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("modem %s not found", id)
}

func (p *Pool) Get(id string) (*Modem, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, m := range p.modems {
		if m.ID == id {
			return m, nil
		}
	}
	return nil, fmt.Errorf("modem %s not found", id)
}

func (p *Pool) All() []*Modem {
	p.mu.RLock()
	defer p.mu.RUnlock()
	result := make([]*Modem, len(p.modems))
	copy(result, p.modems)
	return result
}

func (p *Pool) Count() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.modems)
}

func (p *Pool) OnlineCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := 0
	for _, m := range p.modems {
		if m.GetStatus() == StatusOnline {
			n++
		}
	}
	return n
}

func (p *Pool) HasPort(port int) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, m := range p.modems {
		if m.LocalPort == port {
			return true
		}
	}
	return false
}

func (p *Pool) HasGateway(gatewayIP string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, m := range p.modems {
		if m.GatewayIP == gatewayIP {
			return true
		}
	}
	return false
}

func (p *Pool) HasTable(tableName string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, m := range p.modems {
		if m.TableName == tableName {
			return true
		}
	}
	return false
}

func (p *Pool) Regenerate3Proxy(ctx context.Context) error {
	p.proxy3Mu.Lock()
	defer p.proxy3Mu.Unlock()
	return p.deps.Proxy3.Regenerate(ctx, p.All())
}

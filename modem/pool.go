package modem

import (
	"fmt"
	"sync"
)

type Pool struct {
	modems   []*Modem
	mu       sync.RWMutex
	proxy3Mu sync.Mutex // serialises 3proxy config writes across concurrent rotations
}

func NewPool() *Pool {
	return &Pool{}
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

func (p *Pool) Regenerate3Proxy() error {
	p.proxy3Mu.Lock()
	defer p.proxy3Mu.Unlock()
	return Regenerate3ProxyConfig(p.All())
}

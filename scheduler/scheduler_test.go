package scheduler

import (
	"context"
	"sync"
	"testing"
	"time"

	"proxy-rotator/haproxy"
	"proxy-rotator/modem"
)

type fakeStats struct {
	mu    sync.Mutex
	stats map[string]haproxy.ServerStats
}

func (f *fakeStats) GetStats() (map[string]haproxy.ServerStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]haproxy.ServerStats, len(f.stats))
	for k, v := range f.stats {
		out[k] = v
	}
	return out, nil
}

func (f *fakeStats) set(id string, total int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stats[id] = haproxy.ServerStats{TotalSessions: total}
}

func TestSchedulerFIFOAndIdleDrain(t *testing.T) {
	pool := modem.NewPool()
	m1 := modem.New("modem1", "192.168.11.1", "modem1", 8081)
	m2 := modem.New("modem2", "192.168.12.1", "modem2", 8082)
	m3 := modem.New("modem3", "192.168.13.1", "modem3", 8083)
	m3.SetAutoRotate(false)
	pool.Add(m1)
	pool.Add(m2)
	pool.Add(m3)

	stats := &fakeStats{stats: map[string]haproxy.ServerStats{
		"modem1": {TotalSessions: 10},
		"modem2": {TotalSessions: 10},
		"modem3": {TotalSessions: 10},
	}}

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var rotated []string

	s := New(pool, stats, 5*time.Minute)
	s.nowFn = func() time.Time { return now }
	s.rotateFn = func(ctx context.Context, m *modem.Modem, p *modem.Pool) {
		rotated = append(rotated, m.ID)
	}

	s.SeedBaseline()

	// No new traffic -> no rotations
	s.Tick(context.Background())
	if len(rotated) != 0 {
		t.Fatalf("expected 0 rotations with no new traffic, got %v", rotated)
	}

	// Traffic on all 3 modems; modem3 has autoRotate=false so only modem1 & modem2 enqueue.
	stats.set("modem1", 11)
	stats.set("modem2", 12)
	stats.set("modem3", 15)

	s.Tick(context.Background())
	if len(rotated) != 1 || rotated[0] != "modem1" {
		t.Fatalf("expected modem1 to rotate first (FIFO), got %v", rotated)
	}
	if s.QueueLen() != 1 {
		t.Fatalf("expected modem2 still queued, queueLen=%d", s.QueueLen())
	}

	// Next tick rotates modem2
	s.Tick(context.Background())
	if len(rotated) != 2 || rotated[1] != "modem2" {
		t.Fatalf("expected modem2 to rotate second (FIFO), got %v", rotated)
	}

	// Enqueue modem1 and modem2 again, then advance time past idleTimeout so modem2 is dropped.
	stats.set("modem1", 12)
	stats.set("modem2", 13)
	s.Tick(context.Background()) // rotates modem1, leaves modem2 in queue

	now = now.Add(6 * time.Minute)
	s.Tick(context.Background()) // modem2 should be dropped due to idleTimeout
	if len(rotated) != 3 {
		t.Fatalf("expected stale modem2 to be dropped instead of rotated, got %v", rotated)
	}
	if s.QueueLen() != 0 {
		t.Fatalf("expected empty queue after idle drain, got %d", s.QueueLen())
	}
}

func TestSchedulerRunStopsOnCancel(t *testing.T) {
	pool := modem.NewPool()
	stats := &fakeStats{stats: map[string]haproxy.ServerStats{}}
	s := New(pool, stats, 5*time.Minute)
	s.pollInterval = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx)
	}()

	time.Sleep(15 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("scheduler did not stop on context cancellation")
	}
}

func TestSchedulerHandlesHAProxyCounterReset(t *testing.T) {
	pool := modem.NewPool()
	pool.Add(modem.New("modem1", "192.168.11.1", "modem1", 8081))

	stats := &fakeStats{stats: map[string]haproxy.ServerStats{
		"modem1": {TotalSessions: 500},
	}}
	var rotated []string
	s := New(pool, stats, 5*time.Minute)
	s.rotateFn = func(ctx context.Context, m *modem.Modem, p *modem.Pool) {
		rotated = append(rotated, m.ID)
	}

	s.SeedBaseline()

	// Simulate HAProxy reload/restart resetting TotalSessions back to 1
	stats.set("modem1", 1)
	s.Tick(context.Background())
	if len(rotated) != 1 || rotated[0] != "modem1" {
		t.Fatalf("expected rotation after HAProxy counter reset, got %v", rotated)
	}
}

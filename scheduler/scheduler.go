package scheduler

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"proxy-rotator/haproxy"
	"proxy-rotator/modem"
)

const DefaultPollInterval = 3 * time.Second

// StatsProvider retrieves per-backend session statistics from HAProxy.
type StatsProvider interface {
	GetStats() (map[string]haproxy.ServerStats, error)
}

// Scheduler rotates modems fairly (FIFO) when they serve requests, and stops
// rotating entirely when no modem has seen traffic for idleTimeout.
type Scheduler struct {
	pool         *modem.Pool
	stats        StatsProvider
	idleTimeout  time.Duration
	pollInterval time.Duration
	nowFn        func() time.Time
	rotateFn     func(ctx context.Context, m *modem.Modem, pool *modem.Pool)

	mu           sync.Mutex
	wg           sync.WaitGroup
	lastStatsTot map[string]int64
	lastActivity map[string]time.Time // last time a request was seen on this modem
	pendingQueue []string             // FIFO of modem IDs waiting to rotate
	inQueue      map[string]bool      // dedup guard
}

// New creates a Scheduler with production defaults.
func New(pool *modem.Pool, stats StatsProvider, idleTimeout time.Duration) *Scheduler {
	if stats == nil {
		stats = haproxy.NewClient(haproxy.DefaultBindAddr)
	}
	s := &Scheduler{
		pool:         pool,
		stats:        stats,
		idleTimeout:  idleTimeout,
		pollInterval: DefaultPollInterval,
		nowFn:        time.Now,
		lastStatsTot: make(map[string]int64),
		lastActivity: make(map[string]time.Time),
		inQueue:      make(map[string]bool),
	}
	s.rotateFn = func(ctx context.Context, m *modem.Modem, p *modem.Pool) {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			_ = m.Rotate(ctx, p)
		}()
	}
	return s
}

// SeedBaseline records current HAProxy session counters so pre-existing traffic
// does not trigger immediate rotations on startup.
func (s *Scheduler) SeedBaseline() {
	stats, err := s.stats.GetStats()
	if err != nil {
		slog.Warn("scheduler baseline stats unavailable", "error", err)
		return
	}
	s.mu.Lock()
	for id, stat := range stats {
		s.lastStatsTot[id] = stat.TotalSessions
	}
	s.mu.Unlock()
}

// Run starts the scheduler loop and exits cleanly when ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	s.SeedBaseline()

	interval := s.pollInterval
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			s.wg.Wait()
			slog.Info("scheduler stopped")
			return
		case <-ticker.C:
			s.Tick(ctx)
		}
	}
}

// Tick performs a single poll-and-schedule cycle. Exported for deterministic testing.
func (s *Scheduler) Tick(ctx context.Context) {
	stats, err := s.stats.GetStats()
	if err != nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.nowFn()
	allModems := s.pool.All()

	// If any rotation is in flight, don't touch the queue yet.
	// lastStatsTot is intentionally NOT updated so the pending-request
	// signal survives until the slot opens.
	for _, m := range allModems {
		if m.GetStatus() == modem.StatusRotating {
			return
		}
	}

	// Enqueue any online modem that saw new requests since the last poll.
	for _, m := range allModems {
		if m.GetStatus() != modem.StatusOnline || !m.GetAutoRotate() {
			continue
		}
		stat, ok := stats[m.ID]
		if !ok {
			continue
		}
		// Detect HAProxy counter reset (e.g. after HAProxy reload/restart).
		if stat.TotalSessions < s.lastStatsTot[m.ID] {
			slog.Info("detected HAProxy session counter reset; rebasing", "modem", m.ID, "prev", s.lastStatsTot[m.ID], "curr", stat.TotalSessions)
			s.lastStatsTot[m.ID] = 0
		}
		if stat.TotalSessions > s.lastStatsTot[m.ID] {
			s.lastStatsTot[m.ID] = stat.TotalSessions
			s.lastActivity[m.ID] = now
			if !s.inQueue[m.ID] {
				s.pendingQueue = append(s.pendingQueue, m.ID)
				s.inQueue[m.ID] = true
			}
		}
	}

	// Drain stale entries from the front of the queue.
	for len(s.pendingQueue) > 0 {
		id := s.pendingQueue[0]
		activity, seen := s.lastActivity[id]
		if seen && now.Sub(activity) > s.idleTimeout {
			slog.Info("dropping idle modem from rotation queue", "modem", id, "idle_timeout", s.idleTimeout)
			s.pendingQueue = s.pendingQueue[1:]
			delete(s.inQueue, id)
			continue
		}
		break
	}

	if len(s.pendingQueue) == 0 {
		return
	}

	// Pop the next modem and rotate it.
	id := s.pendingQueue[0]
	s.pendingQueue = s.pendingQueue[1:]
	delete(s.inQueue, id)

	m, err := s.pool.Get(id)
	if err != nil || m.GetStatus() != modem.StatusOnline || !m.GetAutoRotate() {
		return
	}

	slog.Info("rotating modem for fresh IP", "modem", id, "queue_remaining", len(s.pendingQueue))
	s.rotateFn(ctx, m, s.pool)
}

// QueueLen returns the current number of modems waiting in the FIFO queue.
func (s *Scheduler) QueueLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pendingQueue)
}

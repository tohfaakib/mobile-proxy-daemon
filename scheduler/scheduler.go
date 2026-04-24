package scheduler

import (
	"log"
	"sync"
	"time"

	"proxy-rotator/haproxy"
	"proxy-rotator/modem"
)

const pollInterval = 3 * time.Second

// Scheduler rotates modems fairly (FIFO) when they serve requests, and stops
// rotating entirely when no modem has seen traffic for idleTimeout.
type Scheduler struct {
	pool         *modem.Pool
	idleTimeout  time.Duration
	mu           sync.Mutex
	lastStatsTot map[string]int64
	lastActivity map[string]time.Time // last time a request was seen on this modem
	pendingQueue []string             // FIFO of modem IDs waiting to rotate
	inQueue      map[string]bool      // dedup guard
}

func New(pool *modem.Pool, idleTimeout time.Duration) *Scheduler {
	return &Scheduler{
		pool:         pool,
		idleTimeout:  idleTimeout,
		lastStatsTot: make(map[string]int64),
		lastActivity: make(map[string]time.Time),
		inQueue:      make(map[string]bool),
	}
}

// Run starts the scheduler loop. Blocks forever — call in a goroutine.
func (s *Scheduler) Run() {
	// Seed baseline so existing session counts don't trigger immediate rotations.
	if stats, err := haproxy.GetStats(); err == nil {
		s.mu.Lock()
		for id, stat := range stats {
			s.lastStatsTot[id] = stat.TotalSessions
		}
		s.mu.Unlock()
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for range ticker.C {
		s.tick()
	}
}

func (s *Scheduler) tick() {
	stats, err := haproxy.GetStats()
	if err != nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()

	// Enqueue any online modem that saw new requests since the last poll.
	for _, m := range s.pool.All() {
		if m.GetStatus() == modem.StatusRotating {
			// A rotation is in flight — don't touch the queue yet.
			// lastStatsTot is intentionally NOT updated so the pending-request
			// signal survives until the slot opens.
			return
		}
	}

	for _, m := range s.pool.All() {
		if m.GetStatus() != modem.StatusOnline || !m.GetAutoRotate() {
			continue
		}
		stat, ok := stats[m.ID]
		if !ok {
			continue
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
			log.Printf("[scheduler] Dropping %s from queue — idle > %v", id, s.idleTimeout)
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

	log.Printf("[scheduler] Rotating %s for fresh IP (queue len after: %d)", id, len(s.pendingQueue))
	go m.Rotate(s.pool)
}

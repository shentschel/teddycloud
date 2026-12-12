package eventhub

import (
	"context"
	"time"
)

type Subscription struct {
	service    *Service
	capability ReadCapability
	ctx        context.Context
	stop       context.CancelFunc
	stopWatch  func() bool
	unwatch    func()
	cursor     string
	queue      []Record
	charged    int
	closed     bool
	failure    error
	wake       chan struct{}
	writer     bool
}

// Context is canceled on disconnect, expiry, revocation, or service shutdown. A network
// writer must interrupt its active write when this happens.
func (s *Subscription) Context() context.Context { return s.ctx }

// Check authorizes the start of a frame, including an idle heartbeat.
func (s *Subscription) Check() error {
	h := s.service
	h.mu.Lock()
	defer h.mu.Unlock()
	return s.checkLocked()
}

func (s *Subscription) checkLocked() error {
	if !s.closed {
		if err := s.capability.Authorize(); err != nil {
			s.service.closeSubscription(s, err)
		} else if err := s.ctx.Err(); err != nil {
			s.service.closeSubscription(s, err)
		}
	}
	return s.failure
}

func (s *Subscription) Next(ctx context.Context) (Record, error) {
	return s.next(ctx, nil)
}

// NextFrame returns the zero Record after idle time. Queued records always
// take priority over a heartbeat.
func (s *Subscription) NextFrame(ctx context.Context, idle time.Duration) (Record, error) {
	timer := time.NewTimer(idle)
	e := EvidenceFrom(ctx)
	e.Acquire(EvidenceIdleTimer)
	defer func() { timer.Stop(); e.Release(EvidenceIdleTimer) }()
	return s.next(ctx, timer.C)
}

func (s *Subscription) next(ctx context.Context, idle <-chan time.Time) (Record, error) {
	if ctx == nil {
		return Record{}, ErrInvalidEvent
	}
	if s == nil || s.service == nil {
		return Record{}, ErrRevoked
	}
	h := s.service
	timedOut := false
	for {
		h.mu.Lock()
		if err := s.checkLocked(); err != nil {
			h.mu.Unlock()
			return Record{}, err
		}
		if err := ctx.Err(); err != nil {
			h.closeSubscription(s, err)
			h.mu.Unlock()
			return Record{}, err
		}
		if len(s.queue) > 0 {
			r := s.queue[0]
			s.queue[0] = Record{}
			s.queue = s.queue[1:]
			n := r.FrameSize()
			s.charged -= n
			h.diagnostics.QueuedBytes -= uint64(n)
			h.mu.Unlock()
			return r, nil
		}
		h.mu.Unlock()
		if timedOut {
			return Record{}, nil
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-idle:
			timedOut = true
		}
	}
}

func (s *Subscription) Close() {
	if s == nil || s.service == nil {
		return
	}
	h := s.service
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closeSubscription(s, ErrRevoked)
}

func (h *Service) removeSubscription(s *Subscription) {
	for i, live := range h.subscriptions {
		if live == s {
			copy(h.subscriptions[i:], h.subscriptions[i+1:])
			last := len(h.subscriptions) - 1
			h.subscriptions[last] = nil
			h.subscriptions = h.subscriptions[:last]
			return
		}
	}
}

func (h *Service) closeSubscription(s *Subscription, err error) {
	if s.closed {
		return
	}
	s.closed = true
	s.failure = err
	// Unregister/stop never waits here: a transferred callback may need h.mu.
	// Its owner remains charged until completion and is joined by run.
	s.stopWatch()
	s.unwatch()
	s.stop()
	h.diagnostics.QueuedBytes -= uint64(s.charged)
	h.diagnostics.ActiveSubscribers--
	h.countFailureLocked(err)
	s.charged = 0
	s.queue = nil
	close(s.wake)
	if !s.writer {
		h.removeSubscription(s)
	}
}

func (h *Service) closeSubscriptions() {
	for i := len(h.subscriptions) - 1; i >= 0; i-- {
		h.closeSubscription(h.subscriptions[i], ErrStreamShutdown)
	}
}

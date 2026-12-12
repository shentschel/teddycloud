package eventhub

import (
	"context"
	"errors"
	"sync"
	"time"
)

var ErrStreamShutdown = errors.New("event stream shutdown")

type Service struct {
	writers       sync.WaitGroup
	callbacks     callbackOwner
	mu            sync.Mutex
	journal       Journal
	subscriptions []*Subscription
	next          int
	closed        bool
	cancel        context.CancelFunc
	done          chan struct{}
	hints         chan struct{}
	diagnostics   Diagnostics
	evidence      *Evidence
}

func NewService(parent context.Context, journal Journal) (*Service, error) {
	if parent == nil || journal == nil {
		return nil, ErrInvalidEvent
	}
	EvidenceFrom(parent).Acquire(EvidenceLifetimeContext)
	h := &Service{journal: journal, done: make(chan struct{}), hints: make(chan struct{}, 1), evidence: EvidenceFrom(parent)}
	ctx, cancel := context.WithCancel(context.WithValue(parent, callbackOwnerKey{}, &h.callbacks))
	h.cancel = cancel
	h.evidence.Acquire(EvidenceDispatchTask)
	go h.run(ctx)
	return h, nil
}
func (h *Service) Hint() {
	if h == nil {
		return
	}
	select {
	case h.hints <- struct{}{}:
	default:
	}
}
func (h *Service) Subscribe(ctx context.Context, cap ReadCapability, cursor string) (*Subscription, error) {
	return h.subscribe(ctx, cap, cursor, false)
}

// SubscribeWriter tracks a single admitted transport task until its release.
// The handler owns the writer and calls release after all its I/O completes.
func (h *Service) SubscribeWriter(ctx context.Context, cap ReadCapability, cursor string) (*Subscription, func(), error) {
	s, err := h.subscribe(ctx, cap, cursor, true)
	if err != nil {
		return nil, nil, err
	}
	release := sync.OnceFunc(func() {
		h.mu.Lock()
		h.closeSubscription(s, ErrRevoked)
		h.removeSubscription(s)
		h.mu.Unlock()
		h.evidence.Release(EvidenceWriterTask)
		h.writers.Done()
	})
	return s, release, nil
}

func (h *Service) subscribe(ctx context.Context, cap ReadCapability, cursor string, writer bool) (_ *Subscription, err error) {
	if ctx == nil {
		return nil, ErrInvalidEvent
	}
	if h == nil {
		return nil, ErrUnavailable
	}
	defer func() {
		if err != nil {
			h.mu.Lock()
			h.diagnostics.DeniedAdmissions++
			h.countFailureLocked(err)
			h.mu.Unlock()
		}
	}()

	admission, release, err := cap.Bind(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	page, err := h.journal.Replay(admission, cap, cursor, 0)
	if revoked := cap.Authorize(); revoked != nil {
		return nil, revoked
	}
	if err != nil {
		return nil, err
	}
	if writer && cursor == "" {
		return nil, ErrReconcileRequired
	}
	if cursor == "" {
		cursor = page.Barrier
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrStreamShutdown
	}
	if err := admission.Err(); err != nil {
		return nil, err
	}
	stream := 0
	for _, s := range h.subscriptions {
		if s.capability.SameGrant(cap) {
			return nil, ErrCapacityExceeded
		}
		if s.capability.kind == cap.kind && s.capability.box == cap.box && s.capability.authority == cap.authority {
			stream++
		}
	}
	if len(h.subscriptions) >= MaxSubscribers || stream >= MaxStreamSubscribers {
		return nil, ErrCapacityExceeded
	}

	live, stop := cap.withExpiry(context.WithValue(ctx, callbackOwnerKey{}, &h.callbacks))
	s := &Subscription{service: h, capability: cap, ctx: live, stop: stop, cursor: cursor, wake: make(chan struct{}, 1), writer: writer}
	unwatch, err := cap.watch(live, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.closeSubscription(s, ErrRevoked)
	})
	if err != nil {
		stop()
		return nil, err
	}
	s.unwatch = unwatch
	s.stopWatch, err = evidenceAfterFunc(live, EvidenceSubscriptionHook, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		s.checkLocked()
	})
	if err != nil {
		unwatch()
		stop()
		return nil, err
	}
	if writer {
		h.evidence.Acquire(EvidenceWriterTask)
		h.writers.Add(1)
	}
	h.subscriptions = append(h.subscriptions, s)
	h.diagnostics.ActiveSubscribers++
	h.Hint()
	return s, nil
}

func (h *Service) countFailureLocked(err error) {
	if errors.Is(err, ErrReconcileRequired) {
		h.diagnostics.Gaps++
	}
}

func (h *Service) run(ctx context.Context) {
	defer func() {
		h.mu.Lock()
		h.closed = true
		h.closeSubscriptions()
		h.mu.Unlock()
		h.writers.Wait()
		h.callbacks.closeAndWait()
		h.evidence.Release(EvidenceLifetimeContext)
		h.evidence.Release(EvidenceDispatchTask)
		h.mu.Lock()
		h.diagnostics.UnfinishedShutdownTasks = 0
		close(h.done)
		h.mu.Unlock()
	}()
	timer := time.NewTicker(time.Second)
	h.evidence.Acquire(EvidenceDispatchTicker)
	defer func() { timer.Stop(); h.evidence.Release(EvidenceDispatchTicker) }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-h.hints:
		}
		h.mu.Lock()
		groups := make(map[string][]*Subscription)
		keys := []string{}
		for _, s := range h.subscriptions {
			if s.closed {
				continue
			}
			key := s.capability.kind + ":" + s.capability.box
			if _, ok := groups[key]; !ok {
				keys = append(keys, key)
			}
			groups[key] = append(groups[key], s)
		}
		turns := []*Subscription{}
		if len(keys) > 0 {
			h.next %= len(keys)
			for depth := 0; depth < MaxStreamSubscribers; depth++ {
				for k := 0; k < len(keys); k++ {
					group := groups[keys[(h.next+k)%len(keys)]]
					if depth < len(group) {
						turns = append(turns, group[depth])
					}
				}
			}
			h.next = (h.next + 1) % len(keys)
		}
		h.mu.Unlock()
		count := len(turns)
		for i := 0; i < count; i++ {
			if ctx.Err() != nil {
				return
			}
			h.mu.Lock()
			if h.closed || len(h.subscriptions) == 0 {
				h.mu.Unlock()
				break
			}
			s := turns[i]
			cursor := s.cursor
			if s.checkLocked() != nil {
				h.mu.Unlock()
				continue
			}
			call, cancel := context.WithTimeout(s.ctx, time.Second)
			cancel = EvidenceCancel(s.ctx, EvidenceReplayDeadline, cancel)
			stop, hookErr := evidenceAfterFunc(ctx, EvidenceReplayHook, cancel)
			if hookErr != nil {
				cancel()
				h.mu.Unlock()
				return
			}
			h.mu.Unlock()
			page, err := h.journal.Replay(call, s.capability, cursor, MaxTurnEvents)
			stop()
			cancel()
			h.mu.Lock()
			if s.checkLocked() == nil {
				if err != nil {
					h.closeSubscription(s, err)
				} else {
					turn := 0
					for _, r := range page.Records {
						charge := r.FrameSize()
						turn += charge
						if len(r.Bytes) > MaxEnvelopeBytes || len(r.Cursor) > 512 || charge > MaxFrameBytes || turn > MaxTurnBytes || len(s.queue) >= MaxQueueEvents || s.charged+charge > MaxQueueBytes || h.diagnostics.QueuedBytes+uint64(charge) > MaxQueuedBytes {
							h.diagnostics.SlowDisconnects++
							h.closeSubscription(s, ErrCapacityExceeded)
							break
						}
						s.charged += charge
						h.diagnostics.QueuedBytes += uint64(charge)
						r.Bytes = append([]byte(nil), r.Bytes...)
						s.queue = append(s.queue, r)
						h.evidence.Mark(EvidenceEnqueue)
						s.cursor = r.Cursor
						h.diagnostics.Replayed++
						select {
						case s.wake <- struct{}{}:
						default:
						}
					}
					if !page.Complete {
						h.Hint()
					}
				}
			}
			h.mu.Unlock()
		}
	}
}
func (h *Service) Diagnostics() Diagnostics {
	if h == nil {
		return Diagnostics{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.diagnostics
}
func (h *Service) Close(ctx context.Context) error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		h.closeSubscriptions()
		h.cancel()
	}
	h.mu.Unlock()
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	// Close may receive a different caller context; ownership belongs to h.
	if h.evidence != nil {
		bounded = WithEvidence(bounded, h.evidence)
	}
	cancel = EvidenceCancel(bounded, EvidenceShutdownDeadline, cancel)
	defer cancel()
	select {
	case <-h.done:
		h.mu.Lock()
		h.diagnostics.UnfinishedShutdownTasks = 0
		h.mu.Unlock()
		return nil
	case <-bounded.Done():
		h.mu.Lock()
		// Another Close may have completed while this caller's budget expired.
		// Never overwrite completed shutdown with a stale unfinished count.
		select {
		case <-h.done:
		default:
			h.diagnostics.UnfinishedShutdownTasks = 1
		}
		h.mu.Unlock()
		return ErrShutdownIncomplete
	}
}

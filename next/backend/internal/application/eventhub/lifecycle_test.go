package eventhub

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// Ordinary finite publication and explicit ownership cleanup.
// Timer/task evidence is limited to joined service/writer lifetimes, not a
// process-wide goroutine count or stalled-socket race proof.
func TestEventLifecycle(t *testing.T) {
	for _, action := range []string{"cancel", "unsubscribe", "revoke", "close"} {
		t.Run(action, func(t *testing.T) {
			a := testAuthority(t)
			j := &testJournal{}
			h, err := NewService(t.Context(), j)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := h.Close(ctx); err != nil {
					t.Error(err)
				}
			})
			for round := 0; round < 3; round++ {
				ctx, cancel := context.WithCancel(t.Context())
				cap, err := a.IssueRead("control", "", time.Time{})
				if err != nil {
					t.Fatal(err)
				}
				s, err := h.Subscribe(ctx, cap, "")
				if err != nil {
					cancel()
					t.Fatal(err)
				}
				j.add("control", 2)
				h.Hint()
				read, stop := context.WithTimeout(t.Context(), time.Second)
				_, err = s.Next(read)
				stop()
				if err != nil {
					cancel()
					t.Fatal(err)
				}
				want := ErrRevoked
				switch action {
				case "cancel":
					cancel()
					want = context.Canceled
				case "unsubscribe":
					s.Close()
				case "revoke":
					a.Revoke()
				case "close":
					closeCtx, stop := context.WithTimeout(t.Context(), time.Second)
					err = h.Close(closeCtx)
					stop()
					if err != nil {
						cancel()
						t.Fatal(err)
					}
					want = ErrStreamShutdown
				}
				if _, err = s.Next(t.Context()); !errors.Is(err, want) {
					t.Fatalf("terminal error: got %v want %v", err, want)
				}
				cancel()
				s.Close()
				s.Close()
				select {
				case <-s.Context().Done():
				default:
					t.Fatal("subscription context retained")
				}
				d := h.Diagnostics()
				if d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
					t.Fatal("owned resources retained", d)
				}
				h.mu.Lock()
				remaining := len(h.subscriptions)
				h.mu.Unlock()
				if remaining != 0 {
					t.Fatal("registration retained", remaining)
				}
				if action == "revoke" || action == "close" {
					break
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := h.Close(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case <-h.done:
			default:
				t.Fatal("dispatcher not joined")
			}
		})
	}
}

func TestEventLifecycleWriterRelease(t *testing.T) {
	a := testAuthority(t)
	h, err := NewService(t.Context(), &testJournal{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	defer func() {
		if err := h.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	cap, err := a.IssueRead("control", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	s, release, err := h.SubscribeWriter(ctx, cap, "0")
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	release()
	release()
	if err := h.Close(ctx); err != nil {
		t.Fatal("writer release was not joined", err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal(d)
	}
}

func TestEventLifecyclePublicationInFlight(t *testing.T) {
	for _, action := range []string{"cancel", "unsubscribe", "revoke", "close"} {
		t.Run(action, func(t *testing.T) {
			f := acceptanceQueues(t)
			s := f.subscribe(t, "")
			f.until(t, func(Diagnostics) bool { return true })
			call := f.pending // Replay is admitted and blocked outside the hub lock.
			record := acceptanceSizedRecords(t, "", 1100)[0]
			start := make(chan struct{})
			published, finished := make(chan struct{}), make(chan error, 1)
			go func() {
				defer close(published)
				<-start
				select {
				case call.reply <- ReplayPage{Records: []Record{record}, Complete: true}:
				case <-call.ctx.Done():
				}
			}()
			go func() {
				<-start
				switch action {
				case "cancel":
					s.stop()
				case "unsubscribe":
					s.Close()
				case "revoke":
					f.a.Revoke()
				case "close":
					finished <- f.h.Close(f.ctx)
					return
				}
				finished <- nil
			}()
			close(start)
			select {
			case err := <-finished:
				if err != nil {
					t.Fatal(err)
				}
			case <-f.ctx.Done():
				t.Fatal("lifecycle action did not join")
			}
			select {
			case <-published:
			case <-f.ctx.Done():
				t.Fatal("publisher did not join")
			}
			want := ErrRevoked
			if action == "cancel" {
				want = context.Canceled
			} else if action == "close" {
				want = ErrStreamShutdown
			}
			if err := s.Check(); !errors.Is(err, want) {
				t.Fatal("wrong terminal publication outcome", err, want)
			}
			s.Close()
			if err := f.h.Close(f.ctx); err != nil {
				t.Fatal(err)
			}
			f.h.mu.Lock()
			retained := len(s.queue) + s.charged + len(f.h.subscriptions)
			f.h.mu.Unlock()
			if retained != 0 {
				t.Fatal("publication retained closed state", retained)
			}
			select {
			case <-f.h.done:
			default:
				t.Fatal("dispatcher not joined")
			}
		})
	}
}

func TestEventLifecycleConcurrentWriterRelease(t *testing.T) {
	f := acceptanceQueues(t)
	cap, err := f.a.IssueRead("control", "", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	s, release, err := f.h.SubscribeWriter(f.ctx, cap, "0")
	if err != nil {
		t.Fatal(err)
	}
	f.until(t, func(Diagnostics) bool { return true })
	start := make(chan struct{})
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() { <-start; s.Close(); release(); release() })
	}
	workers.Go(func() { <-start; f.a.Revoke() })
	closed := make(chan error, 1)
	go func() { <-start; closed <- f.h.Close(f.ctx) }()
	close(start)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-f.ctx.Done():
		t.Fatal("close did not join writer")
	}
	joined := make(chan struct{})
	go func() { workers.Wait(); close(joined) }()
	select {
	case <-joined:
	case <-f.ctx.Done():
		t.Fatal("release workers did not join")
	}
	select {
	case <-s.Context().Done():
	default:
		t.Fatal("expiry context retained")
	}
}

func evidenceBalanced(t *testing.T, e *Evidence) {
	t.Helper()
	for kind := EvidenceResource(0); kind < evidenceResourceCount; kind++ {
		acquired, released := e.Balance(kind)
		if acquired != released {
			t.Errorf("resource %d: acquired=%d released=%d remaining=%d", kind, acquired, released, acquired-released)
		}
	}
}

// Fixture-side drain is explicit: it establishes eventual callback completion,
// not that Service.Close joined those callbacks.
func evidenceDrain(t *testing.T, ctx context.Context, e *Evidence) {
	t.Helper()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for e.Remaining() != 0 {
		select {
		case <-poll.C:
		case <-ctx.Done():
			evidenceBalanced(t, e)
			t.Fatal("evidence drain timed out")
		}
	}
	evidenceBalanced(t, e)
}

func TestEventEvidenceLifecycleBalance(t *testing.T) {
	for _, action := range []string{"normal", "idle", "cancel", "revoke", "expiry", "shutdown", "replay-error"} {
		t.Run(action, func(t *testing.T) {
			e := &Evidence{}
			fixture, stop := context.WithTimeout(t.Context(), 2*time.Second)
			defer stop()
			ctx := WithEvidence(fixture, e)
			a := testAuthority(t)
			j := &testJournal{}
			h, err := NewService(ctx, j)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := h.Close(context.Background()); err != nil {
					t.Error(err)
				}
			})
			expires := time.Now().Add(time.Hour)
			if action == "expiry" {
				expires = time.Now().Add(50 * time.Millisecond)
			}
			cap, err := a.IssueRead("control", "", expires)
			if err != nil {
				t.Fatal(err)
			}
			request, cancel := context.WithCancel(ctx)
			defer cancel()
			s, release, err := h.SubscribeWriter(request, cap, "0")
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if action == "normal" {
				j.add("control", 1)
				h.Hint()
				if _, err := s.NextFrame(ctx, time.Hour); err != nil {
					t.Fatal(err)
				}
			} else if action == "idle" {
				if r, err := s.NextFrame(ctx, time.Millisecond); err != nil || r.Type != "" {
					t.Fatal("idle", err)
				}
			} else if action == "replay-error" {
				// Invalid journal cursor yields the real dispatch error cleanup path.
				h.mu.Lock()
				s.cursor = "invalid"
				h.mu.Unlock()
				h.Hint()
				if _, err := s.NextFrame(ctx, time.Hour); !errors.Is(err, ErrInvalidCursor) {
					t.Fatal("replay error", err)
				}
			} else if action == "expiry" {
				if _, err := s.NextFrame(ctx, time.Hour); !errors.Is(err, ErrRevoked) {
					t.Fatal("expiry", err)
				}
			} else if action == "cancel" {
				cancel()
				if _, err := s.NextFrame(ctx, time.Hour); !errors.Is(err, context.Canceled) {
					t.Fatal("cancel", err)
				}
			} else if action == "revoke" {
				a.Revoke()
			}
			if action == "shutdown" {
				done := make(chan struct{})
				go func() { <-s.Context().Done(); release(); close(done) }()
				if err := h.Close(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("writer did not join")
				}
			} else {
				s.Close()
				release()
				if err := h.Close(ctx); err != nil {
					t.Fatal(err)
				}
			}
			// No fixture drain: successful Close itself must join owned callbacks.
			evidenceBalanced(t, e)
			h.mu.Lock()
			retained := len(h.subscriptions) + len(s.queue) + s.charged
			h.mu.Unlock()
			if retained != 0 {
				t.Fatal("retained subscription/queue", retained)
			}
			if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
				t.Fatal(d)
			}
			a.mu.Lock()
			watchers := len(a.watchers)
			a.mu.Unlock()
			if watchers != 0 {
				t.Fatal("retained authority hooks", watchers)
			}
			for _, kind := range []EvidenceResource{EvidenceDispatchTask, EvidenceDispatchTicker, EvidenceCapabilityExpiry, EvidenceCapabilityHook, EvidenceSubscriptionHook, EvidenceWriterTask, EvidenceShutdownDeadline} {
				acquired, _ := e.Balance(kind)
				if acquired == 0 {
					t.Fatalf("unexercised resource %d", kind)
				}
			}
		})
	}
}

// Wait for the actual dispatcher finalizer, not a sleep-based scheduling guess.
func evidenceWaitSealed(t *testing.T, ctx context.Context, h *Service) {
	t.Helper()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for {
		h.callbacks.mu.Lock()
		sealed := h.callbacks.sealed
		h.callbacks.mu.Unlock()
		if sealed {
			return
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			t.Fatal("dispatcher did not reach callback join")
		}
	}
}

// Every call is bounded while an owned callback is held outside production
// locks. Failed callers do not abandon the service join; a final retry succeeds.
func evidenceCloseBlocked(t *testing.T, ctx context.Context, h *Service) {
	t.Helper()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.Close(canceled); !errors.Is(err, ErrShutdownIncomplete) {
		t.Fatal("canceled close", err)
	}
	evidenceWaitSealed(t, ctx, h)
	expired, finish := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	if err := h.Close(expired); !errors.Is(err, ErrShutdownIncomplete) {
		finish()
		t.Fatal("expired close", err)
	}
	finish()
	deadline, finish := context.WithTimeout(ctx, 20*time.Millisecond)
	if err := h.Close(deadline); !errors.Is(err, ErrShutdownIncomplete) {
		finish()
		t.Fatal("bounded close returned before callback", err)
	}
	finish()
	select {
	case <-h.done:
		t.Fatal("shutdown completed with an outstanding callback")
	default:
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 1 {
		t.Fatal("incomplete shutdown accounting", d)
	}
}
func evidenceCloseComplete(t *testing.T, ctx context.Context, h *Service, e *Evidence) {
	t.Helper()
	if err := h.Close(ctx); err != nil {
		t.Fatal("final close retry", err)
	}
	// This assertion is immediate: no fixture callback drain after success.
	evidenceBalanced(t, e)
	h.mu.Lock()
	retained := len(h.subscriptions)
	h.mu.Unlock()
	if retained != 0 {
		t.Fatal("retained subscriptions", retained)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal(d)
	}
}

func TestEventEvidenceShutdownRevokeJoin(t *testing.T) {
	e := &Evidence{}
	bounded, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	ctx := WithEvidence(bounded, e)
	a := testAuthority(t)
	h, err := NewService(ctx, &testJournal{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close(context.Background())
	cap, err := a.IssueRead("control", "", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	s, err := h.Subscribe(ctx, cap, "0")
	if err != nil {
		t.Fatal(err)
	}
	entered, resume, joined := make(chan struct{}), make(chan struct{}), make(chan struct{})
	resumeOnce := sync.OnceFunc(func() { close(resume) })
	defer resumeOnce()
	a.mu.Lock()
	if len(a.watchers) != 1 {
		a.mu.Unlock()
		t.Fatal("expected exactly one subscription hook")
	}
	for key, callback := range a.watchers {
		a.watchers[key] = func() { close(entered); <-resume; callback() }
	}
	a.mu.Unlock()
	go func() { defer close(joined); a.Revoke() }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("revoke hook did not start")
	}
	evidenceCloseBlocked(t, ctx, h)
	// Unregister remains nonblocking/idempotent even after transfer by Revoke.
	s.Close()
	s.Close()
	s.unwatch()
	s.unwatch()
	s.stopWatch()
	s.stopWatch()
	acquired, released := e.Balance(EvidenceCapabilityHook)
	if acquired-released != 1 {
		t.Fatal("transferred hook ownership lost", acquired, released)
	}
	// Concurrent successful Close callers share the same dispatcher join.
	closed := make(chan error, 2)
	for range 2 {
		go func() { closed <- h.Close(ctx) }()
	}
	resumeOnce()
	for range 2 {
		select {
		case err := <-closed:
			if err != nil {
				t.Fatal("concurrent Close", err)
			}
		case <-ctx.Done():
			t.Fatal("concurrent Close callers did not join")
		}
	}
	evidenceCloseComplete(t, ctx, h, e)
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("revoke caller did not join")
	}
}

// The same registered AfterFunc seam is used by subscription cancellation and
// dispatch interruption. A held callback must outlive neither successful Close.
func TestEventEvidenceShutdownAfterFuncJoin(t *testing.T) {
	for _, kind := range []EvidenceResource{EvidenceSubscriptionHook, EvidenceReplayHook} {
		t.Run(fmt.Sprint(kind), func(t *testing.T) {
			e := &Evidence{}
			bounded, finish := context.WithTimeout(t.Context(), 2*time.Second)
			defer finish()
			ctx := WithEvidence(bounded, e)
			h, err := NewService(ctx, &testJournal{})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close(context.Background())
			owned, cancel := context.WithCancel(context.WithValue(ctx, callbackOwnerKey{}, &h.callbacks))
			defer cancel()
			entered, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			stop, err := evidenceAfterFunc(owned, kind, func() { close(entered); <-resume })
			if err != nil {
				t.Fatal(err)
			}
			cancel()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("owned hook did not start")
			}
			if stop() || stop() {
				t.Fatal("running hook was reported stopped")
			}
			evidenceCloseBlocked(t, ctx, h)
			release()
			evidenceCloseComplete(t, ctx, h, e)
		})
	}
}

type evidenceBoundReplay struct {
	ready, entered, resume, returned chan struct{}
}

func (j *evidenceBoundReplay) Replay(ctx context.Context, cap ReadCapability, cursor string, limit int) (ReplayPage, error) {
	if limit == 0 {
		return ReplayPage{Barrier: "0", Complete: true}, nil
	}
	defer close(j.returned)
	a := cap.authority
	a.mu.Lock()
	prior := make(map[*byte]bool, len(a.watchers))
	for key := range a.watchers {
		prior[key] = true
	}
	a.mu.Unlock()
	call, release, err := cap.Bind(ctx)
	if err != nil {
		return ReplayPage{}, err
	}
	defer release()
	a.mu.Lock()
	for key, callback := range a.watchers {
		if !prior[key] {
			a.watchers[key] = func() { close(j.entered); <-j.resume; callback() }
		}
	}
	a.mu.Unlock()
	close(j.ready)
	<-call.Done()
	return ReplayPage{}, call.Err()
}
func TestEventEvidenceShutdownReplayBindingJoin(t *testing.T) {
	e := &Evidence{}
	bounded, finish := context.WithTimeout(t.Context(), 2*time.Second)
	defer finish()
	ctx := WithEvidence(bounded, e)
	j := &evidenceBoundReplay{ready: make(chan struct{}), entered: make(chan struct{}), resume: make(chan struct{}), returned: make(chan struct{})}
	h, err := NewService(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close(context.Background())
	release := sync.OnceFunc(func() { close(j.resume) })
	defer release()
	a := testAuthority(t)
	cap, err := a.IssueRead("control", "", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Subscribe(ctx, cap, "0"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-j.ready:
	case <-ctx.Done():
		t.Fatal("replay binding not reached")
	}
	revoked := make(chan struct{})
	go func() { defer close(revoked); a.Revoke() }()
	select {
	case <-j.entered:
	case <-ctx.Done():
		t.Fatal("replay revoke not transferred")
	}
	evidenceCloseBlocked(t, ctx, h)
	select {
	case <-j.returned:
	default:
		t.Fatal("dispatcher did not finish replay before callback join")
	}
	release()
	evidenceCloseComplete(t, ctx, h, e)
	select {
	case <-revoked:
	case <-ctx.Done():
		t.Fatal("revoke caller did not join")
	}
}

func TestEventEvidencePendingCallbackRelease(t *testing.T) {
	e := &Evidence{}
	owner := &callbackOwner{}
	ctx := context.WithValue(WithEvidence(t.Context(), e), callbackOwnerKey{}, owner)
	a := testAuthority(t)
	cap, err := a.IssueRead("control", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	unwatch, err := cap.watch(ctx, func() { t.Error("unregistered callback ran") })
	if err != nil {
		t.Fatal(err)
	}
	stop, err := evidenceAfterFunc(ctx, EvidenceSubscriptionHook, func() { t.Error("stopped callback ran") })
	if err != nil {
		t.Fatal(err)
	}
	unwatch()
	unwatch()
	if !stop() || stop() {
		t.Fatal("stop was not idempotent")
	}
	joined := make(chan struct{})
	go func() { owner.closeAndWait(); close(joined) }()
	bounded, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	select {
	case <-joined:
	case <-bounded.Done():
		t.Fatal("pending callbacks not released")
	}
	evidenceBalanced(t, e)
	if _, err := cap.watch(ctx, func() {}); err != ErrStreamShutdown {
		t.Fatal("late registration after seal", err)
	}
	if _, err := evidenceAfterFunc(ctx, EvidenceReplayHook, func() {}); err != ErrStreamShutdown {
		t.Fatal("late AfterFunc after seal", err)
	}
	evidenceBalanced(t, e)
}

func TestEventEvidenceAfterFuncOwnership(t *testing.T) {
	for _, run := range []bool{false, true} {
		t.Run(fmt.Sprint(run), func(t *testing.T) {
			e := &Evidence{}
			bound, finish := context.WithTimeout(t.Context(), time.Second)
			defer finish()
			ctx, cancel := context.WithCancel(WithEvidence(bound, e))
			defer cancel()
			entered, exit, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(exit) })
			defer release()
			stop, err := evidenceAfterFunc(ctx, EvidenceReplayHook, func() { close(entered); <-exit; close(done) })
			if err != nil {
				t.Fatal(err)
			}
			if !run {
				if !stop() || stop() {
					t.Fatal("stop semantics changed")
				}
			} else {
				cancel()
				select {
				case <-entered:
				case <-bound.Done():
					t.Fatal("hook not started")
				}
				if stop() {
					t.Fatal("running hook reported stopped")
				}
				if e.Remaining() != 1 {
					t.Fatal("running hook was hidden")
				}
				release()
				select {
				case <-done:
				case <-bound.Done():
					t.Fatal("hook not completed")
				}
				evidenceDrain(t, bound, e)
			}
			evidenceBalanced(t, e)
		})
	}
}

func TestEventEvidenceReconcileBalance(t *testing.T) {
	for _, action := range []string{"normal", "cancel", "revoke", "error"} {
		t.Run(action, func(t *testing.T) {
			e := &Evidence{}
			bound, finish := context.WithTimeout(t.Context(), time.Second)
			defer finish()
			ctx, cancel := context.WithCancel(WithEvidence(bound, e))
			defer cancel()
			a := testAuthority(t)
			cap, err := a.IssueRead("box", "11111111111111111111111111111111", time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			h, err := NewService(ctx, &testJournal{})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close(context.Background())
			reader := testSnapshotReader(func(read context.Context, _ ReadCapability, _ SnapshotRequest) (Snapshot, error) {
				switch action {
				case "cancel":
					cancel()
					return Snapshot{}, read.Err()
				case "revoke":
					a.Revoke()
					return Snapshot{}, read.Err()
				case "error":
					return Snapshot{}, ErrUnavailable
				}
				return Snapshot{Observation: &ObservationSnapshot{Revision: 1}}, nil
			})
			_, err = h.Reconcile(ctx, cap, reader, SnapshotRequest{Observation: true})
			if action == "normal" && err != nil || action != "normal" && err == nil {
				t.Fatal("reconcile outcome", err)
			}
			if err := h.Close(bound); err != nil {
				t.Fatal(err)
			}
			evidenceDrain(t, bound, e)
			for _, kind := range []EvidenceResource{EvidenceReconcileDeadline, EvidenceCapabilityExpiry, EvidenceCapabilityHook} {
				acquired, _ := e.Balance(kind)
				if acquired == 0 {
					t.Fatal("unexercised reconcile resource", kind)
				}
			}
		})
	}
}

func TestEventEvidenceRecorder(t *testing.T) {
	var disabled *Evidence
	if EvidenceFrom(context.Background()) != nil {
		t.Fatal("enabled by default")
	}
	if n := testing.AllocsPerRun(100, func() {
		disabled.Mark(EvidenceCommit)
		disabled.Acquire(EvidenceIdleTimer)
		disabled.Release(EvidenceIdleTimer)
	}); n != 0 {
		t.Fatal("disabled allocation", n)
	}
	e := &Evidence{}
	if EvidenceFrom(WithEvidence(context.Background(), e)) != e {
		t.Fatal("recorder context lost")
	}
	e.Mark(EvidenceCommit)
	at, ok := e.Observation(EvidenceCommit, 0)
	if !ok || at.IsZero() || at == at.Round(0) {
		t.Fatal("monotonic component missing")
	}
	if n := testing.AllocsPerRun(100, func() { e.Mark(EvidenceEnqueue); e.Acquire(EvidenceIdleTimer); e.Release(EvidenceIdleTimer) }); n != 0 {
		t.Fatal("observer allocated", n)
	}
	for range 1025 {
		e.Mark(EvidenceWrite)
	}
	if e.Count(EvidenceWrite) != 1025 {
		t.Fatal("overflow was not counted")
	}
	if _, ok := e.Observation(EvidenceWrite, 1023); !ok {
		t.Fatal("last bounded slot absent")
	}
	if _, ok := e.Observation(EvidenceWrite, 1024); ok {
		t.Fatal("overflow allocated a slot")
	}
	if e.Remaining() != 0 {
		t.Fatal("balanced scopes retained")
	}
}

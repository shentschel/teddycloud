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
			// Existing Close joins dispatch and writer work. Pending AfterFunc callbacks
			// may require this separate, bounded fixture drain (see gap test below).
			evidenceDrain(t, ctx, e)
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

// A scheduler gate outside every production lock holds a callback already
// transferred out of Authority.watchers by Revoke. No event behavior is changed.
// This is a regression characterization of an OPEN acceptance gap, not a clean
// shutdown assertion: Close currently returns success before that hook joins.
func TestEventEvidenceShutdownOutstandingRevoke(t *testing.T) {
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
	if _, err := h.Subscribe(ctx, cap, "0"); err != nil {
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
	if err := h.Close(ctx); err != nil {
		t.Fatal("unexpected close failure", err)
	}
	acquired, released := e.Balance(EvidenceCapabilityHook)
	if acquired-released != 1 {
		t.Fatalf("expected one outstanding transferred hook, got %d", acquired-released)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal(d)
	}
	select {
	case <-joined:
		t.Fatal("gated revoke unexpectedly joined")
	default:
	}
	t.Log("OPEN: successful Close and zero diagnostics coexist with one outstanding capability hook")
	resumeOnce()
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("revoke did not finish after fixture release")
	}
	evidenceDrain(t, ctx, e)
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
			stop := evidenceAfterFunc(ctx, EvidenceReplayHook, func() { close(entered); <-exit; close(done) })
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

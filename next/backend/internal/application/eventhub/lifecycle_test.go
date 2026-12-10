package eventhub

import (
	"context"
	"errors"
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

package eventhub

import (
	"context"
	"errors"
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

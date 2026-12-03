package sse

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

type blockedWriter struct {
	*httptest.ResponseRecorder
	mu       sync.Mutex
	deadline time.Time
	cut      chan struct{}
	start    chan time.Time
	once     sync.Once
	short    bool
}

func (w *blockedWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadline = deadline
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		w.once.Do(func() { close(w.cut) })
	}
	return nil
}

func (w *blockedWriter) Write(frame []byte) (int, error) {
	beforeDelimiter := len(frame) - 1
	n, _ := w.ResponseRecorder.Write(frame[:beforeDelimiter])
	if w.short {
		return n, nil
	}
	w.mu.Lock()
	deadline := w.deadline
	w.mu.Unlock()
	w.start <- deadline
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-w.cut:
	case <-timer.C:
	}
	return n, os.ErrDeadlineExceeded
}

func TestEventLifecyclePartialReplay(t *testing.T) {
	o, h := owner(t, tenantA)
	l := lease(t, o, boxA)
	c := scope(t, o, "box", boxA)
	cursor := barrier(t, o, c)
	report(t, o, l, 1, "stopped")
	handler := NewHandler(h, fixed(c))
	w := &blockedWriter{ResponseRecorder: httptest.NewRecorder(), short: true}
	handler.ServeHTTP(w, streamRequest(t, "http://local.invalid/", cursor))
	fragment := w.Body.String()
	if strings.HasSuffix(fragment, "\n\n") || strings.Contains(fragment, "stream.reset") {
		t.Fatal("partial frame gained a terminator")
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	resp := connect(t, server, cursor)
	if got := readFrame(t, bufio.NewReader(resp.Body)); got != fragment+"\n" {
		t.Fatalf("partial event was skipped or changed: %q", got)
	}
}

func TestEventLifecycleBlockedWriter(t *testing.T) {
	for _, action := range []string{"deadline", "disconnect", "revoke", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			o, h := owner(t, tenantA)
			l := lease(t, o, boxA)
			c := scope(t, o, "box", boxA)
			cursor := barrier(t, o, c)
			report(t, o, l, 1, "stopped")
			request, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := &blockedWriter{ResponseRecorder: httptest.NewRecorder(), cut: make(chan struct{}), start: make(chan time.Time, 1)}
			done := make(chan struct{})
			r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(request)
			r.Header.Set("Last-Event-ID", cursor)
			go func() {
				defer close(done)
				NewHandler(h, fixed(c)).ServeHTTP(w, r)
			}()
			select {
			case deadline := <-w.start:
				if remaining := time.Until(deadline); remaining > ev.OperationTimeout || remaining < ev.OperationTimeout-time.Second {
					t.Fatal("unexpected per-frame deadline", remaining)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no partial write")
			}
			switch action {
			case "disconnect":
				cancel()
			case "revoke":
				if err := o.RevokeEventReadCapabilities(t.Context()); err != nil {
					t.Fatal(err)
				}
			case "shutdown":
				if err := o.Close(t.Context()); err != nil {
					t.Fatal("owner failed to join handler", err)
				}
			}
			limit := time.Second
			if action == "deadline" {
				limit += ev.OperationTimeout
			}
			waitForHandler(t, done, limit)
			body := w.Body.String()
			if !strings.HasPrefix(body, "id: ") || strings.Contains(body, "stream.reset") || strings.HasSuffix(body, "\n\n") {
				t.Fatalf("expected partial frame and no reset, got %q", body)
			}
			if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
				t.Fatal("writer leaked registration or charges", d)
			}
		})
	}
}

func waitForHandler(t *testing.T, done <-chan struct{}, limit time.Duration) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatal("HTTP handler did not exit")
	}
}

func TestEventRevocationExpiredGrant(t *testing.T) {
	o, h := owner(t, tenantA)
	cap, err := o.EventReadCapability(t.Context(), "control", "", time.Now().Add(400*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(NewHandler(h, fixed(cap)))
	t.Cleanup(server.Close)
	resp := connect(t, server, barrier(t, o, cap))
	stream := bufio.NewReader(resp.Body)
	if got := readFrame(t, stream); got != string(resetFrame("revoked")) {
		t.Fatal("expiry reset", got)
	}
	if _, err := stream.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatal("expired stream still open", err)
	}
}

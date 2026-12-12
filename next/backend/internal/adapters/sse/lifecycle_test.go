package sse

import (
	"bufio"
	"context"
	"errors"
	"github.com/shentschel/teddycloud/next/backend/internal/adapters/sqlite"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	if !w.deadline.IsZero() {
		t.Fatal("partial-write deadline retained")
	}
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
			w.mu.Lock()
			deadline := w.deadline
			w.mu.Unlock()
			if !deadline.IsZero() {
				t.Fatal("blocked-writer deadline retained")
			}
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

func evidenceOwner(t *testing.T) (*sqlite.LifecycleOwner, *ev.Service, context.Context, *ev.Evidence) {
	t.Helper()
	e := &ev.Evidence{}
	ctx := ev.WithEvidence(t.Context(), e)
	o, err := sqlite.OpenLifecycleOwner(t.Context(), sqlite.Config{Path: filepath.Join(t.TempDir(), "evidence.sqlite")}, sqlite.SchemaMigrations())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := o.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	h, err := o.NewEventHub(ctx, tenantA)
	if err != nil {
		t.Fatal(err)
	}
	return o, h, ctx, e
}

func drainWriterEvidence(t *testing.T, e *ev.Evidence) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for e.Remaining() != 0 {
		select {
		case <-poll.C:
		case <-ctx.Done():
			t.Fatal("fixture callback drain timed out", e.Remaining())
		}
	}
	for kind := ev.EvidenceResource(0); kind <= ev.EvidenceWriteHook; kind++ {
		acquired, released := e.Balance(kind)
		if acquired != released {
			t.Errorf("resource %d acquired=%d released=%d", kind, acquired, released)
		}
	}
}

// Deadline state and hook balance are checked independently at cleanup.
type deadlineExitWriter struct {
	*httptest.ResponseRecorder
	evidence                     *ev.Evidence
	mode                         string
	setErr, clearErr             error
	deadline                     time.Time
	installs, clears, interrupts int
	hookJoined                   bool
	entered, proceed             chan struct{}
	bound                        context.Context
}

func (w *deadlineExitWriter) SetWriteDeadline(d time.Time) error {
	if d.IsZero() {
		w.clears++
		a, r := w.evidence.Balance(ev.EvidenceWriteHook)
		w.hookJoined = a == 1 && r == 1
		if w.clearErr != nil {
			return w.clearErr
		}
		w.deadline = d
		return nil
	}
	if !d.After(time.Now()) {
		w.interrupts++
		w.deadline = d
		close(w.entered)
		select {
		case <-w.proceed:
		case <-w.bound.Done():
			return w.bound.Err()
		}
		return nil
	}
	w.installs++
	if w.setErr != nil {
		return w.setErr
	}
	w.deadline = d
	return nil
}
func (w *deadlineExitWriter) Write(p []byte) (int, error) {
	switch w.mode {
	case "write-error":
		return 0, io.ErrClosedPipe
	case "short-write":
		return w.ResponseRecorder.Write(p[:len(p)-1])
	}
	return w.ResponseRecorder.Write(p)
}
func (w *deadlineExitWriter) FlushError() error {
	if w.mode == "flush-error" {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func TestEventEvidenceWriteExit(t *testing.T) {
	for _, ending := range []string{"normal", "write-error", "short-write", "flush-error", "panic", "check-panic", "cancel", "check-error", "check-cancel", "pre-cancel", "set-error"} {
		t.Run(ending, func(t *testing.T) {
			for _, failClear := range []bool{false, true} {
				name := "clear-ok"
				if failClear {
					name = "clear-error"
				}
				t.Run(name, func(t *testing.T) {
					e := &ev.Evidence{}
					bound, finish := context.WithTimeout(t.Context(), 2*time.Second)
					defer finish()
					ctx, cancel := context.WithCancel(ev.WithEvidence(bound, e))
					defer cancel()
					clearErr := errors.New("synthetic clear failure")
					w := &deadlineExitWriter{ResponseRecorder: httptest.NewRecorder(), evidence: e, mode: ending, bound: bound, entered: make(chan struct{}), proceed: make(chan struct{})}
					resume := sync.OnceFunc(func() { close(w.proceed) })
					defer resume()
					if failClear {
						w.clearErr = clearErr
					}
					if ending == "pre-cancel" {
						cancel()
					}
					if ending == "set-error" {
						w.setErr = ev.ErrUnavailable
					}
					check := func() error {
						switch ending {
						case "check-error":
							return ev.ErrRevoked
						case "check-panic":
							panic("writer panic")
						case "check-cancel":
							cancel()
						}
						return nil
					}
					var got error
					var recovered any
					writes := 0
					done := make(chan struct{})
					go func() {
						defer close(done)
						defer func() { recovered = recover() }()
						got = writeFrame(ctx, http.NewResponseController(w), check, func() error {
							writes++
							switch ending {
							case "panic":
								panic("writer panic")
							case "cancel":
								cancel()
								select {
								case <-w.entered:
								case <-bound.Done():
									return bound.Err()
								}
								return context.Canceled
							}
							return flushFrame(w, http.NewResponseController(w), []byte("data: synthetic\n\n"))
						})
					}()
					if ending == "cancel" {
						select {
						case <-w.entered:
						case <-bound.Done():
							t.Fatal("cancellation hook did not start")
						}
					}
					// Permit an already-started callback to finish; cleanup itself must join it.
					resume()
					select {
					case <-done:
					case <-bound.Done():
						t.Fatal("write did not join")
					}
					installed := ending != "pre-cancel" && ending != "set-error"
					wantScopes := int64(0)
					if installed {
						wantScopes = 1
						if w.clears != 1 || !w.hookJoined {
							t.Fatal("cleanup missing or preceded hook join", w.clears, w.hookJoined)
						}
						if !failClear && !w.deadline.IsZero() {
							t.Fatal("deadline retained")
						}
						if failClear && w.deadline.IsZero() {
							t.Fatal("failed clear reported release")
						}
					} else if w.clears != 0 || writes != 0 {
						t.Fatal("uninstalled deadline or write touched")
					}
					if ending == "cancel" && w.interrupts != 1 {
						t.Fatal("running cancellation hook not exercised")
					}
					for _, kind := range []ev.EvidenceResource{ev.EvidenceWriteScope, ev.EvidenceWriteHook} {
						a, r := e.Balance(kind)
						if a != wantScopes || r != wantScopes {
							t.Fatal("unbalanced write ownership", kind, a, r)
						}
					}
					if ending == "panic" || ending == "check-panic" {
						if recovered != "writer panic" {
							t.Fatal("panic replaced", recovered)
						}
						return
					}
					if recovered != nil {
						t.Fatal(recovered)
					}
					var want error
					switch ending {
					case "write-error":
						want = io.ErrClosedPipe
					case "short-write":
						want = io.ErrShortWrite
					case "flush-error":
						want = io.ErrUnexpectedEOF
					case "cancel", "check-cancel", "pre-cancel":
						want = context.Canceled
					case "check-error":
						want = ev.ErrRevoked
					case "set-error":
						want = ev.ErrUnavailable
					default:
						if failClear {
							want = clearErr
						}
					}
					if got != want {
						t.Fatalf("error precedence changed: got %v want %v", got, want)
					}
					if strings.HasPrefix(ending, "check-") && writes != 0 {
						t.Fatal("rejected check reached write")
					}
				})
			}
		})
	}
}

// A full frame followed by a failed deadline clear is not permission to send
// another frame. The actual handler must stop without a reset or retry.
type clearFailureWriter struct {
	*httptest.ResponseRecorder
	clears, writes int
}

func (w *clearFailureWriter) SetWriteDeadline(d time.Time) error {
	if d.IsZero() {
		w.clears++
		// Admission probe and header cleanup succeed; event cleanup fails.
		if w.clears == 3 {
			return io.ErrClosedPipe
		}
	}
	return nil
}
func (w *clearFailureWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.ResponseRecorder.Write(p)
}

func TestEventWriterDeadlineClearFailureStopsHandler(t *testing.T) {
	o, h := owner(t, tenantA)
	l := lease(t, o, boxA)
	cap := scope(t, o, "box", boxA)
	cursor := barrier(t, o, cap)
	report(t, o, l, 1, "stopped")
	report(t, o, l, 2, "stopped")
	page, err := o.Replay(t.Context(), cap, cursor, 2)
	if err != nil || len(page.Records) != 2 {
		t.Fatal("fixture", err)
	}
	want, err := eventFrame(page.Records[0])
	if err != nil {
		t.Fatal(err)
	}
	w := &clearFailureWriter{ResponseRecorder: httptest.NewRecorder()}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	r.Header.Set("Last-Event-ID", cursor)
	done := make(chan struct{})
	go func() { defer close(done); NewHandler(h, fixed(cap)).ServeHTTP(w, r) }()
	waitForHandler(t, done, 3*time.Second)
	if ctx.Err() != nil {
		t.Fatal("watchdog masked cleanup failure")
	}
	if w.clears != 3 || w.writes != 1 || w.Body.String() != string(want) {
		t.Fatal("handler continued after clear failure")
	}
	if err := h.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal(d)
	}
}

// Store the controller state separately from task lifetime. A rejected clear
// leaves an unconfirmed deadline even after the writer and hub have joined.
type ownershipDeadlineWriter struct {
	*httptest.ResponseRecorder
	cancel    context.CancelFunc
	failClear bool
	clears    int
	deadline  time.Time
}

func (w *ownershipDeadlineWriter) SetWriteDeadline(d time.Time) error {
	if d.IsZero() {
		w.clears++
		if w.failClear && w.clears == 3 {
			return io.ErrClosedPipe
		}
	}
	w.deadline = d
	return nil
}
func (w *ownershipDeadlineWriter) Flush() {
	if w.Body.Len() > 0 && !w.failClear {
		w.cancel()
	}
}
func TestEventEvidenceShutdownWriterOwnership(t *testing.T) {
	for _, failClear := range []bool{false, true} {
		name := "clear-success"
		if failClear {
			name = "clear-failure"
		}
		t.Run(name, func(t *testing.T) {
			o, h, observed, e := evidenceOwner(t)
			l := lease(t, o, boxA)
			grant := scope(t, o, "box", boxA)
			cursor := barrier(t, o, grant)
			report(t, o, l, 1, "stopped")
			page, err := o.Replay(t.Context(), grant, cursor, 1)
			if err != nil || len(page.Records) != 1 {
				t.Fatal("fixture replay", err)
			}
			want, err := eventFrame(page.Records[0])
			if err != nil {
				t.Fatal(err)
			}
			bounded, finish := context.WithTimeout(observed, 2*time.Second)
			defer finish()
			ctx, cancel := context.WithCancel(bounded)
			defer cancel()
			w := &ownershipDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, failClear: failClear}
			r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
			r.Header.Set("Last-Event-ID", cursor)
			done := make(chan struct{})
			go func() { defer close(done); NewHandler(h, fixed(grant)).ServeHTTP(w, r) }()
			waitForHandler(t, done, 3*time.Second)
			if bounded.Err() != nil {
				t.Fatal("watchdog masked writer completion")
			}
			if failClear && ctx.Err() != nil {
				t.Fatal("cancellation masked clear failure")
			}
			if w.Body.String() != string(want) || w.clears != 3 {
				t.Fatal("incorrect frame or cleanup attempt")
			}
			if !failClear && !w.deadline.IsZero() || failClear && w.deadline.IsZero() {
				t.Fatal("unproven deadline release")
			}
			closeCtx, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			if err := o.Close(closeCtx); err != nil {
				t.Fatal(err)
			}
			// No callback polling/drain: the successful Close is the completion fence.
			for kind := ev.EvidenceResource(0); kind <= ev.EvidenceWriteHook; kind++ {
				a, r := e.Balance(kind)
				remaining := int64(0)
				if kind == ev.EvidenceWriteDeadline && failClear {
					remaining = 1
				}
				if a-r != remaining {
					t.Errorf("resource %d acquired=%d released=%d want remaining=%d", kind, a, r, remaining)
				}
			}
			a, rCount := e.Balance(ev.EvidenceWriteDeadline)
			if a != 2 || rCount != 2 && !failClear || rCount != 1 && failClear {
				t.Fatal("header/event deadline accounting", a, rCount)
			}
			if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
				t.Fatal(d)
			}
		})
	}
}

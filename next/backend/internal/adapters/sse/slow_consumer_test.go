package sse

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// A cooperative finite fixture pauses exactly one write. It neither fills a
// socket nor attempts queue overflow; real socket/resource saturation is a gap.
type acceptancePausedWriter struct {
	header      http.Header
	entered     chan struct{}
	proceed     chan struct{}
	interrupted chan struct{}
	frames      chan string
	first       sync.Once
	interrupt   sync.Once
}

func (w *acceptancePausedWriter) Header() http.Header { return w.header }
func (*acceptancePausedWriter) WriteHeader(int)       {}
func (*acceptancePausedWriter) Flush()                {}
func (w *acceptancePausedWriter) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		w.interrupt.Do(func() { close(w.interrupted) })
	}
	return nil
}
func (w *acceptancePausedWriter) Write(p []byte) (int, error) {
	w.first.Do(func() {
		close(w.entered)
		select {
		case <-w.proceed:
		case <-w.interrupted:
		}
	})
	select {
	case <-w.interrupted:
		return 0, context.Canceled
	default:
	}
	select {
	case w.frames <- string(p):
		return len(p), nil
	default:
		return 0, fmt.Errorf("finite fixture frame capacity")
	}
}
func TestEventSlowConsumer(t *testing.T) {
	o, h := owner(t, tenantA)
	slowLease, healthyLease := lease(t, o, boxA), lease(t, o, boxB)
	cap := scope(t, o, "box", boxA)
	start := barrier(t, o, cap)
	w := &acceptancePausedWriter{header: make(http.Header), entered: make(chan struct{}), proceed: make(chan struct{}), interrupted: make(chan struct{}), frames: make(chan string, 4)}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	done := make(chan struct{})
	request := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	request.Header.Set("Last-Event-ID", start)
	go func() { defer close(done); NewHandler(h, fixed(cap)).ServeHTTP(w, request) }()
	resume := sync.OnceFunc(func() { close(w.proceed) })
	t.Cleanup(func() { resume(); cancel(); waitForHandler(t, done, time.Second) })
	report(t, o, slowLease, 1, "stopped")
	select {
	case <-w.entered:
	case <-ctx.Done():
		t.Fatal("fixture write not reached")
	}
	for i := uint64(2); i <= 4; i++ {
		report(t, o, slowLease, i, "stopped")
	}
	healthy := scope(t, o, "box", boxB)
	checkpoint := barrier(t, o, healthy)
	server := httptest.NewServer(NewHandler(h, fixed(healthy)))
	t.Cleanup(server.Close)
	response := connect(t, server, checkpoint)
	report(t, o, healthyLease, 1, "stopped")
	page, err := o.Replay(t.Context(), healthy, checkpoint, 16)
	if err != nil || len(page.Records) != 1 {
		t.Fatal("healthy producer", err)
	}
	expected, err := eventFrame(page.Records[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := readFrame(t, bufio.NewReader(response.Body)); got != string(expected) {
		t.Fatal("healthy stream did not progress independently")
	}
	response.Body.Close()
	resume()
	page, err = o.Replay(t.Context(), cap, start, 16)
	if err != nil || len(page.Records) != 4 {
		t.Fatal("finite slow fixture", err)
	}
	for _, record := range page.Records {
		expected, err := eventFrame(record)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-w.frames:
			if got != string(expected) {
				t.Fatal("slow stream lost order")
			}
		case <-ctx.Done():
			t.Fatal("finite slow stream did not drain")
		}
	}
	cancel()
	waitForHandler(t, done, time.Second)
	if err := h.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 || d.SlowDisconnects != 0 {
		t.Fatal("finite transport cleanup", d)
	}
}

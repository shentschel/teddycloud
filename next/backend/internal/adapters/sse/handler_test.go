package sse

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shentschel/teddycloud/next/backend/internal/adapters/sqlite"
	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

const (
	tenantA = "11111111111111111111111111111111"
	tenantB = "22222222222222222222222222222222"
	boxA    = "33333333333333333333333333333333"
	boxB    = "44444444444444444444444444444444"
)

func owner(t *testing.T, tenant string) (*sqlite.LifecycleOwner, *ev.Service) {
	t.Helper()
	o, err := sqlite.OpenLifecycleOwner(t.Context(), sqlite.Config{Path: filepath.Join(t.TempDir(), "events.sqlite")}, sqlite.SchemaMigrations())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := o.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	hub, err := o.NewEventHub(t.Context(), tenant)
	if err != nil {
		t.Fatal(err)
	}
	return o, hub
}

func scope(t *testing.T, o *sqlite.LifecycleOwner, kind, box string) ev.ReadCapability {
	t.Helper()
	cap, err := o.EventReadCapability(t.Context(), kind, box, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return cap
}

func barrier(t *testing.T, o *sqlite.LifecycleOwner, cap ev.ReadCapability) string {
	t.Helper()
	page, err := o.Replay(t.Context(), cap, "", 0)
	if err != nil || page.Barrier == "" {
		t.Fatal("barrier", err)
	}
	return page.Barrier
}

func lease(t *testing.T, o *sqlite.LifecycleOwner, box string) sqlite.EventObservationLease {
	t.Helper()
	lease, err := o.AcquireEventObservation(t.Context(), box)
	if err != nil {
		t.Fatal(err)
	}
	return lease
}

func report(t *testing.T, o *sqlite.LifecycleOwner, lease sqlite.EventObservationLease, seq uint64, state string) {
	t.Helper()
	_, err := o.ObserveEvent(t.Context(), lease, seq, ev.ObservationInput{
		Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: state},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func fixed(cap ev.ReadCapability) ScopeProvider {
	return func(*http.Request) (ev.ReadCapability, error) { return cap, nil }
}

func streamRequest(t *testing.T, url string, header ...string) *http.Request {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range header {
		r.Header.Add("Last-Event-ID", v)
	}
	return r
}

func connect(t *testing.T, server *httptest.Server, header ...string) *http.Response {
	t.Helper()
	resp, err := server.Client().Do(streamRequest(t, server.URL, header...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("stream admission returned %d: %s", resp.StatusCode, body)
	}
	return resp
}

func readFrame(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var frame strings.Builder
	for range 4 {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal("incomplete frame", err)
		}
		frame.WriteString(line)
		if line == "\n" {
			return frame.String()
		}
	}
	t.Fatal("missing frame boundary")
	return ""
}

func assertAdmission(t *testing.T, handler http.Handler, status int, body string, header ...string) {
	t.Helper()
	w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	handler.ServeHTTP(w, streamRequest(t, "http://local.invalid/?cursor=ignored", header...))
	if w.Code != status || w.Body.String() != body+"\n" ||
		strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("admission %d %q", w.Code, w.Body.String())
	}
}

type deadlineWriter struct{ *httptest.ResponseRecorder }

func (*deadlineWriter) SetWriteDeadline(time.Time) error { return nil }

func TestEventSSEHTTP(t *testing.T) {
	o, h := owner(t, tenantA)
	l := lease(t, o, boxA)
	c := scope(t, o, "box", boxA)
	cursor := barrier(t, o, c)
	handler := NewHandler(h, fixed(c))

	assertAdmission(t, handler, 409, "reconcile-required")
	assertAdmission(t, handler, 409, "reconcile-required", "")
	assertAdmission(t, handler, 400, "invalid-cursor", cursor, cursor)
	assertAdmission(t, handler, 400, "invalid-cursor", cursor+","+cursor)
	assertAdmission(t, handler, 400, "invalid-cursor", strings.Repeat("x", 513))
	assertAdmission(t, handler, 400, "invalid-cursor", "forged")
	assertAdmission(t, NewHandler(h, nil), 403, "forbidden", "forged")
	unsupported := httptest.NewRecorder()
	handler.ServeHTTP(unsupported, streamRequest(t, "http://local.invalid/", cursor))
	if unsupported.Code != 503 || h.Diagnostics().ActiveSubscribers != 0 {
		t.Fatal("unsupported writer admitted", unsupported.Code)
	}

	report(t, o, l, 1, "stopped")
	page, err := o.Replay(t.Context(), c, cursor, 1)
	if err != nil || len(page.Records) != 1 {
		t.Fatal("journal replay", err)
	}
	rec := page.Records[0]
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	resp := connect(t, server, cursor)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" ||
		resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatal("stream headers", resp.StatusCode, resp.Header)
	}
	want := fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", rec.Cursor, rec.Type, rec.Bytes)
	reader := bufio.NewReader(resp.Body)
	if got := readFrame(t, reader); got != want {
		t.Fatalf("frame differs: %q", got)
	}

	if err := o.RevokeEventReadCapabilities(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := readFrame(t, reader); got != string(resetFrame("revoked")) {
		t.Fatalf("reset differs: %q", got)
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatal("expected EOF", err)
	}
	assertAdmission(t, NewHandler(h, fixed(scope(t, o, "box", boxA))), 409, "reconcile-required", rec.Cursor)
}

func TestEventSSEIdleHeartbeat(t *testing.T) {
	o, hub := owner(t, tenantA)
	cap := scope(t, o, "control", "")
	handler := NewHandler(hub, fixed(cap)).(*handler)
	handler.idle = 10 * time.Millisecond
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	resp := connect(t, server, barrier(t, o, cap))
	if got := readFrame(t, bufio.NewReader(resp.Body)); got != heartbeat {
		t.Fatalf("heartbeat differs: %q", got)
	}
}

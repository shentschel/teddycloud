package sse

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/shentschel/teddycloud/next/backend/internal/adapters/sqlite"
	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

// Trusted synthetic ingress + real SQLite + the actual HTTP adapter. A frame
// proves transport progress only, never device acknowledgement.
func TestEventMilestone(t *testing.T) {
	o, h := owner(t, tenantA)
	l := lease(t, o, boxA)
	other := lease(t, o, boxB)
	cap := scope(t, o, "box", boxA)
	reconciled, err := h.Reconcile(t.Context(), cap, o, ev.SnapshotRequest{Observation: true})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{}, 2)
	handler := NewHandler(h, fixed(cap))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	response := connect(t, server, reconciled.Cursor)
	report(t, o, other, 1, "stopped")
	report(t, o, l, 1, "stopped")
	page, err := o.Replay(t.Context(), cap, reconciled.Cursor, 16)
	if err != nil || len(page.Records) != 1 {
		t.Fatal("box-scoped committed record", err)
	}
	assertFrame := func(reader *bufio.Reader, record ev.Record) {
		t.Helper()
		want := fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", record.Cursor, record.Type, record.Bytes)
		if got := readFrame(t, reader); got != want {
			t.Fatal("frame differs from committed record")
		}
	}
	assertFrame(bufio.NewReader(response.Body), page.Records[0])
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	waitForHandler(t, done, time.Second)
	last := page.Records[0].Cursor
	report(t, o, l, 2, "stopped")
	page, err = o.Replay(t.Context(), cap, last, 16)
	if err != nil || len(page.Records) != 1 {
		t.Fatal("offline committed record", err)
	}
	resumed := connect(t, server, last)
	assertFrame(bufio.NewReader(resumed.Body), page.Records[0])
	if err := resumed.Body.Close(); err != nil {
		t.Fatal(err)
	}
	waitForHandler(t, done, time.Second)
	if err := h.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal("HTTP cleanup", d)
	}
}

// Normal close/reopen, retained scoped checkpoint, then new leased input.
// This proves restart continuity, not crash or power-loss durability.
func TestEventMilestoneScopedRestartReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.sqlite")
	open := func() (*sqlite.LifecycleOwner, *ev.Service) {
		t.Helper()
		o, err := sqlite.OpenLifecycleOwner(t.Context(), sqlite.Config{Path: path}, sqlite.SchemaMigrations())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := o.Close(context.Background()); err != nil {
				t.Error(err)
			}
		})
		h, err := o.NewEventHub(t.Context(), tenantA)
		if err != nil {
			t.Fatal(err)
		}
		return o, h
	}
	o, h := open()
	leases := []sqlite.EventObservationLease{lease(t, o, boxA), lease(t, o, boxB)}
	caps := []ev.ReadCapability{scope(t, o, "box", boxA), scope(t, o, "box", boxB)}
	cursors := []string{barrier(t, o, caps[0]), barrier(t, o, caps[1])}
	want := make([][]ev.Record, 2)
	for seq := uint64(1); seq <= 2; seq++ {
		for _, l := range leases {
			report(t, o, l, seq, "stopped")
		}
	}
	for i, c := range caps {
		page, err := o.Replay(t.Context(), c, cursors[i], 16)
		if err != nil || len(page.Records) != 2 {
			t.Fatal("pre-restart fixture", err)
		}
		want[i] = page.Records
	}
	if err := o.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal("pre-restart ownership", d)
	}
	o, h = open()
	for i, box := range []string{boxA, boxB} {
		if err := caps[i].Authorize(); !errors.Is(err, ev.ErrRevoked) {
			t.Fatal("old local authority survived close", err)
		}
		c := scope(t, o, "box", box)
		page, err := o.Replay(t.Context(), c, cursors[i], 16)
		if err != nil || len(page.Records) != 3 || !page.Complete {
			t.Fatal("retained suffix plus restart invalidation", len(page.Records), err)
		}
		for n, r := range page.Records {
			e, err := ev.Decode(r.Bytes)
			if err != nil || e.Stream.BoxID == nil || *e.Stream.BoxID != box {
				t.Fatal("cross-box replay", err)
			}
			if n < 2 && (r.Cursor != want[i][n].Cursor || !bytes.Equal(r.Bytes, want[i][n].Bytes)) {
				t.Fatal("restart changed committed identity")
			}
			if n == 2 {
				p, ok := e.Payload.(ev.InvalidationPayload)
				if !ok || e.Type != ev.BoxInvalidated || p.Reason != "restart" {
					t.Fatal("missing restart fact")
				}
			}
		}
		snapshot, err := o.EventObservationSnapshot(t.Context(), c)
		if err != nil || snapshot.PlaybackFresh {
			t.Fatal("restart fabricated fresh observation", err)
		}
		if _, err := o.ObserveEvent(t.Context(), leases[i], 3, ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}}); !errors.Is(err, ev.ErrRevoked) {
			t.Fatal("old producer lease survived restart", err)
		}
		frames := make([][]byte, len(page.Records))
		for n, r := range page.Records {
			frames[n], err = eventFrame(r)
			if err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		w := &acceptanceBenchmarkWriter{header: make(http.Header), want: frames, cancel: cancel}
		r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		r.Header.Set("Last-Event-ID", cursors[i])
		NewHandler(h, fixed(c)).ServeHTTP(w, r)
		cancel()
		if w.failure != nil || w.count != len(frames) {
			t.Fatal("scoped HTTP restart replay", w.count, w.failure)
		}
		fresh := lease(t, o, box)
		checkpoint := barrier(t, o, c)
		report(t, o, fresh, 1, "stopped")
		live, err := o.Replay(t.Context(), c, checkpoint, 16)
		if err != nil || len(live.Records) != 1 {
			t.Fatal("fresh leased observation", err)
		}
		snapshot, err = o.EventObservationSnapshot(t.Context(), c)
		if err != nil || !snapshot.PlaybackFresh {
			t.Fatal("fresh report not reflected", err)
		}
	}
	if err := h.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal("restart replay cleanup", d)
	}
}

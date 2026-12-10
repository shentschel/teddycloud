package sse

import (
	"bufio"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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

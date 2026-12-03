package sse

import (
	"bufio"
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

type readerFunc func(context.Context, ev.ReadCapability, ev.SnapshotRequest) (ev.Snapshot, error)

func (f readerFunc) ReadEventSnapshot(ctx context.Context, cap ev.ReadCapability, q ev.SnapshotRequest) (ev.Snapshot, error) {
	return f(ctx, cap, q)
}

func TestEventReconciliationHTTP(t *testing.T) {
	o, hub := owner(t, tenantA)
	l := lease(t, o, boxA)
	cap := scope(t, o, "box", boxA)
	n := 0
	r := readerFunc(func(ctx context.Context, c ev.ReadCapability, q ev.SnapshotRequest) (ev.Snapshot, error) {
		s, err := o.ReadEventSnapshot(ctx, c, q)
		n++
		// Commit on each side of the first K. Both stale reads must be
		// discarded without applying any historical envelope to the view.
		switch n {
		case 1:
			report(t, o, l, 1, "stopped")
		case 2:
			if _, err := o.ObserveEvent(ctx, l, 3, ev.ObservationInput{
				Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"},
			}); err != ev.ErrSourceGap {
				t.Fatal("source gap", err)
			}
		}
		return s, err
	})
	out, err := hub.Reconcile(t.Context(), cap, r, ev.SnapshotRequest{Observation: true})
	if err != nil || n != 3 || out.Cursor != barrier(t, o, cap) ||
		out.Snapshot.Observation.PlaybackFresh || out.Snapshot.Observation.Playback == nil {
		t.Fatalf("incorrect reconciled report: reads=%d result=%+v error=%v", n, out, err)
	}
	nextLease := lease(t, o, boxA)
	report(t, o, nextLease, 1, "stopped")
	server := httptest.NewServer(NewHandler(hub, fixed(cap)))
	t.Cleanup(server.Close)
	resp := connect(t, server, out.Cursor)
	frames := bufio.NewReader(resp.Body)
	for _, want := range []string{"event: box.state.invalidated\n", "event: playback.observed\n"} {
		if got := readFrame(t, frames); !strings.Contains(got, want) {
			t.Fatalf("reconnect replay %q, wanted %q", got, want)
		}
	}
}

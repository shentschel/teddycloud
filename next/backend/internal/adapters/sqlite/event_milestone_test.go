package sqlite

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

func TestEventMilestone(t *testing.T) {
	o, h := eventOwner(t)
	const box = "22222222222222222222222222222222"
	lease, err := o.AcquireEventObservation(t.Context(), box)
	if err != nil {
		t.Fatal(err)
	}
	cap := eventScope(t, o, "box", box)
	reconciled, err := h.Reconcile(t.Context(), cap, o, ev.SnapshotRequest{Observation: true})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := h.Subscribe(t.Context(), cap, reconciled.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	input := ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}}
	raw, err := o.ObserveEvent(t.Context(), lease, 1, input)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	first, err := sub.Next(ctx)
	if err != nil || !bytes.Equal(first.Bytes, raw) {
		t.Fatal("live committed delivery", err)
	}
	sub.Close()
	secondRaw, err := o.ObserveEvent(t.Context(), lease, 2, input)
	if err != nil {
		t.Fatal(err)
	}
	fresh := eventScope(t, o, "box", box)
	resumed, err := h.Subscribe(t.Context(), fresh, first.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	second, err := resumed.Next(ctx)
	if err != nil || !bytes.Equal(second.Bytes, secondRaw) || second.Cursor == first.Cursor {
		t.Fatal("ordered reconnect", err)
	}
	snapshot, err := o.EventObservationSnapshot(t.Context(), fresh)
	if err != nil || !snapshot.PlaybackFresh || snapshot.Playback == nil {
		t.Fatal("synthetic snapshot", err)
	}
	var tags int
	if err := o.database.db.QueryRowContext(t.Context(), "SELECT count(*) FROM tc_tags").Scan(&tags); err != nil || tags != 0 {
		t.Fatal("observation inferred tag ownership", err)
	}
	backup, err := o.database.CreateBackup(t.Context(), filepath.Join(t.TempDir(), "backup.sqlite"), SchemaMigrations())
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Restore(t.Context(), backup, filepath.Join(t.TempDir(), "restored.sqlite")); err != nil {
		t.Fatal(err)
	}
	if _, err := resumed.Next(ctx); err != ev.ErrRevoked {
		t.Fatal("restore retained subscription", err)
	}
	if err := h.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal("restore retained hub resources", d)
	}
	after := eventScope(t, o, "box", box)
	if _, err := o.Replay(t.Context(), after, second.Cursor, 16); err != ev.ErrInvalidCursor {
		t.Fatal("restored database reused old cursor", err)
	}
}

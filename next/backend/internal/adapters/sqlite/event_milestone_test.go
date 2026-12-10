package sqlite

import (
	"bytes"
	"context"
	"path/filepath"
	"reflect"
	"strings"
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

func TestEventMilestoneRestartPreservesOwnerReceipt(t *testing.T) {
	o := blobOwner(t)
	h, err := o.NewEventHub(t.Context(), eventTenant)
	if err != nil {
		t.Fatal(err)
	}
	cap := eventScope(t, o, "control", "")
	cursor := eventBarrier(t, o, cap)
	command, key := blobCommand(t, 1, false), blobKey(t, 1)
	receipt, err := blobRecord(t, o, key, command)
	if err != nil {
		t.Fatal(err)
	}
	page, err := o.Replay(t.Context(), cap, cursor, 16)
	if err != nil || len(page.Records) != 1 {
		t.Fatal("committed owner fact", err)
	}
	committed := page.Records[0]
	domainRows := func(owner *LifecycleOwner) map[string][][]any {
		rows := registrationSchemaRows(t, owner.database.db)
		for table := range rows {
			if strings.HasPrefix(table, "tc_event_") {
				delete(rows, table)
			}
		}
		return rows
	}
	before := domainRows(o)
	path := o.config.Path
	if err := o.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal("old hub cleanup", d)
	}
	reopened, err := OpenLifecycleOwner(t.Context(), Config{Path: path}, SchemaMigrations())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if _, err := reopened.NewEventHub(t.Context(), eventTenant); err != nil {
		t.Fatal(err)
	}
	fresh := eventScope(t, reopened, "control", "")
	page, err = reopened.Replay(t.Context(), fresh, cursor, 16)
	if err != nil || len(page.Records) != 2 || !page.Complete {
		t.Fatal("restart suffix", len(page.Records), err)
	}
	if page.Records[0].Cursor != committed.Cursor || !bytes.Equal(page.Records[0].Bytes, committed.Bytes) {
		t.Fatal("restart changed durable identity")
	}
	e, err := ev.Decode(page.Records[1].Bytes)
	if err != nil || e.Type != ev.StorageInvalidated {
		t.Fatal("missing restart invalidation", err)
	}
	if p, ok := e.Payload.(ev.InvalidationPayload); !ok || p.Reason != "restart" {
		t.Fatal("unexpected lifecycle fact")
	}
	got, found, err := blobLookup(t, reopened, key, command)
	if err != nil || !found || !reflect.DeepEqual(got, receipt) {
		t.Fatal("durable receipt changed", found, err)
	}
	checkpoint := eventBarrier(t, reopened, fresh)
	retry, err := blobRecord(t, reopened, key, command)
	if err != nil || !reflect.DeepEqual(retry, receipt) {
		t.Fatal("exact retry changed outcome", err)
	}
	page, err = reopened.Replay(t.Context(), fresh, checkpoint, 16)
	if err != nil || len(page.Records) != 0 || page.Barrier != checkpoint {
		t.Fatal("exact retry republished fact", err)
	}
	if !reflect.DeepEqual(before, domainRows(reopened)) {
		t.Fatal("restart/replay/retry changed owner tables or receipts")
	}
}

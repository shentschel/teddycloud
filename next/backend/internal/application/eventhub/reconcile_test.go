package eventhub

import (
	"context"
	"testing"
	"time"

	"github.com/shentschel/teddycloud/next/backend/internal/domain/identity"
)

type testSnapshotReader func(context.Context, ReadCapability, SnapshotRequest) (Snapshot, error)

func (f testSnapshotReader) ReadEventSnapshot(ctx context.Context, cap ReadCapability, q SnapshotRequest) (Snapshot, error) {
	return f(ctx, cap, q)
}

func TestEventReconciliationSelectiveReread(t *testing.T) {
	a := testAuthority(t)
	cap, err := a.IssueRead("control", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	j := &testJournal{}
	hub, err := NewService(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Close(context.Background())
	tagID, err := identity.ParseTagID("tag_11111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	content := ContentRequest{}
	n := 0
	r := testSnapshotReader(func(_ context.Context, _ ReadCapability, q SnapshotRequest) (Snapshot, error) {
		n++
		s := Snapshot{Tag: &TagSnapshot{Found: n > 1}}
		if n == 1 {
			if q.Content == nil {
				t.Fatal("omitted requested content")
			}
			availability := ContentMissing
			s.Content = &availability
			j.add("control", MaxTurnEvents+1)
		} else if q.Content != nil {
			t.Fatal("reread unchanged content")
		}
		return s, nil
	})
	out, err := hub.Reconcile(t.Context(), cap, r, SnapshotRequest{Tag: &tagID, Content: &content})
	if err != nil || n != 2 || out.Cursor != "17" || !out.Snapshot.Tag.Found || *out.Snapshot.Content != ContentMissing {
		t.Fatal("reconciliation lost owner state", n, out.Cursor, err)
	}
}

func TestEventReconciliationCancel(t *testing.T) {
	a := testAuthority(t)
	cap, _ := a.IssueRead("box", "11111111111111111111111111111111", time.Time{})
	hub, err := NewService(t.Context(), &testJournal{})
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Close(context.Background())
	r := testSnapshotReader(func(ctx context.Context, _ ReadCapability, _ SnapshotRequest) (Snapshot, error) {
		a.Revoke()
		<-ctx.Done()
		return Snapshot{Observation: &ObservationSnapshot{Revision: 1}}, nil
	})
	out, err := hub.Reconcile(t.Context(), cap, r, SnapshotRequest{Observation: true})
	if err != ErrRevoked || out.Cursor != "" || out.Snapshot.Observation != nil || hub.Diagnostics().ReconcileFailures != 1 {
		t.Fatal("revocation exposed snapshot", err, out.Cursor)
	}
}

func TestEventReconciliationBusy(t *testing.T) {
	t.Parallel()
	a := testAuthority(t)
	cap, err := a.IssueRead("box", "11111111111111111111111111111111", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	hub, err := NewService(t.Context(), &testJournal{})
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Close(context.Background())
	reader := testSnapshotReader(func(ctx context.Context, _ ReadCapability, _ SnapshotRequest) (Snapshot, error) {
		<-ctx.Done()
		return Snapshot{}, ctx.Err()
	})
	out, err := hub.Reconcile(t.Context(), cap, reader, SnapshotRequest{Observation: true})
	if err != ErrReconcileBusy || out.Cursor != "" || out.Snapshot.Observation != nil {
		t.Fatal("snapshot exceeded reconciliation budget", err)
	}
}

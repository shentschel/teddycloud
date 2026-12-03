package sqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shentschel/teddycloud/next/backend/internal/application/assignment"
	"github.com/shentschel/teddycloud/next/backend/internal/application/catalog"
	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
	"github.com/shentschel/teddycloud/next/backend/internal/application/library"
	"github.com/shentschel/teddycloud/next/backend/internal/application/tagregistry"
	domainassignment "github.com/shentschel/teddycloud/next/backend/internal/domain/assignment"
	"github.com/shentschel/teddycloud/next/backend/internal/domain/tag"
)

type eventSnapshotFunc func(context.Context, ev.ReadCapability, ev.SnapshotRequest) (ev.Snapshot, error)

func (f eventSnapshotFunc) ReadEventSnapshot(ctx context.Context, cap ev.ReadCapability, q ev.SnapshotRequest) (ev.Snapshot, error) {
	return f(ctx, cap, q)
}

func TestEventReconciliationOwnerWrites(t *testing.T) {
	o, h := eventOwner(t)
	box := strings.Repeat("3", 32)
	if _, err := o.AcquireEventObservation(t.Context(), box); err != nil {
		t.Fatal(err)
	}
	control := eventScope(t, o, "control", "")
	boxCap := eventScope(t, o, "box", box)
	record := testRegistryTag(t, '1', tag.UID{})
	tagID := record.ID()
	content := testContent(t, "Snapshot fixture", false)
	request := ev.SnapshotRequest{
		Tag:        &tagID,
		Catalog:    &catalog.Query{Kind: catalog.GetContent, Content: content.ID(), Page: catalog.PageRequest{Limit: 1}},
		Assignment: &assignment.EffectiveQuery{TagID: tagID, At: time.Now().UTC()},
		Content:    &ev.ContentRequest{},
	}
	if _, err := o.ReadEventSnapshot(t.Context(), boxCap, request); err != ev.ErrRevoked {
		t.Fatal("box grant authorized a control read", err)
	}
	if _, err := o.ReadEventSnapshot(t.Context(), control, ev.SnapshotRequest{Observation: true}); err != ev.ErrRevoked {
		t.Fatal("control grant authorized a box read", err)
	}

	n := 0
	reader := eventSnapshotFunc(func(ctx context.Context, c ev.ReadCapability, q ev.SnapshotRequest) (ev.Snapshot, error) {
		s, err := o.ReadEventSnapshot(ctx, c, q)
		if err != nil {
			return s, err
		}
		n++
		switch n {
		case 1:
			if s.Tag.Found || s.Catalog.Kind != catalog.NoMatch {
				t.Fatal("fixture was already present")
			}
			if err := o.WithinTagTransaction(ctx, func(r tagregistry.TagRepository) error {
				return r.Insert(ctx, record)
			}); err != nil {
				t.Fatal(err)
			}
		case 2:
			if q.Catalog != nil || q.Content != nil {
				t.Fatal("tag invalidation reread an unrelated component")
			}
			if err := o.WithinTransaction(ctx, func(r catalog.ContentRepository) error {
				return r.Save(ctx, content)
			}); err != nil {
				t.Fatal(err)
			}
		}
		return s, nil
	})
	out, err := h.Reconcile(t.Context(), control, reader, request)
	if err != nil || n != 3 || out.Cursor != eventBarrier(t, o, control) {
		t.Fatal("did not reconcile both commits", n, err)
	}
	s := out.Snapshot
	if !s.Tag.Found || s.Tag.Tag.ID() != tagID || len(s.Catalog.Entries) != 1 ||
		s.Catalog.Entries[0].Content != content.ID() || !s.Assignment.TagFound || *s.Content != ev.ContentUnavailable {
		t.Fatal("incorrect owner projections", s)
	}
}

func TestEventReconciliationRestore(t *testing.T) {
	restored := filepath.Join(t.TempDir(), "restored.sqlite")
	o, h := eventOwner(t)
	box := strings.Repeat("4", 32)
	if _, err := o.AcquireEventObservation(t.Context(), box); err != nil {
		t.Fatal(err)
	}
	cap := eventScope(t, o, "box", box)
	request := ev.SnapshotRequest{Observation: true}
	backup, err := o.database.CreateBackup(t.Context(), filepath.Join(t.TempDir(), "backup.sqlite"), SchemaMigrations())
	if err != nil {
		t.Fatal(err)
	}
	r := eventSnapshotFunc(func(ctx context.Context, c ev.ReadCapability, q ev.SnapshotRequest) (ev.Snapshot, error) {
		s, err := o.ReadEventSnapshot(ctx, c, q)
		if err == nil {
			err = o.Restore(t.Context(), backup, restored)
		}
		return s, err
	})
	out, err := h.Reconcile(t.Context(), cap, r, request)
	if err != ev.ErrRevoked || out.Cursor != "" || out.Snapshot.Observation != nil {
		t.Fatal("old epoch escaped restore", err)
	}
}

func TestEventReconciliationFutureAssignment(t *testing.T) {
	fixture := newAssignmentRepositoryFixture(t)
	o, svc, _ := assignmentActivateOwner(t, fixture)
	h, err := o.NewEventHub(t.Context(), eventTenant)
	if err != nil {
		t.Fatal(err)
	}
	cap := eventScope(t, o, "control", "")
	command := fixture.command(t, 1, assignment.Assign, 0)
	q := assignment.EffectiveQuery{TagID: command.TagID, At: command.EffectiveAt.Add(-time.Second)}
	n := 0
	reader := eventSnapshotFunc(func(ctx context.Context, c ev.ReadCapability, q ev.SnapshotRequest) (ev.Snapshot, error) {
		s, err := o.ReadEventSnapshot(ctx, c, q)
		n++
		if err == nil && n == 1 {
			_, err = svc.Execute(ctx, command)
		}
		return s, err
	})
	before, err := h.Reconcile(t.Context(), cap, reader, ev.SnapshotRequest{Assignment: &q})
	if err != nil || n != 2 || before.Snapshot.Assignment.View.Desired.State != domainassignment.NoAssignment ||
		before.Snapshot.Assignment.View.Desired.KnowledgeRevision != 1 {
		t.Fatalf("future assignment snapshot: reads=%d err=%v snapshot=%+v", n, err, before.Snapshot.Assignment)
	}
	q.At = command.EffectiveAt
	after, err := h.Reconcile(t.Context(), cap, o, ev.SnapshotRequest{Assignment: &q})
	if err != nil || after.Cursor != before.Cursor || after.Snapshot.Assignment.View.Desired.State != domainassignment.Assigned {
		t.Fatal("effective-time change required an invented event", err)
	}
}

func TestEventReconciliationLibraryContinuation(t *testing.T) {
	o, h := eventOwner(t)
	libraryUnmanaged(t, o, 1, 1, 4, "baseline")
	svc := library.NewService(o)
	scope := o.LibraryReadScope()
	libraryReady(t, o, svc, scope)
	cap := eventScope(t, o, "control", "")
	request := ev.SnapshotRequest{Library: &ev.LibraryRequest{
		Scope: scope, Page: library.Page{Limit: 1},
	}}
	first, err := h.Reconcile(t.Context(), cap, o, request)
	if err != nil || first.Snapshot.Library.Page.Next == "" {
		t.Fatal("first page", err)
	}
	page := first.Snapshot.Library.Page
	request.Library.Page.Cursor = page.Next
	request.Library.Page.ExpectedSnapshot = page.Snapshot
	second, err := h.Reconcile(t.Context(), cap, o, request)
	if err != nil || second.Snapshot.Library.Restarted || len(second.Snapshot.Library.Page.Items) != 1 ||
		second.Snapshot.Library.Page.Items[0].VersionID == page.Items[0].VersionID {
		t.Fatal("valid continuation was discarded", err)
	}
	request.Library.Scope = o.LibraryReadScope()
	restarted, err := h.Reconcile(t.Context(), cap, o, request)
	if err != nil || !restarted.Snapshot.Library.Restarted || restarted.Cursor != first.Cursor ||
		len(restarted.Snapshot.Library.Page.Items) != 1 ||
		restarted.Snapshot.Library.Page.Items[0].VersionID != page.Items[0].VersionID {
		t.Fatal("expired owner cursor did not restart just its page", err)
	}
}

func TestEventReconciliationPrunedBarrier(t *testing.T) {
	o, h := eventOwner(t)
	box := strings.Repeat("3", 32)
	l, err := o.AcquireEventObservation(t.Context(), box)
	if err != nil {
		t.Fatal(err)
	}
	cap := eventScope(t, o, "box", box)
	r := eventSnapshotFunc(func(ctx context.Context, c ev.ReadCapability, q ev.SnapshotRequest) (ev.Snapshot, error) {
		s, err := o.ReadEventSnapshot(ctx, c, q)
		if err != nil {
			return s, err
		}
		if _, err := o.ObserveEvent(ctx, l, 1, ev.ObservationInput{
			Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"},
		}); err != nil {
			return s, err
		}
		// Move retained commit labels past the existing 24-hour floor.
		_, err = o.database.db.ExecContext(ctx, "UPDATE tc_event_journal SET committed_at=? WHERE scope=?",
			time.Now().UTC().Add(-25*time.Hour).Format(ev.TimestampLayout), box)
		return s, err
	})
	out, err := h.Reconcile(t.Context(), cap, r, ev.SnapshotRequest{Observation: true})
	if err != ev.ErrReconcileRequired || out.Cursor != "" || out.Snapshot.Observation != nil {
		t.Fatal("expired barrier exposed snapshot", err)
	}
}

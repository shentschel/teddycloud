package sqlite

import (
	"context"
	"errors"

	"github.com/shentschel/teddycloud/next/backend/internal/application/assignment"
	"github.com/shentschel/teddycloud/next/backend/internal/application/catalog"
	"github.com/shentschel/teddycloud/next/backend/internal/application/contentstore"
	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
	"github.com/shentschel/teddycloud/next/backend/internal/application/library"
	"github.com/shentschel/teddycloud/next/backend/internal/application/tagregistry"
	"github.com/shentschel/teddycloud/next/backend/internal/domain/content"
)

var _ ev.SnapshotReader = (*LifecycleOwner)(nil)

// ReadEventSnapshot invokes existing bounded owner readers consecutively.
// Each reader owns its operation and finishes before the next reader starts.
func (o *LifecycleOwner) ReadEventSnapshot(ctx context.Context, cap ev.ReadCapability, q ev.SnapshotRequest) (out ev.Snapshot, err error) {
	if err := q.Authorize(cap); err != nil {
		return out, err
	}
	ctx, finish, err := eventOperationContext(ctx)
	if err != nil {
		return out, err
	}
	defer finish()
	ctx, unbind, err := cap.Bind(ctx)
	if err != nil {
		return out, err
	}
	defer unbind()
	defer func() {
		if revoked := cap.Authorize(); revoked != nil {
			err = revoked
		} else if ctx.Err() != nil {
			err = ctx.Err()
		}
		if err != nil {
			out = ev.Snapshot{}
		}
	}()
	if err := o.authorizeEventSnapshot(ctx, cap); err != nil {
		return out, err
	}

	if q.Observation {
		report, err := o.EventObservationSnapshot(ctx, cap)
		if err != nil {
			return out, err
		}
		snapshot := ev.ObservationSnapshot(report)
		out.Observation = &snapshot
		return out, nil
	}
	if q.Tag != nil {
		t, err := tagregistry.New(o).FindByID(ctx, q.Tag.String())
		if err != nil && !errors.Is(err, tagregistry.ErrTagNotFound) {
			return out, err
		}
		out.Tag = &ev.TagSnapshot{Found: err == nil, Tag: t}
	}
	if q.Catalog != nil {
		query := *q.Catalog
		page, err := o.readEventCatalog(ctx, query)
		if errors.Is(err, catalog.ErrStaleCursor) {
			query.Page.Cursor = ""
			query.Page.ExpectedRevision = catalog.PageRequest{}.ExpectedRevision
			page, err = o.readEventCatalog(ctx, query)
		}
		if err != nil {
			return out, err
		}
		out.Catalog = &page
	}
	if q.Library != nil {
		svc := library.NewService(o)
		scope := q.Library.Scope
		if scope == (library.ReadScope{}) {
			scope = o.LibraryReadScope()
		}
		page, err := svc.ListLibrary(ctx, q.Library.Query, q.Library.Page, scope)
		restarted := errors.Is(err, library.ErrStaleCursor) &&
			(q.Library.Page.Cursor != "" || q.Library.Page.ExpectedSnapshot != "")
		if restarted {
			page, err = svc.ListLibrary(ctx, q.Library.Query, library.Page{Limit: q.Library.Page.Limit}, scope)
		}
		if err != nil {
			return out, err
		}
		out.Library = &ev.LibrarySnapshot{Scope: scope, Page: page, Restarted: restarted}
	}
	if q.Assignment != nil {
		read := *q.Assignment
		read.At = read.At.Round(0).UTC()
		view, err := assignment.New(o).GetEffectiveAssignment(ctx, read)
		if err != nil && !errors.Is(err, assignment.ErrTagNotFound) {
			return out, err
		}
		out.Assignment = &ev.AssignmentSnapshot{TagFound: err == nil, At: read, View: view}
	}
	if q.Content != nil {
		status := o.eventContentAvailability(ctx, *q.Content)
		out.Content = &status
	}
	return out, o.authorizeEventSnapshot(ctx, cap)
}

func (o *LifecycleOwner) authorizeEventSnapshot(ctx context.Context, cap ev.ReadCapability) error {
	if o == nil || o.gate == nil {
		return ev.ErrUnavailable
	}
	if err := o.gate.enterOperation(ctx); err != nil {
		return ev.ErrUnavailable
	}
	defer o.gate.leave()
	if o.database == nil || o.database.events == nil {
		return ev.ErrUnsupported
	}
	state := o.database.events
	if !state.authority.OwnsRead(cap) {
		return ev.ErrRevoked
	}
	if state.fenced.Load() {
		return ev.ErrUnavailable
	}
	return nil
}

func (o *LifecycleOwner) readEventCatalog(ctx context.Context, q catalog.Query) (page catalog.QueryResult, err error) {
	err = o.WithinCatalogTransaction(ctx, func(repository catalog.CatalogRepository) error {
		var readErr error
		page, readErr = repository.Query(ctx, q)
		return readErr
	})
	return page, err
}

func (o *LifecycleOwner) eventContentAvailability(ctx context.Context, q ev.ContentRequest) ev.ContentAvailability {
	err := o.WithinContentOperation(ctx, func(ctx context.Context, _ contentstore.Session) error {
		store, ok := o.contentInventory.(interface {
			Verify(context.Context, content.BlobID, uint64) error
		})
		if !ok {
			return contentstore.ErrUnavailable
		}
		return store.Verify(ctx, q.Blob, q.Size)
	})
	switch {
	case err == nil:
		return ev.ContentAvailable
	case errors.Is(err, contentstore.ErrMissing):
		return ev.ContentMissing
	case errors.Is(err, contentstore.ErrCorrupt), errors.Is(err, contentstore.ErrMismatch):
		return ev.ContentCorrupt
	default:
		return ev.ContentUnavailable
	}
}

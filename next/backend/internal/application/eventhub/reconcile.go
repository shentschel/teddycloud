package eventhub

import (
	"context"
	"errors"

	"github.com/shentschel/teddycloud/next/backend/internal/application/assignment"
	"github.com/shentschel/teddycloud/next/backend/internal/application/catalog"
	"github.com/shentschel/teddycloud/next/backend/internal/application/library"
	domaincontent "github.com/shentschel/teddycloud/next/backend/internal/domain/content"
	"github.com/shentschel/teddycloud/next/backend/internal/domain/identity"
	domaintag "github.com/shentschel/teddycloud/next/backend/internal/domain/tag"
)

var ErrReconcileBusy = errors.New("event reconciliation busy")

type LibraryRequest struct {
	Scope library.ReadScope
	Query library.Query
	Page  library.Page
}

type ContentRequest struct {
	Blob domaincontent.BlobID
	Size uint64
}

// SnapshotRequest selects bounded owner reads. A box grant can only ask for
// Observation. Owner pagination tokens and event cursors are distinct.
type SnapshotRequest struct {
	Tag         *identity.TagID
	Catalog     *catalog.Query
	Library     *LibraryRequest
	Assignment  *assignment.EffectiveQuery
	Content     *ContentRequest
	Observation bool
}

type TagSnapshot struct {
	Found bool
	Tag   domaintag.Tag
}

type AssignmentSnapshot struct {
	TagFound bool
	At       assignment.EffectiveQuery
	View     assignment.AssignmentView
}

type LibrarySnapshot struct {
	Scope     library.ReadScope
	Page      library.Result
	Restarted bool
}

type ContentAvailability string

const (
	ContentAvailable   ContentAvailability = "available"
	ContentMissing     ContentAvailability = "missing"
	ContentCorrupt     ContentAvailability = "corrupt"
	ContentUnavailable ContentAvailability = "unavailable"
)

type ObservationSnapshot struct {
	Revision                      uint64
	Placement, Playback           *ObservationInput
	PlacementFresh, PlaybackFresh bool
}

type Snapshot struct {
	Tag         *TagSnapshot
	Catalog     *catalog.QueryResult
	Library     *LibrarySnapshot
	Assignment  *AssignmentSnapshot
	Content     *ContentAvailability
	Observation *ObservationSnapshot
}

type ReconciledSnapshot struct {
	Snapshot Snapshot
	// Cursor identifies K, the last invalidation included. Any later event
	// can invalidate these results. The owner tokens remain in the Snapshot.
	Cursor string
}

type snapshotParts uint8

const (
	tagPart snapshotParts = 1 << iota
	catalogPart
	libraryPart
	assignmentPart
	contentPart
	observationPart
)

func (q SnapshotRequest) parts() (p snapshotParts) {
	if q.Tag != nil {
		p |= tagPart
	}
	if q.Catalog != nil {
		p |= catalogPart
	}
	if q.Library != nil {
		p |= libraryPart
	}
	if q.Assignment != nil {
		p |= assignmentPart
	}
	if q.Content != nil {
		p |= contentPart
	}
	if q.Observation {
		p |= observationPart
	}
	return p
}

// Authorize enforces the scope shape independently of owner identity, which
// the storage adapter must check before calling any existing owner reader.
func (q SnapshotRequest) Authorize(cap ReadCapability) error {
	_, kind, _, err := cap.Scope()
	if err != nil {
		return err
	}
	p := q.parts()
	if p == 0 {
		return ErrInvalidEvent
	}
	if kind == "box" && p != observationPart || kind == "control" && p&observationPart != 0 {
		return ErrRevoked
	}
	return nil
}

func (q SnapshotRequest) selectParts(p snapshotParts) SnapshotRequest {
	if p&tagPart == 0 {
		q.Tag = nil
	}
	if p&catalogPart == 0 {
		q.Catalog = nil
	}
	if p&libraryPart == 0 {
		q.Library = nil
	}
	if p&assignmentPart == 0 {
		q.Assignment = nil
	}
	if p&contentPart == 0 {
		q.Content = nil
	}
	q.Observation = p&observationPart != 0
	return q
}

func (s *Snapshot) update(p snapshotParts, read Snapshot) error {
	if p&tagPart != 0 {
		if read.Tag == nil {
			return ErrUnavailable
		}
		s.Tag = read.Tag
	}
	if p&catalogPart != 0 {
		if read.Catalog == nil {
			return ErrUnavailable
		}
		s.Catalog = read.Catalog
	}
	if p&libraryPart != 0 {
		if read.Library == nil {
			return ErrUnavailable
		}
		s.Library = read.Library
	}
	if p&assignmentPart != 0 {
		if read.Assignment == nil {
			return ErrUnavailable
		}
		s.Assignment = read.Assignment
	}
	if p&contentPart != 0 {
		if read.Content == nil {
			return ErrUnavailable
		}
		s.Content = read.Content
	}
	if p&observationPart != 0 {
		if read.Observation == nil {
			return ErrUnavailable
		}
		s.Observation = read.Observation
	}
	return nil
}

// invalidatedBy is conservative for owner dependencies. Event payloads never
// overwrite owner state, including reports retained after a source gap.
func invalidatedBy(typ Type) snapshotParts {
	switch typ {
	case TagChanged:
		return tagPart | assignmentPart
	case CatalogChanged, CatalogInvalidated:
		return catalogPart | libraryPart | assignmentPart
	case ContentChanged, StorageInvalidated:
		return contentPart | catalogPart | libraryPart | assignmentPart
	case AssignmentChanged:
		return assignmentPart
	case PlacementObserved, RemovalObserved, PlaybackObserved, BoxInvalidated:
		return observationPart
	default:
		return 0
	}
}

// Reconcile starts owner reads after H and drains through a fixed K. If it
// rereads dirty components, it captures a new K to cover writes racing those
// rereads. Each owner validates its own read token. Results are trustworthy
// through the returned cursor, with no simultaneous cross-owner snapshot.
func (h *Service) Reconcile(parent context.Context, cap ReadCapability, reader SnapshotReader, request SnapshotRequest) (out ReconciledSnapshot, err error) {
	if h == nil || reader == nil || parent == nil {
		return out, ErrInvalidEvent
	}
	defer func() {
		if revoked := cap.Authorize(); revoked != nil {
			err = revoked
		}
		if err != nil {
			out = ReconciledSnapshot{}
			h.mu.Lock()
			h.diagnostics.ReconcileFailures++
			h.countFailureLocked(err)
			h.mu.Unlock()
		}
	}()
	if err = request.Authorize(cap); err != nil {
		return out, err
	}
	bounded, cancel := context.WithTimeout(parent, OperationTimeout)
	cancel = EvidenceCancel(parent, EvidenceReconcileDeadline, cancel)
	defer cancel()
	ctx, unbind, err := cap.Bind(bounded)
	if err != nil {
		return out, err
	}
	defer unbind()
	// Inspect the budget before the deferred cancellation above.
	defer func() {
		if parent.Err() != nil {
			err = parent.Err()
		} else if errors.Is(bounded.Err(), context.DeadlineExceeded) {
			err = ErrReconcileBusy
		}
	}()

	start, err := h.journal.Replay(ctx, cap, "", 0)
	if err != nil {
		return out, err
	}
	if start.Barrier == "" || !start.Complete {
		return out, ErrUnavailable
	}
	cursor := start.Barrier
	parts := request.parts()
	dirty := parts
	for {
		if err = ctx.Err(); err != nil {
			return out, err
		}
		read, err := reader.ReadEventSnapshot(ctx, cap, request.selectParts(dirty))
		if err != nil {
			return out, err
		}
		if err := out.Snapshot.update(dirty, read); err != nil {
			return out, err
		}
		tail, err := h.journal.Replay(ctx, cap, cursor, 0)
		if err != nil {
			return out, err
		}
		dirty, err = h.drainThrough(ctx, cap, cursor, tail.Barrier)
		if err != nil {
			return out, err
		}
		dirty &= parts
		cursor = tail.Barrier
		if dirty == 0 {
			out.Cursor = cursor
			return out, ctx.Err()
		}
	}
}

// Consume one bounded journal batch at a time and retain only invalidations.
// A newer journal head cannot move the target of an in-progress drain.
func (h *Service) drainThrough(ctx context.Context, cap ReadCapability, cursor, tail string) (snapshotParts, error) {
	var dirty snapshotParts
	if tail == "" {
		return 0, ErrUnavailable
	}
	for cursor != tail {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		page, err := h.journal.Replay(ctx, cap, cursor, MaxTurnEvents)
		if err != nil {
			return 0, err
		}
		if len(page.Records) == 0 || len(page.Records) > MaxTurnEvents {
			return 0, ErrUnavailable
		}
		charged := 0
		for _, record := range page.Records {
			affected := invalidatedBy(record.Type)
			charged += record.FrameSize()
			if affected == 0 || record.Cursor == "" || record.Cursor == cursor ||
				record.FrameSize() > MaxFrameBytes || charged > MaxTurnBytes {
				return 0, ErrUnavailable
			}
			dirty |= affected
			cursor = record.Cursor
			if cursor == tail {
				return dirty, nil
			}
		}
		if page.Complete {
			return 0, ErrUnavailable
		}
	}
	return dirty, nil
}

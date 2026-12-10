package sqlite

import (
	"bytes"
	"errors"
	"reflect"
	"testing"

	catalogapp "github.com/shentschel/teddycloud/next/backend/internal/application/catalog"
	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
	tagapp "github.com/shentschel/teddycloud/next/backend/internal/application/tagregistry"
)

// Synthetic application rollback; no storage corruption or fault injection.
func TestEventRollback(t *testing.T) {
	t.Run("callback", func(t *testing.T) {
		o, _ := eventOwner(t)
		cap := eventScope(t, o, "control", "")
		cursor := eventBarrier(t, o, cap)
		before := registrationSchemaRows(t, o.database.db)
		sentinel := errors.New("synthetic application cancellation")
		calls := 0
		err := o.WithinTagTransaction(t.Context(), func(r tagapp.TagRepository) error {
			calls++
			if err := r.Insert(t.Context(), eventTag(t, 1)); err != nil {
				return err
			}
			return sentinel
		})
		if !errors.Is(err, sentinel) || calls != 1 {
			t.Fatal("callback outcome", calls, err)
		}
		if !reflect.DeepEqual(before, registrationSchemaRows(t, o.database.db)) {
			t.Fatal("rollback changed domain, journal, or counters")
		}
		page, err := o.Replay(t.Context(), cap, cursor, 16)
		if err != nil || len(page.Records) != 0 || page.Barrier != cursor {
			t.Fatal("rollback became visible", err)
		}
		if err := o.WithinTagTransaction(t.Context(), func(r tagapp.TagRepository) error { return r.Insert(t.Context(), eventTag(t, 1)) }); err != nil {
			t.Fatal(err)
		}
		page, err = o.Replay(t.Context(), cap, cursor, 16)
		if err != nil || len(page.Records) != 1 {
			t.Fatal("ordinary retry did not commit exactly once", err)
		}
	})
	t.Run("transport-stopped", func(t *testing.T) {
		o, h := eventOwner(t)
		if err := h.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := o.RevokeEventReadCapabilities(t.Context()); err != nil {
			t.Fatal(err)
		}
		cap := eventScope(t, o, "control", "")
		cursor := eventBarrier(t, o, cap)
		if err := o.WithinTagTransaction(t.Context(), func(r tagapp.TagRepository) error { return r.Insert(t.Context(), eventTag(t, 2)) }); err != nil {
			t.Fatal(err)
		}
		page, err := o.Replay(t.Context(), cap, cursor, 16)
		if err != nil || len(page.Records) != 1 {
			t.Fatal("stopped transport disabled journal", err)
		}
		if _, err := h.Subscribe(t.Context(), cap, cursor); err != ev.ErrStreamShutdown {
			t.Fatal("transport reopened implicitly", err)
		}
	})
}

func TestEventRedaction(t *testing.T) {
	o, _ := eventOwner(t)
	cap := eventScope(t, o, "control", "")
	cursor := eventBarrier(t, o, cap)
	// Harmless synthetic content metadata, never a real credential or path.
	title := "PI11_SYNTHETIC_PRIVATE_TITLE"
	value := testContent(t, title, false)
	if err := o.WithinTransaction(t.Context(), func(r catalogapp.ContentRepository) error { return r.Save(t.Context(), value) }); err != nil {
		t.Fatal(err)
	}
	page, err := o.Replay(t.Context(), cap, cursor, 16)
	if err != nil || len(page.Records) != 1 {
		t.Fatal("committed fixture", err)
	}
	raw := page.Records[0].Bytes
	if bytes.Contains(raw, []byte(title)) {
		t.Fatal("owner title entered event")
	}
	e, err := ev.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := ev.Encode(e)
	if err != nil || !bytes.Equal(raw, canonical) {
		t.Fatal("noncanonical event", err)
	}
	payload, ok := e.Payload.(ev.CatalogPayload)
	if !ok || e.Type != ev.CatalogChanged || e.Source.Owner != ev.Catalog || payload.ContentID != value.ID().String() || payload.Change != "baseline" || payload.Revision != nil {
		t.Fatal("missing typed unmanaged catalog fact")
	}
	d, err := o.EventDiagnostics(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	typ := reflect.TypeOf(d)
	for i := 0; i < typ.NumField(); i++ {
		if typ.Field(i).Type.Kind() != reflect.Uint64 {
			t.Fatal("diagnostics acquired a non-counter field", typ.Field(i).Name)
		}
	}
}

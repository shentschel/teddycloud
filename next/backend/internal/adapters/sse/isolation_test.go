package sse

import (
	"bufio"
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

func TestEventIsolation(t *testing.T) {
	o, h := owner(t, tenantA)
	other, otherHub := owner(t, tenantB)
	la, lb, lo := lease(t, o, boxA), lease(t, o, boxB), lease(t, other, boxA)
	a, b := scope(t, o, "box", boxA), scope(t, o, "box", boxB)
	foreign := scope(t, other, "box", boxA)
	control := scope(t, o, "control", "")
	startA, startB, startOther := barrier(t, o, a), barrier(t, o, b), barrier(t, other, foreign)
	ha, hb, ho := NewHandler(h, fixed(a)), NewHandler(h, fixed(b)), NewHandler(otherHub, fixed(foreign))
	assertAdmission(t, ha, 400, "invalid-cursor", startB)
	assertAdmission(t, hb, 400, "invalid-cursor", startA)
	assertAdmission(t, ho, 400, "invalid-cursor", startA)
	assertAdmission(t, NewHandler(h, fixed(foreign)), 403, "forbidden", startA)
	assertAdmission(t, NewHandler(h, fixed(control)), 400, "invalid-cursor", startA)
	if _, err := other.ReadEventSnapshot(t.Context(), a, ev.SnapshotRequest{Observation: true}); err != ev.ErrRevoked {
		t.Fatal("same box in another tenant authorized", err)
	}

	report(t, o, la, 1, "stopped")
	report(t, o, lb, 1, "stopped")
	report(t, other, lo, 1, "stopped")
	for _, tc := range []struct {
		handler             *handler
		cursor, tenant, box string
	}{
		{ha.(*handler), startA, tenantA, boxA},
		{hb.(*handler), startB, tenantA, boxB},
		{ho.(*handler), startOther, tenantB, boxA},
	} {
		ts := httptest.NewServer(tc.handler)
		resp := connect(t, ts, tc.cursor)
		frame := readFrame(t, bufio.NewReader(resp.Body))
		if !strings.Contains(frame, "\"tenant_id\":\""+tc.tenant+"\"") || !strings.Contains(frame, "\"box_id\":\""+tc.box+"\"") {
			t.Errorf("incorrect stream: %q", frame)
		}
		resp.Body.Close()
		ts.Close()
	}
	p, err := o.Replay(t.Context(), control, barrier(t, o, control), ev.MaxTurnEvents)
	if err != nil || len(p.Records) != 0 {
		t.Fatal("box events in control journal", err)
	}
}

func TestEventRevocationSnapshot(t *testing.T) {
	o, h := owner(t, tenantA)
	_ = lease(t, o, boxA)
	cap := scope(t, o, "box", boxA)
	r := readerFunc(func(ctx context.Context, c ev.ReadCapability, q ev.SnapshotRequest) (ev.Snapshot, error) {
		s, err := o.ReadEventSnapshot(ctx, c, q)
		if err != nil {
			return s, err
		}
		if err := o.RevokeEventReadCapabilities(t.Context()); err != nil {
			return s, err
		}
		select {
		case <-ctx.Done():
			return s, nil
		case <-time.After(time.Second):
			t.Error("revocation did not cancel snapshot context")
			return s, nil
		}
	})
	s, err := h.Reconcile(t.Context(), cap, r, ev.SnapshotRequest{Observation: true})
	if err != ev.ErrRevoked || s.Cursor != "" || s.Snapshot.Observation != nil {
		t.Fatal("revocation exposed snapshot", err)
	}
}

package sse

import (
	"strings"
	"testing"

	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

func TestEventSSEFraming(t *testing.T) {
	o, _ := owner(t, tenantA)
	l := lease(t, o, boxA)
	cap := scope(t, o, "box", boxA)
	cursor := barrier(t, o, cap)
	report(t, o, l, 1, "stopped")
	page, err := o.Replay(t.Context(), cap, cursor, 1)
	if err != nil || len(page.Records) != 1 {
		t.Fatal("replay", err)
	}
	r := page.Records[0]
	frame, err := eventFrame(r)
	if err != nil || len(frame) != r.FrameSize() {
		t.Fatal("frame bytes", len(frame), r.FrameSize(), err)
	}
	for _, bad := range []ev.Record{
		{Type: r.Type, Bytes: r.Bytes, Cursor: r.Cursor[:135] + "\n"},
		{Type: ev.Type("hello\rworld"), Bytes: r.Bytes, Cursor: r.Cursor},
		{Type: ev.BoxInvalidated, Bytes: r.Bytes, Cursor: r.Cursor},
		{Type: r.Type, Bytes: []byte(strings.Repeat("x", ev.MaxEnvelopeBytes+1)), Cursor: r.Cursor},
		{Type: r.Type, Bytes: append([]byte("\r"), r.Bytes...), Cursor: r.Cursor},
	} {
		if frame, err := eventFrame(bad); err != ev.ErrUnavailable || frame != nil {
			t.Fatal("accepted bad frame", err)
		}
	}
}

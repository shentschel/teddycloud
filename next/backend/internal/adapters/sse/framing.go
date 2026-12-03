package sse

import (
	"bytes"
	"strings"

	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

const heartbeat = ": keep-alive\n\n"

func eventFrame(record ev.Record) ([]byte, error) {
	if len(record.Bytes) > ev.MaxEnvelopeBytes || len(record.Cursor) != 136 ||
		!strings.HasPrefix(record.Cursor, "ec1.") || record.FrameSize() > ev.MaxFrameBytes ||
		strings.ContainsAny(record.Cursor, "\r\n") || bytes.ContainsAny(record.Bytes, "\r\n") {
		return nil, ev.ErrUnavailable
	}
	envelope, err := ev.Decode(record.Bytes)
	if err != nil || record.Type != envelope.Type {
		return nil, ev.ErrUnavailable
	}
	for _, c := range record.Cursor[4:] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return nil, ev.ErrUnavailable
		}
	}
	frame := make([]byte, 0, record.FrameSize())
	frame = append(frame, "id: "...)
	frame = append(frame, record.Cursor...)
	frame = append(frame, "\nevent: "...)
	frame = append(frame, record.Type...)
	frame = append(frame, "\ndata: "...)
	frame = append(frame, record.Bytes...)
	return append(frame, '\n', '\n'), nil
}

func resetFrame(reason string) []byte {
	return []byte("event: stream.reset\ndata: {\"reason\":\"" + reason + "\"}\n\n")
}

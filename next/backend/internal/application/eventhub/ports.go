package eventhub

import (
	"context"
	"time"
)

// OperationTimeout bounds new event-port work without extending inherited deadlines.
const OperationTimeout = 5 * time.Second

// Record owns canonical bytes and a checkpoint for this complete record.
type Record struct {
	Type   Type
	Bytes  []byte
	Cursor string
}
type ReplayPage struct {
	Records  []Record
	Barrier  string
	Complete bool
}
type Journal interface {
	Replay(context.Context, ReadCapability, string, int) (ReplayPage, error)
}

// MaxFrameBytes bounds the complete v1 SSE frame. FrameSize includes all
// literals, including the blank line that completes the event.
const MaxFrameBytes = 9216

func (r Record) FrameSize() int {
	return len(r.Bytes) + len(r.Cursor) + len(r.Type) + len("id: \nevent: \ndata: \n\n")
}

// SnapshotReader returns only the selected owner results for an exact grant.
// It checks owner identity before reading and validates each owner's token.
type SnapshotReader interface {
	ReadEventSnapshot(context.Context, ReadCapability, SnapshotRequest) (Snapshot, error)
}

package eventhub

import (
	"context"
	"sync/atomic"
	"time"
)

// Evidence is an opt-in, fixture-local recorder for internal acceptance tests.
// It is never installed by normal composition. It retains no identifiers,
// records, payloads, callbacks or I/O destinations. Each stage has a fixed
// capacity; excess observations are counted, never allocated or overwritten.
// Correlation is the fixture's responsibility: one outstanding synthetic event,
// one subscriber, and exact frame comparison, not an identifier in telemetry.
type Evidence struct {
	stages    [3]evidenceStage
	resources [evidenceResourceCount]evidenceResource
}
type evidenceStage struct {
	count atomic.Uint64
	slots [1024]evidenceStamp
}
type evidenceStamp struct {
	at    time.Time
	ready atomic.Bool
}
type evidenceResource struct {
	acquired atomic.Int64
	released atomic.Int64
}
type evidenceKey struct{}

type EvidenceStage uint8

const (
	EvidenceCommit EvidenceStage = iota
	EvidenceEnqueue
	EvidenceWrite
)

type EvidenceResource uint8

const (
	EvidenceDispatchTask EvidenceResource = iota
	EvidenceDispatchTicker
	EvidenceIdleTimer
	EvidenceLifetimeContext
	EvidenceCapabilityContext
	EvidenceCapabilityExpiry
	EvidenceCapabilityHook
	EvidenceSubscriptionHook
	EvidenceReplayDeadline
	EvidenceReplayHook
	EvidenceReconcileDeadline
	EvidenceOperationDeadline
	EvidenceTransactionCleanupDeadline
	EvidenceObservationReadbackDeadline
	EvidenceShutdownDeadline
	EvidenceOwnerShutdownDeadline
	EvidenceWriterTask
	EvidenceWriteScope
	// Deadline release is confirmed only by a successful controller clear.
	EvidenceWriteDeadline
	EvidenceWriteHook
	evidenceResourceCount
)

// WithEvidence is internal test composition, not a feature/configuration switch.
// A nil recorder disables observation. Do not copy an Evidence after first use.
func WithEvidence(ctx context.Context, e *Evidence) context.Context {
	return context.WithValue(ctx, evidenceKey{}, e)
}
func EvidenceFrom(ctx context.Context) *Evidence {
	if ctx == nil {
		return nil
	}
	e, _ := ctx.Value(evidenceKey{}).(*Evidence)
	return e
}
func (e *Evidence) Mark(stage EvidenceStage) {
	if e == nil {
		return
	}
	s := &e.stages[stage]
	n := s.count.Add(1) - 1
	if n >= uint64(len(s.slots)) {
		return
	}
	slot := &s.slots[n]
	slot.at = time.Now() // Preserve Go's monotonic clock component.
	slot.ready.Store(true)
}
func (e *Evidence) Observation(stage EvidenceStage, index int) (time.Time, bool) {
	if e == nil || index < 0 || index >= len(e.stages[stage].slots) {
		return time.Time{}, false
	}
	s := &e.stages[stage].slots[index]
	if !s.ready.Load() {
		return time.Time{}, false
	}
	return s.at, true
}
func (e *Evidence) Count(stage EvidenceStage) uint64 {
	if e == nil {
		return 0
	}
	return e.stages[stage].count.Load()
}
func (e *Evidence) Acquire(kind EvidenceResource) {
	if e != nil {
		e.resources[kind].acquired.Add(1)
	}
}
func (e *Evidence) Release(kind EvidenceResource) {
	if e != nil {
		e.resources[kind].released.Add(1)
	}
}

// Balance must be read after the fixture's explicit joins; it is not a
// process-wide timer/goroutine census or a replacement for joining work.
func (e *Evidence) Balance(kind EvidenceResource) (acquired, released int64) {
	if e == nil {
		return 0, 0
	}
	r := &e.resources[kind]
	return r.acquired.Load(), r.released.Load()
}
func (e *Evidence) Remaining() int64 {
	var n int64
	if e != nil {
		for i := range e.resources {
			a, r := e.Balance(EvidenceResource(i))
			n += a - r
		}
	}
	return n
}

// EvidenceCancel observes release at the existing cancellation call, preserving
// its timing and idempotence. Disabled instrumentation returns the original.
func EvidenceCancel(ctx context.Context, kind EvidenceResource, cancel context.CancelFunc) context.CancelFunc {
	e := EvidenceFrom(ctx)
	if e == nil {
		return cancel
	}
	e.Acquire(kind)
	var released atomic.Bool
	return func() {
		cancel()
		if released.CompareAndSwap(false, true) {
			e.Release(kind)
		}
	}
}

// evidenceAfterFunc retains owner and evidence until stop prevents execution
// or the callback actually returns. Stopping is nonblocking, including from the
// callback itself; the service finalizer performs the separate owner join.
func evidenceAfterFunc(ctx context.Context, kind EvidenceResource, f func()) (func() bool, error) {
	owner := callbackOwnerFrom(ctx)
	if !owner.acquire() {
		return nil, ErrStreamShutdown
	}
	e := EvidenceFrom(ctx)
	if e == nil && owner == nil {
		return context.AfterFunc(ctx, f), nil
	}
	e.Acquire(kind)
	finish := func() { e.Release(kind); owner.release() }
	stop := context.AfterFunc(ctx, func() { defer finish(); f() })
	return func() bool {
		stopped := stop()
		if stopped {
			finish()
		}
		return stopped
	}, nil
}

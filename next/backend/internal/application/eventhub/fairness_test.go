package eventhub

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type acceptanceTurn struct {
	key          string
	limit, count int
	bytes        int
}

// Every dispatch is stepped by the test. The next request proves the preceding
// enqueue completed; wall time is only a failure bound, never the queue oracle.
type acceptanceReplayCall struct {
	ctx         context.Context
	key, cursor string
	limit       int
	reply       chan ReplayPage
}
type acceptanceStepJournal struct{ calls chan acceptanceReplayCall }

func (j *acceptanceStepJournal) Replay(ctx context.Context, cap ReadCapability, cursor string, limit int) (ReplayPage, error) {
	_, kind, box, err := cap.Scope()
	if err != nil {
		return ReplayPage{}, err
	}
	if limit == 0 {
		return ReplayPage{Barrier: "0", Complete: true}, nil
	}
	c := acceptanceReplayCall{ctx: ctx, key: kind + box, cursor: cursor, limit: limit, reply: make(chan ReplayPage)}
	select {
	case j.calls <- c:
	case <-ctx.Done():
		return ReplayPage{}, ctx.Err()
	}
	select {
	case p := <-c.reply:
		return p, nil
	case <-ctx.Done():
		return ReplayPage{}, ctx.Err()
	}
}

type acceptanceQueueFixture struct {
	h       *Service
	a       *Authority
	j       *acceptanceStepJournal
	ctx     context.Context
	pending *acceptanceReplayCall
	records map[string][]Record
}

func acceptanceQueues(t *testing.T) *acceptanceQueueFixture {
	t.Helper()
	j := &acceptanceStepJournal{calls: make(chan acceptanceReplayCall)}
	h, err := NewService(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	f := &acceptanceQueueFixture{h: h, a: testAuthority(t), j: j, ctx: ctx, records: make(map[string][]Record)}
	t.Cleanup(func() {
		cancel()
		closeCtx, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if err := h.Close(closeCtx); err != nil {
			t.Error(err)
		}
		if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
			t.Error("cleanup", d)
		}
		h.mu.Lock()
		registrations := len(h.subscriptions)
		h.mu.Unlock()
		f.a.mu.Lock()
		watchers := len(f.a.watchers)
		f.a.mu.Unlock()
		if registrations != 0 || watchers != 0 {
			t.Error("retained ownership", registrations, watchers)
		}
	})
	return f
}
func (f *acceptanceQueueFixture) subscribe(t *testing.T, box string) *Subscription {
	t.Helper()
	kind := "box"
	if box == "" {
		kind = "control"
	}
	c, err := f.a.IssueRead(kind, box, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	s, err := f.h.Subscribe(f.ctx, c, "0")
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func (f *acceptanceQueueFixture) until(t *testing.T, ready func(Diagnostics) bool) {
	t.Helper()
	for range 4096 { // finite upper bound even if dispatch order regresses
		if f.pending == nil {
			select {
			case c := <-f.j.calls:
				f.pending = &c
			case <-f.ctx.Done():
				t.Fatal("dispatch did not reach checkpoint", f.h.Diagnostics())
			}
		}
		if ready(f.h.Diagnostics()) {
			return
		}
		c := f.pending
		if c.limit != MaxTurnEvents {
			t.Fatal("unbounded dispatch request", c.limit)
		}
		start, err := strconv.Atoi(c.cursor)
		rows := f.records[c.key]
		if err != nil || start < 0 || start > len(rows) {
			t.Fatal("fixture cursor", c.cursor)
		}
		end := min(start+c.limit, len(rows))
		page := ReplayPage{Records: rows[start:end], Complete: false}
		select {
		case c.reply <- page:
		case <-c.ctx.Done(): // An explicitly closed sibling may own the pending turn.
		case <-f.ctx.Done():
			t.Fatal("dispatch reply timed out")
		}
		f.pending = nil
	}
	t.Fatal("finite dispatch bound exceeded", f.h.Diagnostics())
}

// Exact canonical frame accounting. Optional opaque references supply legal
// byte variation; no padded payloads or claim about the decoder ceiling.
func acceptanceSizedRecords(t *testing.T, box string, total int) []Record {
	t.Helper()
	return acceptanceRecordBatch(t, box, total, (total+1099)/1100)
}

func acceptanceRecordBatch(t *testing.T, box string, total, count int) []Record {
	t.Helper()
	rows := make([]Record, count)
	for i := range rows {
		size := total / (count - i)
		total -= size
		e := testEnvelope()
		e.Sequence = strconv.Itoa(i + 1)
		e.Source.Sequence = e.Sequence
		e.EventID = "ev1:" + e.Stream.Epoch + ":" + e.Sequence
		if box != "" {
			e.Type = PlaybackObserved
			e.Stream.Kind = "box"
			e.Stream.BoxID = &box
			e.Source.Owner = GatewayObservation
			e.Aggregate = Aggregate{Kind: "box", ID: box, Revision: &e.Sequence}
			e.Payload = PlaybackPayload{State: "stopped"}
		}
		raw, err := Encode(e)
		if err != nil {
			t.Fatal(err)
		}
		r := Record{Type: e.Type, Bytes: raw, Cursor: fmt.Sprintf("%0136d", i+1)}
		extra := size - r.FrameSize()
		if extra < 0 || extra > 252 {
			t.Fatal("unreachable canonical fixture size", size, extra)
		}
		if extra > 126 {
			e.CausationID = eventTextForQueue(strings.Repeat("a", 128))
			e.CorrelationID = eventTextForQueue(strings.Repeat("b", extra-126+2))
		} else if extra > 0 {
			e.CausationID = eventTextForQueue(strings.Repeat("a", extra+2))
		}
		r.Bytes, err = Encode(e)
		if err != nil || r.FrameSize() != size {
			t.Fatal("canonical frame charge", size, r.FrameSize(), err)
		}
		rows[i] = r
	}
	return rows
}

func TestEventFairnessQueueAdmissionExactPlusOne(t *testing.T) {
	for _, kind := range []string{"count", "bytes", "global"} {
		for _, delta := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s/plus-%d", kind, delta), func(t *testing.T) {
				f := acceptanceQueues(t)
				box := fmt.Sprintf("%032x", 1)
				var victim *Subscription
				var siblings []*Subscription
				var retained uint64
				if kind == "global" {
					// Sixteen bounded sibling queues, then a single candidate on a
					// different stream. Only the global guard can reject it.
					for i := 0; i < 16; i++ {
						id := fmt.Sprintf("%032x", i+2)
						n := MaxQueueBytes
						if i == 15 {
							n -= 1100 - delta
						}
						f.records["box"+id] = acceptanceSizedRecords(t, id, n)
						if len(f.records["box"+id]) >= MaxQueueEvents {
							t.Fatal("count masks byte guard")
						}
						siblings = append(siblings, f.subscribe(t, id))
						retained += uint64(n)
						f.until(t, func(d Diagnostics) bool { return d.QueuedBytes == retained })
					}
					f.records["box"+box] = acceptanceSizedRecords(t, box, 1100)
				} else if kind == "bytes" {
					f.records["box"+box] = acceptanceSizedRecords(t, box, MaxQueueBytes+delta)
					if len(f.records["box"+box]) >= MaxQueueEvents {
						t.Fatal("count masks byte guard")
					}
				} else {
					// Count boundary with ample independent byte headroom.
					count := MaxQueueEvents + delta
					f.records["box"+box] = acceptanceRecordBatch(t, box, 1000*count, count)
					if count*1000 >= MaxQueueBytes {
						t.Fatal("bytes mask count guard")
					}
				}
				victim = f.subscribe(t, box)
				// Keep an empty independent stream dispatchable after rejection.
				witness := f.subscribe(t, fmt.Sprintf("%032x", 64))
				rows := f.records["box"+box]
				if delta == 0 {
					f.until(t, func(d Diagnostics) bool { f.h.mu.Lock(); defer f.h.mu.Unlock(); return len(victim.queue) == len(rows) })
					want := retained
					for _, r := range rows {
						want += uint64(r.FrameSize())
					}
					if d := f.h.Diagnostics(); d.QueuedBytes != want || d.SlowDisconnects != 0 {
						t.Fatal("exact boundary rejected", d, want)
					}
					t.Logf("exact admitted: candidate-events=%d queued-frame-bytes=%d", len(rows), want)
					for _, r := range rows {
						got, err := victim.Next(f.ctx)
						if err != nil || got.Cursor != r.Cursor || string(got.Bytes) != string(r.Bytes) {
							t.Fatal("ordered exact drain", err)
						}
					}
				} else {
					f.until(t, func(d Diagnostics) bool { return d.SlowDisconnects == 1 })
					if _, err := victim.Next(f.ctx); !errors.Is(err, ErrCapacityExceeded) {
						t.Fatal("missing explicit capacity outcome", err)
					}
				}
				if d := f.h.Diagnostics(); d.QueuedBytes != retained {
					t.Fatal("candidate charges not released exactly", d, retained)
				}
				if err := witness.Check(); err != nil {
					t.Fatal("unrelated stream closed", err)
				}
				f.h.mu.Lock()
				registrations := len(f.h.subscriptions)
				f.h.mu.Unlock()
				want := 2
				if kind == "global" {
					want += 16
				}
				if delta == 1 {
					want--
				}
				if registrations != want {
					t.Fatal("wrong admission ownership", registrations, want)
				}
				witnessBox := fmt.Sprintf("%032x", 64)
				f.records["box"+witnessBox] = acceptanceSizedRecords(t, witnessBox, 1000)
				f.until(t, func(Diagnostics) bool { f.h.mu.Lock(); defer f.h.mu.Unlock(); return len(witness.queue) == 1 })
				if _, err := witness.Next(f.ctx); err != nil {
					t.Fatal("independent producer/reader did not progress", err)
				}
				if delta == 1 {
					if len(siblings) > 0 {
						siblings[0].Close()
					}
					resumed := f.subscribe(t, box)
					for i := 0; i < len(rows); {
						f.until(t, func(Diagnostics) bool { f.h.mu.Lock(); defer f.h.mu.Unlock(); return len(resumed.queue) > 0 })
						f.h.mu.Lock()
						n := len(resumed.queue)
						f.h.mu.Unlock()
						for range n {
							got, err := resumed.Next(f.ctx)
							if err != nil || got.Cursor != rows[i].Cursor || string(got.Bytes) != string(rows[i].Bytes) {
								t.Fatal("scoped reconnect lost order", i, err)
							}
							i++
						}
					}
					resumed.Close()
				}
			})
		}
	}
}

func TestEventFairnessSubscriberAdmissionExactPlusOne(t *testing.T) {
	f := acceptanceQueues(t)
	var subscriptions []*Subscription
	for i := range MaxSubscribers {
		box := fmt.Sprintf("%032x", i/MaxStreamSubscribers+1)
		subscriptions = append(subscriptions, f.subscribe(t, box))
		if i == MaxStreamSubscribers-1 {
			cap, err := f.a.IssueRead("box", box, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.h.Subscribe(f.ctx, cap, "0"); !errors.Is(err, ErrCapacityExceeded) {
				t.Fatal("stream +1", err)
			}
		}
	}
	cap, err := f.a.IssueRead("box", fmt.Sprintf("%032x", 64), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.Subscribe(f.ctx, cap, "0"); !errors.Is(err, ErrCapacityExceeded) {
		t.Fatal("owner +1", err)
	}
	if _, err := f.h.Subscribe(f.ctx, subscriptions[0].capability, "0"); !errors.Is(err, ErrCapacityExceeded) {
		t.Fatal("duplicate grant", err)
	}
	if d := f.h.Diagnostics(); d.ActiveSubscribers != MaxSubscribers || d.DeniedAdmissions != 3 || d.QueuedBytes != 0 {
		t.Fatal("admission counters", d)
	}
	f.a.mu.Lock()
	watchers := len(f.a.watchers)
	f.a.mu.Unlock()
	if watchers != MaxSubscribers {
		t.Fatal("rejected admission retained watcher", watchers)
	}
	for _, s := range subscriptions {
		s.Close()
		s.Close()
	}
	// Admission capacity must be reusable after idempotent cleanup.
	f.subscribe(t, fmt.Sprintf("%032x", 64)).Close()
}

type acceptanceJournal struct {
	testJournal
	entered chan struct{}
	proceed chan struct{}
	once    sync.Once
	turnsMu sync.Mutex
	turns   []acceptanceTurn
}

func (j *acceptanceJournal) Replay(ctx context.Context, cap ReadCapability, cursor string, limit int) (ReplayPage, error) {
	if limit > 0 {
		j.once.Do(func() {
			close(j.entered)
			select {
			case <-j.proceed:
			case <-ctx.Done():
			}
		})
	}
	page, err := j.testJournal.Replay(ctx, cap, cursor, limit)
	if limit > 0 {
		_, kind, box, scopeErr := cap.Scope()
		if scopeErr != nil {
			return ReplayPage{}, scopeErr
		}
		j.turnsMu.Lock()
		bytes := 0
		for _, r := range page.Records {
			bytes += r.FrameSize()
		}
		j.turns = append(j.turns, acceptanceTurn{kind + box, limit, len(page.Records), bytes})
		j.turnsMu.Unlock()
	}
	return page, err
}

// Gate the first dispatch, admit the complete finite fixture, then inspect
// actual replay turns. No flood, elapsed-time fairness oracle, or overflow.
func TestEventFairnessFiniteQueues(t *testing.T) {
	a := testAuthority(t)
	hot, healthy := fmt.Sprintf("%032x", 1), fmt.Sprintf("%032x", 2)
	j := &acceptanceJournal{entered: make(chan struct{}), proceed: make(chan struct{})}
	j.add("box"+hot, 2*MaxTurnEvents)
	j.add("box"+healthy, 2)
	h, err := NewService(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	resume := sync.OnceFunc(func() { close(j.proceed) })
	t.Cleanup(func() {
		resume()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := h.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	subscribe := func(box string) *Subscription {
		cap, err := a.IssueRead("box", box, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		s, err := h.Subscribe(ctx, cap, "0")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	hotSubs := []*Subscription{subscribe(hot)}
	select {
	case <-j.entered:
	case <-ctx.Done():
		t.Fatal("dispatcher did not reach fixture gate")
	}
	for range 2 {
		hotSubs = append(hotSubs, subscribe(hot))
	}
	cool := subscribe(healthy)
	resume()
	for i := 1; i <= 2; i++ {
		r, err := cool.Next(ctx)
		if err != nil || r.Cursor != fmt.Sprint(i) {
			t.Fatal("healthy stream order", r.Cursor, err)
		}
	}
	j.turnsMu.Lock()
	turns := append([]acceptanceTurn(nil), j.turns...)
	j.turnsMu.Unlock()
	first := -1
	for i, turn := range turns {
		if turn.limit != MaxTurnEvents || turn.count > MaxTurnEvents || turn.bytes > MaxTurnBytes {
			t.Fatal("unbounded replay turn", turn)
		}
		if turn.key == "box"+healthy && first < 0 {
			first = i
		}
	}
	// The already captured initial turn plus one turn per admitted hot reader.
	if first < 0 || first > len(hotSubs) {
		t.Fatal("healthy stream exceeded finite rotation bound", first, turns)
	}
	for _, s := range hotSubs {
		for i := 1; i <= 2*MaxTurnEvents; i++ {
			r, err := s.Next(ctx)
			if err != nil || r.Cursor != fmt.Sprint(i) {
				t.Fatal("hot stream order", r.Cursor, err)
			}
		}
		s.Close()
	}
	cool.Close()
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.SlowDisconnects != 0 {
		t.Fatal("finite fixture did not drain", d)
	}
}

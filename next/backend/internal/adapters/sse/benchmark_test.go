package sse

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shentschel/teddycloud/next/backend/internal/adapters/sqlite"
	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

// Cooperative in-memory HTTP sink: no listener, stalled socket, or network SLA.
// Reproduce: -run '^$' -bench '^BenchmarkEventAcceptance' -benchtime=100x -benchmem.
type acceptanceBenchmarkWriter struct {
	header  http.Header
	want    [][]byte
	count   int
	cancel  context.CancelFunc
	failure error
}

func (w *acceptanceBenchmarkWriter) Header() http.Header            { return w.header }
func (*acceptanceBenchmarkWriter) WriteHeader(int)                  {}
func (*acceptanceBenchmarkWriter) SetWriteDeadline(time.Time) error { return nil }
func (*acceptanceBenchmarkWriter) Flush()                           {}
func (w *acceptanceBenchmarkWriter) Write(p []byte) (int, error) {
	if w.count >= len(w.want) || string(p) != string(w.want[w.count]) {
		w.failure = fmt.Errorf("unexpected benchmark frame")
		w.cancel()
		return 0, w.failure
	}
	w.count++
	if w.count == len(w.want) {
		w.cancel()
	}
	return len(p), nil
}
func BenchmarkEventAcceptanceSSEDelivery(b *testing.B) {
	for _, rows := range []int{1, ev.MaxTurnEvents, ev.MaxQueueEvents} {
		b.Run(fmt.Sprintf("frames-%d", rows), func(b *testing.B) {
			o, err := sqlite.OpenLifecycleOwner(b.Context(), sqlite.Config{Path: filepath.Join(b.TempDir(), "events.sqlite")}, sqlite.SchemaMigrations())
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := o.Close(context.Background()); err != nil {
					b.Error(err)
				}
			})
			h, err := o.NewEventHub(b.Context(), tenantA)
			if err != nil {
				b.Fatal(err)
			}
			lease, err := o.AcquireEventObservation(b.Context(), boxA)
			if err != nil {
				b.Fatal(err)
			}
			grant, err := o.EventReadCapability(b.Context(), "box", boxA, time.Time{})
			if err != nil {
				b.Fatal(err)
			}
			barrier, err := o.Replay(b.Context(), grant, "", 0)
			if err != nil {
				b.Fatal(err)
			}
			for seq := 1; seq <= rows; seq++ {
				if _, err := o.ObserveEvent(b.Context(), lease, uint64(seq), ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}}); err != nil {
					b.Fatal(err)
				}
			}
			var records []ev.Record
			cursor := barrier.Barrier
			for len(records) < rows {
				page, err := o.Replay(b.Context(), grant, cursor, ev.MaxTurnEvents)
				if err != nil || len(page.Records) == 0 {
					b.Fatal("fixture replay", err)
				}
				records = append(records, page.Records...)
				cursor = page.Records[len(page.Records)-1].Cursor
			}
			frames := make([][]byte, rows)
			totalBytes := 0
			for i, record := range records {
				frames[i], err = eventFrame(record)
				if err != nil {
					b.Fatal(err)
				}
				totalBytes += len(frames[i])
			}
			handler := NewHandler(h, fixed(grant))
			samples := make([]time.Duration, 0, min(b.N, 1024))
			b.Logf("warm replay os=%s arch=%s go=%s rows=%d bytes=%d tasks=%d; finite in-memory writer; filesystem recorded by runner", runtime.GOOS, runtime.GOARCH, runtime.Version(), rows, totalBytes, runtime.NumGoroutine())
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx, cancel := context.WithTimeout(b.Context(), time.Second)
				w := &acceptanceBenchmarkWriter{header: make(http.Header), want: frames, cancel: cancel}
				request := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
				request.Header.Set("Last-Event-ID", barrier.Barrier)
				start := time.Now()
				handler.ServeHTTP(w, request)
				elapsed := time.Since(start)
				cancel()
				if w.failure != nil || w.count != rows {
					b.Fatal("finite HTTP delivery", w.count, w.failure)
				}
				if len(samples) < cap(samples) {
					samples = append(samples, elapsed)
				}
			}
			b.StopTimer()
			if err := h.Close(b.Context()); err != nil {
				b.Fatal(err)
			}
			if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
				b.Fatal("HTTP resources retained", d)
			}
			slices.Sort(samples)
			for _, p := range []int{50, 95, 99} {
				b.ReportMetric(float64(samples[(len(samples)*p+99)/100-1].Nanoseconds()), fmt.Sprintf("reconnect-write-p%d-ns", p))
			}
			b.SetBytes(int64(totalBytes))
			b.ReportMetric(float64(rows), "fixture-events")
			b.ReportMetric(float64(totalBytes), "fixture-frame-B")
			b.ReportMetric(float64(len(samples)), "samples")
		})
	}
}

type acceptanceLiveFrame struct {
	raw     []byte
	written time.Time
}
type acceptanceLiveWriter struct {
	header http.Header
	ready  chan struct{}
	frames chan acceptanceLiveFrame
	once   sync.Once
}

func (w *acceptanceLiveWriter) Header() http.Header            { return w.header }
func (*acceptanceLiveWriter) WriteHeader(int)                  {}
func (*acceptanceLiveWriter) SetWriteDeadline(time.Time) error { return nil }
func (w *acceptanceLiveWriter) Flush()                         { w.once.Do(func() { close(w.ready) }) }
func (w *acceptanceLiveWriter) Write(p []byte) (int, error) {
	select {
	case w.frames <- acceptanceLiveFrame{raw: append([]byte(nil), p...), written: time.Now()}:
		return len(p), nil
	default:
		return 0, fmt.Errorf("finite benchmark sink capacity")
	}
}

func BenchmarkEventAcceptanceLiveWrite(b *testing.B) {
	for _, boxes := range []int{1, 2} {
		b.Run(fmt.Sprintf("boxes-%d", boxes), func(b *testing.B) {
			o, err := sqlite.OpenLifecycleOwner(b.Context(), sqlite.Config{Path: filepath.Join(b.TempDir(), "live.sqlite")}, sqlite.SchemaMigrations())
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := o.Close(context.Background()); err != nil {
					b.Error(err)
				}
			})
			h, err := o.NewEventHub(b.Context(), tenantA)
			if err != nil {
				b.Fatal(err)
			}
			ctx, cancel := context.WithCancel(b.Context())
			leases := make([]sqlite.EventObservationLease, boxes)
			writers := make([]*acceptanceLiveWriter, boxes)
			sequences := make([]uint64, boxes)
			var handlers sync.WaitGroup
			b.Cleanup(func() {
				cancel()
				joined := make(chan struct{})
				go func() { handlers.Wait(); close(joined) }()
				select {
				case <-joined:
				case <-time.After(time.Second):
					b.Error("live benchmark handlers did not join")
				}
			})
			for i := range boxes {
				box := fmt.Sprintf("%032x", i+2)
				leases[i], err = o.AcquireEventObservation(b.Context(), box)
				if err != nil {
					b.Fatal(err)
				}
				cap, err := o.EventReadCapability(b.Context(), "box", box, time.Time{})
				if err != nil {
					b.Fatal(err)
				}
				page, err := o.Replay(b.Context(), cap, "", 0)
				if err != nil {
					b.Fatal(err)
				}
				w := &acceptanceLiveWriter{header: make(http.Header), ready: make(chan struct{}), frames: make(chan acceptanceLiveFrame, 1)}
				writers[i] = w
				r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
				r.Header.Set("Last-Event-ID", page.Barrier)
				handler := NewHandler(h, fixed(cap))
				handlers.Go(func() { handler.ServeHTTP(w, r) })
				select {
				case <-w.ready:
				case <-time.After(time.Second):
					b.Fatal("stream admission timeout")
				}
			}
			b.Logf("warm live SQLite/HTTP; %d boxes; one outstanding record; mixed ratio 3:1; os=%s arch=%s go=%s; write timestamp is the in-process sink, not network acknowledgement", boxes, runtime.GOOS, runtime.GOARCH, runtime.Version())
			tasksActive := runtime.NumGoroutine()
			writeSamples := make([]time.Duration, 0, min(b.N, 1024))
			returnSamples := make([]time.Duration, 0, min(b.N, 1024))
			var queueSample uint64
			fixtureBytes := 0
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				box := 0
				if boxes == 2 && i%4 == 3 {
					box = 1
				}
				sequences[box]++
				start := time.Now()
				raw, err := o.ObserveEvent(b.Context(), leases[box], sequences[box], ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}})
				if err != nil {
					b.Fatal(err)
				}
				returned := time.Now()
				queueSample = max(queueSample, h.Diagnostics().QueuedBytes)
				select {
				case frame := <-writers[box].frames:
					if !bytes.HasSuffix(frame.raw, append(append([]byte("data: "), raw...), '\n', '\n')) {
						b.Fatal("live frame differs from committed envelope")
					}
					fixtureBytes += len(frame.raw)
					if len(writeSamples) < cap(writeSamples) {
						writeSamples = append(writeSamples, frame.written.Sub(start))
						returnSamples = append(returnSamples, time.Since(returned))
					}
				case <-time.After(time.Second):
					b.Fatal("live frame timeout")
				}
			}
			b.StopTimer()
			cancel()
			if err := h.Close(b.Context()); err != nil {
				b.Fatal(err)
			}
			if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
				b.Fatal("live writer cleanup", d)
			}
			for _, series := range []struct {
				name   string
				values []time.Duration
			}{{"append-start-write", writeSamples}, {"append-return-receive", returnSamples}} {
				slices.Sort(series.values)
				for _, p := range []int{50, 95, 99} {
					b.ReportMetric(float64(series.values[(len(series.values)*p+99)/100-1].Nanoseconds()), fmt.Sprintf("%s-p%d-ns", series.name, p))
				}
			}
			b.ReportMetric(float64(tasksActive), "process-tasks-active")
			b.ReportMetric(float64(runtime.NumGoroutine()), "process-tasks-hub-closed")
			b.ReportMetric(float64(queueSample), "sampled-queue-max-B")
			b.ReportMetric(float64(b.N), "fixture-events")
			b.ReportMetric(float64(fixtureBytes), "fixture-frame-B")
			b.ReportMetric(float64(len(writeSamples)), "samples")
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "events/s")
		})
	}
}

type timingFixture struct {
	name            string
	boxes, retained int
}

// Same-event correlation is fixture-local: one report is outstanding globally,
// one writer per box, and the complete canonical frame is compared to SQLite.
// The bounded/mixed profiles describe retained rows, not socket saturation.
func BenchmarkEventAcceptanceCommitStages(b *testing.B) {
	for _, profile := range []timingFixture{{"empty", 1, 0}, {"bounded", 1, ev.MaxQueueEvents}, {"mixed", 2, ev.MaxTurnEvents}} {
		b.Run(profile.name, func(b *testing.B) { runCommitStages(b, profile, b.N) })
	}
}

func TestEventEvidenceCommitStages(t *testing.T) {
	for _, profile := range []timingFixture{{"empty", 1, 0}, {"bounded", 1, ev.MaxQueueEvents}, {"mixed", 2, ev.MaxTurnEvents}} {
		t.Run(profile.name, func(t *testing.T) { runCommitStages(t, profile, 4) })
	}
}

// Only testing.B reports distributions; the same fixture is exercised under race.
func runCommitStages(tb testing.TB, profile timingFixture, samples int) {
	tb.Helper()
	if samples < 1 || samples > 1000 {
		tb.Fatal("use -benchtime=100x: bounded recorder supports 1..1000 samples")
	}
	observation := &ev.Evidence{}
	observed := ev.WithEvidence(tb.Context(), observation)
	o, err := sqlite.OpenLifecycleOwner(tb.Context(), sqlite.Config{Path: filepath.Join(tb.TempDir(), "timing.sqlite")}, sqlite.SchemaMigrations())
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := o.Close(context.Background()); err != nil {
			tb.Error(err)
		}
	})
	h, err := o.NewEventHub(observed, tenantA)
	if err != nil {
		tb.Fatal(err)
	}
	requestContext, cancel := context.WithCancel(observed)
	var handlers sync.WaitGroup
	tb.Cleanup(func() {
		cancel()
		bound, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		if err := h.Close(bound); err != nil {
			tb.Error(err)
		}
	})
	leases := make([]sqlite.EventObservationLease, profile.boxes)
	writers := make([]*acceptanceLiveWriter, profile.boxes)
	grants := make([]ev.ReadCapability, profile.boxes)
	cursors := make([]string, profile.boxes)
	sequences := make([]uint64, profile.boxes)
	for box := range profile.boxes {
		id := fmt.Sprintf("%032x", box+2)
		leases[box], err = o.AcquireEventObservation(tb.Context(), id)
		if err != nil {
			tb.Fatal(err)
		}
		grants[box], err = o.EventReadCapability(tb.Context(), "box", id, time.Now().Add(time.Hour))
		if err != nil {
			tb.Fatal(err)
		}
		for seq := 1; seq <= profile.retained; seq++ {
			_, err = o.ObserveEvent(tb.Context(), leases[box], uint64(seq), ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}})
			if err != nil {
				tb.Fatal(err)
			}
		}
		sequences[box] = uint64(profile.retained)
		page, err := o.Replay(tb.Context(), grants[box], "", 0)
		if err != nil {
			tb.Fatal(err)
		}
		cursors[box] = page.Barrier
		w := &acceptanceLiveWriter{header: make(http.Header), ready: make(chan struct{}), frames: make(chan acceptanceLiveFrame, 1)}
		writers[box] = w
		r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(requestContext)
		r.Header.Set("Last-Event-ID", cursors[box])
		handler := NewHandler(h, fixed(grants[box]))
		handlers.Go(func() { handler.ServeHTTP(w, r) })
		ready, stop := context.WithTimeout(tb.Context(), 2*time.Second)
		select {
		case <-w.ready:
		case <-ready.Done():
			tb.Fatal("timing stream admission timeout")
		}
		stop()
	}
	// NewEventHub initialization commits are outside the measured event series.
	commitBase := int(observation.Count(ev.EvidenceCommit))
	if observation.Count(ev.EvidenceEnqueue) != 0 || observation.Count(ev.EvidenceWrite) != 0 {
		tb.Fatal("fixture setup unexpectedly delivered an event")
	}
	enqueue := make([]time.Duration, 0, samples)
	write := make([]time.Duration, 0, samples)
	dispatchWrite := make([]time.Duration, 0, samples)
	bytesTotal := 0
	if b, ok := tb.(*testing.B); ok {
		b.ReportAllocs()
		b.ResetTimer()
	}
	for i := range samples {
		box := 0
		if profile.boxes == 2 && i%4 == 3 {
			box = 1
		}
		sequences[box]++
		call, stop := context.WithTimeout(observed, 2*time.Second)
		raw, err := o.ObserveEvent(call, leases[box], sequences[box], ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}})
		if err != nil {
			stop()
			tb.Fatal(err)
		}
		var frame acceptanceLiveFrame
		select {
		case frame = <-writers[box].frames:
		case <-call.Done():
			stop()
			tb.Fatal("timing frame timeout")
		}
		// The writer's notification is deliberately NOT the timing oracle.
		poll := time.NewTicker(100 * time.Microsecond)
		var written time.Time
	wait:
		for {
			if at, ok := observation.Observation(ev.EvidenceWrite, i); ok {
				written = at
				break
			}
			select {
			case <-poll.C:
			case <-call.Done():
				break wait
			}
		}
		poll.Stop()
		stop()
		committed, commitOK := observation.Observation(ev.EvidenceCommit, commitBase+i)
		queued, enqueueOK := observation.Observation(ev.EvidenceEnqueue, i)
		if !commitOK || !enqueueOK || written.IsZero() || !queued.After(committed) || !written.After(queued) {
			tb.Fatalf("missing/unordered successful milestones at sample %d", i)
		}
		page, err := o.Replay(tb.Context(), grants[box], cursors[box], 1)
		if err != nil || len(page.Records) != 1 || !bytes.Equal(page.Records[0].Bytes, raw) {
			tb.Fatal("same-event SQLite correspondence", err)
		}
		want, err := eventFrame(page.Records[0])
		if err != nil || !bytes.Equal(frame.raw, want) {
			tb.Fatal("same-event SSE correspondence", err)
		}
		cursors[box] = page.Records[0].Cursor
		enqueue = append(enqueue, queued.Sub(committed))
		write = append(write, written.Sub(committed))
		dispatchWrite = append(dispatchWrite, written.Sub(queued))
		bytesTotal += len(frame.raw)
	}
	if b, ok := tb.(*testing.B); ok {
		b.StopTimer()
	}
	cancel()
	closeContext, stop := context.WithTimeout(tb.Context(), 2*time.Second)
	defer stop()
	if err := h.Close(closeContext); err != nil {
		tb.Fatal(err)
	}
	joined := make(chan struct{})
	go func() { handlers.Wait(); close(joined) }()
	select {
	case <-joined:
	case <-closeContext.Done():
		tb.Fatal("timing handlers not joined")
	}
	if observation.Count(ev.EvidenceCommit) != uint64(commitBase+samples) ||
		observation.Count(ev.EvidenceEnqueue) != uint64(samples) || observation.Count(ev.EvidenceWrite) != uint64(samples) {
		tb.Fatal("extra/missing observations in measured series")
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		tb.Fatal("timing fixture retained hub resources", d)
	}
	if b, ok := tb.(*testing.B); ok {
		for _, series := range []struct {
			name   string
			values []time.Duration
		}{
			{"commit-enqueue", enqueue}, {"commit-write-flush", write}, {"enqueue-write-flush", dispatchWrite},
		} {
			slices.Sort(series.values)
			for _, p := range []int{50, 95, 99} {
				b.ReportMetric(float64(series.values[(len(series.values)*p+99)/100-1].Nanoseconds()), fmt.Sprintf("%s-p%d-ns", series.name, p))
			}
		}
		b.ReportMetric(float64(samples), "samples")
		b.ReportMetric(float64(profile.boxes*profile.retained), "initial-retained-observations")
		b.ReportMetric(float64(bytesTotal), "measured-frame-B")
		b.Logf("fixture-local monotonic successful commit/enqueue/write+flush; %s; %d boxes, one outstanding event, mixed 3:1; os=%s arch=%s go=%s; warm after setup, finite memory sink, no network acknowledgement", profile.name, profile.boxes, runtime.GOOS, runtime.GOARCH, runtime.Version())
	}
}

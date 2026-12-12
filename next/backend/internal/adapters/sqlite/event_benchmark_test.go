package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

// Reproduce with -run '^$' -bench '^BenchmarkEventAcceptance' -benchtime=100x
// -count=1 -benchmem. FreshSchema is application-cold, not OS-cache-cold.
// Every fixture uses temporary SQLite and trusted synthetic observations.
func acceptanceBenchmarkOwner(b *testing.B) (*LifecycleOwner, *ev.Service) {
	b.Helper()
	o, err := OpenLifecycleOwner(b.Context(), Config{Path: filepath.Join(b.TempDir(), "events.sqlite")}, SchemaMigrations())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := o.Close(context.Background()); err != nil {
			b.Error(err)
		}
	})
	h, err := o.NewEventHub(b.Context(), eventTenant)
	if err != nil {
		b.Fatal(err)
	}
	return o, h
}
func acceptanceDistribution(b *testing.B, samples []time.Duration, prefix string) {
	b.Helper()
	slices.Sort(samples)
	for _, p := range []int{50, 95, 99} {
		index := (len(samples)*p+99)/100 - 1
		b.ReportMetric(float64(samples[index].Nanoseconds()), fmt.Sprintf("%s-p%d-ns", prefix, p))
	}
	b.ReportMetric(float64(len(samples)), "samples")
}
func acceptanceBenchmarkProfile(b *testing.B, profile string) {
	b.Helper()
	b.Logf("profile=%s os=%s arch=%s go=%s temp=%s tasks=%d; filesystem recorded by runner; no latency SLA", profile, runtime.GOOS, runtime.GOARCH, runtime.Version(), b.TempDir(), runtime.NumGoroutine())
}
func BenchmarkEventAcceptanceFreshSchema(b *testing.B) {
	acceptanceBenchmarkProfile(b, "fresh schema, empty domain, application-cold")
	b.ReportAllocs()
	samples := make([]time.Duration, 0, min(b.N, 1024))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		path := filepath.Join(b.TempDir(), "fresh.sqlite")
		b.StartTimer()
		start := time.Now()
		o, err := OpenLifecycleOwner(b.Context(), Config{Path: path}, SchemaMigrations())
		if err != nil {
			b.Fatal(err)
		}
		_, err = o.NewEventHub(b.Context(), eventTenant)
		if err != nil {
			o.Close(context.Background())
			b.Fatal(err)
		}
		elapsed := time.Since(start)
		b.StopTimer()
		if len(samples) < cap(samples) {
			samples = append(samples, elapsed)
		}
		if err := o.Close(context.Background()); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
	b.StopTimer()
	acceptanceDistribution(b, samples, "open-validate")
}
func BenchmarkEventAcceptanceReplay(b *testing.B) {
	for _, fixture := range []struct {
		name        string
		boxes, rows int
	}{
		{"empty", 1, 0}, {"turn", 1, ev.MaxTurnEvents},
		{"queue-count-sized", 1, ev.MaxQueueEvents}, {"mixed", 2, ev.MaxTurnEvents},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			o, _ := acceptanceBenchmarkOwner(b)
			caps := make([]ev.ReadCapability, fixture.boxes)
			cursors := make([]string, fixture.boxes)
			totalBytes := 0
			for box := 0; box < fixture.boxes; box++ {
				id := fmt.Sprintf("%032x", box+2)
				lease, err := o.AcquireEventObservation(b.Context(), id)
				if err != nil {
					b.Fatal(err)
				}
				caps[box], err = o.EventReadCapability(b.Context(), "box", id, time.Time{})
				if err != nil {
					b.Fatal(err)
				}
				page, err := o.Replay(b.Context(), caps[box], "", 0)
				if err != nil {
					b.Fatal(err)
				}
				cursors[box] = page.Barrier
				for seq := 1; seq <= fixture.rows; seq++ {
					raw, err := o.ObserveEvent(b.Context(), lease, uint64(seq), ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}})
					if err != nil {
						b.Fatal(err)
					}
					totalBytes += len(raw)
				}
			}
			acceptanceBenchmarkProfile(b, "warm "+fixture.name)
			b.ReportAllocs()
			samples := make([]time.Duration, 0, min(b.N, 1024))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				start := time.Now()
				for box, cap := range caps {
					cursor, count := cursors[box], 0
					for {
						page, err := o.Replay(b.Context(), cap, cursor, ev.MaxTurnEvents)
						if err != nil {
							b.Fatal(err)
						}
						count += len(page.Records)
						if page.Complete {
							break
						}
						if len(page.Records) == 0 || count > fixture.rows {
							b.Fatal("replay did not advance within fixture")
						}
						cursor = page.Records[len(page.Records)-1].Cursor
					}
					if count != fixture.rows {
						b.Fatal("replay count", count)
					}
				}
				if len(samples) < cap(samples) {
					samples = append(samples, time.Since(start))
				}
			}
			b.StopTimer()
			b.SetBytes(int64(totalBytes))
			b.ReportMetric(float64(fixture.boxes*fixture.rows), "fixture-events")
			b.ReportMetric(float64(totalBytes), "fixture-bytes")
			acceptanceDistribution(b, samples, "replay")
		})
	}
}
func BenchmarkEventAcceptanceAppendDelivery(b *testing.B) {
	o, h := acceptanceBenchmarkOwner(b)
	const box = "22222222222222222222222222222222"
	lease, err := o.AcquireEventObservation(b.Context(), box)
	if err != nil {
		b.Fatal(err)
	}
	grant, err := o.EventReadCapability(b.Context(), "box", box, time.Time{})
	if err != nil {
		b.Fatal(err)
	}
	sub, err := h.Subscribe(b.Context(), grant, "")
	if err != nil {
		b.Fatal(err)
	}
	defer sub.Close()
	acceptanceBenchmarkProfile(b, "warm sequential append and dequeue; one outstanding record; retained journal bounded by production limits")
	samples := make([]time.Duration, 0, min(b.N, 1024))
	var sampledPeak uint64
	appendSamples := make([]time.Duration, 0, min(b.N, 1024))
	tasksBefore := runtime.NumGoroutine()
	fixtureBytes := 0
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		appendStart := time.Now()
		raw, err := o.ObserveEvent(b.Context(), lease, uint64(i+1), ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}})
		if err != nil {
			b.Fatal(err)
		}
		start := time.Now() // Commit-return to dequeue, not exact internal commit/enqueue.
		fixtureBytes += len(raw)
		if len(appendSamples) < cap(appendSamples) {
			appendSamples = append(appendSamples, start.Sub(appendStart))
		}
		sampledPeak = max(sampledPeak, h.Diagnostics().QueuedBytes)
		ctx, cancel := context.WithTimeout(b.Context(), time.Second)
		record, err := sub.Next(ctx)
		cancel()
		if err != nil || string(record.Bytes) != string(raw) {
			b.Fatal("delivery", err)
		}
		if len(samples) < cap(samples) {
			samples = append(samples, time.Since(start))
		}
	}
	b.StopTimer()
	sub.Close()
	if err := h.Close(b.Context()); err != nil {
		b.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		b.Fatal("cleanup", d)
	}
	b.ReportMetric(float64(sampledPeak), "sampled-queue-max-B")
	b.ReportMetric(float64(tasksBefore), "process-tasks-active")
	b.ReportMetric(float64(runtime.NumGoroutine()), "process-tasks-hub-closed")
	b.ReportMetric(float64(b.N), "fixture-events")
	b.ReportMetric(float64(fixtureBytes), "fixture-envelope-B")
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "events/s")
	acceptanceDistribution(b, appendSamples, "append")
	acceptanceDistribution(b, samples, "append-return-dequeue")
}

func BenchmarkEventAcceptanceReopenValidation(b *testing.B) {
	for _, fixture := range []struct {
		name        string
		boxes, rows int
	}{
		{"empty", 0, 0}, {"queue-count-sized", 1, ev.MaxQueueEvents}, {"mixed", 2, ev.MaxTurnEvents},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			o, _ := acceptanceBenchmarkOwner(b)
			for box := 0; box < fixture.boxes; box++ {
				lease, err := o.AcquireEventObservation(b.Context(), fmt.Sprintf("%032x", box+2))
				if err != nil {
					b.Fatal(err)
				}
				for seq := 1; seq <= fixture.rows; seq++ {
					if _, err := o.ObserveEvent(b.Context(), lease, uint64(seq), ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}}); err != nil {
						b.Fatal(err)
					}
				}
			}
			var rows, bytes int
			if err := o.database.db.QueryRowContext(b.Context(), "SELECT count(*),coalesce(sum(length(envelope)),0) FROM tc_event_journal").Scan(&rows, &bytes); err != nil {
				b.Fatal(err)
			}
			backup, err := o.database.CreateBackup(b.Context(), filepath.Join(b.TempDir(), "baseline.sqlite"), SchemaMigrations())
			if err != nil {
				b.Fatal(err)
			}
			if err := o.Close(b.Context()); err != nil {
				b.Fatal(err)
			}
			acceptanceBenchmarkProfile(b, "application-cold reopen; identical verified baseline per iteration; OS cache warm")
			samples := make([]time.Duration, 0, min(b.N, 1024))
			var tasksPeak int
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				path := filepath.Join(b.TempDir(), "reopen.sqlite")
				if err := RestoreBackupToNew(b.Context(), backup, path, SchemaMigrations()); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				start := time.Now()
				reopened, err := OpenLifecycleOwner(b.Context(), Config{Path: path}, SchemaMigrations())
				if err != nil {
					b.Fatal(err)
				}
				h, err := reopened.NewEventHub(b.Context(), eventTenant)
				if err != nil {
					reopened.Close(context.Background())
					b.Fatal(err)
				}
				elapsed := time.Since(start)
				b.StopTimer()
				if len(samples) < cap(samples) {
					samples = append(samples, elapsed)
				}
				tasksPeak = max(tasksPeak, runtime.NumGoroutine())
				if err := reopened.Close(b.Context()); err != nil {
					b.Fatal(err)
				}
				if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
					b.Fatal("reopen cleanup", d)
				}
				b.StartTimer()
			}
			b.StopTimer()
			b.ReportMetric(float64(rows), "fixture-events")
			b.ReportMetric(float64(bytes), "fixture-envelope-B")
			b.ReportMetric(float64(tasksPeak), "sampled-process-tasks-max")
			acceptanceDistribution(b, samples, "reopen-validate")
		})
	}
}

// Request one terminal empty replay after a finite suffix. Its arrival proves
// preceding batches have been enqueued, without sampling a moving queue or
// changing production limits. No consumer drains until measurement finishes.
type acceptanceQueueProbe struct {
	*LifecycleOwner
	settled chan string
}

func (j *acceptanceQueueProbe) Replay(ctx context.Context, cap ev.ReadCapability, cursor string, limit int) (ev.ReplayPage, error) {
	page, err := j.LifecycleOwner.Replay(ctx, cap, cursor, limit)
	if err == nil && limit > 0 {
		if len(page.Records) > 0 {
			page.Complete = false
		} else {
			_, _, box, scopeErr := cap.Scope()
			if scopeErr != nil {
				return ev.ReplayPage{}, scopeErr
			}
			select {
			case j.settled <- box:
			default:
			}
		}
	}
	return page, err
}

func BenchmarkEventAcceptanceQueueOccupancy(b *testing.B) {
	for _, fixture := range []struct {
		name        string
		boxes, rows int
	}{{"empty", 1, 0}, {"boundary", 1, ev.MaxQueueEvents}, {"mixed", 2, ev.MaxTurnEvents}} {
		b.Run(fixture.name, func(b *testing.B) {
			o, original := acceptanceBenchmarkOwner(b)
			if err := original.Close(b.Context()); err != nil {
				b.Fatal(err)
			}
			caps := make([]ev.ReadCapability, fixture.boxes)
			cursors := make([]string, fixture.boxes)
			wantBytes := 0
			for box := 0; box < fixture.boxes; box++ {
				id := fmt.Sprintf("%032x", box+2)
				lease, err := o.AcquireEventObservation(b.Context(), id)
				if err != nil {
					b.Fatal(err)
				}
				caps[box], err = o.EventReadCapability(b.Context(), "box", id, time.Time{})
				if err != nil {
					b.Fatal(err)
				}
				page, err := o.Replay(b.Context(), caps[box], "", 0)
				if err != nil {
					b.Fatal(err)
				}
				cursors[box] = page.Barrier
				for seq := 1; seq <= fixture.rows; seq++ {
					if _, err := o.ObserveEvent(b.Context(), lease, uint64(seq), ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}}); err != nil {
						b.Fatal(err)
					}
				}
				cursor := cursors[box]
				for {
					page, err := o.Replay(b.Context(), caps[box], cursor, ev.MaxTurnEvents)
					if err != nil {
						b.Fatal(err)
					}
					for _, r := range page.Records {
						wantBytes += r.FrameSize()
						cursor = r.Cursor
					}
					if page.Complete {
						break
					}
				}
			}
			acceptanceBenchmarkProfile(b, "warm finite SQLite replay to undrained queues; terminal empty-read checkpoint")
			var taskPeak int
			var queuePeak uint64
			samples := make([]time.Duration, 0, min(b.N, 1024))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx, cancel := context.WithTimeout(b.Context(), time.Second)
				probe := &acceptanceQueueProbe{LifecycleOwner: o, settled: make(chan string, fixture.boxes)}
				h, err := ev.NewService(ctx, probe)
				if err != nil {
					cancel()
					b.Fatal(err)
				}
				start := time.Now()
				for box, cap := range caps {
					if _, err := h.Subscribe(ctx, cap, cursors[box]); err != nil {
						cancel()
						h.Close(context.Background())
						b.Fatal(err)
					}
				}
				seen := make(map[string]bool)
				for len(seen) < fixture.boxes {
					select {
					case box := <-probe.settled:
						seen[box] = true
					case <-ctx.Done():
						cancel()
						h.Close(context.Background())
						b.Fatal("queue checkpoint timeout")
					}
				}
				d := h.Diagnostics()
				if d.Replayed != uint64(fixture.boxes*fixture.rows) || d.QueuedBytes != uint64(wantBytes) || d.SlowDisconnects != 0 {
					cancel()
					h.Close(context.Background())
					b.Fatal("finite queue accounting", d, wantBytes)
				}
				queuePeak = max(queuePeak, d.QueuedBytes)
				taskPeak = max(taskPeak, runtime.NumGoroutine())
				if len(samples) < cap(samples) {
					samples = append(samples, time.Since(start))
				}
				if err := h.Close(b.Context()); err != nil {
					cancel()
					b.Fatal(err)
				}
				cancel()
				if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
					b.Fatal("queue ownership cleanup", d)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(queuePeak), "queue-peak-B")
			b.ReportMetric(float64(fixture.rows*fixture.boxes), "fixture-events")
			b.ReportMetric(float64(wantBytes), "fixture-frame-B")
			b.ReportMetric(float64(taskPeak), "sampled-process-tasks-max")
			acceptanceDistribution(b, samples, "subscribe-enqueue")
		})
	}
}

func TestEventEvidenceOperationBalance(t *testing.T) {
	e := &ev.Evidence{}
	ctx := ev.WithEvidence(t.Context(), e)
	o, err := OpenLifecycleOwner(t.Context(), Config{Path: filepath.Join(t.TempDir(), "evidence.sqlite")}, SchemaMigrations())
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close(context.Background())
	h, err := o.NewEventHub(ctx, eventTenant)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := o.AcquireEventObservation(ctx, "22222222222222222222222222222222")
	if err != nil {
		t.Fatal(err)
	}
	grant, err := o.EventReadCapability(ctx, "box", "22222222222222222222222222222222", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	input := ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}}
	before := e.Count(ev.EvidenceCommit)
	if _, err := o.ObserveEvent(ctx, lease, 1, input); err != nil {
		t.Fatal(err)
	}
	if e.Count(ev.EvidenceCommit) != before+1 {
		t.Fatal("successful commit not observed exactly once")
	}
	before = e.Count(ev.EvidenceCommit)
	if _, err := o.ObserveEvent(ctx, lease, 0, input); err == nil {
		t.Fatal("stale observation unexpectedly committed")
	}
	if e.Count(ev.EvidenceCommit) != before {
		t.Fatal("rollback reported successful commit")
	}
	if _, err := o.Replay(ctx, grant, "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Replay(ctx, grant, "invalid", 1); err == nil {
		t.Fatal("invalid replay unexpectedly succeeded")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := o.Replay(canceled, grant, "", 0); err == nil {
		t.Fatal("canceled replay unexpectedly succeeded")
	}
	if err := o.RevokeEventReadCapabilities(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Replay(ctx, grant, "", 0); err == nil {
		t.Fatal("revoked replay unexpectedly succeeded")
	}
	if err := o.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for kind := ev.EvidenceResource(0); kind <= ev.EvidenceWriteHook; kind++ {
		acquired, released := e.Balance(kind)
		if acquired != released {
			t.Errorf("resource %d acquired=%d released=%d", kind, acquired, released)
		}
	}
	for _, kind := range []ev.EvidenceResource{ev.EvidenceOperationDeadline, ev.EvidenceTransactionCleanupDeadline, ev.EvidenceObservationReadbackDeadline, ev.EvidenceCapabilityExpiry, ev.EvidenceCapabilityHook, ev.EvidenceOwnerShutdownDeadline} {
		acquired, _ := e.Balance(kind)
		if acquired == 0 {
			t.Fatal("unexercised SQLite resource", kind)
		}
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal(d)
	}
}

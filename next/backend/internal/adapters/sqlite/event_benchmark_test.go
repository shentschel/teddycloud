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

// Reproduce with -run '^$' -bench '^BenchmarkEventAcceptance' -benchtime=3x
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
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		raw, err := o.ObserveEvent(b.Context(), lease, uint64(i+1), ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}})
		if err != nil {
			b.Fatal(err)
		}
		start := time.Now() // Commit-return to dequeue, not exact internal commit/enqueue.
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
	acceptanceDistribution(b, samples, "append-return-dequeue")
}

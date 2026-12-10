package sse

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/shentschel/teddycloud/next/backend/internal/adapters/sqlite"
	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

// Cooperative in-memory HTTP sink: no listener, stalled socket, or network SLA.
// Reproduce: -run '^$' -bench '^BenchmarkEventAcceptance' -benchtime=3x -benchmem.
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
	for _, rows := range []int{1, ev.MaxTurnEvents} {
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
			page, err := o.Replay(b.Context(), grant, barrier.Barrier, ev.MaxTurnEvents)
			if err != nil || len(page.Records) != rows {
				b.Fatal("fixture", err)
			}
			frames := make([][]byte, rows)
			totalBytes := 0
			for i, record := range page.Records {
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

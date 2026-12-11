package sse

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/shentschel/teddycloud/next/backend/internal/adapters/sqlite"
	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

// Trusted synthetic ingress + real SQLite + the actual HTTP adapter. A frame
// proves transport progress only, never device acknowledgement.
func TestEventMilestone(t *testing.T) {
	o, h := owner(t, tenantA)
	l := lease(t, o, boxA)
	other := lease(t, o, boxB)
	cap := scope(t, o, "box", boxA)
	reconciled, err := h.Reconcile(t.Context(), cap, o, ev.SnapshotRequest{Observation: true})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{}, 2)
	handler := NewHandler(h, fixed(cap))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	response := connect(t, server, reconciled.Cursor)
	report(t, o, other, 1, "stopped")
	report(t, o, l, 1, "stopped")
	page, err := o.Replay(t.Context(), cap, reconciled.Cursor, 16)
	if err != nil || len(page.Records) != 1 {
		t.Fatal("box-scoped committed record", err)
	}
	assertFrame := func(reader *bufio.Reader, record ev.Record) {
		t.Helper()
		want := fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", record.Cursor, record.Type, record.Bytes)
		if got := readFrame(t, reader); got != want {
			t.Fatal("frame differs from committed record")
		}
	}
	assertFrame(bufio.NewReader(response.Body), page.Records[0])
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	waitForHandler(t, done, time.Second)
	last := page.Records[0].Cursor
	report(t, o, l, 2, "stopped")
	page, err = o.Replay(t.Context(), cap, last, 16)
	if err != nil || len(page.Records) != 1 {
		t.Fatal("offline committed record", err)
	}
	resumed := connect(t, server, last)
	assertFrame(bufio.NewReader(resumed.Body), page.Records[0])
	if err := resumed.Body.Close(); err != nil {
		t.Fatal(err)
	}
	waitForHandler(t, done, time.Second)
	if err := h.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal("HTTP cleanup", d)
	}
}

// Normal close/reopen, retained scoped checkpoint, then new leased input.
// This proves restart continuity, not crash or power-loss durability.
func TestEventMilestoneScopedRestartReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.sqlite")
	open := func() (*sqlite.LifecycleOwner, *ev.Service) { return milestoneOwner(t, path) }
	o, h := open()
	leases := []sqlite.EventObservationLease{lease(t, o, boxA), lease(t, o, boxB)}
	caps := []ev.ReadCapability{scope(t, o, "box", boxA), scope(t, o, "box", boxB)}
	cursors := []string{barrier(t, o, caps[0]), barrier(t, o, caps[1])}
	want := make([][]ev.Record, 2)
	for seq := uint64(1); seq <= 2; seq++ {
		for _, l := range leases {
			report(t, o, l, seq, "stopped")
		}
	}
	for i, c := range caps {
		page, err := o.Replay(t.Context(), c, cursors[i], 16)
		if err != nil || len(page.Records) != 2 {
			t.Fatal("pre-restart fixture", err)
		}
		want[i] = page.Records
	}
	if err := o.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal("pre-restart ownership", d)
	}
	o, h = open()
	for i, box := range []string{boxA, boxB} {
		if err := caps[i].Authorize(); !errors.Is(err, ev.ErrRevoked) {
			t.Fatal("old local authority survived close", err)
		}
		c := scope(t, o, "box", box)
		page, err := o.Replay(t.Context(), c, cursors[i], 16)
		if err != nil || len(page.Records) != 3 || !page.Complete {
			t.Fatal("retained suffix plus restart invalidation", len(page.Records), err)
		}
		for n, r := range page.Records {
			e, err := ev.Decode(r.Bytes)
			if err != nil || e.Stream.BoxID == nil || *e.Stream.BoxID != box {
				t.Fatal("cross-box replay", err)
			}
			if n < 2 && (r.Cursor != want[i][n].Cursor || !bytes.Equal(r.Bytes, want[i][n].Bytes)) {
				t.Fatal("restart changed committed identity")
			}
			if n == 2 {
				p, ok := e.Payload.(ev.InvalidationPayload)
				if !ok || e.Type != ev.BoxInvalidated || p.Reason != "restart" {
					t.Fatal("missing restart fact")
				}
			}
		}
		snapshot, err := o.EventObservationSnapshot(t.Context(), c)
		if err != nil || snapshot.PlaybackFresh {
			t.Fatal("restart fabricated fresh observation", err)
		}
		if _, err := o.ObserveEvent(t.Context(), leases[i], 3, ev.ObservationInput{Type: ev.PlaybackObserved, Payload: ev.PlaybackPayload{State: "stopped"}}); !errors.Is(err, ev.ErrRevoked) {
			t.Fatal("old producer lease survived restart", err)
		}
		frames := make([][]byte, len(page.Records))
		for n, r := range page.Records {
			frames[n], err = eventFrame(r)
			if err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		w := &acceptanceBenchmarkWriter{header: make(http.Header), want: frames, cancel: cancel}
		r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		r.Header.Set("Last-Event-ID", cursors[i])
		NewHandler(h, fixed(c)).ServeHTTP(w, r)
		cancel()
		if w.failure != nil || w.count != len(frames) {
			t.Fatal("scoped HTTP restart replay", w.count, w.failure)
		}
		fresh := lease(t, o, box)
		checkpoint := barrier(t, o, c)
		report(t, o, fresh, 1, "stopped")
		live, err := o.Replay(t.Context(), c, checkpoint, 16)
		if err != nil || len(live.Records) != 1 {
			t.Fatal("fresh leased observation", err)
		}
		snapshot, err = o.EventObservationSnapshot(t.Context(), c)
		if err != nil || !snapshot.PlaybackFresh {
			t.Fatal("fresh report not reflected", err)
		}
	}
	if err := h.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal("restart replay cleanup", d)
	}
}

func milestoneOwner(t *testing.T, path string) (*sqlite.LifecycleOwner, *ev.Service) {
	t.Helper()
	o, err := sqlite.OpenLifecycleOwner(t.Context(), sqlite.Config{Path: path}, sqlite.SchemaMigrations())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := o.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	h, err := o.NewEventHub(t.Context(), tenantA)
	if err != nil {
		t.Fatal(err)
	}
	return o, h
}

type milestoneProcessWitness struct {
	Checkpoint string
	Record     ev.Record
}

// Like SQLite's package-private restart helper, run this test executable with
// a readiness pipe, kill only that child and reap it before opening its database.
// The consumer observes a complete frame but deliberately retains its old cursor.
// This proves process interruption/reopen, not power-loss durability or device ack.
func TestEventMilestonePostFrameRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix process-kill status")
	}
	path := filepath.Join(t.TempDir(), "post-frame.sqlite")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestEventMilestonePostFrameRecoveryHelper$", "-test.timeout=15s")
	cmd.Env = append(os.Environ(), "TC_SSE_POST_FRAME_HELPER=1", "TC_SSE_POST_FRAME_PATH="+path, "TMPDIR="+filepath.Dir(path))
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() error {
		if stopped {
			return nil
		}
		stopped = true
		killErr := cmd.Process.Kill()
		waitErr := cmd.Wait()
		var exitErr *exec.ExitError
		if ctx.Err() != nil || killErr != nil || !errors.As(waitErr, &exitErr) || cmd.ProcessState.ExitCode() != -1 || stderr.Len() != 0 {
			return fmt.Errorf("fixture kill/reap: context=%v kill=%v wait=%v; stderr=%s", ctx.Err(), killErr, waitErr, stderr.String())
		}
		return nil
	}
	defer func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	}()

	// The child deadline bounds pipe reads; the byte limit bounds malformed output.
	reader := bufio.NewReader(io.LimitReader(stdout, 64<<10))
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatal("fixture witness", err)
	}
	var witness milestoneProcessWitness
	if err := json.Unmarshal(line, &witness); err != nil {
		t.Fatal("fixture witness", err)
	}
	checkpoint := witness.Checkpoint
	record := witness.Record
	if checkpoint == "" || record.Cursor == "" || record.Cursor == checkpoint || record.Type != ev.PlaybackObserved {
		t.Fatal("missing old checkpoint or committed observation")
	}
	wantFrame := func(r ev.Record) string {
		return fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", r.Cursor, r.Type, r.Bytes)
	}
	observed := readFrame(t, reader)
	if observed != wantFrame(record) {
		t.Fatal("child output differs from committed frame")
	}
	if marker, err := reader.ReadString('\n'); err != nil || marker != "frame-flushed\n" {
		t.Fatal("missing post-frame flush synchronization", marker, err)
	}
	// No consumer checkpoint update, cancellation or orderly owner close precedes kill.
	if err := stop(); err != nil {
		t.Fatal(err)
	}

	o, h := milestoneOwner(t, path)
	cap := scope(t, o, "box", boxA)
	page, err := o.Replay(t.Context(), cap, checkpoint, 16)
	if err != nil || !page.Complete || len(page.Records) != 2 {
		t.Fatal("expected retained observation plus restart invalidation", len(page.Records), err)
	}
	if got := page.Records[0]; got.Cursor != record.Cursor || got.Type != record.Type || !bytes.Equal(got.Bytes, record.Bytes) {
		t.Fatal("process interruption changed committed identity")
	}
	restart := page.Records[1]
	e, err := ev.Decode(restart.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	payload, ok := e.Payload.(ev.InvalidationPayload)
	if !ok || e.Type != ev.BoxInvalidated || payload.Reason != "restart" || e.Stream.BoxID == nil || *e.Stream.BoxID != boxA || restart.Cursor == record.Cursor {
		t.Fatal("unexpected restart progression")
	}
	snapshot, err := o.EventObservationSnapshot(t.Context(), cap)
	if err != nil || snapshot.PlaybackFresh {
		t.Fatal("restart fabricated fresh playback", err)
	}

	done := make(chan struct{}, 1)
	handler := NewHandler(h, fixed(cap))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	assertReplay := func(cursor string, frames ...string) {
		t.Helper()
		response := connect(t, server, cursor)
		reader := bufio.NewReader(response.Body)
		for _, want := range frames {
			if got := readFrame(t, reader); got != want {
				t.Fatal("reopened SSE frame differs")
			}
		}
		if err := response.Body.Close(); err != nil {
			t.Fatal(err)
		}
		waitForHandler(t, done, time.Second)
		if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
			t.Fatal("reconnect resources retained", d)
		}
	}
	assertReplay(checkpoint, observed, wantFrame(restart))

	// Acknowledgement is the consumer choosing its next Last-Event-ID, not a
	// server-side durable ack. The duplicate disappears; the restart fact remains.
	checkpoint = record.Cursor
	page, err = o.Replay(t.Context(), cap, checkpoint, 16)
	if err != nil || !page.Complete || len(page.Records) != 1 || page.Records[0].Cursor != restart.Cursor || !bytes.Equal(page.Records[0].Bytes, restart.Bytes) {
		t.Fatal("acknowledged observation replayed or restart skipped", err)
	}
	assertReplay(checkpoint, wantFrame(restart))
	checkpoint = restart.Cursor
	page, err = o.Replay(t.Context(), cap, checkpoint, 16)
	if err != nil || !page.Complete || len(page.Records) != 0 {
		t.Fatal("acknowledged suffix is not exhausted", err)
	}
	if err := o.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
		t.Fatal("post-frame recovery cleanup", d)
	}
	t.Log("reaped fixture after full SSE frame; old cursor replay identical; acknowledged cursor advanced; resources released")
}

// Pipe-backed HTTP writer: actual frame bytes precede the flush marker. No
// listener is needed in the child, and only one synthetic event is written.
type milestoneProcessWriter struct {
	ctx     context.Context
	header  http.Header
	output  *os.File
	written bool
	flushed bool
}

func (w *milestoneProcessWriter) Header() http.Header { return w.header }
func (*milestoneProcessWriter) WriteHeader(int)       {}

// The finite pipe is bounded by the parent's child-process deadline. This sink
// does not model network backpressure or transport deadline support.
func (*milestoneProcessWriter) SetWriteDeadline(time.Time) error { return nil }
func (w *milestoneProcessWriter) Write(p []byte) (int, error) {
	if w.written {
		return 0, errors.New("unexpected second fixture frame")
	}
	w.written = true
	return w.output.Write(p)
}
func (w *milestoneProcessWriter) FlushError() error {
	if !w.written || w.flushed {
		return nil
	}
	w.flushed = true
	if _, err := io.WriteString(w.output, "frame-flushed\n"); err != nil {
		return err
	}
	// Hold the exact post-output boundary: no handler return or owner cleanup
	// can race the parent's kill. The parent's deadline starts before this one.
	<-w.ctx.Done()
	return w.ctx.Err()
}

func TestEventMilestonePostFrameRecoveryHelper(t *testing.T) {
	if os.Getenv("TC_SSE_POST_FRAME_HELPER") != "1" {
		return
	}
	path := os.Getenv("TC_SSE_POST_FRAME_PATH")
	if path == "" {
		t.Fatal("missing private fixture path")
	}
	o, h := milestoneOwner(t, path)
	l := lease(t, o, boxA)
	cap := scope(t, o, "box", boxA)
	checkpoint := barrier(t, o, cap)
	report(t, o, l, 1, "stopped")
	page, err := o.Replay(t.Context(), cap, checkpoint, 16)
	if err != nil || !page.Complete || len(page.Records) != 1 {
		t.Fatal("expected one committed synthetic event", err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(milestoneProcessWitness{checkpoint, page.Records[0]}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	request.Header.Set("Last-Event-ID", checkpoint)
	writer := &milestoneProcessWriter{ctx: ctx, header: make(http.Header), output: os.Stdout}
	NewHandler(h, fixed(cap)).ServeHTTP(writer, request)
	t.Fatal("fixture handler returned before parent termination")
}

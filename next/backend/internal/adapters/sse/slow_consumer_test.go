package sse

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/shentschel/teddycloud/next/backend/internal/adapters/sqlite"
	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

// A cooperative finite fixture pauses exactly one write. It neither fills a
// socket nor attempts queue overflow; the private socket fixture below covers
// kernel-backed backpressure separately.
type acceptancePausedWriter struct {
	header      http.Header
	entered     chan struct{}
	proceed     chan struct{}
	interrupted chan struct{}
	frames      chan string
	first       sync.Once
	interrupt   sync.Once
}

// Only body writes and deadlines are forwarded to the private kernel socket.
// HTTP headers/flush are inert: this tests the actual handler's transport
// ownership, not net/http buffering, TCP windows, or production HTTP framing.
type acceptanceSocketWriter struct {
	conn    *net.UnixConn
	header  http.Header
	entered chan struct{}
	result  chan acceptanceSocketResult
	first   sync.Once
	writes  int // Read only after the handler has joined.
}

type acceptanceSocketResult struct {
	n   int
	err error
}

func (w *acceptanceSocketWriter) Header() http.Header { return w.header }
func (*acceptanceSocketWriter) WriteHeader(int)       {}
func (*acceptanceSocketWriter) Flush()                {}
func (w *acceptanceSocketWriter) SetWriteDeadline(deadline time.Time) error {
	return w.conn.SetWriteDeadline(deadline)
}
func (w *acceptanceSocketWriter) Write(p []byte) (int, error) {
	w.writes++
	w.first.Do(func() { close(w.entered) })
	n, err := w.conn.Write(p)
	select {
	case w.result <- acceptanceSocketResult{n: n, err: err}:
	default:
	}
	return n, err
}

func acceptancePrivateSocket(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	address := &net.UnixAddr{Name: filepath.Join(t.TempDir(), "stream"), Net: "unix"}
	listener, err := net.ListenUnix("unix", address)
	if err != nil {
		t.Fatal("private socket listen failed")
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal("private socket accept deadline failed")
	}
	connection, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "unix", address.Name)
	if err != nil {
		t.Fatal("private socket connect failed")
	}
	writer := connection.(*net.UnixConn)
	t.Cleanup(func() { _ = writer.Close() })
	reader, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal("private socket accept failed")
	}
	t.Cleanup(func() { _ = reader.Close() })
	if writer.SetWriteBuffer(1024) != nil || reader.SetReadBuffer(1024) != nil {
		t.Fatal("private socket buffer configuration failed")
	}
	return writer, reader
}

func TestEventSlowConsumerSocket(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("private Unix socket buffer evidence is Linux-specific")
	}
	for _, action := range []string{"deadline", "cancel", "close"} {
		t.Run(action, func(t *testing.T) {
			o, h := owner(t, tenantA)
			slowLease, healthyLease := lease(t, o, boxA), lease(t, o, boxB)
			cap := scope(t, o, "box", boxA)
			start := barrier(t, o, cap)
			// Two ordinary records: one in flight and one charged to the queue.
			report(t, o, slowLease, 1, "stopped")
			report(t, o, slowLease, 2, "stopped")
			page, err := o.Replay(t.Context(), cap, start, 2)
			if err != nil || len(page.Records) != 2 {
				t.Fatal("finite socket journal fixture failed")
			}
			writer, reader := acceptancePrivateSocket(t)
			gate, ready, readerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(gate) })
			// One fixed 32 KiB prefill attempt, not a producer/traffic loop.
			// The kernel may round buffer sizes; require a real partial timeout
			// rather than assuming that a requested buffer size took effect.
			seed := bytes.Repeat([]byte("."), 32*1024)
			var prefilled int
			var readErr error
			var same bool
			go func() {
				defer close(readerDone)
				close(ready)
				<-gate
				if readErr = reader.SetReadDeadline(time.Now().Add(time.Second)); readErr != nil {
					return
				}
				got := make([]byte, prefilled)
				_, readErr = io.ReadFull(reader, got)
				same = bytes.Equal(got, seed[:prefilled])
			}()
			t.Cleanup(func() {
				resume()
				_ = reader.Close()
				waitForHandler(t, readerDone, time.Second)
			})
			<-ready
			if err := writer.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				t.Fatal("prefill deadline failed")
			}
			prefilled, err = writer.Write(seed)
			if !errors.Is(err, os.ErrDeadlineExceeded) || prefilled <= 0 || prefilled >= len(seed) {
				t.Fatal("bounded prefill did not encounter kernel backpressure")
			}
			w := &acceptanceSocketWriter{conn: writer, header: make(http.Header), entered: make(chan struct{}), result: make(chan acceptanceSocketResult, 1)}
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			done := make(chan struct{})
			r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
			r.Header.Set("Last-Event-ID", start)
			go func() { defer close(done); NewHandler(h, fixed(cap)).ServeHTTP(w, r) }()
			t.Cleanup(func() {
				cancel()
				_ = writer.Close()
				waitForHandler(t, done, time.Second)
			})
			select {
			case <-w.entered:
			case <-ctx.Done():
				t.Fatal("handler did not reach socket write")
			}
			if d := h.Diagnostics(); d.ActiveSubscribers != 1 || d.QueuedBytes != uint64(page.Records[1].FrameSize()) || d.SlowDisconnects != 0 {
				t.Fatal("socket fixture did not retain exactly one queued frame", d)
			}
			// A second box commits and the actual handler delivers its exact
			// frame to a finite independent sink while the socket read gate stays shut.
			healthy := scope(t, o, "box", boxB)
			checkpoint := barrier(t, o, healthy)
			report(t, o, healthyLease, 1, "stopped")
			healthyPage, err := o.Replay(t.Context(), healthy, checkpoint, 1)
			if err != nil || len(healthyPage.Records) != 1 {
				t.Fatal("independent producer did not progress")
			}
			frame, err := eventFrame(healthyPage.Records[0])
			if err != nil {
				t.Fatal("independent frame encoding failed")
			}
			healthyCtx, stop := context.WithTimeout(ctx, time.Second)
			defer stop()
			sink := &acceptanceBenchmarkWriter{header: make(http.Header), want: [][]byte{frame}, cancel: stop}
			healthyRequest := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(healthyCtx)
			healthyRequest.Header.Set("Last-Event-ID", checkpoint)
			NewHandler(h, fixed(healthy)).ServeHTTP(sink, healthyRequest)
			if sink.failure != nil || sink.count != 1 {
				t.Fatal("independent handler did not deliver the committed frame")
			}
			select {
			case <-w.result:
				t.Fatal("socket write ended before independent reader progress")
			default:
			}
			switch action {
			case "cancel":
				cancel()
			case "close":
				closeCtx, stopClose := context.WithTimeout(t.Context(), time.Second)
				defer stopClose()
				if err := o.Close(closeCtx); err != nil {
					t.Fatal("owner failed to join socket writer")
				}
			}
			limit := time.Second
			if action == "deadline" {
				limit += ev.OperationTimeout
			}
			waitForHandler(t, done, limit)
			result := <-w.result
			var networkError net.Error
			if result.n != 0 || !errors.Is(result.err, os.ErrDeadlineExceeded) || !errors.As(result.err, &networkError) || !networkError.Timeout() || w.writes != 1 {
				t.Fatal("expected one kernel-timed-out frame attempt with no reset or completed bytes")
			}
			if action != "cancel" && ctx.Err() != nil {
				t.Fatal("request watchdog masked transport deadline or owner shutdown")
			}
			if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 || d.SlowDisconnects != 0 {
				t.Fatal("socket handler retained ownership", d)
			}
			if err := h.Close(t.Context()); err != nil {
				t.Fatal("socket writer ownership did not join")
			}
			if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
				t.Fatal("socket shutdown retained ownership", d)
			}
			// Only now release the synchronized reader; verify the finite seed
			// bytes actually crossed the kernel socket and join the reader.
			resume()
			waitForHandler(t, readerDone, 2*time.Second)
			if readErr != nil || !same {
				t.Fatal("private socket seed did not drain intact")
			}
			t.Logf("prefill=%d/%d B; queued frame released; independent frame delivered; socket timeout and handler/reader joins observed", prefilled, len(seed))
		})
	}
}

type acceptanceEndingWriter struct {
	*acceptancePausedWriter
	ending string
}

func (w *acceptanceEndingWriter) Write(p []byte) (int, error) {
	n, err := w.acceptancePausedWriter.Write(p)
	if err != nil {
		return n, err
	}
	if w.ending == "panic" {
		panic("synthetic writer panic")
	}
	if w.ending == "error" {
		return 0, errors.New("synthetic writer error")
	}
	return n, nil
}

func TestEventLifecycleFiniteWriterCleanup(t *testing.T) {
	for _, action := range []string{"cancel", "revoke", "close", "restore", "error", "panic"} {
		t.Run(action, func(t *testing.T) {
			o, h, observed, evidence := evidenceOwner(t)
			l := lease(t, o, boxA)
			cap := scope(t, o, "box", boxA)
			cursor := barrier(t, o, cap)
			var backup sqlite.BackupFile
			if action == "restore" {
				db, err := sqlite.Open(t.Context(), sqlite.Config{Path: filepath.Join(t.TempDir(), "source.sqlite")}, sqlite.SchemaMigrations())
				if err != nil {
					t.Fatal(err)
				}
				backup, err = db.CreateBackup(t.Context(), filepath.Join(t.TempDir(), "backup.sqlite"), sqlite.SchemaMigrations())
				closeErr := db.Close()
				if err != nil || closeErr != nil {
					t.Fatal("backup fixture", err, closeErr)
				}
			}
			w := &acceptanceEndingWriter{acceptancePausedWriter: &acceptancePausedWriter{header: make(http.Header), entered: make(chan struct{}), proceed: make(chan struct{}), interrupted: make(chan struct{}), frames: make(chan string, 4)}, ending: action}
			ctx, cancel := context.WithTimeout(observed, 3*time.Second)
			resume := sync.OnceFunc(func() { close(w.proceed) })
			done := make(chan struct{})
			var recovered any
			r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
			r.Header.Set("Last-Event-ID", cursor)
			go func() {
				defer close(done)
				defer func() { recovered = recover() }()
				NewHandler(h, fixed(cap)).ServeHTTP(w, r)
			}()
			t.Cleanup(func() { cancel(); resume(); waitForHandler(t, done, time.Second) })
			report(t, o, l, 1, "stopped")
			select {
			case <-w.entered:
			case <-ctx.Done():
				t.Fatal("writer gate not reached")
			}
			// These ordinary commits complete while the writer remains paused.
			for seq := uint64(2); seq <= 4; seq++ {
				report(t, o, l, seq, "stopped")
			}
			switch action {
			case "cancel":
				cancel()
			case "revoke":
				if err := o.RevokeEventReadCapabilities(t.Context()); err != nil {
					t.Fatal(err)
				}
			case "close":
				if err := o.Close(t.Context()); err != nil {
					t.Fatal(err)
				}
			case "restore":
				if err := o.Restore(t.Context(), backup, filepath.Join(t.TempDir(), "restored.sqlite")); err != nil {
					t.Fatal(err)
				}
			default:
				resume()
			}
			waitForHandler(t, done, time.Second)
			if action == "panic" {
				if recovered != "synthetic writer panic" {
					t.Fatal("panic fixture not exercised", recovered)
				}
			} else if recovered != nil {
				t.Fatal("unexpected handler panic", recovered)
			}
			if action != "error" && action != "panic" {
				select {
				case <-w.interrupted:
				default:
					t.Fatal("blocked write not interrupted")
				}
				if len(w.frames) != 0 {
					t.Fatal("frame completed after cancellation")
				}
			}
			if err := h.Close(t.Context()); err != nil {
				t.Fatal("writer ownership not joined", err)
			}
			if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
				t.Fatal("transport cleanup", d)
			}
			if action != "restore" {
				if err := o.Close(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			drainWriterEvidence(t, evidence)
			for _, kind := range []ev.EvidenceResource{ev.EvidenceWriteScope, ev.EvidenceWriteHook, ev.EvidenceOwnerShutdownDeadline} {
				acquired, _ := evidence.Balance(kind)
				if acquired == 0 {
					t.Fatal("unexercised writer resource", kind)
				}
			}
			if action == "restore" {
				if err := cap.Authorize(); !errors.Is(err, ev.ErrRevoked) {
					t.Fatal("restore retained old authority", err)
				}
				freshHub, err := o.NewEventHub(t.Context(), tenantA)
				if err != nil {
					t.Fatal(err)
				}
				fresh := scope(t, o, "control", "")
				freshSub, err := freshHub.Subscribe(t.Context(), fresh, "")
				if err != nil {
					t.Fatal("restore failed to reopen local admission", err)
				}
				freshSub.Close()
				if err := freshHub.Close(t.Context()); err != nil {
					t.Fatal("restored hub did not join", err)
				}
				if d := freshHub.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 {
					t.Fatal("restored hub cleanup", d)
				}
			}
		})
	}
}

func (w *acceptancePausedWriter) Header() http.Header { return w.header }
func (*acceptancePausedWriter) WriteHeader(int)       {}
func (*acceptancePausedWriter) Flush()                {}
func (w *acceptancePausedWriter) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		w.interrupt.Do(func() { close(w.interrupted) })
	}
	return nil
}
func (w *acceptancePausedWriter) Write(p []byte) (int, error) {
	w.first.Do(func() {
		close(w.entered)
		select {
		case <-w.proceed:
		case <-w.interrupted:
		}
	})
	select {
	case <-w.interrupted:
		return 0, context.Canceled
	default:
	}
	select {
	case w.frames <- string(p):
		return len(p), nil
	default:
		return 0, fmt.Errorf("finite fixture frame capacity")
	}
}
func TestEventSlowConsumer(t *testing.T) {
	o, h := owner(t, tenantA)
	slowLease, healthyLease := lease(t, o, boxA), lease(t, o, boxB)
	cap := scope(t, o, "box", boxA)
	start := barrier(t, o, cap)
	w := &acceptancePausedWriter{header: make(http.Header), entered: make(chan struct{}), proceed: make(chan struct{}), interrupted: make(chan struct{}), frames: make(chan string, 4)}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	done := make(chan struct{})
	request := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	request.Header.Set("Last-Event-ID", start)
	go func() { defer close(done); NewHandler(h, fixed(cap)).ServeHTTP(w, request) }()
	resume := sync.OnceFunc(func() { close(w.proceed) })
	t.Cleanup(func() { resume(); cancel(); waitForHandler(t, done, time.Second) })
	report(t, o, slowLease, 1, "stopped")
	select {
	case <-w.entered:
	case <-ctx.Done():
		t.Fatal("fixture write not reached")
	}
	for i := uint64(2); i <= 4; i++ {
		report(t, o, slowLease, i, "stopped")
	}
	healthy := scope(t, o, "box", boxB)
	checkpoint := barrier(t, o, healthy)
	server := httptest.NewServer(NewHandler(h, fixed(healthy)))
	t.Cleanup(server.Close)
	response := connect(t, server, checkpoint)
	report(t, o, healthyLease, 1, "stopped")
	page, err := o.Replay(t.Context(), healthy, checkpoint, 16)
	if err != nil || len(page.Records) != 1 {
		t.Fatal("healthy producer", err)
	}
	expected, err := eventFrame(page.Records[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := readFrame(t, bufio.NewReader(response.Body)); got != string(expected) {
		t.Fatal("healthy stream did not progress independently")
	}
	response.Body.Close()
	resume()
	page, err = o.Replay(t.Context(), cap, start, 16)
	if err != nil || len(page.Records) != 4 {
		t.Fatal("finite slow fixture", err)
	}
	for _, record := range page.Records {
		expected, err := eventFrame(record)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-w.frames:
			if got != string(expected) {
				t.Fatal("slow stream lost order")
			}
		case <-ctx.Done():
			t.Fatal("finite slow stream did not drain")
		}
	}
	cancel()
	waitForHandler(t, done, time.Second)
	if err := h.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 || d.SlowDisconnects != 0 {
		t.Fatal("finite transport cleanup", d)
	}
}

// A finite, locally configured journal view exposes an ordinary SQLite suffix
// in three steps: one in-flight frame, exactly one queue, then one extra event.
// Reconnect credits serialize the fixture, not the production dispatcher.
type acceptanceVisibleJournal struct {
	mu      sync.Mutex
	start   string
	rows    []ev.Record
	visible int
	settled chan string
	credits <-chan struct{}
}

func (j *acceptanceVisibleJournal) Replay(ctx context.Context, cap ev.ReadCapability, cursor string, limit int) (ev.ReplayPage, error) {
	tenant, kind, box, err := cap.Scope()
	if err != nil {
		return ev.ReplayPage{}, err
	}
	if tenant != tenantA || kind != "box" || box != boxA {
		return ev.ReplayPage{}, ev.ErrRevoked
	}
	j.mu.Lock()
	credits := j.credits
	j.mu.Unlock()
	if limit > 0 && credits != nil {
		select {
		case <-credits:
		case <-ctx.Done():
			return ev.ReplayPage{}, ctx.Err()
		}
		limit = 1
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	n := -1
	if cursor == j.start {
		n = 0
	} else {
		for i, r := range j.rows[:j.visible] {
			if cursor == r.Cursor {
				n = i + 1
				break
			}
		}
	}
	if n < 0 {
		return ev.ReplayPage{}, ev.ErrInvalidCursor
	}
	end := min(n+limit, j.visible)
	page := ev.ReplayPage{Records: append([]ev.Record(nil), j.rows[n:end]...), Barrier: j.rows[j.visible-1].Cursor, Complete: end == j.visible}
	if limit > 0 {
		if end > n {
			page.Complete = false
		} else {
			select {
			case j.settled <- cursor:
			default:
			}
		}
	}
	return page, nil
}

type acceptanceCreditWriter struct {
	*acceptanceBenchmarkWriter
	credits chan<- struct{}
}

func (w *acceptanceCreditWriter) Write(p []byte) (int, error) {
	n, err := w.acceptanceBenchmarkWriter.Write(p)
	select {
	case w.credits <- struct{}{}:
	default:
	}
	return n, err
}

func TestEventSlowConsumerFiniteReplay(t *testing.T) {
	o, original := owner(t, tenantA)
	l := lease(t, o, boxA)
	cap := scope(t, o, "box", boxA)
	start := barrier(t, o, cap)
	for seq := uint64(1); seq <= ev.MaxQueueEvents+2; seq++ {
		report(t, o, l, seq, "stopped")
	}
	var rows []ev.Record
	for cursor := start; ; {
		page, err := o.Replay(t.Context(), cap, cursor, ev.MaxTurnEvents)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, page.Records...)
		if page.Complete {
			break
		}
		if len(page.Records) == 0 {
			t.Fatal("finite SQLite suffix did not advance")
		}
		cursor = page.Records[len(page.Records)-1].Cursor
	}
	if len(rows) != ev.MaxQueueEvents+2 {
		t.Fatal("wrong finite suffix length", len(rows))
	}
	if err := original.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	j := &acceptanceVisibleJournal{start: start, rows: rows, visible: 1, settled: make(chan string, 4)}
	h, err := ev.NewService(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := h.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	w := &acceptancePausedWriter{header: make(http.Header), entered: make(chan struct{}), proceed: make(chan struct{}), interrupted: make(chan struct{}), frames: make(chan string, 1)}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	done := make(chan struct{})
	r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	r.Header.Set("Last-Event-ID", start)
	go func() { defer close(done); NewHandler(h, fixed(cap)).ServeHTTP(w, r) }()
	t.Cleanup(func() { cancel(); waitForHandler(t, done, time.Second) })
	select {
	case <-w.entered:
	case <-ctx.Done():
		t.Fatal("first frame did not enter writer")
	}
	j.mu.Lock()
	j.visible = ev.MaxQueueEvents + 1
	j.mu.Unlock()
	h.Hint()
	for settled := false; !settled; {
		select {
		case cursor := <-j.settled:
			settled = cursor == rows[ev.MaxQueueEvents].Cursor
		case <-ctx.Done():
			t.Fatal("exact queue checkpoint not reached")
		}
	}
	queued := 0
	for _, r := range rows[1 : ev.MaxQueueEvents+1] {
		queued += r.FrameSize()
	}
	if queued >= ev.MaxQueueBytes {
		t.Fatal("byte guard masks count boundary")
	}
	if d := h.Diagnostics(); d.QueuedBytes != uint64(queued) || d.Replayed != ev.MaxQueueEvents+1 || d.SlowDisconnects != 0 {
		t.Fatal("exact handler queue", d, queued)
	}
	j.mu.Lock()
	j.visible = len(rows)
	j.mu.Unlock()
	h.Hint()
	waitForHandler(t, done, time.Second)
	if len(w.frames) != 0 {
		t.Fatal("blocked frame completed after overflow")
	}
	select {
	case <-w.interrupted:
	default:
		t.Fatal("overflow failed to interrupt writer")
	}
	if d := h.Diagnostics(); d.SlowDisconnects != 1 || d.ActiveSubscribers != 0 || d.QueuedBytes != 0 {
		t.Fatal("overflow outcome or cleanup", d)
	}
	// No complete frame was observed, so the client retains the original cursor.
	credits := make(chan struct{}, 1)
	credits <- struct{}{}
	j.mu.Lock()
	j.credits = credits
	j.mu.Unlock()
	frames := make([][]byte, len(rows))
	for i, r := range rows {
		frames[i], err = eventFrame(r)
		if err != nil {
			t.Fatal(err)
		}
	}
	replayCtx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	sink := &acceptanceCreditWriter{acceptanceBenchmarkWriter: &acceptanceBenchmarkWriter{header: make(http.Header), want: frames, cancel: stop}, credits: credits}
	reconnect := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(replayCtx)
	reconnect.Header.Set("Last-Event-ID", start)
	NewHandler(h, fixed(cap)).ServeHTTP(sink, reconnect)
	if sink.failure != nil || sink.count != len(rows) {
		t.Fatal("reconnect silently lost committed frames", sink.count, sink.failure)
	}
	if err := h.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := h.Diagnostics(); d.ActiveSubscribers != 0 || d.QueuedBytes != 0 || d.UnfinishedShutdownTasks != 0 || d.SlowDisconnects != 1 {
		t.Fatal("reconnect ownership cleanup", d)
	}
}

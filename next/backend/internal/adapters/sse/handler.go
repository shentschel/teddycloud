// Package sse provides an internal HTTP adapter for an already-authorized
// event stream. Callers reconcile before connecting and treat every transport
// end as stale. Only a complete event frame supplies a reconnect cursor.
package sse

import (
	"context"
	"errors"
	"io"
	"net/http"

	"time"

	ev "github.com/shentschel/teddycloud/next/backend/internal/application/eventhub"
)

const heartbeatInterval = 15 * time.Second

// ScopeProvider resolves one trusted, exact grant. Header, query and path text
// are never credentials issued by this package.
type ScopeProvider func(*http.Request) (ev.ReadCapability, error)

type handler struct {
	hub   *ev.Service
	scope ScopeProvider
	idle  time.Duration
}

// NewHandler constructs the adapter without registering routes or listeners.
func NewHandler(hub *ev.Service, scope ScopeProvider) http.Handler {
	return &handler{hub: hub, scope: scope, idle: heartbeatInterval}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.scope == nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	capability, err := h.scope(r)
	if err == nil {
		err = capability.Authorize()
	}
	if err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method-not-allowed", http.StatusMethodNotAllowed)
		return
	}
	var cursor string
	header := r.Header.Values("Last-Event-ID")
	if len(header) > 1 {
		writeAdmissionError(w, ev.ErrInvalidCursor)
		return
	}
	if len(header) == 1 {
		cursor = header[0]
	}
	writer := http.NewResponseController(w)
	if !flushSupported(w) || writer.SetWriteDeadline(time.Time{}) != nil {
		writeAdmissionError(w, ev.ErrUnavailable)
		return
	}
	sub, release, err := h.hub.SubscribeWriter(r.Context(), capability, cursor)
	if err != nil {
		writeAdmissionError(w, err)
		return
	}
	defer release()

	if err = sub.Check(); err != nil {
		writeAdmissionError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	started := false
	if err = writeFrame(sub.Context(), writer, sub.Check, func() error {
		started = true
		w.WriteHeader(http.StatusOK)
		return writer.Flush()
	}); err != nil {
		if !started && r.Context().Err() == nil {
			if failure := sub.Check(); failure != nil {
				err = failure
			}
			writeAdmissionError(w, err)
		}
		return
	}
	for {
		record, nextErr := sub.NextFrame(r.Context(), h.idle)
		if nextErr != nil {
			sendReset(r.Context(), w, writer, nextErr)
			return
		}
		frame := []byte(heartbeat)
		if record.Type != "" {
			frame, err = eventFrame(record)
			if err != nil {
				sendReset(r.Context(), w, writer, err)
				return
			}
		}

		// Once any portion of a frame has been attempted, EOF is the only
		// safe signal on failure. A reset could complete a truncated event.
		started := false
		err = writeFrame(sub.Context(), writer, sub.Check, func() error {
			started = true
			err := flushFrame(w, writer, frame)
			if err == nil && record.Type != "" {
				ev.EvidenceFrom(r.Context()).Mark(ev.EvidenceWrite)
			}
			return err
		})
		if err != nil {
			if !started {
				if failure := sub.Check(); failure != nil {
					sendReset(r.Context(), w, writer, failure)
				}
			}
			return
		}
	}
}

func writeAdmissionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ev.ErrRevoked):
		http.Error(w, "forbidden", http.StatusForbidden)
	case errors.Is(err, ev.ErrInvalidCursor):
		http.Error(w, "invalid-cursor", http.StatusBadRequest)
	case errors.Is(err, ev.ErrReconcileRequired):
		http.Error(w, "reconcile-required", http.StatusConflict)
	default:
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}
}

func flushSupported(w http.ResponseWriter) bool {
	for range 16 {
		switch v := w.(type) {
		case interface{ FlushError() error }, http.Flusher:
			return true
		case interface{ Unwrap() http.ResponseWriter }:
			w = v.Unwrap()
		default:
			return false
		}
	}
	return false
}

func flushFrame(w http.ResponseWriter, writer *http.ResponseController, frame []byte) error {
	n, err := w.Write(frame)
	if err != nil {
		return err
	}
	if n != len(frame) {
		return io.ErrShortWrite
	}
	return writer.Flush()
}

func sendReset(ctx context.Context, w http.ResponseWriter, writer *http.ResponseController, failure error) {
	reason := "unavailable"
	switch {
	case errors.Is(failure, ev.ErrRevoked):
		reason = "revoked"
	case errors.Is(failure, ev.ErrStreamShutdown):
		reason = "shutdown"
	case errors.Is(failure, ev.ErrReconcileRequired):
		reason = "gap"
	case errors.Is(failure, ev.ErrCapacityExceeded):
		reason = "slow-consumer"
	}
	_ = writeFrame(ctx, writer, nil, func() error {
		return flushFrame(w, writer, resetFrame(reason))
	})
}

// The cancellation callback can tighten the deadline while Write or Flush
// blocks. It is joined before returning so it can never race a later frame
// or retain the response writer after ServeHTTP returns.
func writeFrame(ctx context.Context, writer *http.ResponseController, check func() error, write func() error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writer.SetWriteDeadline(time.Now().Add(ev.OperationTimeout)); err != nil {
		return err
	}
	e := ev.EvidenceFrom(ctx)
	e.Acquire(ev.EvidenceWriteScope)
	e.Acquire(ev.EvidenceWriteDeadline)
	defer e.Release(ev.EvidenceWriteScope)
	cancelled := make(chan struct{})
	e.Acquire(ev.EvidenceWriteHook)
	stop := context.AfterFunc(ctx, func() {
		defer close(cancelled)
		defer e.Release(ev.EvidenceWriteHook)
		_ = writer.SetWriteDeadline(time.Now())
	})
	defer func() {
		if !stop() {
			<-cancelled
		} else {
			e.Release(ev.EvidenceWriteHook)
		}
		// Release every successfully installed deadline, including failed writes,
		// rejected checks, cancellation and panic. Join the interrupt first so
		// it cannot reinstall a deadline after cleanup. Preserve the primary error.
		clearErr := writer.SetWriteDeadline(time.Time{})
		if clearErr == nil {
			e.Release(ev.EvidenceWriteDeadline)
		}
		if err == nil {
			err = clearErr
		}
	}()
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return write()
}

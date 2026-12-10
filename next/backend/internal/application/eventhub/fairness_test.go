package eventhub

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

type acceptanceTurn struct {
	key          string
	limit, count int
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
		j.turns = append(j.turns, acceptanceTurn{kind + box, limit, len(page.Records)})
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
		if turn.limit != MaxTurnEvents || turn.count > MaxTurnEvents {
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

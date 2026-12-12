package eventhub

import (
	"context"
	"sync"
	"time"
)

// Authority is trusted local composition, never a serialized credential.
type Authority struct {
	mu               sync.Mutex
	tenant, instance string
	generation, next uint64
	closed           bool
	watchers         map[*byte]func()
}
type ReadCapability struct {
	authority      *Authority
	generation, id uint64
	kind, box      string
	expires        time.Time
}
type ProducerCapability struct {
	authority  *Authority
	generation uint64
	owner      Owner
	box, epoch string
}

func NewAuthority(tenant, instance string) (*Authority, error) {
	if !ValidOpaqueID(tenant) || !ValidOpaqueID(instance) {
		return nil, ErrInvalidEvent
	}
	return &Authority{tenant: tenant, instance: instance, generation: 1}, nil
}
func (a *Authority) IssueRead(kind, box string, expires time.Time) (ReadCapability, error) {
	if a == nil {
		return ReadCapability{}, ErrRevoked
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.next == 1<<63-1 {
		return ReadCapability{}, ErrRevoked
	}
	if !(kind == "control" && box == "" || kind == "box" && ValidOpaqueID(box)) {
		return ReadCapability{}, ErrInvalidEvent
	}
	if !expires.IsZero() && !time.Now().Before(expires) {
		return ReadCapability{}, ErrRevoked
	}
	a.next++
	return ReadCapability{a, a.generation, a.next, kind, box, expires}, nil
}
func (a *Authority) IssueProducer(owner Owner, box, epoch string) (ProducerCapability, error) {
	if a == nil {
		return ProducerCapability{}, ErrRevoked
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return ProducerCapability{}, ErrRevoked
	}
	if !ValidOpaqueID(epoch) || !one(string(owner), string(TagRegistry), string(ContentStore), string(Catalog), string(Assignment), string(GatewayObservation), string(Lifecycle)) {
		return ProducerCapability{}, ErrUnauthorizedProducer
	}
	if box != "" && !ValidOpaqueID(box) || owner == GatewayObservation && box == "" || box != "" && owner != GatewayObservation && owner != Lifecycle {
		return ProducerCapability{}, ErrUnauthorizedProducer
	}
	return ProducerCapability{a, a.generation, owner, box, epoch}, nil
}
func (a *Authority) Revoke() {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.generation == 1<<63-1 {
		a.closed = true
	} else {
		a.generation++
	}
	callbacks := a.watchers
	a.watchers = nil
	a.mu.Unlock()
	for _, callback := range callbacks {
		callback()
	}
}
func (a *Authority) Close() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.closed = true
	callbacks := a.watchers
	a.watchers = nil
	a.mu.Unlock()
	for _, callback := range callbacks {
		callback()
	}
}
func (c ReadCapability) watch(ctx context.Context, callback func()) (func(), error) {
	a := c.authority
	if a == nil {
		return nil, ErrRevoked
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || c.generation != a.generation || !c.expires.IsZero() && !time.Now().Before(c.expires) {
		return nil, ErrRevoked
	}
	if a.watchers == nil {
		a.watchers = make(map[*byte]func())
	}
	key := new(byte)
	owner := callbackOwnerFrom(ctx)
	if !owner.acquire() {
		return nil, ErrStreamShutdown
	}
	e := EvidenceFrom(ctx)
	e.Acquire(EvidenceCapabilityHook)
	finish := func() {
		e.Release(EvidenceCapabilityHook)
		owner.release()
	}
	a.watchers[key] = func() { defer finish(); callback() }
	return func() {
		a.mu.Lock()
		if _, pending := a.watchers[key]; pending {
			finish()
		}
		delete(a.watchers, key)
		a.mu.Unlock()
	}, nil
}

// Bind gives a bounded operation a context canceled on grant expiry or revocation.
// The caller must release it, then use Authorize to distinguish revocation from
// cancellation inherited from the parent.
func (c ReadCapability) Bind(parent context.Context) (context.Context, context.CancelFunc, error) {
	if parent == nil {
		return nil, nil, ErrInvalidEvent
	}
	ctx, cancel := c.withExpiry(parent)
	unwatch, err := c.watch(ctx, cancel)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, func() {
		unwatch()
		cancel()
	}, nil
}

func (c ReadCapability) withExpiry(parent context.Context) (context.Context, context.CancelFunc) {
	if c.expires.IsZero() {
		ctx, cancel := context.WithCancel(parent)
		return ctx, EvidenceCancel(parent, EvidenceCapabilityContext, cancel)
	}
	ctx, cancel := context.WithDeadline(parent, c.expires)
	return ctx, EvidenceCancel(parent, EvidenceCapabilityExpiry, cancel)
}
func (c ReadCapability) Authorize() error {
	a := c.authority
	if a == nil {
		return ErrRevoked
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || c.generation != a.generation || !c.expires.IsZero() && !time.Now().Before(c.expires) {
		return ErrRevoked
	}
	return nil
}
func (c ReadCapability) Scope() (tenant, kind, box string, err error) {
	if err = c.Authorize(); err != nil {
		return
	}
	return c.authority.tenant, c.kind, c.box, nil
}
func (c ReadCapability) SameGrant(o ReadCapability) bool {
	return c.authority == o.authority && c.id == o.id && c.generation == o.generation
}
func (c ProducerCapability) Authorize(e Envelope) error {
	a := c.authority
	if a == nil {
		return ErrUnauthorizedProducer
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.generation != c.generation || e.Stream.TenantID != a.tenant || e.Source.InstanceID != a.instance || e.Source.Epoch != c.epoch || e.Source.Owner != c.owner {
		return ErrUnauthorizedProducer
	}
	if c.box == "" && e.Stream.Kind != "control" || c.box != "" && (e.Stream.Kind != "box" || e.Stream.BoxID == nil || *e.Stream.BoxID != c.box) {
		return ErrUnauthorizedProducer
	}
	if p, ok := e.Payload.(InvalidationPayload); ok && e.Type == CatalogInvalidated && p.Reason == "source-revocation" {
		return ErrUnsupported
	}
	return Validate(e)
}

// OwnsRead rejects capabilities from another owner even for equal tenant text.
func (a *Authority) OwnsRead(c ReadCapability) bool {
	return a != nil && c.authority == a && c.Authorize() == nil
}

// callbackOwner retains ownership across unregister/stop racing callback start.
// Sealing prevents late registration from racing Wait when its count is zero.
// It stores no callbacks and starts no waiter goroutine.
type callbackOwner struct {
	mu     sync.Mutex
	tasks  sync.WaitGroup
	sealed bool
}
type callbackOwnerKey struct{}

func callbackOwnerFrom(ctx context.Context) *callbackOwner {
	if ctx == nil {
		return nil
	}
	o, _ := ctx.Value(callbackOwnerKey{}).(*callbackOwner)
	return o
}
func (o *callbackOwner) acquire() bool {
	if o == nil {
		return true
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.sealed {
		return false
	}
	o.tasks.Add(1)
	return true
}
func (o *callbackOwner) release() {
	if o != nil {
		o.tasks.Done()
	}
}

// Only the dispatcher finalizer waits, outside h.mu and every callback.
// All writers and dispatch calls have ended before this admission seal.
func (o *callbackOwner) closeAndWait() {
	o.mu.Lock()
	o.sealed = true
	o.mu.Unlock()
	o.tasks.Wait()
}

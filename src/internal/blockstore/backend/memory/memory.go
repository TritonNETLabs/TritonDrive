package memory

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Provider is the name the driver registers under.
const Provider = "memory"

func init() {
	backend.Register(Provider, open)
}

// Op names a backend operation, for fault injection and call counting.
type Op string

const (
	OpPut    Op = "put"
	OpGet    Op = "get"
	OpDelete Op = "delete"
	OpStat   Op = "stat"
	OpList   Op = "list"
	OpUsage  Op = "usage"
)

// Backend is the mock provider. Construct it with New.
type Backend struct {
	name, domain string

	mu       sync.Mutex
	objects  map[backend.ObjectID]object
	used     int64
	capacity int64 // 0 = unlimited
	foreign  int64 // bytes used in the account by things other than us
	latency  time.Duration
	download *Link // nil: downloads take no time
	offline  bool
	now      func() time.Time

	failures      map[Op][]error
	putAfterStore int // next n Puts store the data and then report failure

	rateLimit  int
	rateWindow time.Duration
	requests   []time.Time

	calls        map[Op]int
	bytesRead    int64
	bytesWritten int64
}

type object struct {
	data    []byte
	modTime time.Time
}

// Option configures a Backend.
type Option func(*Backend)

// WithCapacity limits the bytes the account can hold; a Put that would exceed
// it fails with backend.ErrCapacity.
func WithCapacity(bytes int64) Option { return func(b *Backend) { b.capacity = bytes } }

// WithLatency delays every request, honouring context cancellation.
func WithLatency(d time.Duration) Option { return func(b *Backend) { b.latency = d } }

// WithRateLimit emulates a per-account request quota, like Google Drive's:
// at most n requests per sliding window, beyond which requests fail with
// backend.ErrThrottled.
func WithRateLimit(n int, window time.Duration) Option {
	return func(b *Backend) { b.rateLimit, b.rateWindow = n, window }
}

// WithDownload makes the bytes every Get returns travel over l, after the
// request's latency. Accounts given the same Link share its bandwidth, as
// accounts reached over one home connection do.
func WithDownload(l *Link) Option { return func(b *Backend) { b.download = l } }

// Link is a connection of limited bandwidth. Transfers queue on it, each
// taking its size over the rate, so concurrent ones share the rate between
// them.
type Link struct {
	mu   sync.Mutex
	rate float64   // bytes per second
	free time.Time // when the link is next idle
}

// NewLink returns a link carrying bytesPerSecond.
func NewLink(bytesPerSecond int64) *Link { return &Link{rate: float64(bytesPerSecond)} }

// carry returns once the link has carried n bytes, or ctx ends.
func (l *Link) carry(ctx context.Context, n int64) error {
	if l == nil || n <= 0 || l.rate <= 0 {
		return nil
	}
	l.mu.Lock()
	start := time.Now()
	if l.free.After(start) {
		start = l.free
	}
	l.free = start.Add(time.Duration(float64(n) / l.rate * float64(time.Second)))
	until := time.Until(l.free)
	l.mu.Unlock()
	timer := time.NewTimer(until)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// WithClock replaces time.Now, for deterministic ModTime and rate limiting.
func WithClock(now func() time.Time) Option { return func(b *Backend) { b.now = now } }

// New returns an empty mock provider account.
func New(name, domain string, opts ...Option) *Backend {
	b := &Backend{
		name:     name,
		domain:   domain,
		objects:  map[backend.ObjectID]object{},
		failures: map[Op][]error{},
		calls:    map[Op]int{},
		now:      time.Now,
	}
	for _, o := range opts {
		o(b)
	}
	return b
}

func open(_ context.Context, cfg backend.Config) (backend.Backend, error) {
	var opts []Option
	for key, val := range cfg.Settings {
		switch key {
		case "capacity":
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("setting capacity = %q: want a positive byte count", val)
			}
			opts = append(opts, WithCapacity(n))
		case "latency":
			d, err := time.ParseDuration(val)
			if err != nil || d < 0 {
				return nil, fmt.Errorf("setting latency = %q: want a duration such as 20ms", val)
			}
			opts = append(opts, WithLatency(d))
		case "download":
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("setting download = %q: want bytes per second", val)
			}
			opts = append(opts, WithDownload(NewLink(n)))
		case "rate_limit":
			n, window, err := parseRate(val)
			if err != nil {
				return nil, fmt.Errorf("setting rate_limit = %q: %w", val, err)
			}
			opts = append(opts, WithRateLimit(n, window))
		default:
			return nil, fmt.Errorf("unknown setting %q", key)
		}
	}
	return New(cfg.Name, cfg.Domain, opts...), nil
}

func parseRate(s string) (int, time.Duration, error) {
	count, window, ok := strings.Cut(s, "/")
	if !ok {
		return 0, 0, fmt.Errorf("want requests/window, such as 100/1s")
	}
	n, err := strconv.Atoi(count)
	if err != nil || n <= 0 {
		return 0, 0, fmt.Errorf("request count %q is not a positive integer", count)
	}
	d, err := time.ParseDuration(window)
	if err != nil || d <= 0 {
		return 0, 0, fmt.Errorf("window %q is not a positive duration", window)
	}
	return n, d, nil
}

// Name implements backend.Backend.
func (b *Backend) Name() string { return b.name }

// Domain implements backend.Backend.
func (b *Backend) Domain() string { return b.domain }

// begin runs the steps shared by every request: context check, latency, call
// counting and fault injection. On success it returns with b.mu held.
func (b *Backend) begin(ctx context.Context, op Op) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	latency := b.latency
	b.mu.Unlock()
	if latency > 0 {
		timer := time.NewTimer(latency)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}

	b.mu.Lock()
	b.calls[op]++
	if b.offline {
		b.mu.Unlock()
		return fmt.Errorf("%s %s: %w (offline)", b.name, op, backend.ErrUnavailable)
	}
	if b.rateLimit > 0 {
		now := b.now()
		cutoff := now.Add(-b.rateWindow)
		kept := b.requests[:0]
		for _, t := range b.requests {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		b.requests = kept
		if len(b.requests) >= b.rateLimit {
			b.mu.Unlock()
			return fmt.Errorf("%s %s: %w (%d requests per %s)", b.name, op, backend.ErrThrottled, b.rateLimit, b.rateWindow)
		}
		b.requests = append(b.requests, now)
	}
	if q := b.failures[op]; len(q) > 0 {
		err := q[0]
		b.failures[op] = q[1:]
		b.mu.Unlock()
		return fmt.Errorf("%s %s: injected: %w", b.name, op, err)
	}
	return nil
}

// Put implements backend.Backend.
func (b *Backend) Put(ctx context.Context, id backend.ObjectID, data []byte) error {
	if err := b.begin(ctx, OpPut); err != nil {
		return err
	}
	defer b.mu.Unlock()

	old := int64(len(b.objects[id].data))
	if b.capacity > 0 && b.foreign+b.used-old+int64(len(data)) > b.capacity {
		return fmt.Errorf("%s put %s: %w (%d of %d bytes used)", b.name, id, backend.ErrCapacity, b.used, b.capacity)
	}
	b.objects[id] = object{data: bytes.Clone(data), modTime: b.now()}
	b.used += int64(len(data)) - old
	b.bytesWritten += int64(len(data))

	if b.putAfterStore > 0 {
		b.putAfterStore--
		return fmt.Errorf("%s put %s: injected after store: %w", b.name, id, backend.ErrUnavailable)
	}
	return nil
}

// Get implements backend.Backend.
func (b *Backend) Get(ctx context.Context, id backend.ObjectID, offset, length int64) ([]byte, error) {
	if err := b.begin(ctx, OpGet); err != nil {
		return nil, err
	}
	data, err := b.getLocked(id, offset, length)
	link := b.download
	b.mu.Unlock()
	if err == nil {
		err = link.carry(ctx, int64(len(data)))
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (b *Backend) getLocked(id backend.ObjectID, offset, length int64) ([]byte, error) {
	obj, ok := b.objects[id]
	if !ok {
		return nil, fmt.Errorf("%s get %s: %w", b.name, id, backend.ErrNotFound)
	}
	size := int64(len(obj.data))
	end := size
	switch {
	case offset < 0 || offset > size:
		return nil, fmt.Errorf("%s get %s: %w: offset %d of %d", b.name, id, backend.ErrInvalidRange, offset, size)
	case length == -1:
	case length < 0 || length > size-offset:
		return nil, fmt.Errorf("%s get %s: %w: %d bytes at %d of %d", b.name, id, backend.ErrInvalidRange, length, offset, size)
	default:
		end = offset + length
	}
	b.bytesRead += end - offset
	return bytes.Clone(obj.data[offset:end]), nil
}

// Delete implements backend.Backend.
func (b *Backend) Delete(ctx context.Context, id backend.ObjectID) error {
	if err := b.begin(ctx, OpDelete); err != nil {
		return err
	}
	defer b.mu.Unlock()
	b.removeLocked(id)
	return nil
}

// Stat implements backend.Backend.
func (b *Backend) Stat(ctx context.Context, id backend.ObjectID) (backend.ObjectInfo, error) {
	if err := b.begin(ctx, OpStat); err != nil {
		return backend.ObjectInfo{}, err
	}
	defer b.mu.Unlock()
	obj, ok := b.objects[id]
	if !ok {
		return backend.ObjectInfo{}, fmt.Errorf("%s stat %s: %w", b.name, id, backend.ErrNotFound)
	}
	return backend.ObjectInfo{ID: id, Size: int64(len(obj.data)), ModTime: obj.modTime}, nil
}

// List implements backend.Backend. It snapshots the listing first, so fn may
// call back into the backend.
func (b *Backend) List(ctx context.Context, prefix string, fn func(backend.ObjectInfo) error) error {
	if err := b.begin(ctx, OpList); err != nil {
		return err
	}
	infos := make([]backend.ObjectInfo, 0, len(b.objects))
	for id, obj := range b.objects {
		if strings.HasPrefix(string(id), prefix) {
			infos = append(infos, backend.ObjectInfo{ID: id, Size: int64(len(obj.data)), ModTime: obj.modTime})
		}
	}
	b.mu.Unlock()

	sort.Slice(infos, func(i, j int) bool { return infos[i].ID < infos[j].ID })
	for _, info := range infos {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(info); err != nil {
			return err
		}
	}
	return nil
}

// Usage implements backend.UsageReporter: Total is the capacity set with
// WithCapacity (0 when unlimited), Used counts every object plus any foreign
// usage set with SetForeignUsage.
func (b *Backend) Usage(ctx context.Context) (backend.Usage, error) {
	if err := b.begin(ctx, OpUsage); err != nil {
		return backend.Usage{}, err
	}
	defer b.mu.Unlock()
	return backend.Usage{Total: b.capacity, Used: b.used + b.foreign}, nil
}

func (b *Backend) removeLocked(id backend.ObjectID) bool {
	obj, ok := b.objects[id]
	if ok {
		b.used -= int64(len(obj.data))
		delete(b.objects, id)
	}
	return ok
}

// ---- Fault injection -------------------------------------------------------

// SetOffline makes every request fail with backend.ErrUnavailable, as if the
// provider were unreachable, until called again with false. Stored objects
// survive.
func (b *Backend) SetOffline(offline bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.offline = offline
}

// FailNext makes the next n calls of op fail with err, which defaults to
// backend.ErrUnavailable when nil.
func (b *Backend) FailNext(op Op, n int, err error) {
	if err == nil {
		err = backend.ErrUnavailable
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := 0; i < n; i++ {
		b.failures[op] = append(b.failures[op], err)
	}
}

// FailPutAfterStore makes the next n Puts store their data and then report
// backend.ErrUnavailable: the ambiguous failure a timeout after a successful
// upload produces.
func (b *Backend) FailPutAfterStore(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.putAfterStore += n
}

// SetCapacity changes the account's capacity; 0 means unlimited.
func (b *Backend) SetCapacity(bytes int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.capacity = bytes
}

// SetForeignUsage simulates space taken in the account by files that are not
// TritonDrive's, such as a person's own documents in their Google Drive.
func (b *Backend) SetForeignUsage(bytes int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.foreign = bytes
}

// SetDownload changes the link reads travel over; nil makes them instant.
func (b *Backend) SetDownload(l *Link) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.download = l
}

// SetLatency changes the per-request delay.
func (b *Backend) SetLatency(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.latency = d
}

// Corrupt flips one byte in the middle of a stored object, as silent bit rot
// at the provider would. It reports whether the object existed.
func (b *Backend) Corrupt(id backend.ObjectID) bool {
	return b.Tamper(id, func(data []byte) []byte {
		data[len(data)/2] ^= 0x5a
		return data
	})
}

// Tamper replaces a stored object's bytes with fn(bytes) without updating
// anything a client could notice except the content. It reports whether the
// object existed.
func (b *Backend) Tamper(id backend.ObjectID, fn func([]byte) []byte) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	obj, ok := b.objects[id]
	if !ok {
		return false
	}
	data := fn(bytes.Clone(obj.data))
	b.used += int64(len(data)) - int64(len(obj.data))
	obj.data = data
	b.objects[id] = obj
	return true
}

// Remove deletes an object behind the client's back, as a provider losing it
// would. It reports whether the object existed.
func (b *Backend) Remove(id backend.ObjectID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.removeLocked(id)
}

// Wipe deletes every object: the account was suspended, emptied or lost.
func (b *Backend) Wipe() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects = map[backend.ObjectID]object{}
	b.used = 0
}

// ---- Inspection ------------------------------------------------------------

// Has reports whether id is stored.
func (b *Backend) Has(id backend.ObjectID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.objects[id]
	return ok
}

// Data returns a copy of a stored object's bytes.
func (b *Backend) Data(id backend.ObjectID) ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	obj, ok := b.objects[id]
	return bytes.Clone(obj.data), ok
}

// Objects lists the stored object ids, sorted.
func (b *Backend) Objects() []backend.ObjectID {
	b.mu.Lock()
	defer b.mu.Unlock()
	ids := make([]backend.ObjectID, 0, len(b.objects))
	for id := range b.objects {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// Len reports how many objects are stored.
func (b *Backend) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.objects)
}

// UsedBytes reports the bytes stored.
func (b *Backend) UsedBytes() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// Calls reports how many requests of op were attempted, including failed ones.
func (b *Backend) Calls(op Op) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[op]
}

// BytesRead reports the payload bytes returned by successful Gets.
func (b *Backend) BytesRead() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bytesRead
}

// BytesWritten reports the payload bytes accepted by successful Puts.
func (b *Backend) BytesWritten() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bytesWritten
}

// ResetStats zeroes the call and byte counters.
func (b *Backend) ResetStats() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = map[Op]int{}
	b.bytesRead, b.bytesWritten = 0, 0
}

var (
	_ backend.Backend       = (*Backend)(nil)
	_ backend.UsageReporter = (*Backend)(nil)
)

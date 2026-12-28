package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
)

var (
	ErrClosed       = errors.New("store closed")
	ErrKeyNotFound  = errors.New("key not found")
	ErrKindRequired = errors.New("kind required")

	// ErrNameTooLong means a write named a kind longer than MaxKindLen or a
	// key longer than MaxKeyLen. Nothing was written.
	ErrNameTooLong = errors.New("name too long")

	// ErrWatchOverflow terminates a watch whose consumer fell too far behind.
	// It is delivered as the Err field of a final EventTypeError event, after
	// which the channel is closed. The consumer's view of the store is
	// incomplete at that point and must be rebuilt with a fresh watch that
	// uses WithInitialReplay into an empty map. See the Watcher contract below.
	ErrWatchOverflow = errors.New("watch overflow: consumer fell behind, re-list required")

	// ErrDecode terminates a watch when a stored value cannot be decoded. The
	// events queued ahead of the bad one are delivered first. The consumer's
	// view is incomplete and must be rebuilt by re-listing and re-watching.
	ErrDecode = errors.New("watch decode: stored value could not be decoded, re-list required")

	// ErrTxDone means a Tx was used after its Update returned.
	ErrTxDone = errors.New("transaction finished")

	// ErrPageLimit means a page was requested with a limit below 1.
	ErrPageLimit = errors.New("page limit must be positive")
)

// Limits on names, in bytes. Every backend applies them. PostgreSQL sets the
// bound: an index entry, which holds the kind and the key together, cannot
// exceed about 2700 bytes.
//
// To be accepted by every backend, a name must also be valid UTF-8 without NUL
// bytes. gomap and sqlite take any bytes, postgres takes neither of those, and
// remote does not take invalid UTF-8.
const (
	MaxKindLen = 1024
	MaxKeyLen  = 1024
)

// CheckName returns an error matching ErrNameTooLong if kind or key is over its
// limit. Backends call it from Set and SetMany. Reads, SetFn, and Delete do
// not, so an entry stored before the limits existed stays usable and removable.
func CheckName(kind, key string) error {
	if len(kind) > MaxKindLen {
		return nameTooLong("kind", kind, MaxKindLen)
	}
	if len(key) > MaxKeyLen {
		return nameTooLong("key", key, MaxKeyLen)
	}
	return nil
}

func nameTooLong(what, name string, limit int) error {
	// Enough of the name to find it in a batch, without repeating all of it.
	return fmt.Errorf("%w: %s %.32q... is %d bytes, max %d", ErrNameTooLong, what, name, len(name), limit)
}

// Reader provides read-only access to the store.
type Reader[T any] interface {
	Get(ctx context.Context, kind, key string) (val T, ok bool, err error)
	// List returns the entries of kind that pass every filter. A filter must
	// not call back into the store: List may hold a lock or a database
	// connection while filters run, so a nested call can deadlock. On gomap,
	// a nested write always does.
	List(ctx context.Context, kind string, filter ...FilterFunc[T]) (map[string]T, error)
	Count(ctx context.Context, kind string) (int, error)
	// Keys returns the keys of kind. The order is unspecified: it can differ
	// between calls and between backends. Sort the result for a stable order.
	Keys(ctx context.Context, kind string) ([]string, error)
	// Values returns the entries of kind. The order is unspecified, as for Keys.
	Values(ctx context.Context, kind string) ([]KeyValue[T], error)
	GetAll(ctx context.Context) (map[string]map[string]T, error)
}

// SetResult reports what a write actually did. A bare "created" boolean could
// not distinguish an update from a write that changed nothing, which is
// information every backend computes and used to discard.
type SetResult uint8

const (
	// SetUnchanged means the value compared equal to what was already stored:
	// nothing was written and no event was emitted.
	SetUnchanged SetResult = iota
	// SetCreated means the key did not exist and now does.
	SetCreated
	// SetUpdated means the key existed and its value changed.
	SetUpdated
)

func (r SetResult) String() string {
	switch r {
	case SetCreated:
		return "created"
	case SetUpdated:
		return "updated"
	case SetUnchanged:
		return "unchanged"
	}
	return "unknown"
}

// Writer provides write access to the store.
type Writer[T any] interface {
	// Set stores value at kind/key. A kind or key over MaxKindLen or MaxKeyLen
	// is rejected with ErrNameTooLong, even if it is already stored.
	Set(ctx context.Context, kind, key string, value T) (SetResult, error)
	// SetFn atomically applies fn to the value stored at kind/key. It reports
	// whether the stored value actually changed: false means either fn returned
	// a value equal to the previous one, or an error occurred.
	//
	// fn must leave v and every value reachable from it unchanged. Copy nested
	// slices, maps, and pointers before editing them. A struct assignment copies
	// a slice header and still shares the backing array; use slices.Clone or an
	// equivalent deep copy for the data fn will change. On gomap, v is the
	// stored value itself, so an in-place edit mutates the store even when fn
	// returns an error or validation rejects the result.
	//
	// If ctx has ended by the time fn returns, nothing is written and SetFn
	// returns an error matching ctx.Err().
	//
	// fn runs while the store's write lock is held. It must not call back into
	// the store; doing so deadlocks.
	SetFn(ctx context.Context, kind, key string, fn func(v T) (T, error)) (changed bool, err error)

	// SetMany writes several values to one kind. It merges: keys already present
	// in the kind but absent from values are left alone, and no delete events
	// are emitted for them. Keys whose value compares equal to what is already
	// stored are skipped, exactly as a single Set would skip them, so a
	// re-import of unchanged data emits nothing.
	//
	// Events are emitted in key order, so the stream is deterministic.
	//
	// The names are checked as in Set. One that is too long rejects the batch.
	SetMany(ctx context.Context, kind string, values map[string]T) error
	Delete(ctx context.Context, kind, key string) (existed bool, prev T, err error)
}

// Watcher provides the ability to watch for changes.
//
// Every implementation guarantees:
//
//  1. Ordering — events for a given kind are delivered in the order the writes
//     were applied. A consumer that applies events in receive order converges on
//     the same state the store holds.
//
//  2. Replay precedes live — with WithInitialReplay, every replayed event is
//     delivered before every event for a write that happened after the call to
//     Watch. The snapshot is taken atomically with the subscription.
//
//  3. No silent gaps — BufferSize is how many live events may be accepted and
//     not yet sent to the consumer. One more ends the watch rather than
//     letting it fall further behind: a final event with EventType
//     EventTypeError and Err ErrWatchOverflow is delivered, then the channel
//     is closed. The delivery channel holds one event past that count, and the
//     initial replay does not count at all. Live events that arrive during
//     replay do count: they are admitted as they arrive, and one past
//     BufferSize ends the watch with ErrWatchOverflow after the snapshot has
//     been delivered. Event type filters never suppress the terminal event.
//     WithCoalescing replaces overflow with merging.
//
//  4. Exactly-once close — the channel is closed exactly once, when ctx is
//     cancelled, when the watch overflows, or when the store is closed. The
//     consumer can therefore range over it safely.
//
//     The endings are distinguishable. Cancellation leaves ctx.Err() set and
//     sends no event. Overflow sends a final EventTypeError carrying
//     ErrWatchOverflow. A stored value that cannot be decoded sends
//     ErrDecode, after the events queued ahead of it. Store closure does not
//     cancel ctx; a consumer that is waiting receives a final EventTypeError
//     carrying ErrClosed. A consumer that has not read an already-buffered
//     event may observe only the close, because delivering ErrClosed must not
//     block Close.
//
// The watch lives until ctx is cancelled or the store is closed; cancelling
// ctx is the only way for a caller to unsubscribe.
type Watcher[T any] interface {
	Watch(ctx context.Context, kind string, opts ...WatchOption[T]) (<-chan *Event[T], error)
}

// ReadWriter combines Reader and Writer interfaces.
type ReadWriter[T any] interface {
	Reader[T]
	Writer[T]
}

// Store is the full interface combining all capabilities.
type Store[T any] interface {
	Reader[T]
	Writer[T]
	Watcher[T]
	// Close shuts the store down and is idempotent. An operation that has
	// already started runs to completion; one that starts afterwards returns
	// ErrClosed. Close does not cancel watcher contexts.
	Close() error
}

// Dumper is an optional debugging capability. It is deliberately not part of
// Store: it is not something callers build on, it can move an unbounded amount
// of data, and forcing it into the core interface obliged every implementation
// to provide one with no way to report failure.
//
//	if d, ok := s.(store.Dumper); ok {
//	    _ = d.Dump(ctx, os.Stdout)
//	}
type Dumper interface {
	Dump(ctx context.Context, w io.Writer) error
}

// PageCursor is a position in a GetAll page. The next page starts after it.
type PageCursor struct {
	Kind string
	Key  string
}

// KindValue is one entry of a GetAll page, in (kind, key) order.
type KindValue[T any] struct {
	Kind  string
	Key   string
	Value T
}

// Pager reads a store in ascending key order, a page at a time. It is
// optional, like Dumper: Store does not include it. A backend that does not
// implement it still serves List, Keys, and GetAll.
//
// after is nil to start at the first key. A non-nil after, including a
// pointer to the empty string, returns entries strictly greater than that
// key. limit is the most entries to return and must be positive; fewer means
// this is the last page. ListPage and KeysPage order by key. GetAllPage
// orders by kind, then key. Comparison is bytewise, the same order Go uses
// for strings.
//
// The pages of one walk are separate calls, so a bulk write can land between
// them. List, Keys, and GetAll stay the single-call reads.
type Pager[T any] interface {
	ListPage(ctx context.Context, kind string, after *string, limit int) ([]KeyValue[T], error)
	KeysPage(ctx context.Context, kind string, after *string, limit int) ([]string, error)
	GetAllPage(ctx context.Context, after *PageCursor, limit int) ([]KindValue[T], error)
}

type KeyValue[T any] struct {
	Key   string
	Value T
}

// Updater runs several reads and writes, on any keys and kinds, as one step.
// It is optional, like Pager: Store does not include it.
type Updater[T any] interface {
	// Update calls fn once and commits what it wrote. If fn returns an error or
	// panics, nothing is written, no event is sent, and the error is returned as
	// is. ctx is also checked before the commit.
	//
	// No other write runs between fn's reads and the commit, and readers see
	// all of the writes or none. Other writers wait while fn runs, so keep it
	// short. fn must use only tx: calling the store itself can deadlock.
	//
	// Watchers get one event per key that changed overall, after the commit, in
	// the order the keys were first written. A key that ends as it started
	// sends nothing. A large Update can overflow a watcher, as SetMany can.
	Update(ctx context.Context, fn func(tx Tx[T]) error) error
}

// Tx is the store as seen inside Update, including the writes made so far.
// Its methods follow the same rules as those of Store: names, validation,
// CompareFn, and leaving returned values unmodified. An error from Set leaves
// the key as it was; return it from fn to abandon the Update.
//
// Set can replace a stored value that no longer decodes, unless a CompareFn has
// to see it. The other methods fail on such a value, and List keeps failing
// until the replacement is committed.
//
// A Tx is not safe for concurrent use. After Update returns, every method
// fails with ErrTxDone.
type Tx[T any] interface {
	Get(kind, key string) (val T, ok bool, err error)
	List(kind string, filter ...FilterFunc[T]) (map[string]T, error)
	Set(kind, key string, value T) (SetResult, error)
	Delete(kind, key string) (existed bool, prev T, err error)
}

// FilterFunc decides whether List keeps one entry. It must not call back into
// the store: List may hold a lock or a database connection while filters run,
// so a nested call can deadlock. On gomap, a nested write always does.
type FilterFunc[T any] func(key string, val T) bool

// Event is read-only. Subscribers of the same write share one event, so
// changing Name, EventType, Replay, or Object is visible to the others.
type Event[T any] struct {
	Kind      string
	Name      string
	EventType EventType
	// Object is the value the writer passed in for the gomap and sqlite
	// backends. If T contains a slice, map, or pointer, it aliases that data
	// and must not be mutated. postgres delivers the value decoded from
	// storage instead. For a delete, Object is the previous value. For
	// EventTypeError it is the zero value.
	Object T
	// Err is set only on EventTypeError, the terminal event of a watch.
	Err error
	// Replay is true for the create events of the initial replay requested
	// with WithInitialReplay, and false for every event of a live write.
	Replay bool
}

type EventType string

const (
	EventTypeCreate EventType = "create"
	EventTypeUpdate EventType = "update"
	EventTypeDelete EventType = "delete"
	// EventTypeError is the terminal event of a watch. It carries the reason in
	// Event.Err and is followed by the channel closing. It is never filtered out
	// by WithEventTypes, because a consumer that filtered it away could not
	// learn that its view had become incomplete.
	EventTypeError EventType = "error"
)

// Watch options
type WatchOption[T any] func(*WatchCfg[T])

// DefaultWatchBufferSize is how many live events a watcher may have accepted
// but not yet sent before the watch overflows. The initial replay does not
// count against it. Live events that arrive during replay do count.
const DefaultWatchBufferSize = 128

type WatchCfg[T any] struct {
	// send current keys as create events immediately
	Initial bool
	// only send events of the specified types
	EventTypes map[EventType]struct{}
	// how many live events may be outstanding before ErrWatchOverflow.
	// 0 means DefaultWatchBufferSize. The initial replay does not count.
	// Live events that arrive during replay do count.
	BufferSize int
	// merge waiting events per key instead of ending with ErrWatchOverflow
	Coalesce bool
}

func WithInitialReplay[T any]() WatchOption[T] {
	return func(w *WatchCfg[T]) {
		w.Initial = true
	}
}

// WithEventTypes limits the watch, including its initial replay, to the given
// types. Without the option every type is delivered. With no arguments no data
// event is, only the terminal EventTypeError, which is never filtered.
func WithEventTypes[T any](eventTypes ...EventType) WatchOption[T] {
	return func(w *WatchCfg[T]) {
		if w.EventTypes == nil {
			w.EventTypes = make(map[EventType]struct{})
		}
		for _, eventType := range eventTypes {
			w.EventTypes[eventType] = struct{}{}
		}
	}
}

func WithBufferSize[T any](size int) WatchOption[T] {
	return func(w *WatchCfg[T]) {
		w.BufferSize = size
	}
}

// WithCoalescing keeps a watch alive when its consumer falls behind. Once more
// than BufferSize events wait, events for the same key are merged into one that
// carries the latest value, until the consumer has caught up. The watch then
// never ends with ErrWatchOverflow, and at most one event waits per key. That
// includes keys already deleted, so a consumer that never reads costs memory
// for every key changed since.
//
// Applying the events in the order received still gives the state the store
// holds. What is lost is intermediate values and, while events are being
// merged, the order between keys. Do not use it where every change matters,
// such as an audit log.
//
// Handle create and update alike, and ignore a delete for an unknown key: a key
// deleted and created again arrives as an update, or as a create if
// WithEventTypes leaves updates out, and a key created and deleted while the
// consumer was behind arrives as only a delete.
//
// A remote watch needs a server that supports it too. An older server ignores
// the option, and its watch can still overflow if the connection is slow.
func WithCoalescing[T any]() WatchOption[T] {
	return func(w *WatchCfg[T]) {
		w.Coalesce = true
	}
}

type StoreOptions[T any] struct {
	CompareFn   CompareFunc[T]
	ValidateFns map[string]ValidateFunc[T]
}

// ValidateFunc rejects a value before it is written. It runs during the write,
// so it must not call back into the store.
type ValidateFunc[T any] func(v T) error

// CompareFunc reports whether a write is unchanged. It runs during the write,
// so it must not call back into the store.
type CompareFunc[T any] func(prev, new T) bool

// DefaultCompareFunc is reflect.DeepEqual. Do not use it for protocol buffer
// messages: it reads internal fields that encoding a message changes, so equal
// messages can differ, and comparing one while it is being encoded is a data
// race. Set CompareFn to codec.ProtoEqual for them.
func DefaultCompareFunc[T any](prev, new T) bool {
	return reflect.DeepEqual(prev, new)
}

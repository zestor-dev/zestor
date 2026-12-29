// Package storetest is the conformance suite for store.Store implementations.
//
// It is exported rather than internal so that out-of-tree backends can prove
// themselves against the same contract. A backend supplies a constructor and
// declares which optional capabilities it supports; everything it does not opt
// out of is mandatory.
//
//	func TestConformance(t *testing.T) {
//	    storetest.Run(t, storetest.Config{
//	        New: func(t *testing.T) store.Store[storetest.Value] { ... },
//	        NewWithOptions: ...,   // omit to skip validation / compare cases
//	        NewShared: ...,        // two handles on one database; omit for in-process
//	    })
//	}
//
// A backend that implements store.Dumper, store.Pager, or store.Updater is
// exercised for it too; one that does not simply skips those cases.
package storetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
)

// ErrInvalid is the error the validation case's validator returns. A backend
// that carries errors over a network has to map it back, so that errors.Is
// still finds it on the caller's side.
var ErrInvalid = errors.New("storetest: invalid value")

// Value is the element type every backend is exercised with. The struct tags
// keep it usable with the JSON and YAML codecs.
type Value struct {
	Name string `json:"name" yaml:"name"`
	N    int    `json:"n" yaml:"n"`
}

// Config describes the backend under test.
type Config struct {
	// New returns a fresh, empty store. The suite closes it.
	New func(t *testing.T) store.Store[Value]

	// NewWithOptions returns a fresh, empty store honouring opts. Leave nil if
	// the backend does not support StoreOptions; the validation and compare
	// cases are then skipped, and the skip is visible in the test output.
	NewWithOptions func(t *testing.T, opts store.StoreOptions[Value]) store.Store[Value]

	// NewShared returns two stores that read and write the same data. The
	// consistency cases write through both and watch through the second, so a
	// committed write that one of them never delivers fails the test. Leave
	// nil when a second handle cannot see the first's watch events; both
	// roles then use New.
	NewShared func(t *testing.T) (write, read store.Store[Value])

	// EventDelay bounds how long an event may take to reach a watcher. Backends
	// that publish through a database round-trip need a generous value.
	// Defaults to 2s.
	EventDelay time.Duration

	// SettleDelay is how long the suite waits before concluding that no event
	// arrived. Defaults to EventDelay.
	SettleDelay time.Duration
}

func (c Config) eventDelay() time.Duration {
	if c.EventDelay > 0 {
		return c.EventDelay
	}
	return 2 * time.Second
}

func (c Config) settleDelay() time.Duration {
	if c.SettleDelay > 0 {
		return c.SettleDelay
	}
	return c.eventDelay()
}

// Run executes the full conformance suite.
func Run(t *testing.T, cfg Config) {
	t.Helper()
	if cfg.New == nil {
		t.Fatal("storetest: Config.New is required")
	}

	cases := []struct {
		name string
		fn   func(*testing.T, Config)
	}{
		// --- read / write semantics -------------------------------------
		{"GetMissingKey", testGetMissingKey},
		{"SetCreatesThenUpdates", testSetCreatesThenUpdates},
		{"SetNoOpIsNotAChange", testSetNoOpIsNotAChange},
		{"DeleteReturnsPrevious", testDeleteReturnsPrevious},
		{"DeleteMissingKey", testDeleteMissingKey},
		{"SetFnMissingKey", testSetFnMissingKey},
		{"SetFnReportsChanged", testSetFnReportsChanged},
		{"SetFnPropagatesError", testSetFnPropagatesError},
		{"SetFnCancelledInside", testSetFnCancelledInside},
		{"SetManyMergesIntoExisting", testSetManyMergesIntoExisting},
		{"SetManySuppressesNoOps", testSetManySuppressesNoOps},
		{"ListAppliesFilters", testListAppliesFilters},
		{"ReadersAgree", testReadersAgree},
		{"KindsAreIsolated", testKindsAreIsolated},
		{"WritesRequireKind", testWritesRequireKind},
		{"WritesRejectLongNames", testWritesRejectLongNames},
		{"EmptyKindIsGoneAfterDelete", testEmptyKindIsGoneAfterDelete},

		// --- context (C2) -----------------------------------------------
		{"CancelledContextIsRejected", testCancelledContextIsRejected},

		// --- watch contract (C1, W1) ------------------------------------
		{"WatchRequiresKind", testWatchRequiresKind},
		{"WatchDeliversAllEventTypes", testWatchDeliversAllEventTypes},
		{"WatchFiltersEventTypes", testWatchFiltersEventTypes},
		{"WatchEmptyTypeFilterMatchesNothing", testWatchEmptyTypeFilterMatchesNothing},
		{"WatchInitialReplay", testWatchInitialReplay},
		{"WatchReplayLargerThanBuffer", testWatchReplayLargerThanBuffer},
		{"WatchReplayLiveWithinBuffer", testWatchReplayLiveWithinBuffer},
		{"WatchReplayLiveBurstOverflows", testWatchReplayLiveBurstOverflows},
		{"WatchHugeBufferKeepsLiveEventsDuringReplay", testWatchHugeBufferKeepsLiveEventsDuringReplay},
		{"WatchReplayPrecedesLive", testWatchReplayPrecedesLive},
		{"WatchPreservesWriteOrder", testWatchPreservesWriteOrder},
		{"WatchOverflowIsSignalled", testWatchOverflowIsSignalled},
		{"WatchKeepingUpDoesNotOverflow", testWatchKeepingUpDoesNotOverflow},
		{"WatchOverflowBypassesTypeFilter", testWatchOverflowBypassesTypeFilter},
		{"WatchContextCancelClosesChannel", testWatchContextCancelClosesChannel},
		{"WatchMultipleWatchersAreIndependent", testWatchMultipleWatchersAreIndependent},

		// --- consistency under concurrency -------------------------------
		{"ConcurrentIncrementsHaveNoGaps", testConcurrentIncrementsHaveNoGaps},
		{"ConcurrentWritesMatchTheWatch", testConcurrentWritesMatchTheWatch},
		{"SetManyIsAtomicToReaders", testSetManyIsAtomicToReaders},

		// --- lifecycle ---------------------------------------------------
		{"CloseClosesWatchers", testCloseClosesWatchers},
		{"CloseRejectsOperations", testCloseRejectsOperations},
		{"CloseIsIdempotent", testCloseIsIdempotent},
		{"CloseWaitsForWrite", testCloseWaitsForWrite},
		{"CloseDeliversErrClosed", testCloseDeliversErrClosed},
		{"CloseRacesWithOperations", testCloseRacesWithOperations},

		// --- optional Dumper and Pager ----------------------------------
		{"DumperWritesEveryKey", testDumperWritesEveryKey},
		{"PagesWalkInOrder", testPagesWalkInOrder},

		// --- optional Updater --------------------------------------------
		{"UpdateIsAtomic", testUpdateIsAtomic},
		{"UpdateNetEvents", testUpdateNetEvents},
		{"UpdateSerializes", testUpdateSerializes},
		{"UpdateRejects", testUpdateRejects},
		{"UpdateListSeesOwnWrites", testUpdateListSeesOwnWrites},
		{"UpdateIsAtomicToReaders", testUpdateIsAtomicToReaders},
		{"UpdateHonoursOptions", testUpdateHonoursOptions},

		// --- optional capabilities ---------------------------------------
		{"ValidationRejectsWrites", testValidationRejectsWrites},
		{"CompareFnSuppressesUpdates", testCompareFnSuppressesUpdates},
		{"CompareFnForcesUpdates", testCompareFnForcesUpdates},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.fn(t, cfg) })
	}
}

// -----------------------------------------------------------------------------
// helpers
// -----------------------------------------------------------------------------

func newStore(t *testing.T, cfg Config) store.Store[Value] {
	t.Helper()
	s := cfg.New(t)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// watchCtx starts a watch whose lifetime is bound to the test.
func watchCtx(t *testing.T, cfg Config, s store.Store[Value], kind string, opts ...store.WatchOption[Value]) <-chan *store.Event[Value] {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := s.Watch(ctx, kind, opts...)
	if err != nil {
		t.Fatalf("Watch(%q): %v", kind, err)
	}
	return ch
}

// recv waits up to EventDelay for one event.
func recv(t *testing.T, cfg Config, ch <-chan *store.Event[Value]) *store.Event[Value] {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("watch channel closed while an event was expected")
		}
		return ev
	case <-time.After(cfg.eventDelay()):
		t.Fatalf("timed out after %v waiting for an event", cfg.eventDelay())
		return nil
	}
}

// recvN collects n events, failing if they do not all arrive.
func recvN(t *testing.T, cfg Config, ch <-chan *store.Event[Value], n int) []*store.Event[Value] {
	t.Helper()
	out := make([]*store.Event[Value], 0, n)
	for range n {
		out = append(out, recv(t, cfg, ch))
	}
	return out
}

// expectNoEvent fails if anything arrives within SettleDelay.
func expectNoEvent(t *testing.T, cfg Config, ch <-chan *store.Event[Value]) {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("watch channel closed while no event was expected")
		}
		t.Fatalf("unexpected event %s %s/%s", ev.EventType, ev.Kind, ev.Name)
	case <-time.After(cfg.settleDelay()):
	}
}

// drainUntilClosed reads every remaining event, failing if the channel does not
// close within EventDelay.
func drainUntilClosed(t *testing.T, cfg Config, ch <-chan *store.Event[Value]) []*store.Event[Value] {
	t.Helper()
	var out []*store.Event[Value]
	deadline := time.After(cfg.eventDelay())
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-deadline:
			t.Fatalf("watch channel was not closed within %v (got %d events)", cfg.eventDelay(), len(out))
			return out
		}
	}
}

func mustSet(t *testing.T, s store.Store[Value], kind, key string, v Value) {
	t.Helper()
	if _, err := s.Set(context.Background(), kind, key, v); err != nil {
		t.Fatalf("Set(%q,%q): %v", kind, key, err)
	}
}

// -----------------------------------------------------------------------------
// read / write semantics
// -----------------------------------------------------------------------------

func testGetMissingKey(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	v, ok, err := s.Get(context.Background(), "k", "nope")
	if err != nil {
		t.Fatalf("Get on a missing key must not error, got %v", err)
	}
	if ok {
		t.Errorf("Get reported ok=true for a missing key (value %+v)", v)
	}
}

func testSetCreatesThenUpdates(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()

	res, err := s.Set(ctx, "k", "a", Value{Name: "a", N: 1})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if res != store.SetCreated {
		t.Errorf("first Set reported %v, want created", res)
	}

	res, err = s.Set(ctx, "k", "a", Value{Name: "a", N: 2})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if res != store.SetUpdated {
		t.Errorf("Set of a new value reported %v, want updated", res)
	}

	res, err = s.Set(ctx, "k", "a", Value{Name: "a", N: 2})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if res != store.SetUnchanged {
		t.Errorf("Set of an identical value reported %v, want unchanged", res)
	}

	got, ok, err := s.Get(ctx, "k", "a")
	if err != nil || !ok {
		t.Fatalf("Get: err=%v ok=%v", err, ok)
	}
	if got.N != 2 {
		t.Errorf("Get returned N=%d, want 2", got.N)
	}
}

func testSetNoOpIsNotAChange(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	v := Value{Name: "a", N: 1}
	mustSet(t, s, "k", "a", v)

	ch := watchCtx(t, cfg, s, "k")
	res, err := s.Set(context.Background(), "k", "a", v)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if res != store.SetUnchanged {
		t.Errorf("Set of an identical value reported %v, want unchanged", res)
	}
	expectNoEvent(t, cfg, ch)
}

func testDeleteReturnsPrevious(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	mustSet(t, s, "k", "a", Value{Name: "a", N: 7})

	existed, prev, err := s.Delete(ctx, "k", "a")
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if !existed {
		t.Fatal("Delete must report existed=true for a present key")
	}
	if prev.N != 7 {
		t.Errorf("Delete returned prev.N=%d, want 7", prev.N)
	}
	if _, ok, _ := s.Get(ctx, "k", "a"); ok {
		t.Error("key is still readable after Delete")
	}
}

func testDeleteMissingKey(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	existed, _, err := s.Delete(context.Background(), "k", "nope")
	if err != nil {
		t.Fatalf("Delete on a missing key must not error, got %v", err)
	}
	if existed {
		t.Error("Delete reported existed=true for a missing key")
	}
}

func testSetFnMissingKey(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	_, err := s.SetFn(context.Background(), "k", "nope", func(v Value) (Value, error) { return v, nil })
	if !errors.Is(err, store.ErrKeyNotFound) {
		t.Errorf("SetFn on a missing key returned %v, want ErrKeyNotFound", err)
	}
}

// testSetFnReportsChanged pins C3: the documented `changed` return must reflect
// whether the stored value actually changed.
func testSetFnReportsChanged(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})

	changed, err := s.SetFn(ctx, "k", "a", func(v Value) (Value, error) {
		v.N++
		return v, nil
	})
	if err != nil {
		t.Fatalf("SetFn: %v", err)
	}
	got, _, _ := s.Get(ctx, "k", "a")
	if got.N != 2 {
		t.Fatalf("SetFn did not apply the transform: N=%d, want 2", got.N)
	}
	if !changed {
		t.Error("SetFn changed the stored value but reported changed=false")
	}

	changed, err = s.SetFn(ctx, "k", "a", func(v Value) (Value, error) { return v, nil })
	if err != nil {
		t.Fatalf("SetFn: %v", err)
	}
	if changed {
		t.Error("SetFn reported changed=true for a no-op transform")
	}
}

func testSetFnPropagatesError(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})

	sentinel := errors.New("nope")
	changed, err := s.SetFn(ctx, "k", "a", func(v Value) (Value, error) {
		v.N = 99
		return v, sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Errorf("SetFn returned %v, want the transform's error", err)
	}
	if changed {
		t.Error("SetFn reported changed=true after the transform failed")
	}
	if got, _, _ := s.Get(ctx, "k", "a"); got.N != 1 {
		t.Errorf("a failed transform was persisted: N=%d, want 1", got.N)
	}
}

// A context that ends while the transform runs stops the write, whether or not
// the transform changed the value.
func testSetFnCancelledInside(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})
	ch := watchCtx(t, cfg, s, "k")

	for _, n := range []int{1, 2} {
		inner, cancel := context.WithCancel(ctx)
		changed, err := s.SetFn(inner, "k", "a", func(v Value) (Value, error) {
			cancel()
			v.N = n
			return v, nil
		})
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("SetFn to N=%d cancelled inside the transform returned %v, want context.Canceled", n, err)
		}
		if changed {
			t.Errorf("SetFn to N=%d cancelled inside the transform reported changed=true", n)
		}
	}
	if got, _, err := s.Get(ctx, "k", "a"); err != nil || got.N != 1 {
		t.Errorf("a cancelled transform was persisted: N=%d, %v, want 1", got.N, err)
	}
	expectNoEvent(t, cfg, ch)
}

func testSetManyMergesIntoExisting(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	mustSet(t, s, "k", "keep", Value{Name: "keep", N: 1})

	if err := s.SetMany(ctx, "k", map[string]Value{
		"a": {Name: "a", N: 1},
		"b": {Name: "b", N: 2},
	}); err != nil {
		t.Fatalf("SetMany: %v", err)
	}

	n, err := s.Count(ctx, "k")
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if n != 3 {
		t.Errorf("Count=%d, want 3 — SetMany merges, it does not replace the kind", n)
	}
	if _, ok, _ := s.Get(ctx, "k", "keep"); !ok {
		t.Error("SetMany removed a key that was not in the supplied map")
	}
}

// A bulk write must skip keys whose value is unchanged, exactly as a single Set
// does. Re-importing identical data should be silent.
func testSetManySuppressesNoOps(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	values := map[string]Value{
		"a": {Name: "a", N: 1},
		"b": {Name: "b", N: 2},
		"c": {Name: "c", N: 3},
	}
	if err := s.SetMany(ctx, "k", values); err != nil {
		t.Fatalf("SetMany: %v", err)
	}

	ch := watchCtx(t, cfg, s, "k")

	// Same data again: nothing changed, so nothing may be emitted.
	if err := s.SetMany(ctx, "k", values); err != nil {
		t.Fatalf("SetMany: %v", err)
	}
	expectNoEvent(t, cfg, ch)

	// One real change among unchanged keys: exactly one event.
	changed := map[string]Value{
		"a": {Name: "a", N: 1},
		"b": {Name: "b", N: 99},
		"c": {Name: "c", N: 3},
	}
	if err := s.SetMany(ctx, "k", changed); err != nil {
		t.Fatalf("SetMany: %v", err)
	}
	ev := recv(t, cfg, ch)
	if ev.Name != "b" || ev.EventType != store.EventTypeUpdate {
		t.Errorf("got %s for %q, want an update for \"b\"", ev.EventType, ev.Name)
	}
	expectNoEvent(t, cfg, ch)
}

func testListAppliesFilters(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	for i := range 6 {
		mustSet(t, s, "k", fmt.Sprintf("k%d", i), Value{Name: "v", N: i})
	}

	got, err := s.List(ctx, "k", func(_ string, v Value) bool { return v.N%2 == 0 })
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("List with one filter returned %d values, want 3", len(got))
	}

	got, err = s.List(ctx, "k",
		func(_ string, v Value) bool { return v.N%2 == 0 },
		func(_ string, v Value) bool { return v.N >= 2 },
	)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	// {0,2,4} AND {2,3,4,5} == {2,4}
	if len(got) != 2 {
		t.Errorf("filters must compose with AND: got %d values, want 2", len(got))
	}
}

func testReadersAgree(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	for i := range 4 {
		mustSet(t, s, "k", fmt.Sprintf("k%d", i), Value{Name: "v", N: i})
	}

	list, err := s.List(ctx, "k")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	count, err := s.Count(ctx, "k")
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	keys, err := s.Keys(ctx, "k")
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	values, err := s.Values(ctx, "k")
	if err != nil {
		t.Fatalf("Values: %v", err)
	}
	all, err := s.GetAll(ctx)
	if err != nil {
		t.Fatalf("GetAll: %v", err)
	}

	if len(list) != 4 || count != 4 || len(keys) != 4 || len(values) != 4 || len(all["k"]) != 4 {
		t.Errorf("readers disagree: List=%d Count=%d Keys=%d Values=%d GetAll=%d, want 4",
			len(list), count, len(keys), len(values), len(all["k"]))
	}
	for _, kv := range values {
		if list[kv.Key] != kv.Value {
			t.Errorf("Values[%q]=%+v disagrees with List[%q]=%+v", kv.Key, kv.Value, kv.Key, list[kv.Key])
		}
	}
}

func testKindsAreIsolated(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	mustSet(t, s, "a", "same", Value{Name: "in-a", N: 1})
	mustSet(t, s, "b", "same", Value{Name: "in-b", N: 2})

	va, _, _ := s.Get(ctx, "a", "same")
	vb, _, _ := s.Get(ctx, "b", "same")
	if va.Name != "in-a" || vb.Name != "in-b" {
		t.Errorf("kinds are not isolated: a=%+v b=%+v", va, vb)
	}

	if _, _, err := s.Delete(ctx, "a", "same"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok, _ := s.Get(ctx, "b", "same"); !ok {
		t.Error("deleting from one kind removed the same key from another")
	}
}

// The limits are the same everywhere, so a name that works on one backend works
// on all of them. A name at the limit has to survive a write and a watch.
func testWritesRejectLongNames(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	kind, key := longName(store.MaxKindLen), longName(store.MaxKeyLen)

	ch := watchCtx(t, cfg, s, kind)
	mustSet(t, s, kind, key, Value{Name: "a", N: 1})
	if ev := recv(t, cfg, ch); ev.Err != nil || ev.Name != key {
		t.Errorf("got %s for a %d-byte key (err %v), want a create for the written key", ev.EventType, len(ev.Name), ev.Err)
	}
	if err := s.SetMany(ctx, kind, map[string]Value{key: {Name: "a", N: 2}}); err != nil {
		t.Errorf("SetMany at the limits: %v", err)
	}
	if v, ok, err := s.Get(ctx, kind, key); err != nil || !ok || v.N != 2 {
		t.Errorf("Get at the limits = %+v, %v, %v, want N=2", v, ok, err)
	}

	_, setKind := s.Set(ctx, kind+"x", "a", Value{Name: "a"})
	_, setKey := s.Set(ctx, "k", key+"x", Value{Name: "a"})
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"Set kind", setKind},
		{"Set key", setKey},
		{"SetMany kind", s.SetMany(ctx, kind+"x", map[string]Value{"a": {Name: "a"}})},
		{"SetMany kind without values", s.SetMany(ctx, kind+"x", nil)},
		{"SetMany key", s.SetMany(ctx, "k", map[string]Value{"a": {Name: "a"}, key + "x": {Name: "b"}})},
	} {
		if !errors.Is(tc.err, store.ErrNameTooLong) {
			t.Errorf("%s over the limit returned %v, want ErrNameTooLong", tc.name, tc.err)
		}
	}
	if n, err := s.Count(ctx, "k"); err != nil || n != 0 {
		t.Errorf("Count = %d, %v after rejected writes, want 0", n, err)
	}
}

// longName returns n printable bytes that do not compress well. PostgreSQL
// compresses long index entries, so a repeated character would hide its limit.
func longName(n int) string {
	r := rand.New(rand.NewPCG(1, uint64(n)))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('!' + r.IntN('~'-'!'+1))
	}
	return string(b)
}

// Watch rejects an empty kind, so a write or read of one would create or
// surface a kind nobody can ever watch.
func testWritesRequireKind(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()

	if _, err := s.Set(ctx, "", "a", Value{Name: "a"}); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("Set with an empty kind returned %v, want ErrKindRequired", err)
	}
	if err := s.SetMany(ctx, "", map[string]Value{"a": {Name: "a"}}); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("SetMany with an empty kind returned %v, want ErrKindRequired", err)
	}
	if err := s.SetMany(ctx, "", nil); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("SetMany with an empty kind and no values returned %v, want ErrKindRequired", err)
	}
	if _, err := s.SetFn(ctx, "", "a", func(v Value) (Value, error) { return v, nil }); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("SetFn with an empty kind returned %v, want ErrKindRequired", err)
	}
	if _, _, err := s.Delete(ctx, "", "a"); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("Delete with an empty kind returned %v, want ErrKindRequired", err)
	}
	if _, _, err := s.Get(ctx, "", "a"); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("Get with an empty kind returned %v, want ErrKindRequired", err)
	}
	if _, err := s.List(ctx, ""); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("List with an empty kind returned %v, want ErrKindRequired", err)
	}
	if _, err := s.Count(ctx, ""); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("Count with an empty kind returned %v, want ErrKindRequired", err)
	}
	if _, err := s.Keys(ctx, ""); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("Keys with an empty kind returned %v, want ErrKindRequired", err)
	}
	if _, err := s.Values(ctx, ""); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("Values with an empty kind returned %v, want ErrKindRequired", err)
	}
	all, err := s.GetAll(ctx)
	if err != nil {
		t.Fatalf("GetAll: %v", err)
	}
	if _, ok := all[""]; ok {
		t.Error("a rejected write left an empty kind behind")
	}
}

// Deleting the last key of a kind must leave GetAll with no entry for it, so
// backends that keep an in-process kind map match those that store rows only.
func testEmptyKindIsGoneAfterDelete(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})
	if _, _, err := s.Delete(ctx, "k", "a"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	all, err := s.GetAll(ctx)
	if err != nil {
		t.Fatalf("GetAll: %v", err)
	}
	if _, ok := all["k"]; ok {
		t.Error("GetAll still lists a kind whose last key was deleted")
	}
}

// -----------------------------------------------------------------------------
// context (C2)
// -----------------------------------------------------------------------------

func testCancelledContextIsRejected(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, _, err := s.Get(ctx, "k", "a"); !errors.Is(err, context.Canceled) {
		t.Errorf("Get with a cancelled context returned %v, want context.Canceled", err)
	}
	if _, err := s.Set(ctx, "k", "b", Value{Name: "b"}); !errors.Is(err, context.Canceled) {
		t.Errorf("Set with a cancelled context returned %v, want context.Canceled", err)
	}
	if _, err := s.List(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("List with a cancelled context returned %v, want context.Canceled", err)
	}
	if _, _, err := s.Delete(ctx, "k", "a"); !errors.Is(err, context.Canceled) {
		t.Errorf("Delete with a cancelled context returned %v, want context.Canceled", err)
	}
}

// -----------------------------------------------------------------------------
// watch contract (C1, W1)
// -----------------------------------------------------------------------------

func testWatchRequiresKind(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := s.Watch(ctx, ""); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("Watch with an empty kind returned %v, want ErrKindRequired", err)
	}
}

func testWatchDeliversAllEventTypes(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	ch := watchCtx(t, cfg, s, "k")

	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})
	mustSet(t, s, "k", "a", Value{Name: "a", N: 2})
	if _, _, err := s.Delete(ctx, "k", "a"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	evs := recvN(t, cfg, ch, 3)
	want := []store.EventType{store.EventTypeCreate, store.EventTypeUpdate, store.EventTypeDelete}
	for i, ev := range evs {
		if ev.EventType != want[i] {
			t.Errorf("event %d is %s, want %s", i, ev.EventType, want[i])
		}
		if ev.Kind != "k" || ev.Name != "a" {
			t.Errorf("event %d has kind/name %s/%s, want k/a", i, ev.Kind, ev.Name)
		}
	}
	if evs[1].Object.N != 2 {
		t.Errorf("update event carries N=%d, want the new value 2", evs[1].Object.N)
	}
	if evs[2].Object.N != 2 {
		t.Errorf("delete event carries N=%d, want the previous value 2", evs[2].Object.N)
	}
}

func testWatchFiltersEventTypes(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	ch := watchCtx(t, cfg, s, "k", store.WithEventTypes[Value](store.EventTypeDelete))

	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})
	mustSet(t, s, "k", "a", Value{Name: "a", N: 2})
	if _, _, err := s.Delete(ctx, "k", "a"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	ev := recv(t, cfg, ch)
	if ev.EventType != store.EventTypeDelete {
		t.Fatalf("first delivered event is %s, want only delete events", ev.EventType)
	}
	expectNoEvent(t, cfg, ch)
}

// WithEventTypes with no arguments is a filter that matches nothing. It is not
// the same as leaving the option out.
func testWatchEmptyTypeFilterMatchesNothing(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})
	ch := watchCtx(t, cfg, s, "k", store.WithInitialReplay[Value](), store.WithEventTypes[Value]())

	mustSet(t, s, "k", "a", Value{Name: "a", N: 2})
	mustSet(t, s, "k", "b", Value{Name: "b", N: 1})
	if _, _, err := s.Delete(context.Background(), "k", "a"); err != nil {
		t.Fatal(err)
	}
	expectNoEvent(t, cfg, ch)
}

func testWatchInitialReplay(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	for i := range 3 {
		mustSet(t, s, "k", fmt.Sprintf("k%d", i), Value{Name: "v", N: i})
	}

	ch := watchCtx(t, cfg, s, "k", store.WithInitialReplay[Value]())
	evs := recvN(t, cfg, ch, 3)
	seen := map[string]bool{}
	for _, ev := range evs {
		if ev.EventType != store.EventTypeCreate {
			t.Errorf("replayed event for %s is %s, want create", ev.Name, ev.EventType)
		}
		if !ev.Replay {
			t.Errorf("replayed event for %s has Replay=false", ev.Name)
		}
		seen[ev.Name] = true
	}
	for i := range 3 {
		if !seen[fmt.Sprintf("k%d", i)] {
			t.Errorf("initial replay omitted k%d", i)
		}
	}

	mustSet(t, s, "k", "live", Value{Name: "live"})
	if ev := recv(t, cfg, ch); ev.Name != "live" || ev.Replay {
		t.Errorf("live write delivered as %s %q with Replay=%v, want a live create", ev.EventType, ev.Name, ev.Replay)
	}
}

// testWatchReplayLargerThanBuffer: BufferSize bounds how far a consumer may lag
// behind live writes. The initial replay is not lag — a snapshot larger than
// the buffer must be delivered in full to a consumer that is reading, and the
// watch must stay live afterwards.
func testWatchReplayLargerThanBuffer(t *testing.T, cfg Config) {
	const n = 2 * store.DefaultWatchBufferSize
	values := make(map[string]Value, n)
	for i := range n {
		values[fmt.Sprintf("k%04d", i)] = Value{Name: "v", N: i}
	}

	for _, tc := range []struct {
		name string
		opts []store.WatchOption[Value]
	}{
		{"DefaultBuffer", nil},
		{"SmallBuffer", []store.WatchOption[Value]{store.WithBufferSize[Value](4)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t, cfg)
			if err := s.SetMany(context.Background(), "k", values); err != nil {
				t.Fatalf("SetMany: %v", err)
			}
			opts := append([]store.WatchOption[Value]{store.WithInitialReplay[Value]()}, tc.opts...)
			ch := watchCtx(t, cfg, s, "k", opts...)

			// Not reading yet lets the whole replay queue up. A consumer that
			// keeps pace would hide an implementation that counts the replay
			// against the buffer.
			time.Sleep(cfg.settleDelay())

			seen := make(map[string]bool, n)
			for i := range n {
				ev := recv(t, cfg, ch)
				if ev.Err != nil {
					t.Fatalf("replay of %d keys terminated after %d events: %v", n, i, ev.Err)
				}
				seen[ev.Name] = true
			}
			if len(seen) != n {
				t.Errorf("replay delivered %d distinct keys, want %d", len(seen), n)
			}

			const key = "live"
			mustSet(t, s, "k", key, Value{Name: "live"})
			if ev := recv(t, cfg, ch); ev.Err != nil || ev.Name != key || ev.Replay {
				t.Errorf("after the replay got %s %q (err %v, Replay=%v), want a live create for %q",
					ev.EventType, ev.Name, ev.Err, ev.Replay, key)
			}
		})
	}
}

// testWatchReplayPrecedesLive pins C1 guarantee 2. A watcher that applies events
// in receive order must not have a replayed value overwrite a newer live one.
//
// An implementation that replays from its own goroutine only loses this race
// some of the time, so the subscribe-then-write window is exercised repeatedly.
// The rounds reuse one populated kind: each adds a single write, not a reload.
func testWatchReplayPrecedesLive(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	const n = 60
	for i := range n {
		mustSet(t, s, "k", fmt.Sprintf("k%03d", i), Value{Name: "old", N: i})
	}

	const rounds = 5
	for round := range rounds {
		// A distinct key per round, so a round's live write is still part of the
		// next round's snapshot.
		key := fmt.Sprintf("k%03d", round)

		wctx, cancel := context.WithCancel(context.Background())
		ch, err := s.Watch(wctx, "k",
			store.WithInitialReplay[Value](),
			store.WithBufferSize[Value](4*n),
		)
		if err != nil {
			cancel()
			t.Fatalf("Watch: %v", err)
		}

		// A live write that supersedes one of the replayed keys.
		mustSet(t, s, "k", key, Value{Name: "new", N: 1000 + round})

		state := map[string]Value{}
		got := 0
		deadline := time.After(cfg.eventDelay())
		for got < n+1 {
			select {
			case ev, ok := <-ch:
				if !ok {
					cancel()
					t.Fatalf("round %d: channel closed after %d of %d events", round, got, n+1)
				}
				if ev.Err != nil {
					cancel()
					t.Fatalf("round %d: watch terminated early: %v", round, ev.Err)
				}
				state[ev.Name] = ev.Object
				got++
			case <-deadline:
				cancel()
				t.Fatalf("round %d: received %d of %d events before timing out", round, got, n+1)
			}
		}
		cancel()

		if state[key].Name != "new" {
			t.Fatalf("round %d: the replayed value won: a consumer applying events in order ended up "+
				"with %+v for %s, but the store holds the newer value", round, state[key], key)
		}
	}
}

func seedReplayKind(t *testing.T, s store.Store[Value], n int) {
	t.Helper()
	for i := range n {
		mustSet(t, s, "k", fmt.Sprintf("k%02d", i), Value{Name: "v", N: i})
	}
}

// Live writes that arrive during replay and stay within BufferSize must be
// delivered after the snapshot, and the watch must stay open.
func testWatchReplayLiveWithinBuffer(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	const (
		replayN = 12
		liveN   = 5
	)
	seedReplayKind(t, s, replayN)
	ch := watchCtx(t, cfg, s, "k",
		store.WithInitialReplay[Value](),
		store.WithBufferSize[Value](8),
	)
	for i := range liveN {
		mustSet(t, s, "k", fmt.Sprintf("live%d", i), Value{Name: "live", N: i})
	}

	for i := range replayN + liveN {
		ev := recv(t, cfg, ch)
		if ev.Err != nil {
			t.Fatalf("event %d terminated the watch: %v", i, ev.Err)
		}
		if i < replayN && !ev.Replay {
			t.Fatalf("event %d is live, want replay first", i)
		}
		if i >= replayN && ev.Replay {
			t.Fatalf("event %d is replay, want live", i)
		}
	}
	mustSet(t, s, "k", "after", Value{Name: "after"})
	if ev := recv(t, cfg, ch); ev.Err != nil || ev.Name != "after" {
		t.Fatalf("watch did not stay live: %+v", ev)
	}
}

// A live burst larger than BufferSize during replay must still deliver the
// snapshot in full, then end with overflow. The number of live events before
// that overflow is not a portable bound: a remote server and client can keep
// handing events along while the writes are still in flight.
func testWatchReplayLiveBurstOverflows(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	const replayN = 16
	seedReplayKind(t, s, replayN)
	ch := watchCtx(t, cfg, s, "k",
		store.WithInitialReplay[Value](),
		store.WithBufferSize[Value](4),
	)
	for i := range 40 {
		mustSet(t, s, "k", fmt.Sprintf("live%02d", i), Value{Name: "live", N: i})
	}

	var replay, live int
	deadline := time.After(cfg.eventDelay())
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("watch closed without overflow")
			}
			if ev.Err != nil {
				if !errors.Is(ev.Err, store.ErrWatchOverflow) {
					t.Fatalf("terminal err=%v, want overflow", ev.Err)
				}
				if replay != replayN {
					t.Fatalf("replay delivered %d events, want %d", replay, replayN)
				}
				return
			}
			if ev.Replay {
				if live != 0 {
					t.Fatal("replay event arrived after a live event")
				}
				replay++
				continue
			}
			live++
		case <-deadline:
			t.Fatalf("watch stuck after replay=%d live=%d", replay, live)
		}
	}
}

// A BufferSize large enough to overflow BufferSize*32 must not drop live
// events or stop the watch. The old safety cap fell back to 4096 and then
// refused later writes without reporting overflow.
func testWatchHugeBufferKeepsLiveEventsDuringReplay(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	const (
		replayN = 8
		liveN   = 64
	)
	seedReplayKind(t, s, replayN)
	ch := watchCtx(t, cfg, s, "k",
		store.WithInitialReplay[Value](),
		store.WithBufferSize[Value](math.MaxInt),
	)
	for i := range liveN {
		mustSet(t, s, "k", fmt.Sprintf("live%02d", i), Value{Name: "live", N: i})
	}

	seenLive := 0
	for i := range replayN + liveN {
		ev := recv(t, cfg, ch)
		if ev.Err != nil {
			t.Fatalf("event %d terminated the watch: %v", i, ev.Err)
		}
		if i < replayN {
			if !ev.Replay {
				t.Fatalf("event %d is live, want replay first", i)
			}
			continue
		}
		if ev.Replay {
			t.Fatalf("event %d is replay, want live", i)
		}
		seenLive++
	}
	if seenLive != liveN {
		t.Fatalf("delivered %d live events, want %d", seenLive, liveN)
	}
	mustSet(t, s, "k", "after", Value{Name: "after"})
	if ev := recv(t, cfg, ch); ev.Err != nil || ev.Name != "after" {
		t.Fatalf("watch stopped after a huge BufferSize: %+v", ev)
	}
}

// testWatchPreservesWriteOrder pins C1 guarantee 1 against concurrent writers.
//
// Each round starts from an absent key, so two racing Sets always produce
// exactly two events (a create then an update) whichever order they land in.
// The last one delivered must agree with what the store ended up holding.
func testWatchPreservesWriteOrder(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()

	const rounds = 25
	for round := range rounds {
		wctx, cancel := context.WithCancel(ctx)
		ch, err := s.Watch(wctx, "k", store.WithBufferSize[Value](64))
		if err != nil {
			cancel()
			t.Fatalf("Watch: %v", err)
		}

		var wg sync.WaitGroup
		for i := 1; i <= 2; i++ {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				_, _ = s.Set(ctx, "k", "a", Value{Name: "a", N: n})
			}(i)
		}
		wg.Wait()

		evs := recvN(t, cfg, ch, 2)
		last := evs[1]
		if last.Err != nil {
			cancel()
			t.Fatalf("watch terminated: %v", last.Err)
		}

		final, _, err := s.Get(ctx, "k", "a")
		if err != nil {
			cancel()
			t.Fatalf("Get: %v", err)
		}
		if last.Object != final {
			cancel()
			t.Fatalf("round %d: the last event delivered was %+v but the store holds %+v — "+
				"a watcher rebuilding state is now permanently wrong", round, last.Object, final)
		}

		cancel()
		if _, _, err := s.Delete(ctx, "k", "a"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
}

// testWatchOverflowIsSignalled pins C1 guarantee 3: falling behind must never be
// a silent gap.
func testWatchOverflowIsSignalled(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ch := watchCtx(t, cfg, s, "k", store.WithBufferSize[Value](4))

	// Never read while writing, so the consumer is guaranteed to fall behind.
	for i := range 100 {
		mustSet(t, s, "k", fmt.Sprintf("k%03d", i), Value{Name: "v", N: i})
	}

	evs := drainUntilClosed(t, cfg, ch)
	if len(evs) == 0 {
		t.Fatal("watch delivered nothing at all")
	}
	last := evs[len(evs)-1]
	// The cap counts events accepted but not yet sent, so a consumer that never
	// reads is told after about one buffer, not two. The delivery channel holds
	// one event past the count.
	if data := len(evs) - 1; data > 5 {
		t.Errorf("a buffer of 4 delivered %d data events before overflow, want at most 5", data)
	}
	if last.EventType != store.EventTypeError {
		t.Fatalf("a watcher that fell behind received %d events ending in %s, with no indication "+
			"that its view is incomplete; want a terminal EventTypeError",
			len(evs), last.EventType)
	}
	if !errors.Is(last.Err, store.ErrWatchOverflow) {
		t.Errorf("terminal event carries Err=%v, want ErrWatchOverflow", last.Err)
	}
	for _, ev := range evs[:len(evs)-1] {
		if ev.EventType == store.EventTypeError {
			t.Error("EventTypeError must be the final event on the channel")
		}
	}
}

// A consumer that reads each event before the next write is not behind, at any
// buffer size, and must not be told that it overflowed.
func testWatchKeepingUpDoesNotOverflow(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ch := watchCtx(t, cfg, s, "k", store.WithBufferSize[Value](4))
	for i := range 40 {
		mustSet(t, s, "k", fmt.Sprintf("k%02d", i), Value{Name: "v", N: i})
		ev := recv(t, cfg, ch)
		if ev.Err != nil || ev.Name != fmt.Sprintf("k%02d", i) {
			t.Fatalf("event %d: %s %q (err %v)", i, ev.EventType, ev.Name, ev.Err)
		}
	}
}

// testWatchOverflowBypassesTypeFilter: a consumer that filtered the terminal
// event away could not learn that its view had become incomplete.
func testWatchOverflowBypassesTypeFilter(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ch := watchCtx(t, cfg, s, "k",
		store.WithBufferSize[Value](4),
		store.WithEventTypes[Value](store.EventTypeCreate),
	)

	for i := range 100 {
		mustSet(t, s, "k", fmt.Sprintf("k%03d", i), Value{Name: "v", N: i})
	}

	evs := drainUntilClosed(t, cfg, ch)
	if len(evs) == 0 || evs[len(evs)-1].EventType != store.EventTypeError {
		t.Fatalf("a watcher filtering on create events received %d events and never learned it overflowed", len(evs))
	}
}

func testWatchContextCancelClosesChannel(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := s.Watch(ctx, "k")
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})
	recv(t, cfg, ch)

	cancel()
	drainUntilClosed(t, cfg, ch)

	// Cancelling again, and writing afterwards, must not panic.
	cancel()
	mustSet(t, s, "k", "b", Value{Name: "b", N: 2})
}

func testWatchMultipleWatchersAreIndependent(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	all := watchCtx(t, cfg, s, "k")
	deletes := watchCtx(t, cfg, s, "k", store.WithEventTypes[Value](store.EventTypeDelete))
	other := watchCtx(t, cfg, s, "other")

	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})
	if _, _, err := s.Delete(context.Background(), "k", "a"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	evs := recvN(t, cfg, all, 2)
	if evs[0].EventType != store.EventTypeCreate || evs[1].EventType != store.EventTypeDelete {
		t.Errorf("unfiltered watcher saw %s,%s; want create,delete", evs[0].EventType, evs[1].EventType)
	}
	if ev := recv(t, cfg, deletes); ev.EventType != store.EventTypeDelete {
		t.Errorf("filtered watcher saw %s, want delete", ev.EventType)
	}
	expectNoEvent(t, cfg, other)
}

// -----------------------------------------------------------------------------
// lifecycle
// -----------------------------------------------------------------------------

func testCloseClosesWatchers(t *testing.T, cfg Config) {
	s := cfg.New(t)
	ch := watchCtx(t, cfg, s, "k")
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	drainUntilClosed(t, cfg, ch)
}

func testCloseRejectsOperations(t *testing.T, cfg Config) {
	s := cfg.New(t)
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	ctx := context.Background()
	if _, _, err := s.Get(ctx, "k", "a"); !errors.Is(err, store.ErrClosed) {
		t.Errorf("Get after Close returned %v, want ErrClosed", err)
	}
	if _, err := s.Set(ctx, "k", "b", Value{Name: "b"}); !errors.Is(err, store.ErrClosed) {
		t.Errorf("Set after Close returned %v, want ErrClosed", err)
	}
	if _, err := s.List(ctx, "k"); !errors.Is(err, store.ErrClosed) {
		t.Errorf("List after Close returned %v, want ErrClosed", err)
	}
	if _, err := s.Count(ctx, "k"); !errors.Is(err, store.ErrClosed) {
		t.Errorf("Count after Close returned %v, want ErrClosed", err)
	}
	if _, _, err := s.Delete(ctx, "k", "a"); !errors.Is(err, store.ErrClosed) {
		t.Errorf("Delete after Close returned %v, want ErrClosed", err)
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if _, err := s.Watch(wctx, "k"); !errors.Is(err, store.ErrClosed) {
		t.Errorf("Watch after Close returned %v, want ErrClosed", err)
	}
}

// A watcher blocked in receive must learn that the store shut down, and its
// context must stay uncancelled so it can tell shutdown from its own cancel.
// The type filter must not swallow the signal.
func testCloseDeliversErrClosed(t *testing.T, cfg Config) {
	s := cfg.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := s.Watch(ctx, "k", store.WithEventTypes[Value](store.EventTypeDelete))
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("channel closed without a terminal event")
		}
		if ev.EventType != store.EventTypeError || !errors.Is(ev.Err, store.ErrClosed) {
			t.Fatalf("got %s (err %v), want a terminal ErrClosed", ev.EventType, ev.Err)
		}
	case <-time.After(cfg.eventDelay()):
		t.Fatal("timed out waiting for ErrClosed")
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("channel stayed open after ErrClosed")
		}
	case <-time.After(cfg.eventDelay()):
		t.Fatal("channel was not closed after ErrClosed")
	}
	if ctx.Err() != nil {
		t.Errorf("Close cancelled the watcher's context: %v", ctx.Err())
	}
}

// An operation in flight when Close runs must finish cleanly or return
// ErrClosed, never a driver error from a database that was closed underneath it.
func testCloseRacesWithOperations(t *testing.T, cfg Config) {
	s := cfg.New(t)
	ctx := context.Background()
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})

	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, 1)
	report := func(err error) {
		if err == nil || errors.Is(err, store.ErrClosed) {
			return
		}
		select {
		case errs <- err:
		default:
		}
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, _, err := s.Get(ctx, "k", "a"); err != nil {
					report(err)
				}
				if _, err := s.Set(ctx, "k", "b", Value{Name: "b", N: 1}); err != nil {
					report(err)
				}
				if _, err := s.List(ctx, "k"); err != nil {
					report(err)
				}
			}
		}()
	}

	time.Sleep(20 * time.Millisecond)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errs:
		t.Errorf("operation racing Close returned %v, want success or ErrClosed", err)
	default:
	}
}

// A write that has started when Close is called runs to completion, however long
// the caller's function takes.
func testCloseWaitsForWrite(t *testing.T, cfg Config) {
	writes := map[string]func(s store.Store[Value], inside func()) error{
		"SetFn": func(s store.Store[Value], inside func()) error {
			changed, err := s.SetFn(context.Background(), "k", "a", func(v Value) (Value, error) {
				inside()
				v.N++
				return v, nil
			})
			if err == nil && !changed {
				err = errors.New("nothing changed")
			}
			return err
		},
		"Update": func(s store.Store[Value], inside func()) error {
			return s.(store.Updater[Value]).Update(context.Background(), func(tx store.Tx[Value]) error {
				inside()
				_, err := tx.Set("k", "a", Value{N: 2})
				return err
			})
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			s := cfg.New(t)
			if _, ok := s.(store.Updater[Value]); !ok && name == "Update" {
				_ = s.Close()
				t.Skip("no store.Updater")
			}
			mustSet(t, s, "k", "a", Value{N: 1})

			started, release := make(chan struct{}), make(chan struct{})
			wrote, closed := make(chan error, 1), make(chan error, 1)
			go func() {
				wrote <- write(s, func() {
					close(started)
					<-release
				})
			}()
			<-started
			go func() { closed <- s.Close() }()
			select {
			case err := <-closed:
				t.Error("Close returned before the write finished")
				closed <- err
			case <-time.After(20 * time.Millisecond):
			}
			close(release)
			for what, ch := range map[string]chan error{name: wrote, "Close": closed} {
				select {
				case err := <-ch:
					if err != nil {
						t.Errorf("%s = %v", what, err)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("%s did not return", what)
				}
			}
		})
	}
}

func testCloseIsIdempotent(t *testing.T, cfg Config) {
	s := cfg.New(t)
	if err := s.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

// -----------------------------------------------------------------------------
// optional capabilities
// -----------------------------------------------------------------------------

// Dump is optional: store.Dumper is asserted for, not required.
// testPagesWalkInOrder checks the optional Pager: ascending bytewise order,
// a cursor that is the last key (including the empty key), and a short page
// at the end. List, Keys, and GetAll are unchanged and still return everything.
func testPagesWalkInOrder(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	p, ok := s.(store.Pager[Value])
	if !ok {
		t.Skip("backend does not implement store.Pager")
	}
	ctx := context.Background()

	mustSet(t, s, "k", "", Value{Name: "empty", N: 0})
	mustSet(t, s, "k", "b", Value{Name: "b", N: 2})
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})
	mustSet(t, s, "k", "c", Value{Name: "c", N: 3})
	mustSet(t, s, "other", "a", Value{Name: "other", N: 9})

	if _, err := p.ListPage(ctx, "k", nil, 0); !errors.Is(err, store.ErrPageLimit) {
		t.Errorf("ListPage limit 0 returned %v, want ErrPageLimit", err)
	}
	if _, err := p.KeysPage(ctx, "k", nil, -1); !errors.Is(err, store.ErrPageLimit) {
		t.Errorf("KeysPage limit -1 returned %v, want ErrPageLimit", err)
	}
	if _, err := p.GetAllPage(ctx, nil, 0); !errors.Is(err, store.ErrPageLimit) {
		t.Errorf("GetAllPage limit 0 returned %v, want ErrPageLimit", err)
	}
	if _, err := p.ListPage(ctx, "", nil, 1); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("ListPage empty kind returned %v, want ErrKindRequired", err)
	}
	if _, err := p.KeysPage(ctx, "", nil, 1); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("KeysPage empty kind returned %v, want ErrKindRequired", err)
	}

	want := []string{"", "a", "b", "c"}
	var after *string
	var got []string
	for range len(want) + 1 {
		page, err := p.ListPage(ctx, "k", after, 2)
		if err != nil {
			t.Fatalf("ListPage: %v", err)
		}
		if len(page) > 2 {
			t.Fatalf("ListPage returned %d entries, limit is 2", len(page))
		}
		for _, e := range page {
			got = append(got, e.Key)
			if e.Value.Name != e.Key && !(e.Key == "" && e.Value.Name == "empty") {
				t.Fatalf("ListPage entry %q has value %+v", e.Key, e.Value)
			}
		}
		if len(page) < 2 {
			break
		}
		last := page[len(page)-1].Key
		after = &last
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ListPage walk = %#v, want %#v", got, want)
	}

	// A cursor on a key that is not stored still means "strictly greater".
	hole := "aa"
	page, err := p.ListPage(ctx, "k", &hole, 10)
	if err != nil {
		t.Fatalf("ListPage after missing key: %v", err)
	}
	got = got[:0]
	for _, e := range page {
		got = append(got, e.Key)
	}
	if !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("ListPage after %q = %#v, want b, c", hole, got)
	}

	empty := ""
	keys, err := p.KeysPage(ctx, "k", &empty, 10)
	if err != nil {
		t.Fatalf("KeysPage after empty key: %v", err)
	}
	if !slices.Equal(keys, []string{"a", "b", "c"}) {
		t.Fatalf("KeysPage after empty key = %#v", keys)
	}
	got = nil
	after = nil
	for range len(want) + 1 {
		keys, err = p.KeysPage(ctx, "k", after, 1)
		if err != nil {
			t.Fatalf("KeysPage: %v", err)
		}
		got = append(got, keys...)
		if len(keys) < 1 {
			break
		}
		after = &keys[0]
	}
	if !slices.Equal(got, want) {
		t.Fatalf("KeysPage walk = %#v, want %#v", got, want)
	}

	wantAll := []string{"k/", "k/a", "k/b", "k/c", "other/a"}
	var cur *store.PageCursor
	got = nil
	for range len(wantAll) + 1 {
		rows, err := p.GetAllPage(ctx, cur, 2)
		if err != nil {
			t.Fatalf("GetAllPage: %v", err)
		}
		if len(rows) > 2 {
			t.Fatalf("GetAllPage returned %d entries, limit is 2", len(rows))
		}
		for _, e := range rows {
			got = append(got, e.Kind+"/"+e.Key)
		}
		if len(rows) < 2 {
			break
		}
		last := rows[len(rows)-1]
		cur = &store.PageCursor{Kind: last.Kind, Key: last.Key}
	}
	if !slices.Equal(got, wantAll) {
		t.Fatalf("GetAllPage walk = %#v, want %#v", got, wantAll)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.ListPage(canceled, "k", nil, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("ListPage on a canceled context returned %v, want Canceled", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := p.ListPage(ctx, "k", nil, 1); !errors.Is(err, store.ErrClosed) {
		t.Errorf("ListPage after Close returned %v, want ErrClosed", err)
	}
	if _, err := p.KeysPage(ctx, "k", nil, 1); !errors.Is(err, store.ErrClosed) {
		t.Errorf("KeysPage after Close returned %v, want ErrClosed", err)
	}
	if _, err := p.GetAllPage(ctx, nil, 1); !errors.Is(err, store.ErrClosed) {
		t.Errorf("GetAllPage after Close returned %v, want ErrClosed", err)
	}
}

func testDumperWritesEveryKey(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	ctx := context.Background()
	d, ok := s.(store.Dumper)
	if !ok {
		t.Skip("backend does not implement store.Dumper")
	}

	for i := range 3 {
		mustSet(t, s, "k", fmt.Sprintf("k%d", i), Value{Name: "v", N: i})
	}

	var buf bytes.Buffer
	if err := d.Dump(ctx, &buf); err != nil {
		t.Fatalf("Dump: %v", err)
	}
	for i := range 3 {
		if key := fmt.Sprintf("k%d", i); !bytes.Contains(buf.Bytes(), []byte(key)) {
			t.Errorf("Dump output omits %q:\n%s", key, buf.String())
		}
	}

	// A failing writer must surface as an error, not be swallowed.
	if err := d.Dump(ctx, errWriter{}); err == nil {
		t.Error("Dump to a failing writer returned nil")
	}
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func testValidationRejectsWrites(t *testing.T, cfg Config) {
	if cfg.NewWithOptions == nil {
		t.Skip("backend does not accept store.StoreOptions")
	}
	sentinel := ErrInvalid
	s := cfg.NewWithOptions(t, store.StoreOptions[Value]{
		ValidateFns: map[string]store.ValidateFunc[Value]{
			"k": func(v Value) error {
				if v.Name == "" {
					return sentinel
				}
				return nil
			},
		},
	})
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()

	if _, err := s.Set(ctx, "k", "bad", Value{}); !errors.Is(err, sentinel) {
		t.Errorf("Set of an invalid value returned %v, want the validation error", err)
	}
	if _, ok, _ := s.Get(ctx, "k", "bad"); ok {
		t.Error("an invalid value was persisted")
	}
	if _, err := s.Set(ctx, "k", "ok", Value{Name: "fine"}); err != nil {
		t.Errorf("Set of a valid value returned %v", err)
	}
	// A kind with no validator is unconstrained.
	if _, err := s.Set(ctx, "other", "bad", Value{}); err != nil {
		t.Errorf("validation leaked into an unregistered kind: %v", err)
	}

	// One invalid value rejects the whole batch: nothing from it is written.
	err := s.SetMany(ctx, "k", map[string]Value{
		"batch-good": {Name: "fine"},
		"batch-bad":  {},
	})
	if !errors.Is(err, sentinel) {
		t.Errorf("SetMany containing an invalid value returned %v, want the validation error", err)
	}
	if _, ok, _ := s.Get(ctx, "k", "batch-good"); ok {
		t.Error("SetMany persisted part of a batch that failed validation")
	}

	// The transform's result is what gets validated.
	changed, err := s.SetFn(ctx, "k", "ok", func(v Value) (Value, error) {
		v.Name = ""
		return v, nil
	})
	if !errors.Is(err, sentinel) {
		t.Errorf("SetFn producing an invalid value returned %v, want the validation error", err)
	}
	if changed {
		t.Error("SetFn reported changed=true after validation failed")
	}
	if got, _, _ := s.Get(ctx, "k", "ok"); got.Name != "fine" {
		t.Errorf("SetFn persisted an invalid value: %+v", got)
	}
}

func testCompareFnSuppressesUpdates(t *testing.T, cfg Config) {
	if cfg.NewWithOptions == nil {
		t.Skip("backend does not accept store.StoreOptions")
	}
	s := cfg.NewWithOptions(t, store.StoreOptions[Value]{
		// Only Name is significant; N changes are not real changes.
		CompareFn: func(prev, next Value) bool { return prev.Name == next.Name },
	})
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})

	ch := watchCtx(t, cfg, s, "k")
	res, err := s.Set(ctx, "k", "a", Value{Name: "a", N: 2})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if res != store.SetUnchanged {
		t.Errorf("Set equal under CompareFn reported %v, want unchanged", res)
	}
	if err := s.SetMany(ctx, "k", map[string]Value{"a": {Name: "a", N: 3}}); err != nil {
		t.Fatalf("SetMany: %v", err)
	}
	changed, err := s.SetFn(ctx, "k", "a", func(v Value) (Value, error) {
		v.N = 4
		return v, nil
	})
	if err != nil {
		t.Fatalf("SetFn: %v", err)
	}
	if changed {
		t.Error("SetFn equal under CompareFn reported changed=true")
	}
	expectNoEvent(t, cfg, ch)

	// A change CompareFn does consider significant is still a change.
	if res, err := s.Set(ctx, "k", "a", Value{Name: "b", N: 1}); err != nil || res != store.SetUpdated {
		t.Errorf("Set different under CompareFn returned %v, %v; want updated", res, err)
	}
	if ev := recv(t, cfg, ch); ev.EventType != store.EventTypeUpdate || ev.Object.Name != "b" {
		t.Errorf("got %s %+v, want an update to Name=b", ev.EventType, ev.Object)
	}
}

// CompareFn decides in the other direction as well: a write it calls a change is
// one, for the caller and for watchers, even if the value is the same.
func testCompareFnForcesUpdates(t *testing.T, cfg Config) {
	if cfg.NewWithOptions == nil {
		t.Skip("backend does not accept store.StoreOptions")
	}
	s := cfg.NewWithOptions(t, store.StoreOptions[Value]{CompareFn: func(prev, next Value) bool { return false }})
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	v := Value{Name: "a", N: 1}
	mustSet(t, s, "k", "a", v)
	ch := watchCtx(t, cfg, s, "k")
	if res, err := s.Set(ctx, "k", "a", v); err != nil || res != store.SetUpdated {
		t.Errorf("Set = %v, %v, want updated", res, err)
	}
	if err := s.SetMany(ctx, "k", map[string]Value{"a": v}); err != nil {
		t.Errorf("SetMany: %v", err)
	}
	if changed, err := s.SetFn(ctx, "k", "a", func(v Value) (Value, error) { return v, nil }); err != nil || !changed {
		t.Errorf("SetFn = %v, %v, want changed", changed, err)
	}
	n := 3
	if u, ok := s.(store.Updater[Value]); ok {
		n++
		if err := u.Update(ctx, func(tx store.Tx[Value]) error {
			res, err := tx.Set("k", "a", v)
			if res != store.SetUpdated {
				t.Errorf("Set in Update = %v, want updated", res)
			}
			return err
		}); err != nil {
			t.Errorf("Update: %v", err)
		}
	}
	for range n {
		if ev := recv(t, cfg, ch); ev.EventType != store.EventTypeUpdate || ev.Object != v {
			t.Errorf("got %s %+v, want an update to %+v", ev.EventType, ev.Object, v)
		}
	}
	expectNoEvent(t, cfg, ch)
}

func updater(t *testing.T, s store.Store[Value]) store.Updater[Value] {
	t.Helper()
	u, ok := s.(store.Updater[Value])
	if !ok {
		t.Skip("backend does not implement store.Updater")
	}
	return u
}

func testUpdateIsAtomic(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	u := updater(t, s)
	ctx := context.Background()
	mustSet(t, s, "k", "a", Value{Name: "a", N: 1})
	ch := watchCtx(t, cfg, s, "k")
	boom := errors.New("boom")
	work := func(tx store.Tx[Value]) {
		if _, err := tx.Set("k", "a", Value{Name: "a", N: 2}); err != nil {
			t.Error(err)
		}
		if _, err := tx.Set("other", "b", Value{Name: "b"}); err != nil {
			t.Error(err)
		}
		if v, ok, err := tx.Get("k", "a"); err != nil || !ok || v.N != 2 {
			t.Errorf("tx.Get = %+v %v %v, want its own write", v, ok, err)
		}
	}
	if err := u.Update(ctx, func(tx store.Tx[Value]) error { work(tx); return boom }); !errors.Is(err, boom) {
		t.Fatalf("Update = %v, want fn's error", err)
	}
	func() {
		defer func() { _ = recover() }()
		_ = u.Update(ctx, func(tx store.Tx[Value]) error { work(tx); panic("boom") })
	}()
	if v, _, _ := s.Get(ctx, "k", "a"); v.N != 1 {
		t.Errorf("a failed Update left N=%d", v.N)
	}
	if n, _ := s.Count(ctx, "other"); n != 0 {
		t.Errorf("a failed Update left %d entries", n)
	}
	expectNoEvent(t, cfg, ch)
	if err := u.Update(ctx, func(tx store.Tx[Value]) error { work(tx); return nil }); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.Get(ctx, "k", "a"); v.N != 2 {
		t.Errorf("N=%d after commit, want 2", v.N)
	}
	if ev := recv(t, cfg, ch); ev.EventType != store.EventTypeUpdate || ev.Object.N != 2 {
		t.Errorf("event = %+v", ev)
	}
}

func testUpdateNetEvents(t *testing.T, cfg Config) {
	s, read := openPair(t, cfg)
	u := updater(t, s)
	for _, k := range []string{"same", "gone", "back", "upd"} {
		mustSet(t, s, "k", k, Value{Name: k, N: 1})
	}
	ch := watchCtx(t, cfg, read, "k")
	err := u.Update(context.Background(), func(tx store.Tx[Value]) error {
		set := func(k string, n int) {
			if _, err := tx.Set("k", k, Value{Name: k, N: n}); err != nil {
				t.Error(err)
			}
		}
		del := func(k string) {
			if _, _, err := tx.Delete("k", k); err != nil {
				t.Error(err)
			}
		}
		set("same", 5)
		set("same", 1)
		set("temp", 1)
		del("temp")
		del("back")
		set("back", 2)
		del("gone")
		set("upd", 2)
		set("upd", 3)
		set("new", 1)
		got, err := tx.List("k")
		if err != nil || len(got) != 4 || got["upd"].N != 3 {
			t.Errorf("tx.List = %v %v", got, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ev := range recvN(t, cfg, ch, 4) {
		got = append(got, fmt.Sprintf("%s %s %d", ev.EventType, ev.Name, ev.Object.N))
	}
	if want := []string{"update back 2", "delete gone 1", "update upd 3", "create new 1"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	expectNoEvent(t, cfg, ch)
}

func testUpdateSerializes(t *testing.T, cfg Config) {
	s, other := openPair(t, cfg)
	us := []store.Updater[Value]{updater(t, s), updater(t, other)}
	ctx := context.Background()
	var created atomic.Int64
	var wg sync.WaitGroup
	for w := range 8 {
		u := us[w%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 10 {
				err := u.Update(ctx, func(tx store.Tx[Value]) error {
					if _, ok, err := tx.Get("once", fmt.Sprint(i)); err != nil {
						return err
					} else if !ok {
						created.Add(1)
						if _, err := tx.Set("once", fmt.Sprint(i), Value{}); err != nil {
							return err
						}
					}
					v, _, err := tx.Get("k", "n")
					if err != nil {
						return err
					}
					v.N++
					_, err = tx.Set("k", "n", v)
					return err
				})
				if err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if v, _, _ := s.Get(ctx, "k", "n"); v.N != 80 {
		t.Errorf("counter = %d, want 80", v.N)
	}
	if created.Load() != 10 {
		t.Errorf("%d creates won, want 10", created.Load())
	}
}

func testUpdateRejects(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	u := updater(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	err := u.Update(ctx, func(tx store.Tx[Value]) error {
		if _, err := tx.Set("k", "cancelled", Value{}); err != nil {
			t.Error(err)
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("ctx cancelled during fn: %v", err)
	}
	if err := u.Update(ctx, func(store.Tx[Value]) error { t.Error("fn ran with a cancelled ctx"); return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("ctx cancelled before Update: %v", err)
	}
	if n, _ := s.Count(context.Background(), "k"); n != 0 {
		t.Errorf("a cancelled Update wrote %d entries", n)
	}
	var kept store.Tx[Value]
	if err := u.Update(context.Background(), func(tx store.Tx[Value]) error {
		kept = tx
		if _, err := tx.Set("", "a", Value{}); !errors.Is(err, store.ErrKindRequired) {
			t.Errorf("empty kind: %v", err)
		}
		if _, err := tx.Set("k", longName(store.MaxKeyLen+1), Value{}); !errors.Is(err, store.ErrNameTooLong) {
			t.Errorf("long key: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := kept.Set("k", "a", Value{}); !errors.Is(err, store.ErrTxDone) {
		t.Errorf("tx used after Update: %v, want ErrTxDone", err)
	}
	_ = s.Close()
	if err := u.Update(context.Background(), func(store.Tx[Value]) error { return nil }); !errors.Is(err, store.ErrClosed) {
		t.Errorf("Update after Close: %v, want ErrClosed", err)
	}
}

// Writes made before and after the first List of a kind must both show in later
// reads, and the returned map must be the caller's own.
func testUpdateListSeesOwnWrites(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	u := updater(t, s)
	for _, k := range []string{"a", "b", "c", "d"} {
		mustSet(t, s, "k", k, Value{N: 1})
	}
	err := u.Update(context.Background(), func(tx store.Tx[Value]) error {
		set := func(k string, n int) {
			if _, err := tx.Set("k", k, Value{N: n}); err != nil {
				t.Error(err)
			}
		}
		del := func(k string) {
			if existed, _, err := tx.Delete("k", k); err != nil || !existed {
				t.Errorf("Delete(%q) = %v, %v", k, existed, err)
			}
		}
		check := func(want map[string]int, filters ...store.FilterFunc[Value]) {
			t.Helper()
			got, err := tx.List("k", filters...)
			ns := map[string]int{}
			for k, v := range got {
				ns[k] = v.N
			}
			if err != nil || !maps.Equal(ns, want) {
				t.Errorf("List = %v, %v, want %v", ns, err, want)
			}
			clear(got)
		}
		set("a", 2)
		del("b")
		check(map[string]int{"a": 2, "c": 1, "d": 1})
		set("c", 2)
		del("d")
		set("e", 2)
		check(map[string]int{"a": 2, "c": 2, "e": 2})
		check(map[string]int{"c": 2}, func(k string, v Value) bool { return k == "c" })
		if _, ok, err := tx.Get("k", "d"); ok || err != nil {
			t.Errorf("Get of a deleted key = %v, %v", ok, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Count(context.Background(), "k"); n != 3 {
		t.Errorf("%d entries after commit, want 3", n)
	}
}

// An Update that moves an entry between keys: a reader must always see exactly
// one of them.
func testUpdateIsAtomicToReaders(t *testing.T, cfg Config) {
	s := newStore(t, cfg)
	u := updater(t, s)
	ctx := context.Background()
	mustSet(t, s, "k", "a", Value{Name: "x"})
	done := make(chan struct{})
	go func() {
		defer close(done)
		from, to := "a", "b"
		for range 50 {
			err := u.Update(ctx, func(tx store.Tx[Value]) error {
				_, v, err := tx.Delete("k", from)
				if err != nil {
					return err
				}
				_, err = tx.Set("k", to, v)
				return err
			})
			if err != nil {
				t.Error(err)
				return
			}
			from, to = to, from
		}
	}()
	for {
		m, err := s.List(ctx, "k")
		if err != nil || len(m) != 1 {
			t.Errorf("List during Update = %v, %v, want one entry", m, err)
			<-done
			return
		}
		select {
		case <-done:
			return
		default:
		}
	}
}

func testUpdateHonoursOptions(t *testing.T, cfg Config) {
	if cfg.NewWithOptions == nil {
		t.Skip("backend does not support StoreOptions")
	}
	s := cfg.NewWithOptions(t, store.StoreOptions[Value]{
		ValidateFns: map[string]store.ValidateFunc[Value]{"k": func(v Value) error {
			if v.N < 0 {
				return ErrInvalid
			}
			return nil
		}},
		CompareFn: func(prev, next Value) bool { return prev.N == next.N },
	})
	t.Cleanup(func() { _ = s.Close() })
	u := updater(t, s)
	mustSet(t, s, "k", "a", Value{Name: "first", N: 1})
	err := u.Update(context.Background(), func(tx store.Tx[Value]) error {
		if _, err := tx.Set("k", "a", Value{N: -1}); !errors.Is(err, ErrInvalid) {
			t.Errorf("invalid value: %v, want ErrInvalid", err)
		}
		if res, err := tx.Set("k", "a", Value{Name: "second", N: 1}); err != nil || res != store.SetUnchanged {
			t.Errorf("value equal by CompareFn: %v, %v, want unchanged", res, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.Get(context.Background(), "k", "a"); v.Name != "first" {
		t.Errorf("stored %+v, want the first value", v)
	}
}

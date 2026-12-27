package gomap_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
	"github.com/zestor-dev/zestor/store/storetest"
)

func TestConformance(t *testing.T) {
	cfg := storetest.Config{
		New: func(t *testing.T) store.Store[storetest.Value] {
			return gomap.NewMemStore[storetest.Value](store.StoreOptions[storetest.Value]{})
		},
		NewWithOptions: func(t *testing.T, opts store.StoreOptions[storetest.Value]) store.Store[storetest.Value] {
			return gomap.NewMemStore[storetest.Value](opts)
		},
		// In-memory: events are queued synchronously with the write.
		EventDelay:  time.Second,
		SettleDelay: 100 * time.Millisecond,
	}
	storetest.Run(t, cfg)
	t.Run("Coalescing", func(t *testing.T) { storetest.RunCoalescing(t, cfg) })
}

// --- gomap-specific behaviour ------------------------------------------------

type item struct {
	Name string
	Tags []string
}

func newStore(t *testing.T) store.Store[item] {
	t.Helper()
	s := gomap.NewMemStore[item](store.StoreOptions[item]{})
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// GetAll copies the kind and key maps, so mutating the result cannot reach the
// store. (The values themselves are copied shallowly — see the method doc.)
func TestGetAllCopiesMaps(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if _, err := s.Set(ctx, "k", "a", item{Name: "a"}); err != nil {
		t.Fatal(err)
	}

	all, err := s.GetAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	all["k"]["b"] = item{Name: "injected"}
	delete(all, "k")

	if _, ok, _ := s.Get(ctx, "k", "b"); ok {
		t.Error("writing to the map returned by GetAll reached the store")
	}
	if n, _ := s.Count(ctx, "k"); n != 1 {
		t.Errorf("Count=%d after mutating GetAll's result, want 1", n)
	}
}

// Watch tolerates nil options, which a caller building an option slice
// dynamically can easily produce.
func TestWatchIgnoresNilOptions(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newStore(t)

	ch, err := s.Watch(ctx, "k", nil, store.WithBufferSize[item](8), nil)
	if err != nil {
		t.Fatalf("Watch with nil options: %v", err)
	}
	if _, err := s.Set(ctx, "k", "a", item{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	if ev := <-ch; ev.Name != "a" {
		t.Errorf("got event for %q, want a", ev.Name)
	}
}

// Delete and SetFn on a kind that was never written must not bring it into
// existence.
func TestMissingKindIsNotMaterialized(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	for _, kind := range []string{"never-1", "never-2", "never-3"} {
		if _, _, err := s.Delete(ctx, kind, "k"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetFn(ctx, kind, "k", func(v item) (item, error) { return v, nil }); err != store.ErrKeyNotFound {
			t.Fatalf("SetFn on a missing kind returned %v, want ErrKeyNotFound", err)
		}
	}

	all, err := s.GetAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Errorf("GetAll reports %d kinds after only reads and misses, want 0: %v", len(all), all)
	}
}

type target struct {
	Addresses []string
}

type counter struct {
	N int
}

// SetFn must copy nested data before changing it. A successful copy leaves the
// original backing array alone, stores the new value, and emits one update.
func TestSetFnCopyPreservesNestedSlice(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewMemStore[target](store.StoreOptions[target]{})
	t.Cleanup(func() { _ = s.Close() })

	addrs := make([]string, 1, 4)
	addrs[0] = "a"
	if _, err := s.Set(ctx, "targets", "k", target{Addresses: addrs}); err != nil {
		t.Fatal(err)
	}

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := s.Watch(watchCtx, "targets")
	if err != nil {
		t.Fatal(err)
	}

	changed, err := s.SetFn(ctx, "targets", "k", func(prev target) (target, error) {
		next := prev
		next.Addresses = append(slices.Clone(prev.Addresses), "b")
		return next, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("SetFn reported changed=false")
	}
	if !slices.Equal(addrs, []string{"a"}) {
		t.Fatalf("original backing array = %v, want [a]", addrs)
	}
	got, ok, err := s.Get(ctx, "targets", "k")
	if err != nil || !ok {
		t.Fatalf("Get: ok=%v err=%v", ok, err)
	}
	if !slices.Equal(got.Addresses, []string{"a", "b"}) {
		t.Fatalf("stored addresses = %v, want [a b]", got.Addresses)
	}

	select {
	case ev := <-ch:
		if ev.EventType != store.EventTypeUpdate || ev.Name != "k" {
			t.Fatalf("event = %+v, want update of k", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("missing update event")
	}
	select {
	case ev := <-ch:
		t.Fatalf("extra event %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
}

// A copied nested value stays unchanged when validation rejects the write.
func TestSetFnCopySurvivesValidationRejection(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewMemStore[target](store.StoreOptions[target]{
		ValidateFns: map[string]store.ValidateFunc[target]{
			"targets": func(v target) error {
				for _, addr := range v.Addresses {
					if addr == "" {
						return errors.New("empty address")
					}
				}
				return nil
			},
		},
	})
	t.Cleanup(func() { _ = s.Close() })

	if _, err := s.Set(ctx, "targets", "k", target{Addresses: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	_, err := s.SetFn(ctx, "targets", "k", func(prev target) (target, error) {
		next := prev
		next.Addresses = append(slices.Clone(prev.Addresses), "")
		return next, nil
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
	got, _, err := s.Get(ctx, "targets", "k")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Addresses, []string{"a"}) {
		t.Fatalf("stored addresses = %v after rejected SetFn, want [a]", got.Addresses)
	}
}

func TestSetFnCopyPointer(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewMemStore[*counter](store.StoreOptions[*counter]{})
	t.Cleanup(func() { _ = s.Close() })

	orig := &counter{N: 1}
	if _, err := s.Set(ctx, "k", "a", orig); err != nil {
		t.Fatal(err)
	}
	changed, err := s.SetFn(ctx, "k", "a", func(prev *counter) (*counter, error) {
		next := *prev
		next.N++
		return &next, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("SetFn reported changed=false")
	}
	if orig.N != 1 {
		t.Fatalf("original pointer N=%d, want 1", orig.N)
	}
	got, _, err := s.Get(ctx, "k", "a")
	if err != nil {
		t.Fatal(err)
	}
	if got.N != 2 {
		t.Fatalf("stored N=%d, want 2", got.N)
	}
}

func TestDumpIsSorted(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	for _, k := range []string{"c", "a", "b"} {
		if _, err := s.Set(ctx, "kind", k, item{Name: k}); err != nil {
			t.Fatal(err)
		}
	}

	var buf bytes.Buffer
	if err := s.(store.Dumper).Dump(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	if want := "kind:\n  a: "; !strings.HasPrefix(buf.String(), want) {
		t.Errorf("Dump() = %q, want it to start with %q", buf.String(), want)
	}
}

func TestPageHugeLimitOnSmallStore(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewMemStore[storetest.Value](store.StoreOptions[storetest.Value]{})
	t.Cleanup(func() { _ = s.Close() })
	p := s.(store.Pager[storetest.Value])

	if _, err := s.Set(ctx, "k", "a", storetest.Value{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(ctx, "k", "b", storetest.Value{Name: "b"}); err != nil {
		t.Fatal(err)
	}

	const huge = 1 << 20
	page, err := p.ListPage(ctx, "k", nil, huge)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 {
		t.Fatalf("ListPage len=%d, want 2", len(page))
	}
	keys, err := p.KeysPage(ctx, "k", nil, huge)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{"a", "b"}) {
		t.Fatalf("KeysPage = %v, want [a b]", keys)
	}
	all, err := p.GetAllPage(ctx, nil, huge)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("GetAllPage len=%d, want 2", len(all))
	}
}

func TestPageHugeLimitDoesNotReserveLimit(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewMemStore[int](store.StoreOptions[int]{})
	t.Cleanup(func() { _ = s.Close() })
	p := s.(store.Pager[int])

	const huge = 1 << 20
	// A limit this large used to reserve a heap of that capacity even when the
	// store was empty, which allocated tens of megabytes for a zero-length page.
	check := func(name string, fn func()) {
		t.Helper()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		delta := after.TotalAlloc - before.TotalAlloc
		if delta > 1<<20 {
			t.Errorf("%s allocated %d bytes for an empty page with limit %d", name, delta, huge)
		}
	}
	check("ListPage", func() {
		got, err := p.ListPage(ctx, "k", nil, huge)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("ListPage len=%d, want 0", len(got))
		}
	})
	check("KeysPage", func() {
		got, err := p.KeysPage(ctx, "k", nil, huge)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("KeysPage len=%d, want 0", len(got))
		}
	})
	check("GetAllPage", func() {
		got, err := p.GetAllPage(ctx, nil, huge)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("GetAllPage len=%d, want 0", len(got))
		}
	})
}

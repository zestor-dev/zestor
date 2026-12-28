package remote

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

// A NaN is not equal to itself. That is not a concurrent write.
func TestRemoteSetFnNaN(t *testing.T) {
	t.Run("scalar", func(t *testing.T) {
		testSetFnNaN(t, math.NaN(), 42.0, func(v float64) bool { return v == 42 })
	})
	t.Run("nested", func(t *testing.T) {
		type nested struct{ F map[string][]float64 }
		testSetFnNaN(t,
			nested{map[string][]float64{"a": {1, math.NaN()}, "b": {2}, "c": {math.NaN()}}},
			nested{map[string][]float64{"a": {42}}},
			func(v nested) bool { return len(v.F) == 1 && v.F["a"][0] == 42 })
	})
	t.Run("any", func(t *testing.T) {
		testSetFnNaN[any](t, []any{math.NaN()}, "done", func(v any) bool { return v == "done" })
	})
}

func testSetFnNaN[T any](t *testing.T, from, to T, stored func(T) bool) {
	ctx := t.Context()
	backend := gomap.NewMemStore(store.StoreOptions[T]{})
	client := serveClient(t, backend, &codec.YAML{})
	if _, err := backend.Set(ctx, "k", "a", from); err != nil {
		t.Fatal(err)
	}
	calls := 0
	changed, err := client.SetFn(ctx, "k", "a", func(T) (T, error) {
		if calls++; calls > 5 {
			return to, errors.New("fn keeps running without another writer")
		}
		return to, nil
	})
	if err != nil || !changed || calls != 1 {
		t.Fatalf("SetFn = %v, %v after %d calls, want true after 1", changed, err, calls)
	}
	if v, _, err := backend.Get(ctx, "k", "a"); err != nil || !stored(v) {
		t.Errorf("stored %v, %v, want %v", v, err, to)
	}
}

// A real concurrent write is still a conflict, and the context ends the retries.
func TestRemoteSetFnNaNConflict(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	backend := gomap.NewMemStore(store.StoreOptions[float64]{})
	client := serveClient(t, backend, &codec.YAML{})
	put := func(v float64) {
		if _, err := backend.Set(t.Context(), "k", "a", v); err != nil {
			t.Error(err)
		}
	}
	put(math.NaN())
	calls := 0
	changed, err := client.SetFn(ctx, "k", "a", func(v float64) (float64, error) {
		if calls++; calls == 1 {
			put(7)
		}
		return v + 1, nil
	})
	if err != nil || !changed || calls != 2 {
		t.Fatalf("SetFn = %v, %v after %d calls, want true after 2", changed, err, calls)
	}
	if v, _, _ := backend.Get(ctx, "k", "a"); v != 8 {
		t.Errorf("stored %v, want 8", v)
	}

	put(math.NaN())
	calls = 0
	changed, err = client.SetFn(ctx, "k", "a", func(v float64) (float64, error) {
		if calls++; calls == 3 {
			cancel()
		}
		put(float64(calls)) // always another writer
		return v + 100, nil
	})
	if !errors.Is(err, context.Canceled) || changed || calls != 3 {
		t.Errorf("SetFn = %v, %v after %d calls, want context.Canceled after 3", changed, err, calls)
	}
}

package postgres_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/postgres"
)

// PostgreSQL aborts a transaction on the first failed query. An Update whose
// callback ignores that error must still fail, and write nothing.
func TestUpdateFailsAfterIgnoredDatabaseError(t *testing.T) {
	ctx := context.Background()
	s := newStore[int](t, nextNamespace())
	err := s.(store.Updater[int]).Update(ctx, func(tx store.Tx[int]) error {
		if _, err := tx.Set("k", "a", 1); err != nil {
			return err
		}
		if _, err := tx.Set("k", "nul\x00byte", 1); err == nil {
			t.Error("a key with a NUL byte was accepted")
		}
		return nil
	})
	if err == nil {
		t.Error("Update succeeded after a failed query")
	}
	if n, err := s.Count(ctx, "k"); n != 0 || err != nil {
		t.Errorf("Count = %d, %v, want 0", n, err)
	}
}

// More changes than one outbox read returns, in an order that is not key order.
func TestLargeUpdateKeepsWriteOrder(t *testing.T) {
	const n = 700
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newStore[int](t, nextNamespace())
	ch, err := s.Watch(ctx, "k", store.WithBufferSize[int](n))
	if err != nil {
		t.Fatal(err)
	}
	key := func(i int) string { return fmt.Sprintf("k%04d", n-i) }
	err = s.(store.Updater[int]).Update(ctx, func(tx store.Tx[int]) error {
		if _, err := tx.List("k"); err != nil {
			return err
		}
		for i := range n {
			if _, err := tx.Set("k", key(i), i); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	timeout := time.After(20 * time.Second)
	for i := range n {
		select {
		case ev := <-ch:
			if ev == nil || ev.EventType != store.EventTypeCreate || ev.Name != key(i) || ev.Object != i {
				t.Fatalf("event %d = %+v, want create of %s", i, ev, key(i))
			}
		case <-timeout:
			t.Fatalf("got %d events, want %d", i, n)
		}
	}
}

// tx.Set follows Set: without a CompareFn it replaces a value that no longer
// decodes. Whatever needs the old value fails and leaves it alone.
func TestUpdateReplacesUndecodableValue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opts := postgres.Options{ConnString: getPostgresConn(), Codec: &codec.JSON{}, Namespace: nextNamespace()}
	texts := newStore[string](t, opts.Namespace)
	defer texts.Close()
	ints := func(same store.CompareFunc[int]) store.Store[int] {
		s, err := postgres.NewWithStoreOptions(ctx, opts, store.StoreOptions[int]{CompareFn: same})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	for _, key := range []string{"bad", "bad2"} {
		if _, err := texts.Set(ctx, "k", key, "text"); err != nil {
			t.Fatal(err)
		}
	}
	update := func(s store.Store[int], fn func(tx store.Tx[int]) error) error {
		return s.(store.Updater[int]).Update(ctx, fn)
	}

	setBad := func(tx store.Tx[int]) error { _, err := tx.Set("k", "bad", 1); return err }
	compared := ints(func(prev, next int) bool { return prev == next })
	if _, err := compared.Set(ctx, "k", "bad", 1); err == nil {
		t.Error("Set with a CompareFn did not need the old value")
	}
	if err := update(compared, setBad); err == nil {
		t.Error("tx.Set with a CompareFn did not need the old value")
	}

	s := ints(nil)
	ch, err := s.Watch(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if err := update(s, func(tx store.Tx[int]) error {
		_, _, err := tx.Delete("k", "bad")
		return err
	}); err == nil {
		t.Error("tx.Delete did not need the old value")
	}
	if err := update(s, func(tx store.Tx[int]) error {
		if err := setBad(tx); err != nil {
			t.Errorf("tx.Set: %v", err)
		}
		_, _, err := tx.Delete("k", "bad")
		if err != nil {
			t.Errorf("tx.Delete of the new value: %v", err)
		}
		return nil
	}); err == nil {
		t.Error("an Update that deletes the value overall succeeded")
	}
	if v, _, err := texts.Get(ctx, "k", "bad"); v != "text" || err != nil {
		t.Fatalf("a failed Update left %q, %v", v, err)
	}

	// The callback looks at the values first, and repairs what it cannot read.
	if err := update(s, func(tx store.Tx[int]) error {
		if _, err := tx.List("k"); err == nil {
			t.Error("tx.List hid an undecodable value")
		}
		for i, key := range []string{"bad", "bad2"} {
			if _, _, err := tx.Get("k", key); err == nil {
				t.Errorf("tx.Get(%q) hid an undecodable value", key)
			}
			if res, err := tx.Set("k", key, i+1); res != store.SetUpdated || err != nil {
				t.Errorf("tx.Set(%q) = %v, %v", key, res, err)
			}
			if v, ok, err := tx.Get("k", key); v != i+1 || !ok || err != nil {
				t.Errorf("tx.Get(%q) = %d, %v, %v", key, v, ok, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got, err := s.List(ctx, "k"); err != nil || len(got) != 2 || got["bad"] != 1 || got["bad2"] != 2 {
		t.Errorf("List = %v, %v", got, err)
	}
	for i, key := range []string{"bad", "bad2"} {
		select {
		case ev := <-ch:
			if ev.EventType != store.EventTypeUpdate || ev.Name != key || ev.Object != i+1 {
				t.Errorf("event %+v, want an update of %s to %d", ev, key, i+1)
			}
		case <-ctx.Done():
			t.Fatal("no event")
		}
	}
}

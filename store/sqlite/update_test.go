package sqlite_test

import (
	"context"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/sqlite"
)

// writeMu does not cover another process. A second store on the same file
// stands in for one: if it writes after fn has read, the Update must fail
// rather than store something decided on old data.
func TestUpdateFailsWhenAnotherProcessWrites(t *testing.T) {
	ctx := context.Background()
	opts := sqlite.Options{DSN: dsn(t), Codec: &codec.JSON{}}
	open := func() store.Store[int] {
		s, err := sqlite.New[int](ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	a, b := open(), open()
	if _, err := a.Set(ctx, "k", "n", 1); err != nil {
		t.Fatal(err)
	}
	conflict := true
	update := func() error {
		return a.(store.Updater[int]).Update(ctx, func(tx store.Tx[int]) error {
			n, _, err := tx.Get("k", "n")
			if err != nil {
				return err
			}
			if conflict {
				if _, err := b.Set(ctx, "k", "n", 10); err != nil {
					t.Error(err)
				}
			}
			_, err = tx.Set("k", "seen", n)
			return err
		})
	}
	if err := update(); err == nil {
		t.Error("Update succeeded on data another process had changed")
	} else {
		t.Logf("conflict reported as: %v", err)
	}
	if _, ok, err := a.Get(ctx, "k", "seen"); ok || err != nil {
		t.Errorf("a failed Update left a write behind (%v, %v)", ok, err)
	}
	conflict = false
	if err := update(); err != nil {
		t.Fatalf("second try: %v", err)
	}
	if n, _, _ := a.Get(ctx, "k", "seen"); n != 10 {
		t.Errorf("stored %d, want 10", n)
	}
}

// tx.Set follows Set: without a CompareFn it replaces a value that no longer
// decodes. Whatever needs the old value fails and leaves it alone.
func TestUpdateReplacesUndecodableValue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opts := sqlite.Options{DSN: dsn(t), Codec: &codec.JSON{}}
	texts, err := sqlite.New[string](ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer texts.Close()
	ints := func(same store.CompareFunc[int]) store.Store[int] {
		s, err := sqlite.NewWithStoreOptions(ctx, opts, store.StoreOptions[int]{CompareFn: same})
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

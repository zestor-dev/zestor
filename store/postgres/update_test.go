package postgres_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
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

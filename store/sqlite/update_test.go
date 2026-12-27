package sqlite_test

import (
	"context"
	"testing"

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

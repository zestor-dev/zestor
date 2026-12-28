package sqlite

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
)

func openFault(t *testing.T, c codec.Codec, so store.StoreOptions[int]) store.Store[int] {
	t.Helper()
	s, err := NewWithStoreOptions(context.Background(), Options{
		DSN: "file:" + filepath.Join(t.TempDir(), "f.db"), Codec: c,
	}, so)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.Set(context.Background(), "k", "a", 1); err != nil {
		t.Fatal(err)
	}
	return s
}

func exec(t *testing.T, s store.Store[int], query string) {
	t.Helper()
	if _, err := s.(*sqLiteStore[int]).db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func corrupt(t *testing.T, s store.Store[int]) {
	exec(t, s, `UPDATE zestor_kv SET value = CAST('{' AS BLOB)`)
}

func refuseWrites(t *testing.T, s store.Store[int]) (allow func()) {
	for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
		exec(t, s, `CREATE TRIGGER refuse_`+op+` AFTER `+op+` ON zestor_kv BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	}
	return func() {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			exec(t, s, `DROP TRIGGER refuse_`+op)
		}
	}
}

func hideTable(t *testing.T, s store.Store[int]) (restore func()) {
	exec(t, s, `ALTER TABLE zestor_kv RENAME TO hidden`)
	return func() { exec(t, s, `ALTER TABLE hidden RENAME TO zestor_kv`) }
}

// calls has every method of the store, on key "a" of kind "k".
func calls(s store.Store[int]) map[string]func(ctx context.Context) error {
	p, u := s.(store.Pager[int]), s.(store.Updater[int])
	return map[string]func(ctx context.Context) error{
		"Get":        func(ctx context.Context) error { _, _, err := s.Get(ctx, "k", "a"); return err },
		"List":       func(ctx context.Context) error { _, err := s.List(ctx, "k"); return err },
		"Count":      func(ctx context.Context) error { _, err := s.Count(ctx, "k"); return err },
		"Keys":       func(ctx context.Context) error { _, err := s.Keys(ctx, "k"); return err },
		"Values":     func(ctx context.Context) error { _, err := s.Values(ctx, "k"); return err },
		"GetAll":     func(ctx context.Context) error { _, err := s.GetAll(ctx); return err },
		"ListPage":   func(ctx context.Context) error { _, err := p.ListPage(ctx, "k", nil, 1); return err },
		"KeysPage":   func(ctx context.Context) error { _, err := p.KeysPage(ctx, "k", nil, 1); return err },
		"GetAllPage": func(ctx context.Context) error { _, err := p.GetAllPage(ctx, nil, 1); return err },
		"Dump":       func(ctx context.Context) error { return s.(store.Dumper).Dump(ctx, io.Discard) },
		"Watch": func(ctx context.Context) error {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			_, err := s.Watch(ctx, "k", store.WithInitialReplay[int]())
			return err
		},
		"Set":     func(ctx context.Context) error { _, err := s.Set(ctx, "k", "a", 2); return err },
		"SetMany": func(ctx context.Context) error { return s.SetMany(ctx, "k", map[string]int{"a": 2, "b": 2}) },
		"SetFn": func(ctx context.Context) error {
			_, err := s.SetFn(ctx, "k", "a", func(int) (int, error) { return 2, nil })
			return err
		},
		"Delete": func(ctx context.Context) error { _, _, err := s.Delete(ctx, "k", "a"); return err },
		"Update/Get": func(ctx context.Context) error {
			return u.Update(ctx, func(tx store.Tx[int]) error { _, _, err := tx.Get("k", "a"); return err })
		},
		"Update/List": func(ctx context.Context) error {
			return u.Update(ctx, func(tx store.Tx[int]) error { _, err := tx.List("k"); return err })
		},
		"Update/Set": func(ctx context.Context) error {
			return u.Update(ctx, func(tx store.Tx[int]) error { _, err := tx.Set("k", "a", 2); return err })
		},
		"Update/Delete": func(ctx context.Context) error {
			return u.Update(ctx, func(tx store.Tx[int]) error { _, _, err := tx.Delete("k", "a"); return err })
		},
	}
}

var writes = []string{"Set", "SetMany", "SetFn", "Delete", "Update/Set", "Update/Delete"}

// failingCodec cannot encode 2.
type failingCodec struct{ codec.JSON }

var errEncode = errors.New("cannot encode")

func (c *failingCodec) Marshal(v any) ([]byte, error) {
	if v == 2 {
		return nil, errEncode
	}
	return c.JSON.Marshal(v)
}

type fullWriter struct{}

func (fullWriter) Write([]byte) (int, error) { return 0, io.ErrShortWrite }

// intact checks that kind k holds only a=1, and that the store still writes.
func intact(t *testing.T, s store.Store[int]) {
	t.Helper()
	ctx := context.Background()
	if got, err := s.List(ctx, "k"); err != nil || len(got) != 1 || got["a"] != 1 {
		t.Errorf("after the failure the kind holds %v, %v; want a=1", got, err)
	}
	if _, err := s.Set(ctx, "after", "x", 1); err != nil {
		t.Errorf("the store no longer writes: %v", err)
	}
}

func TestCancelledContextStopsEveryMethod(t *testing.T) {
	s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, call := range calls(s) {
		if err := call(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("%s = %v", name, err)
		}
	}
	intact(t, s)
}

// A stored value that no longer decodes fails every method that returns it,
// and none of them touches it. Writing a new value repairs it.
func TestUndecodableValue(t *testing.T) {
	ctx := context.Background()
	for name := range calls(openFault(t, &codec.JSON{}, store.StoreOptions[int]{})) {
		t.Run(name, func(t *testing.T) {
			s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{})
			corrupt(t, s)
			err := calls(s)[name](ctx)
			switch name {
			case "Count", "Keys", "KeysPage", "Dump":
				if err != nil {
					t.Errorf("does not need the value, but failed: %v", err)
				}
			case "Set", "SetMany", "Update/Set":
				if err != nil {
					t.Fatalf("cannot replace the value: %v", err)
				}
				if v, _, err := s.Get(ctx, "k", "a"); v != 2 || err != nil {
					t.Errorf("a = %d, %v", v, err)
				}
				return
			default:
				if err == nil {
					t.Error("no error")
				}
			}
			if n, err := s.Count(ctx, "k"); n != 1 || err != nil {
				t.Errorf("%d keys, %v", n, err)
			}
		})
	}
	// A CompareFn has to see the old value.
	s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{CompareFn: func(a, b int) bool { return a == b }})
	corrupt(t, s)
	for _, name := range writes {
		if err := calls(s)[name](ctx); err == nil {
			t.Errorf("%s with a CompareFn succeeded", name)
		}
	}
}

func TestUnencodableValueWritesNothing(t *testing.T) {
	for _, cmp := range []store.CompareFunc[int]{nil, func(a, b int) bool { return a == b }} {
		s := openFault(t, &failingCodec{}, store.StoreOptions[int]{CompareFn: cmp})
		for _, name := range []string{"Set", "SetMany", "SetFn", "Update/Set"} {
			if err := calls(s)[name](context.Background()); !errors.Is(err, errEncode) {
				t.Errorf("%s = %v", name, err)
			}
		}
		intact(t, s)
	}
}

// The database refuses the statement that writes. Nothing may be stored, no
// event sent, and no lock or transaction left behind.
func TestFailedWriteLeavesNothingBehind(t *testing.T) {
	ctx := context.Background()
	for _, cmp := range []store.CompareFunc[int]{nil, func(a, b int) bool { return a == b }} {
		s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{CompareFn: cmp})
		ch, err := s.Watch(t.Context(), "k")
		if err != nil {
			t.Fatal(err)
		}
		allow := refuseWrites(t, s)
		for _, name := range writes {
			if err := calls(s)[name](ctx); err == nil || !strings.Contains(err.Error(), "refused") {
				t.Errorf("%s = %v", name, err)
			}
		}
		allow()
		intact(t, s)
		if _, err := s.Set(ctx, "k", "marker", 1); err != nil {
			t.Fatal(err)
		}
		if ev := <-ch; ev.Name != "marker" {
			t.Errorf("a failed write sent %+v", ev)
		}
	}
}

// Without its table every method reports the database's error.
func TestMissingTable(t *testing.T) {
	ctx := context.Background()
	s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{})
	restore := hideTable(t, s)
	for name, call := range calls(s) {
		if err := call(ctx); err == nil {
			t.Errorf("%s succeeded without a table", name)
		}
	}
	restore()
	intact(t, s)
}

func TestDumpReportsWriteErrors(t *testing.T) {
	s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{})
	if err := s.(store.Dumper).Dump(context.Background(), fullWriter{}); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("Dump = %v", err)
	}
}

func TestOpenErrors(t *testing.T) {
	ctx := context.Background()
	for name, dsn := range map[string]string{
		"missing directory": "file:" + filepath.Join(t.TempDir(), "no", "such", "x.db"),
		"bad pragma":        "file:" + filepath.Join(t.TempDir(), "x.db") + "?_pragma=busy_timeout(",
	} {
		for _, noWAL := range []bool{false, true} {
			if _, err := New[int](ctx, Options{DSN: dsn, Codec: &codec.JSON{}, DisableWAL: noWAL}); err == nil {
				t.Errorf("%s (DisableWAL=%v): no error", name, noWAL)
			}
		}
	}
}

// A write whose context ends part way returns the context's error, wherever it
// was, and leaves the file unlocked for the next one. No BusyTimeout is set, so
// that a lock left behind is an error and not a delay.
func TestWriteCancelledPartWay(t *testing.T) {
	s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{})
	many := func(n int) map[string]int {
		m := map[string]int{}
		for i := range 20 {
			m[strings.Repeat("b", i+1)] = n
		}
		return m
	}
	for name, write := range map[string]func(ctx context.Context, n int) error{
		"Set":     func(ctx context.Context, n int) error { _, err := s.Set(ctx, "k", "a", n); return err },
		"SetSame": func(ctx context.Context, n int) error { _, err := s.Set(ctx, "k", "same", 1); return err },
		"SetFn": func(ctx context.Context, n int) error {
			_, err := s.SetFn(ctx, "k", "a", func(int) (int, error) { return n, nil })
			return err
		},
		"SetMany": func(ctx context.Context, n int) error { return s.SetMany(ctx, "k", many(n)) },
		"Delete":  func(ctx context.Context, n int) error { _, _, err := s.Delete(ctx, "k", "b"); return err },
		"Update": func(ctx context.Context, n int) error {
			return s.(store.Updater[int]).Update(ctx, func(tx store.Tx[int]) error {
				for k := range many(n) {
					if _, err := tx.Set("k", k, n); err != nil {
						return err
					}
				}
				return nil
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			if err := write(context.Background(), -1); err != nil {
				t.Fatal(err)
			}
			took := time.Since(start) + time.Microsecond
			cancelled := 0
			for n := range 60 {
				ctx, cancel := context.WithCancel(context.Background())
				timer := time.AfterFunc(rand.N(took), cancel)
				err := write(ctx, n)
				timer.Stop()
				cancel()
				if errors.Is(err, context.Canceled) {
					cancelled++
				} else if err != nil {
					t.Fatalf("write %d returned %v, want context.Canceled", n, err)
				}
				if _, err := s.Set(context.Background(), "k", "other", n); err != nil {
					t.Fatalf("the write after write %d: %v", n, err)
				}
			}
			t.Logf("%d of 60 cancelled", cancelled)
		})
	}
}

// The wait for another process's lock ends with the context, not BusyTimeout.
func TestWaitForLockEndsWithContext(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "f.db")
	open := func() *sqLiteStore[int] {
		s, err := New[int](context.Background(), Options{DSN: dsn, Codec: &codec.JSON{}, BusyTimeout: 30 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s.(*sqLiteStore[int])
	}
	holder, s := open(), open()
	tx, err := holder.begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := s.Set(ctx, "k", "a", 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Set returned %v, want context.DeadlineExceeded", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("Set returned after %v, long after its deadline", took)
	}
	tx.end()
	if _, err := s.Set(context.Background(), "k", "a", 1); err != nil {
		t.Errorf("Set after the lock was released: %v", err)
	}
}

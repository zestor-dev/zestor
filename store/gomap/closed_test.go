package gomap_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

// Every method must refuse a cancelled context and a closed store.
func TestEveryMethodChecksContextAndClosed(t *testing.T) {
	calls := map[string]func(ctx context.Context, s store.Store[int]) error{
		"Get":    func(ctx context.Context, s store.Store[int]) error { _, _, err := s.Get(ctx, "k", "a"); return err },
		"List":   func(ctx context.Context, s store.Store[int]) error { _, err := s.List(ctx, "k"); return err },
		"Keys":   func(ctx context.Context, s store.Store[int]) error { _, err := s.Keys(ctx, "k"); return err },
		"Values": func(ctx context.Context, s store.Store[int]) error { _, err := s.Values(ctx, "k"); return err },
		"Count":  func(ctx context.Context, s store.Store[int]) error { _, err := s.Count(ctx, "k"); return err },
		"GetAll": func(ctx context.Context, s store.Store[int]) error { _, err := s.GetAll(ctx); return err },
		"Set":    func(ctx context.Context, s store.Store[int]) error { _, err := s.Set(ctx, "k", "a", 2); return err },
		"SetMany": func(ctx context.Context, s store.Store[int]) error {
			return s.SetMany(ctx, "k", map[string]int{"a": 2})
		},
		"SetFn": func(ctx context.Context, s store.Store[int]) error {
			_, err := s.SetFn(ctx, "k", "a", func(int) (int, error) { return 2, nil })
			return err
		},
		"Delete": func(ctx context.Context, s store.Store[int]) error { _, _, err := s.Delete(ctx, "k", "a"); return err },
		"Dump":   func(ctx context.Context, s store.Store[int]) error { return s.(store.Dumper).Dump(ctx, io.Discard) },
		"ListPage": func(ctx context.Context, s store.Store[int]) error {
			_, err := s.(store.Pager[int]).ListPage(ctx, "k", nil, 1)
			return err
		},
		"KeysPage": func(ctx context.Context, s store.Store[int]) error {
			_, err := s.(store.Pager[int]).KeysPage(ctx, "k", nil, 1)
			return err
		},
		"GetAllPage": func(ctx context.Context, s store.Store[int]) error {
			_, err := s.(store.Pager[int]).GetAllPage(ctx, nil, 1)
			return err
		},
		"Update": func(ctx context.Context, s store.Store[int]) error {
			return s.(store.Updater[int]).Update(ctx, func(tx store.Tx[int]) error {
				_, err := tx.Set("k", "a", 2)
				return err
			})
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			s := gomap.NewMemStore[int](store.StoreOptions[int]{})
			set(t, s, "a", 1)
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			if err := call(cancelled, s); !errors.Is(err, context.Canceled) {
				t.Errorf("cancelled context: %v", err)
			}
			if v, _, _ := s.Get(context.Background(), "k", "a"); v != 1 {
				t.Errorf("a cancelled call changed the value to %d", v)
			}
			if err := call(context.Background(), s); err != nil {
				t.Errorf("open store: %v", err)
			}
			must(t, s.Close())
			if err := call(context.Background(), s); !errors.Is(err, store.ErrClosed) {
				t.Errorf("closed store: %v", err)
			}
		})
	}
}

func TestUpdateCancelledInsideCommitsNothing(t *testing.T) {
	s := newStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	err := s.(store.Updater[item]).Update(ctx, func(tx store.Tx[item]) error {
		_, err := tx.Set("k", "a", item{Name: "a"})
		cancel()
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Update = %v", err)
	}
	if n, _ := s.Count(context.Background(), "k"); n != 0 {
		t.Errorf("%d keys stored", n)
	}
}

// Functions the caller supplies can be slow. Reads must not wait for them.
func TestReadsContinueDuringSlowWrites(t *testing.T) {
	ctx := context.Background()
	var s store.Store[int]
	// inside is called from each function that runs during a write.
	inside := func() {
		done := make(chan error, 1)
		go func() {
			_, _, err := s.Get(ctx, "k", "a")
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Get waited for the write")
		}
	}
	s = gomap.NewMemStore(store.StoreOptions[int]{
		CompareFn:   func(a, b int) bool { inside(); return a == b },
		ValidateFns: map[string]store.ValidateFunc[int]{"k": func(int) error { inside(); return nil }},
	})
	defer s.Close()
	if _, err := s.Set(ctx, "k", "a", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(ctx, "k", "a", 2); err != nil {
		t.Fatal(err)
	}
	must(t, s.SetMany(ctx, "k", map[string]int{"a": 3, "b": 1}))
	if _, err := s.SetFn(ctx, "k", "a", func(v int) (int, error) { inside(); return v + 1, nil }); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.Get(ctx, "k", "a"); v != 4 {
		t.Errorf("a = %d, want 4", v)
	}
}

func TestSetManyNothing(t *testing.T) {
	s := newStore(t)
	if err := s.SetMany(context.Background(), "k", nil); err != nil {
		t.Error(err)
	}
	if all, _ := s.GetAll(context.Background()); len(all) != 0 {
		t.Errorf("stored %v", all)
	}
}

var errFull = errors.New("full")

type fullWriter struct{}

func (fullWriter) Write([]byte) (int, error) { return 0, errFull }

func TestDumpReportsWriteErrors(t *testing.T) {
	// Dump writes through a 4 KB buffer, so the size of the data decides which
	// of its writes sees the error.
	ctx := context.Background()
	longKind := strings.Repeat("x", store.MaxKindLen-1)
	for name, data := range map[string]map[string]item{
		"at the end": {"k": {}},
		"on a value": {"k": {Name: strings.Repeat("x", 5000)}},
		"on a kind":  {longKind + "1": {}, longKind + "2": {}, longKind + "3": {}, longKind + "4": {}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			for kind, v := range data {
				if _, err := s.Set(ctx, kind, "a", v); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.(store.Dumper).Dump(ctx, fullWriter{}); !errors.Is(err, errFull) {
				t.Errorf("Dump = %v", err)
			}
		})
	}
}

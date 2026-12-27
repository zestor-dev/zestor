package sqlite_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/sqlite"
)

// Two stores on one file stand for two processes. A write has to wait for the
// other's, up to BusyTimeout, and must not lose it.
func TestWritersInTwoStoresWaitForEachOther(t *testing.T) {
	const rounds = 50
	ctx := context.Background()
	dsn := "file:" + filepath.Join(t.TempDir(), "shared.db")
	stores := make([]store.Store[int], 2)
	for i := range stores {
		s, err := sqlite.New[int](ctx, sqlite.Options{DSN: dsn, Codec: &codec.JSON{}, BusyTimeout: 30 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		stores[i] = s
	}
	seed := map[string]int{"fn": 0, "tx": 0}
	if err := stores[0].SetMany(ctx, "k", seed); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for w, s := range stores {
		own := fmt.Sprint("own", w)
		for name, write := range map[string]func(i int) error{
			"SetFn": func(int) error {
				_, err := s.SetFn(ctx, "k", "fn", func(v int) (int, error) { return v + 1, nil })
				return err
			},
			"Update": func(int) error {
				return s.(store.Updater[int]).Update(ctx, func(tx store.Tx[int]) error {
					v, _, err := tx.Get("k", "tx")
					if err == nil {
						_, err = tx.Set("k", "tx", v+1)
					}
					return err
				})
			},
			"SetMany": func(i int) error { return s.SetMany(ctx, "k", map[string]int{"many": 2*i + w}) },
			"Delete": func(i int) error {
				if _, err := s.Set(ctx, "k", own, i); err != nil {
					return err
				}
				existed, _, err := s.Delete(ctx, "k", own)
				if err == nil && !existed {
					err = fmt.Errorf("%s was not there", own)
				}
				return err
			},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range rounds {
					if err := write(i); err != nil {
						t.Errorf("%s: %v", name, err)
						return
					}
				}
			}()
		}
	}
	wg.Wait()
	for _, key := range []string{"fn", "tx"} {
		if v, _, err := stores[0].Get(ctx, "k", key); err != nil || v != len(stores)*rounds {
			t.Errorf("%s = %d, %v; want %d", key, v, err, len(stores)*rounds)
		}
	}
}

func TestDSNKeepsItsOwnTxlock(t *testing.T) {
	_, err := sqlite.New[int](context.Background(), sqlite.Options{
		DSN: "file:" + filepath.Join(t.TempDir(), "x.db") + "?_txlock=nonsense", Codec: &codec.JSON{},
	})
	if err == nil {
		t.Error("the DSN's _txlock was replaced")
	}
}

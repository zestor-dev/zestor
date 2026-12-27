package gomap_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

func TestReadsContinueDuringUpdate(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewMemStore[int](store.StoreOptions[int]{})
	defer s.Close()
	if _, err := s.Set(ctx, "k", "a", 1); err != nil {
		t.Fatal(err)
	}
	err := s.(store.Updater[int]).Update(ctx, func(tx store.Tx[int]) error {
		if _, err := tx.Set("k", "a", 2); err != nil {
			return err
		}
		got := make(chan int, 1)
		go func() {
			v, _, _ := s.Get(ctx, "k", "a")
			got <- v
		}()
		select {
		case v := <-got:
			if v != 1 {
				t.Errorf("reader saw %d before the commit, want 1", v)
			}
		case <-time.After(5 * time.Second):
			return errors.New("a read waited for the callback")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestUpdateKeepsIndexAndDropsEmptyKinds(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewIndexedMemStore[int](store.StoreOptions[int]{})
	defer s.Close()
	if err := s.SetMany(ctx, "k", map[string]int{"b": 1, "d": 1, "f": 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMany(ctx, "gone", map[string]int{"x": 1, "y": 1}); err != nil {
		t.Fatal(err)
	}
	err := s.(store.Updater[int]).Update(ctx, func(tx store.Tx[int]) error {
		var errs []error
		for _, k := range []string{"e", "a", "d"} {
			_, err := tx.Set("k", k, 2)
			errs = append(errs, err)
		}
		for _, kk := range [][2]string{{"k", "f"}, {"k", "b"}, {"gone", "y"}, {"gone", "x"}, {"none", "z"}} {
			_, _, err := tx.Delete(kk[0], kk[1])
			errs = append(errs, err)
		}
		return errors.Join(errs...)
	})
	if err != nil {
		t.Fatal(err)
	}
	keys, err := s.(store.Pager[int]).KeysPage(ctx, "k", nil, 10)
	if want := []string{"a", "d", "e"}; err != nil || !slices.Equal(keys, want) {
		t.Errorf("KeysPage = %q, %v, want %q", keys, err, want)
	}
	if all, _ := s.GetAll(ctx); len(all) != 1 {
		t.Errorf("GetAll = %v, want only kind k", all)
	}
}

func TestUpdateRacesWithClose(t *testing.T) {
	ctx := context.Background()
	for range 100 {
		s := gomap.NewMemStore[int](store.StoreOptions[int]{})
		var wg sync.WaitGroup
		for g := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 20 {
					err := s.(store.Updater[int]).Update(ctx, func(tx store.Tx[int]) error {
						if _, err := tx.List("k"); err != nil {
							return err
						}
						_, err := tx.Set("k", fmt.Sprint(g, i), i)
						return err
					})
					if err != nil && !errors.Is(err, store.ErrClosed) {
						t.Error(err)
					}
					if _, err := s.List(ctx, "k"); err != nil && !errors.Is(err, store.ErrClosed) {
						t.Error(err)
					}
				}
			}()
		}
		_ = s.Close()
		wg.Wait()
	}
}

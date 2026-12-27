package gomap_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

func BenchmarkUpdate(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{1, 100, 10_000} {
		b.Run(fmt.Sprintf("keys=%d", n), func(b *testing.B) {
			s := gomap.NewMemStore[int](store.StoreOptions[int]{})
			defer s.Close()
			keys := make([]string, n)
			for i := range keys {
				keys[i] = fmt.Sprintf("k%05d", i)
			}
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				err := s.(store.Updater[int]).Update(ctx, func(tx store.Tx[int]) error {
					for _, k := range keys {
						if _, err := tx.Set("k", k, i); err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

package txn

import (
	"fmt"
	"testing"

	"github.com/zestor-dev/zestor/store"
)

// memBackend does as little as possible, so the cost measured is that of Tx.
type memBackend map[string]Entry[int]

func (m memBackend) Get(_, key string) (Entry[int], bool, error) {
	e, ok := m[key]
	return e, ok, nil
}
func (m memBackend) List(string) (map[string]Entry[int], error) { return m, nil }
func (m memBackend) Prepare(_ string, v int) (Entry[int], error) {
	return Entry[int]{Value: v}, nil
}
func (m memBackend) Same(prev, next Entry[int]) (bool, error) { return prev.Value == next.Value, nil }

// One operation is a whole transaction over n stored keys, up to its Changes.
func BenchmarkTx(b *testing.B) {
	set := func(tx *Tx[int], keys []string, v int) error {
		for _, k := range keys {
			if _, err := tx.Set("k", k, v); err != nil {
				return err
			}
		}
		return nil
	}
	for _, bc := range []struct {
		name string
		run  func(tx *Tx[int], keys []string) error
	}{
		{"get", func(tx *Tx[int], keys []string) error {
			for _, k := range keys {
				if _, _, err := tx.Get("k", k); err != nil {
					return err
				}
			}
			return nil
		}},
		{"set", func(tx *Tx[int], keys []string) error { return set(tx, keys, 1) }},
		{"set twice", func(tx *Tx[int], keys []string) error {
			if err := set(tx, keys, 1); err != nil {
				return err
			}
			return set(tx, keys, 2)
		}},
		{"list, set, list", func(tx *Tx[int], keys []string) error {
			if _, err := tx.List("k"); err != nil {
				return err
			}
			if err := set(tx, keys, 1); err != nil {
				return err
			}
			_, err := tx.List("k")
			return err
		}},
		{"delete", func(tx *Tx[int], keys []string) error {
			for _, k := range keys {
				if _, _, err := tx.Delete("k", k); err != nil {
					return err
				}
			}
			return nil
		}},
	} {
		for _, n := range []int{1, 100, 10_000} {
			b.Run(fmt.Sprintf("%s/keys=%d", bc.name, n), func(b *testing.B) {
				m, keys := memBackend{}, make([]string, n)
				for i := range keys {
					keys[i] = fmt.Sprintf("k%05d", i)
					m[keys[i]] = Entry[int]{}
				}
				b.ReportAllocs()
				for b.Loop() {
					tx := New[int](m)
					if err := bc.run(tx, keys); err != nil {
						b.Fatal(err)
					}
					if _, err := tx.Changes(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func BenchmarkEvents(b *testing.B) {
	changes := make([]Change[int], 1000)
	for i := range changes {
		changes[i] = Change[int]{Kind: "k", Key: "key", Type: store.EventTypeUpdate}
	}
	b.ReportAllocs()
	for b.Loop() {
		Events(changes, func(string, ...*store.Event[int]) {})
	}
}

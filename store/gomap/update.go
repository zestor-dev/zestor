package gomap

import (
	"context"
	"slices"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/internal/txn"
)

var _ store.Updater[struct{}] = (*memStore[struct{}])(nil)

// txBackend reads the maps without mu: only a holder of writeMu changes them.
type txBackend[T any] struct{ s *memStore[T] }

func (b txBackend[T]) Get(kind, key string) (txn.Entry[T], bool, error) {
	v, ok := b.s.kinds[kind][key]
	return txn.Entry[T]{Value: v}, ok, nil
}

func (b txBackend[T]) List(kind string) (map[string]txn.Entry[T], error) {
	out := make(map[string]txn.Entry[T], len(b.s.kinds[kind]))
	for k, v := range b.s.kinds[kind] {
		out[k] = txn.Entry[T]{Value: v}
	}
	return out, nil
}

func (b txBackend[T]) Prepare(kind string, v T) (txn.Entry[T], error) {
	if fn, ok := b.s.validationFns[kind]; ok {
		if err := fn(v); err != nil {
			return txn.Entry[T]{}, err
		}
	}
	return txn.Entry[T]{Value: v}, nil
}

func (b txBackend[T]) Same(prev, next txn.Entry[T]) (bool, error) {
	return b.s.compareFn(prev.Value, next.Value), nil
}

// Update implements store.Updater.
func (s *memStore[T]) Update(ctx context.Context, fn func(tx store.Tx[T]) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return store.ErrClosed
	}
	tx := txn.New[T](txBackend[T]{s})
	defer tx.End()
	if err := fn(tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	changes, err := tx.Changes()
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return store.ErrClosed
	}
	created, deleted := map[string][]string{}, map[string][]string{}
	for _, c := range changes {
		switch c.Type {
		case store.EventTypeDelete:
			delete(s.kinds[c.Kind], c.Key)
			deleted[c.Kind] = append(deleted[c.Kind], c.Key)
			continue
		case store.EventTypeCreate:
			created[c.Kind] = append(created[c.Kind], c.Key)
		}
		s.ensureKind(c.Kind)
		s.kinds[c.Kind][c.Key] = c.Entry.Value
	}
	if s.indexed {
		for kind, keys := range deleted {
			slices.Sort(keys)
			s.order[kind].deleteMany(keys)
		}
		for kind, keys := range created {
			slices.Sort(keys)
			s.order[kind].insertMany(keys)
		}
	}
	for kind := range deleted {
		s.dropEmptyKind(kind)
	}
	// Published under mu, like every other write, so that queue order matches
	// write order.
	txn.Events(changes, s.hub.Publish)
	return nil
}

// Package txn holds the staged writes of one Update. It is shared by the
// backends: each supplies the reads under the transaction and applies the
// resulting changes at commit.
package txn

import (
	"github.com/zestor-dev/zestor/store"
)

// Entry is a value and, for backends that store bytes, its encoding.
type Entry[T any] struct {
	Value T
	Raw   []byte
}

// Backend is what a store provides to a transaction. All calls happen while
// the store excludes other writers.
type Backend[T any] interface {
	// Get returns false with an error if the read failed. If the key is stored
	// but its value cannot be decoded, it returns true, the entry with only Raw
	// to be trusted, and the decode error.
	Get(kind, key string) (Entry[T], bool, error)
	List(kind string) (map[string]Entry[T], error)
	// Prepare validates v and encodes it if the backend stores bytes.
	Prepare(kind string, v T) (Entry[T], error)
	Same(prev, next Entry[T]) (bool, error)
}

// Change is the net effect of a transaction on one key.
type Change[T any] struct {
	Kind, Key string
	Type      store.EventType
	Entry     Entry[T] // the new value, or the previous one for a delete
}

type slot[T any] struct {
	orig, cur       Entry[T]
	existed, exists bool
	writes          int
	origErr         error // why orig cannot be decoded
}

// err is why cur has no usable value. After a write it always has one.
func (s *slot[T]) err() error {
	if s.writes == 0 {
		return s.origErr
	}
	return nil
}

type id struct{ kind, key string }

// Tx implements store.Tx.
type Tx[T any] struct {
	b      Backend[T]
	kinds  map[string]map[string]*slot[T]
	listed map[string]map[string]Entry[T] // what the backend holds, per listed kind
	order  []id
	done   bool
}

func New[T any](b Backend[T]) *Tx[T] {
	return &Tx[T]{b: b, kinds: map[string]map[string]*slot[T]{}, listed: map[string]map[string]Entry[T]{}}
}

// End makes every later call fail, so a tx kept after Update cannot be used.
func (t *Tx[T]) End() { t.done = true }

func (t *Tx[T]) check(kind string) error {
	if t.done {
		return store.ErrTxDone
	}
	if kind == "" {
		return store.ErrKindRequired
	}
	return nil
}

func (t *Tx[T]) put(kind, key string, s *slot[T]) {
	m := t.kinds[kind]
	if m == nil {
		m = map[string]*slot[T]{}
		t.kinds[kind] = m
	}
	m[key] = s
}

func (t *Tx[T]) slot(kind, key string) (*slot[T], error) {
	if s := t.kinds[kind][key]; s != nil {
		return s, nil
	}
	s := &slot[T]{}
	base, listed := t.listed[kind]
	e, ok := base[key]
	if !listed {
		var err error
		if e, ok, err = t.b.Get(kind, key); err != nil && !ok {
			return nil, err
		}
		s.origErr = err
	}
	s.orig, s.cur, s.existed, s.exists = e, e, ok, ok
	t.put(kind, key, s)
	return s, nil
}

func (t *Tx[T]) touch(kind, key string, s *slot[T]) {
	if s.writes == 0 {
		t.order = append(t.order, id{kind, key})
	}
	s.writes++
}

func (t *Tx[T]) Get(kind, key string) (T, bool, error) {
	var zero T
	if err := t.check(kind); err != nil {
		return zero, false, err
	}
	s, err := t.slot(kind, key)
	if err != nil {
		return zero, false, err
	}
	if err := s.err(); err != nil || !s.exists {
		return zero, false, err
	}
	return s.cur.Value, true, nil
}

func (t *Tx[T]) List(kind string, filters ...store.FilterFunc[T]) (map[string]T, error) {
	if err := t.check(kind); err != nil {
		return nil, err
	}
	base, listed := t.listed[kind]
	if !listed {
		var err error
		if base, err = t.b.List(kind); err != nil {
			return nil, err
		}
		t.listed[kind] = base
	}
	keep := func(k string, v T) bool {
		for _, f := range filters {
			if f != nil && !f(k, v) {
				return false
			}
		}
		return true
	}
	out := make(map[string]T, len(base))
	slots := t.kinds[kind]
	for k, e := range base {
		if slots[k] == nil && keep(k, e.Value) {
			out[k] = e.Value
		}
	}
	for k, s := range slots {
		if s.exists && keep(k, s.cur.Value) {
			out[k] = s.cur.Value
		}
	}
	return out, nil
}

func (t *Tx[T]) Set(kind, key string, v T) (store.SetResult, error) {
	if err := t.check(kind); err != nil {
		return store.SetUnchanged, err
	}
	if err := store.CheckName(kind, key); err != nil {
		return store.SetUnchanged, err
	}
	next, err := t.b.Prepare(kind, v)
	if err != nil {
		return store.SetUnchanged, err
	}
	s, err := t.slot(kind, key)
	if err != nil {
		return store.SetUnchanged, err
	}
	res := store.SetCreated
	if s.exists {
		same, err := t.b.Same(s.cur, next)
		if err != nil || same {
			return store.SetUnchanged, err
		}
		res = store.SetUpdated
	}
	s.cur, s.exists = next, true
	t.touch(kind, key, s)
	return res, nil
}

func (t *Tx[T]) Delete(kind, key string) (bool, T, error) {
	var zero T
	if err := t.check(kind); err != nil {
		return false, zero, err
	}
	s, err := t.slot(kind, key)
	if err != nil {
		return false, zero, err
	}
	if err := s.err(); err != nil || !s.exists {
		return false, zero, err
	}
	prev := s.cur.Value
	s.cur, s.exists = Entry[T]{}, false
	t.touch(kind, key, s)
	return true, prev, nil
}

// Changes returns the net effect per key, in the order keys were first
// written. A key written back to what it was is left out.
func (t *Tx[T]) Changes() ([]Change[T], error) {
	out := make([]Change[T], 0, len(t.order))
	for _, i := range t.order {
		s := t.kinds[i.kind][i.key]
		c := Change[T]{Kind: i.kind, Key: i.key, Entry: s.cur}
		switch {
		case s.existed && s.exists:
			// Set already compared a single write with orig.
			if s.writes > 1 {
				same, err := t.b.Same(s.orig, s.cur)
				if err != nil {
					return nil, err
				}
				if same {
					continue
				}
			}
			c.Type = store.EventTypeUpdate
		case s.exists:
			c.Type = store.EventTypeCreate
		case s.existed:
			// The event needs the old value, so this fails as Delete alone does.
			if s.origErr != nil {
				return nil, s.origErr
			}
			c.Type, c.Entry = store.EventTypeDelete, s.orig
		default:
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// Events publishes changes in order. Neighbours of the same kind go in one
// call, so a kind whose deletes come last also publishes them last.
func Events[T any](changes []Change[T], publish func(kind string, evs ...*store.Event[T])) {
	for len(changes) > 0 {
		kind := changes[0].Kind
		var evs []*store.Event[T]
		for _, c := range changes {
			if c.Kind != kind {
				break
			}
			evs = append(evs, &store.Event[T]{Kind: kind, Name: c.Key, EventType: c.Type, Object: c.Entry.Value})
		}
		publish(kind, evs...)
		changes = changes[len(evs):]
	}
}

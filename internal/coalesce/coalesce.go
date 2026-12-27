// Package coalesce holds the events a slow watcher has not received yet, at
// most one per key. The watch hub and the remote client share it, so that both
// merge events the same way.
package coalesce

import (
	"container/list"

	"github.com/zestor-dev/zestor/store"
)

// Queue is not safe for concurrent use.
//
// A merged event takes the place in the queue of the older one, so a key that
// changes all the time cannot keep being pushed back. The cost is that events
// of different keys can arrive in another order than they were written.
type Queue[T any] struct {
	wants func(store.EventType) bool
	order list.List // of *entry[T]
	byKey map[string]*list.Element
}

type entry[T any] struct {
	ev *store.Event[T]
	// known is whether the key existed before the first event merged here, and
	// so whether the consumer has been told about it.
	known bool
}

// New returns an empty queue. wants reports whether the watcher receives a type
// of event. Only events of such types may be added.
func New[T any](wants func(store.EventType) bool) *Queue[T] {
	return &Queue[T]{wants: wants, byKey: make(map[string]*list.Element)}
}

func (q *Queue[T]) Len() int { return q.order.Len() }

// Add queues ev, merging it with the event waiting for the same key, if any.
// Watchers share events, so a merged event with another type is a copy.
func (q *Queue[T]) Add(ev *store.Event[T]) {
	el := q.byKey[ev.Name]
	if el == nil {
		q.byKey[ev.Name] = q.order.PushBack(&entry[T]{ev: ev, known: ev.EventType != store.EventTypeCreate})
		return
	}
	e := el.Value.(*entry[T])
	var et store.EventType
	switch {
	case ev.EventType == store.EventTypeDelete:
		// Delivered even if the create it follows was not. The consumer may
		// have read the key from the store in the meantime, and would
		// otherwise keep it forever.
		et = store.EventTypeDelete
	case !e.known:
		et = store.EventTypeCreate
	case q.wants(store.EventTypeUpdate):
		et = store.EventTypeUpdate
	default:
		// Deleted and created again, and the watcher does not take updates.
		// It asked for creates, so the new value still has to reach it.
		et = ev.EventType
	}
	if ev.EventType != et {
		c := *ev
		c.EventType = et
		ev = &c
	}
	e.ev = ev
}

// Next removes and returns the oldest event, or nil if there is none.
func (q *Queue[T]) Next() *store.Event[T] {
	el := q.order.Front()
	if el == nil {
		return nil
	}
	ev := q.order.Remove(el).(*entry[T]).ev
	delete(q.byKey, ev.Name)
	return ev
}

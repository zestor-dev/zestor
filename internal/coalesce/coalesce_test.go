package coalesce

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/zestor-dev/zestor/store"
)

var types = []store.EventType{store.EventTypeCreate, store.EventTypeUpdate, store.EventTypeDelete}

// step is formatted only if a test fails: there are too many to print each.
type step struct {
	read bool
	ev   store.Event[int]
}

func (s step) String() string {
	arrow := ""
	if s.read {
		arrow = "->"
	}
	return fmt.Sprintf("%s%s(%s,%d)", arrow, s.ev.EventType, s.ev.Name, s.ev.Object)
}

// world is a store, a consumer that receives every event, and one behind a
// Queue. Both consumers fold what they get into a map.
type world struct {
	t       *testing.T
	filter  int // bit i set: types[i] is wanted
	n       int
	state   map[string]int
	every   map[string]int
	merged  map[string]int
	q       *Queue[int]
	history []step
	peeked  bool
}

func newWorld(t *testing.T, filter int, initial map[string]int) *world {
	w := &world{t: t, filter: filter, state: maps.Clone(initial), every: maps.Clone(initial), merged: maps.Clone(initial)}
	w.q = New[int](w.wants)
	return w
}

func (w *world) wants(et store.EventType) bool {
	return w.filter&(1<<slices.Index(types, et)) != 0
}

func (w *world) fatalf(format string, args ...any) {
	w.t.Helper()
	w.t.Fatalf("filter %03b, %s: %s", w.filter, fmt.Sprint(w.history), fmt.Sprintf(format, args...))
}

func fold(m map[string]int, ev *store.Event[int]) {
	if ev.EventType == store.EventTypeDelete {
		delete(m, ev.Name)
	} else {
		m[ev.Name] = ev.Object
	}
}

func (w *world) emit(ev *store.Event[int]) {
	w.history = append(w.history, step{ev: *ev})
	if !w.wants(ev.EventType) {
		return
	}
	before := *ev
	fold(w.every, ev)
	w.q.Add(ev)
	if *ev != before {
		w.fatalf("Add changed an event other watchers share")
	}
}

func (w *world) write(key string) {
	et := store.EventTypeCreate
	if _, ok := w.state[key]; ok {
		et = store.EventTypeUpdate
	}
	w.n++
	w.state[key] = w.n
	w.emit(&store.Event[int]{Name: key, EventType: et, Object: w.n})
}

func (w *world) delete(key string) {
	if v, ok := w.state[key]; ok {
		delete(w.state, key)
		w.emit(&store.Event[int]{Name: key, EventType: store.EventTypeDelete, Object: v})
	}
}

func (w *world) next() bool {
	ev := w.q.Next()
	if ev == nil {
		return false
	}
	w.history = append(w.history, step{read: true, ev: *ev})
	if !w.wants(ev.EventType) {
		w.fatalf("delivered a type the watcher filtered out")
	}
	if _, has := w.merged[ev.Name]; w.filter == 0b111 && !w.peeked {
		// A delete may name a key the consumer never had.
		if has && ev.EventType == store.EventTypeCreate || !has && ev.EventType == store.EventTypeUpdate {
			w.fatalf("consumer has the key: %v", has)
		}
	}
	fold(w.merged, ev)
	return true
}

// peek is the consumer reading a key from the store itself, which can tell it
// about a key whose events are still queued.
func (w *world) peek(key string) {
	w.peeked = true
	w.history = append(w.history, step{read: true, ev: store.Event[int]{Name: key, EventType: "peek", Object: w.state[key]}})
	if v, ok := w.state[key]; ok {
		w.merged[key] = v
	} else {
		delete(w.merged, key)
	}
}

func (w *world) finish() {
	for w.next() {
	}
	if !w.peeked && !maps.Equal(w.merged, w.every) {
		w.fatalf("consumer has %v, every event gives %v", w.merged, w.every)
	}
	if w.filter == 0b111 && !maps.Equal(w.merged, w.state) {
		w.fatalf("consumer has %v, store has %v", w.merged, w.state)
	}
	if w.q.Len() != 0 || len(w.q.byKey) != 0 {
		w.fatalf("drained queue still holds %d events, %d keys", w.q.Len(), len(w.q.byKey))
	}
}

// Every sequence of up to 7 writes, deletes, deliveries, and direct reads of
// one key, under every type filter, with the key present or absent at first.
func TestEverySequenceForOneKey(t *testing.T) {
	const length = 7
	total := 1
	for range length {
		total *= 4
	}
	for filter := range 8 {
		for _, initial := range []map[string]int{{}, {"a": 0}} {
			for seq := range total {
				w := newWorld(t, filter, initial)
				for i, s := 0, seq; i < length; i, s = i+1, s/4 {
					switch s % 4 {
					case 0:
						w.write("a")
					case 1:
						w.delete("a")
					case 2:
						w.next()
					case 3:
						// Without every type, a direct read can show what the
						// watch is not meant to report.
						if filter == 0b111 {
							w.peek("a")
						}
					}
					if w.q.Len() > 1 {
						w.fatalf("%d events wait for one key", w.q.Len())
					}
				}
				w.finish()
			}
		}
	}
}

func TestRandomKeys(t *testing.T) {
	for seed := range uint64(2000) {
		r := rand.New(rand.NewPCG(seed, 1))
		w := newWorld(t, int(seed%8), map[string]int{"a": 0, "b": 0})
		for range 200 {
			key := string(rune('a' + r.IntN(6)))
			switch r.IntN(6) {
			case 5:
				if w.filter == 0b111 && seed%16 > 7 {
					w.peek(key)
				}
			case 0, 1:
				w.write(key)
			case 2:
				w.delete(key)
			default:
				if r.IntN(3) == 0 {
					w.next()
				}
			}
			if w.q.Len() > 6 {
				w.fatalf("%d events wait for 6 keys", w.q.Len())
			}
		}
		w.finish()
	}
}

func TestMergedEventKeepsItsPlace(t *testing.T) {
	w := newWorld(t, 0b111, map[string]int{"a": 0, "b": 0, "c": 0})
	for _, k := range []string{"a", "b", "a", "c", "a"} {
		w.write(k)
	}
	var got []string
	for ev := w.q.Next(); ev != nil; ev = w.q.Next() {
		got = append(got, fmt.Sprint(ev.Name, ev.Object))
	}
	if want := []string{"a5", "b2", "c4"}; !slices.Equal(got, want) {
		t.Errorf("order %q, want %q", got, want)
	}
}

// A consumer that is stuck costs one event per key, however often keys change.
func TestOneEventPerKeyChanged(t *testing.T) {
	const keys = 1000
	w := newWorld(t, 0b111, map[string]int{})
	for i := range 20 * keys {
		w.history = nil
		w.write(fmt.Sprint(i % keys))
		w.delete(fmt.Sprint(i % keys))
	}
	if w.q.Len() != keys || len(w.q.byKey) != keys {
		t.Errorf("%d events and %d keys wait, want %d", w.q.Len(), len(w.q.byKey), keys)
	}
	w.finish()
}

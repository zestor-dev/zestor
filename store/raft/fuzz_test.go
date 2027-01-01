package raft

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

type memSink struct{ bytes.Buffer }

func (*memSink) ID() string    { return "mem" }
func (*memSink) Cancel() error { return nil }
func (*memSink) Close() error  { return nil }

func replica() *Store[V] {
	s := newStore(none(), &codec.JSON{})
	s.r = nil
	return s
}

// consistent checks that what readers see is what the encoded state says.
func consistent(t *testing.T, s *Store[V]) {
	t.Helper()
	n := 0
	for kind, m := range s.raw {
		if len(m) == 0 {
			t.Fatalf("empty kind %q kept", kind)
		}
		vals, err := s.backend.List(context.Background(), kind)
		if err != nil || len(vals) != len(m) {
			t.Fatalf("%q: %d values, %d encoded (%v)", kind, len(vals), len(m), err)
		}
		for k, raw := range m {
			var v V
			if err := json.Unmarshal(raw, &v); err != nil || v != vals[k] {
				t.Fatalf("%q/%q: %v, encoded %s (%v)", kind, k, vals[k], raw, err)
			}
		}
		n += len(m)
	}
	all, err := s.GetAllPage(context.Background(), nil, n+1)
	if err != nil || len(all) != n {
		t.Fatalf("%d values, %d encoded (%v)", len(all), n, err)
	}
}

// Any program of writes gives the same results, values, and events as on gomap.
// A replica that gets the log, and now and then a snapshot, ends up the same.
func FuzzOperations(f *testing.F) {
	f.Add([]byte("\x00\x01\x01\x05\x01\x01\x01\x05\x02\x01\x01\x03\x01\x02\x04\x03\x03\x01\x01\x02\x01\x02\x03\x07"))
	f.Add([]byte("a set of bytes that is long enough to run a few of the operations \x04\x04\x04\x05\x05\x06\x07"))
	c := newSim(f, 1, none(), Config{Heartbeat: time.Second, SnapshotThreshold: 1 << 40, TrailingLogs: 1 << 20})
	_, s := c.leader()
	logs := c.disks[0].logs
	ctx := context.Background()
	marks := 0
	kinds := []string{"k", "l", "", "bad\x00", strings.Repeat("x", 5000)}
	keys := []string{"a", "b", "c", "a/b", "", "é", strings.Repeat("y", 5000)}

	f.Fuzz(func(t *testing.T, prog []byte) {
		if len(prog) > 400 {
			return
		}
		ref := gomap.NewIndexedMemStore(store.StoreOptions[V]{CompareFn: func(a, b V) bool { return a == b }}).(backend[V])
		defer ref.Close()
		for kind, m := range s.state() { // what the last program left
			for k := range m {
				if _, _, err := s.Delete(ctx, kind, k); err != nil {
					t.Fatal(err)
				}
			}
		}
		wctx, cancel := context.WithCancel(ctx)
		defer cancel()
		rep := replica()
		defer rep.backend.Close()
		var watches []<-chan *store.Event[V]
		for _, x := range []store.Watcher[V]{ref, s, rep.backend} {
			ch, err := x.Watch(wctx, "k", store.WithBufferSize[V](1<<16))
			if err != nil {
				t.Fatal(err)
			}
			watches = append(watches, ch)
		}
		at, _ := logs.LastIndex()
		snapshots := 0
		follow := func() { // give the replica what was logged since
			last, _ := logs.LastIndex()
			for at++; at <= last; at++ {
				var l raft.Log
				if err := logs.GetLog(at, &l); err != nil {
					t.Fatal(err)
				}
				if l.Type == raft.LogCommand {
					if res := (fsm[V]{rep}).Apply(&l).(result[V]); res.err != nil {
						t.Fatal(res.err)
					}
				}
			}
			at = last
		}
		next := func(n int) int {
			if len(prog) == 0 {
				return 0
			}
			b := prog[0]
			prog = prog[1:]
			return int(b) % n
		}
		kind := func() string { // mostly good ones
			if i := next(16); i < len(kinds) {
				return kinds[i]
			}
			return kinds[0]
		}
		key := func() string {
			if i := next(16); i < len(keys) {
				return keys[i]
			}
			return keys[next(3)]
		}
		both := func(what string, do func(backend[V]) (any, error)) {
			a, aerr := do(ref)
			b, berr := do(s)
			if !reflect.DeepEqual(a, b) || (aerr == nil) != (berr == nil) || aerr != nil && !errors.Is(berr, aerr) && berr.Error() != aerr.Error() {
				t.Fatalf("%s: gomap %v (%v), raft %v (%v)", what, a, aerr, b, berr)
			}
		}
		errStop := errors.New("stop")
		for len(prog) > 0 {
			switch op := next(9); op {
			case 0, 1:
				k, n, v := kind(), key(), V{N: next(4)}
				both("set", func(x backend[V]) (any, error) { return x.Set(ctx, k, n, v) })
			case 2:
				k, m := kind(), map[string]V{}
				for range next(6) {
					m[key()] = V{N: next(4)}
				}
				both("set many", func(x backend[V]) (any, error) { return nil, x.SetMany(ctx, k, m) })
			case 3:
				k, n := kind(), key()
				both("delete", func(x backend[V]) (any, error) {
					ok, v, err := x.Delete(ctx, k, n)
					return []any{ok, v}, err
				})
			case 4:
				k, n, add, stop := kind(), key(), next(3), next(5) == 0
				both("set fn", func(x backend[V]) (any, error) {
					return x.SetFn(ctx, k, n, func(v V) (V, error) {
						if stop {
							return v, errStop
						}
						v.N += add
						return v, nil
					})
				})
			case 5, 6:
				steps := make([]int, 5*next(8))
				for i := range steps {
					steps[i] = next(256)
				}
				stop := next(6) == 0
				both("update", func(x backend[V]) (any, error) {
					var out []any
					err := x.Update(ctx, func(tx store.Tx[V]) error {
						for i := 0; i < len(steps); i += 5 {
							k, n := kinds[0], keys[steps[i+1]%len(keys)]
							if steps[i]%8 < len(kinds) {
								k = kinds[steps[i]%8]
							}
							switch steps[i+2] % 4 {
							case 0, 1:
								r, err := tx.Set(k, n, V{N: steps[i+3] % 4})
								out = append(out, r, err != nil)
							case 2:
								ok, v, err := tx.Delete(k, n)
								out = append(out, ok, v, err != nil)
							case 3:
								v, ok, err := tx.Get(k, n)
								l, lerr := tx.List(k)
								out = append(out, v, ok, err != nil, fmt.Sprint(l), lerr != nil)
							}
						}
						if stop {
							return errStop
						}
						return nil
					})
					return out, err
				})
			case 7: // the replica falls behind and gets a snapshot
				snapshots++
				at, _ = logs.LastIndex()
				sn, err := fsm[V]{s}.Snapshot()
				if err != nil {
					t.Fatal(err)
				}
				var sink memSink
				if err := sn.Persist(&sink); err != nil {
					t.Fatal(err)
				}
				if err := (fsm[V]{rep}).Restore(io.NopCloser(&sink.Buffer)); err != nil {
					t.Fatal(err)
				}
			case 8:
				follow()
			}
		}
		follow()
		// One more write marks the end of the events.
		marks++
		both("mark", func(x backend[V]) (any, error) { return x.Set(ctx, "k", "mark", V{N: marks}) })
		follow()
		var events []string
		for i, ch := range watches {
			var got []string
			for e := range ch {
				got = append(got, fmt.Sprint(e.Name, e.EventType, e.Object, e.Err))
				if e.Name == "mark" || e.EventType == store.EventTypeError {
					break
				}
			}
			switch {
			case i == 0:
				events = got
			case i == 2 && snapshots > 0: // it saw only the difference
			case !reflect.DeepEqual(got, events):
				t.Fatalf("watch %d: gomap sent %v, raft %v", i, events, got)
			}
		}
		if a, b := fmt.Sprint(s.state()), fmt.Sprint(rep.state()); a != b {
			t.Fatalf("leader %s\nreplica %s", a, b)
		}
		consistent(t, s)
		consistent(t, rep)
	})
}

// Whatever a log entry or a snapshot contains, two nodes that get it end up the
// same, and one that refuses it is left as it was.
func FuzzApplyAnything(f *testing.F) {
	x, y := []byte(`{"n":1}`), []byte(`{"n":2}`)
	f.Add(command{Ops: []op{{Kind: "k", Key: "a", Raw: x}, {Kind: "k", Key: "a", Del: true}, {Kind: "k", Key: "a", Raw: y}}}.encode(), false)
	f.Add(command{Term: 9, Ops: []op{{Kind: "k", Key: "b", Raw: y}, {Kind: "l", Key: "a", Raw: []byte("{")}}}.encode(), true)
	f.Add(command{Session: 2, Seq: 1, Ops: []op{{Kind: "k", Key: "b", Raw: y}, {Kind: "k", Key: "c", Del: true}}}.encode(), false)
	f.Add(command{Open: time.Second}.encode(), false)
	f.Add(command{End: []uint64{2}, Sessions: []saved{{ID: 7, Codes: []byte{1}}}, Ops: []op{{Kind: "k", Key: "b", Raw: y, Owner: 7}}}.encode(), true)
	f.Add(command{Ops: []op{{Kind: "", Key: "b", Raw: y}, {Kind: "k", Key: "b", Del: true}}}.encode(), true)
	f.Fuzz(func(t *testing.T, b []byte, snap bool) {
		start := command{Ops: []op{{Kind: "k", Key: "a", Raw: x}, {Kind: "k", Key: "b", Raw: y}, {Kind: "l", Key: "a", Raw: x}}}
		var after []string
		for range 2 {
			s := replica()
			defer s.backend.Close()
			var res result[V]
			if err := s.apply(start.Ops, false, &res); err != nil {
				t.Fatal(err)
			}
			before := fmt.Sprint(s.state())
			var err error
			if snap {
				err = fsm[V]{s}.Restore(io.NopCloser(bytes.NewReader(b)))
			} else if c, derr := decodeCommand(b); derr != nil {
				err = derr
			} else {
				err = s.apply(c.Ops, c.Term != 0, &res)
			}
			now := fmt.Sprint(s.state())
			if err != nil && now != before {
				t.Fatalf("refused (%v), but changed from %s to %s", err, before, now)
			}
			consistent(t, s)
			after = append(after, now)
		}
		if after[0] != after[1] {
			t.Fatalf("%s and %s", after[0], after[1])
		}
	})
}

// Whatever a stranger sends, the listener survives, keeps no connection for
// long, and lets raft have only those that name this node.
func FuzzConnection(f *testing.F) {
	const self = "h:1#me"
	frame := func(kind string, b string) []byte {
		var w bytes.Buffer
		_ = writeFrame(&w, []byte(kind), []byte(b))
		return w.Bytes()
	}
	f.Add(frame("R", self))
	f.Add(frame("R", "h:1#other"))
	f.Add(append(frame("M", `{"Op":"probe"}`), frame("", `{"Op":"join","ID":"x"}`)...))
	f.Add([]byte("M\xff\xff\xff\xff"))
	f.Add([]byte("GET / HTTP/1.1\r\n\r\n"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.Fatal(err)
	}
	m := newMux(ln, nil, self, nil)
	f.Cleanup(func() { _ = m.Close() })
	m.handle(func(q message) answer { return answer{ID: q.ID} })
	f.Fuzz(func(t *testing.T, b []byte) {
		ours, theirs := net.Pipe()
		done := make(chan struct{})
		go func() { defer close(done); m.route(m.track(theirs)) }()
		go func() { _, _ = io.Copy(io.Discard, ours) }()
		go func() { _, _ = ours.Write(b); time.Sleep(time.Millisecond); _ = ours.Close() }()
		named := bytes.HasPrefix(b, frame("R", self))
		select {
		case c := <-m.ch:
			if !named {
				t.Fatalf("raft got a connection that starts with %q", b)
			}
			_ = c.Close()
			<-done
		case <-done:
			if named {
				t.Fatal("a good connection was refused")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("still open")
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.conns) != 0 {
			t.Fatalf("%d connections kept", len(m.conns))
		}
	})
}

// One small value must not keep the whole entry it came with in memory.
func TestValuesDoNotKeepTheirEntry(t *testing.T) {
	s := replica()
	defer s.backend.Close()
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	pad := strings.Repeat("x", 1<<20)
	for i := range 24 {
		big, _ := json.Marshal(V{Name: pad, N: i})
		l := raft.Log{Index: uint64(i + 1), Data: command{Ops: []op{
			{Kind: "k", Key: "same", Raw: big},
			{Kind: "k", Key: fmt.Sprint(i), Raw: []byte(`{"n":1}`)},
		}}.encode()}
		if res := (fsm[V]{s}).Apply(&l).(result[V]); res.err != nil {
			t.Fatal(res.err)
		}
	}
	if used := int64(heap()) - int64(before); used > 8<<20 {
		t.Errorf("%d MB in use for 2 MB of values", used>>20)
	}
	runtime.KeepAlive(s)
}

// Raft installs a snapshot without asking whether the node is already past it.
func TestOlderSnapshotDoesNotTurnBackTime(t *testing.T) {
	s := replica()
	ch, err := s.Watch(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	set := func(i int) {
		b, _ := json.Marshal(V{N: i})
		l := raft.Log{Index: uint64(i), Data: command{Ops: []op{{Kind: "k", Key: "a", Raw: b}}}.encode()}
		if res := (fsm[V]{s}).Apply(&l).(result[V]); res.err != nil {
			t.Fatal(res.err)
		}
	}
	var old memSink
	for i := 1; i <= 9; i++ {
		set(i)
		if i == 4 {
			sn, _ := fsm[V]{s}.Snapshot()
			if err := sn.Persist(&old); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := (fsm[V]{s}).Restore(io.NopCloser(&old.Buffer)); err != nil {
		t.Fatal(err)
	}
	for i := 5; i <= 11; i++ { // raft repeats what came after the snapshot
		if v, _, _ := s.Get(context.Background(), "k", "a"); v.N < 9 || s.index < 9 {
			t.Fatalf("back to %d at index %d", v.N, s.index)
		}
		set(i)
	}
	for want := 1; want <= 11; want++ {
		if e := <-ch; e.Object.N != want {
			t.Fatalf("event %d, want %d", e.Object.N, want)
		}
	}
	_ = s.backend.Close()
	for e := range ch {
		if e.EventType != store.EventTypeError {
			t.Fatalf("one more event: %v", e)
		}
	}
}

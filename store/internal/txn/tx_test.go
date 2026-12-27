package txn

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/zestor-dev/zestor/store"
)

var _ store.Tx[int] = (*Tx[int])(nil)

var (
	errBackend = errors.New("backend failed")
	errDecode  = errors.New("cannot decode")
)

// fake is a store of ints. Raw is the decimal form, so tests can check that a
// value and its encoding stay together.
type fake struct {
	data  map[id]int
	same  func(prev, next int) bool // nil means equal
	fail  string                    // the method that returns errBackend
	bad   map[id]bool               // keys whose value cannot be decoded
	calls []string
}

func entry(v int) Entry[int] { return Entry[int]{Value: v, Raw: []byte(fmt.Sprint(v))} }

func (f *fake) call(method, args string) error {
	f.calls = append(f.calls, strings.TrimSpace(method+" "+args))
	if f.fail == method {
		return errBackend
	}
	return nil
}

func (f *fake) Get(kind, key string) (Entry[int], bool, error) {
	if err := f.call("Get", kind+"/"+key); err != nil {
		// A careless backend: what comes with an error must not be used.
		return entry(-1), false, err
	}
	if f.bad[id{kind, key}] {
		return Entry[int]{Value: -1, Raw: []byte("garbage")}, true, errDecode
	}
	v, ok := f.data[id{kind, key}]
	if !ok {
		return Entry[int]{}, false, nil
	}
	return entry(v), true, nil
}

func (f *fake) List(kind string) (map[string]Entry[int], error) {
	if err := f.call("List", kind); err != nil {
		return map[string]Entry[int]{"k": entry(-1)}, err
	}
	out := map[string]Entry[int]{}
	for i, v := range f.data {
		if i.kind == kind {
			out[i.key] = entry(v)
		}
	}
	return out, nil
}

func (f *fake) Prepare(kind string, v int) (Entry[int], error) {
	return entry(v), f.call("Prepare", kind)
}

func (f *fake) Same(prev, next Entry[int]) (bool, error) {
	if err := f.call("Same", ""); err != nil {
		return true, err
	}
	if f.same != nil {
		return f.same(prev.Value, next.Value), nil
	}
	return string(prev.Raw) == string(next.Raw), nil
}

func newTx(data map[id]int) (*Tx[int], *fake) {
	f := &fake{data: data}
	return New[int](f), f
}

func a(key string) id { return id{"a", key} }

func wantGet(t *testing.T, tx *Tx[int], i id, want int, wantOK bool) {
	t.Helper()
	if v, ok, err := tx.Get(i.kind, i.key); v != want || ok != wantOK || err != nil {
		t.Errorf("Get(%v) = %d, %v, %v, want %d, %v", i, v, ok, err, want, wantOK)
	}
}

func wantSet(t *testing.T, tx *Tx[int], i id, v int, want store.SetResult) {
	t.Helper()
	if res, err := tx.Set(i.kind, i.key, v); res != want || err != nil {
		t.Errorf("Set(%v, %d) = %v, %v, want %v", i, v, res, err, want)
	}
}

func wantDelete(t *testing.T, tx *Tx[int], i id, want int, wantExisted bool) {
	t.Helper()
	if existed, prev, err := tx.Delete(i.kind, i.key); existed != wantExisted || prev != want || err != nil {
		t.Errorf("Delete(%v) = %v, %d, %v, want %v, %d", i, existed, prev, err, wantExisted, want)
	}
}

func wantList(t *testing.T, tx *Tx[int], kind string, want map[string]int, filters ...store.FilterFunc[int]) {
	t.Helper()
	if got, err := tx.List(kind, filters...); err != nil || got == nil || !maps.Equal(got, want) {
		t.Errorf("List(%q) = %v, %v, want %v", kind, got, err, want)
	}
}

// changes formats Changes, and checks that each entry kept its encoding.
func changes(t *testing.T, tx *Tx[int]) []string {
	t.Helper()
	cs, err := tx.Changes()
	if err != nil {
		t.Fatalf("Changes: %v", err)
	}
	out := []string{}
	for _, c := range cs {
		if want := fmt.Sprint(c.Entry.Value); string(c.Entry.Raw) != want {
			t.Errorf("%s/%s: value %s with encoding %q", c.Kind, c.Key, want, c.Entry.Raw)
		}
		out = append(out, fmt.Sprintf("%s %s/%s %d", c.Type, c.Kind, c.Key, c.Entry.Value))
	}
	return out
}

func wantChanges(t *testing.T, tx *Tx[int], want ...string) {
	t.Helper()
	if got := changes(t, tx); !slices.Equal(got, want) {
		t.Errorf("Changes = %q, want %q", got, want)
	}
}

func TestReadsSeeEarlierWrites(t *testing.T) {
	tx, f := newTx(map[id]int{a("stays"): 1, a("goes"): 2, a("changes"): 3, {"b", "stays"}: 9})
	wantGet(t, tx, a("stays"), 1, true)
	wantGet(t, tx, a("missing"), 0, false)
	wantSet(t, tx, a("changes"), 30, store.SetUpdated)
	wantSet(t, tx, a("new"), 4, store.SetCreated)
	wantDelete(t, tx, a("goes"), 2, true)
	wantDelete(t, tx, a("goes"), 0, false)
	wantDelete(t, tx, a("missing"), 0, false)

	wantGet(t, tx, a("changes"), 30, true)
	wantGet(t, tx, a("new"), 4, true)
	wantGet(t, tx, a("goes"), 0, false)
	wantList(t, tx, "a", map[string]int{"stays": 1, "changes": 30, "new": 4})
	wantList(t, tx, "b", map[string]int{"stays": 9})
	wantList(t, tx, "none", map[string]int{})

	// Written after List, which has read the kind already.
	wantSet(t, tx, a("stays"), 10, store.SetUpdated)
	wantDelete(t, tx, a("new"), 4, true)
	wantList(t, tx, "a", map[string]int{"stays": 10, "changes": 30})

	if f.data[a("stays")] != 1 || len(f.data) != 4 {
		t.Errorf("the transaction wrote to the backend: %v", f.data)
	}
}

func TestListFilters(t *testing.T) {
	tx, _ := newTx(map[id]int{a("k1"): 1, a("k2"): 2, a("k3"): 3})
	// k1 no longer matches, k4 is new. Filters must see the staged values.
	wantSet(t, tx, a("k1"), 100, store.SetUpdated)
	wantSet(t, tx, a("k4"), 4, store.SetCreated)
	small := func(_ string, v int) bool { return v < 10 }
	notK3 := func(k string, _ int) bool { return k != "k3" }
	wantList(t, tx, "a", map[string]int{"k2": 2, "k3": 3, "k4": 4}, small)
	wantList(t, tx, "a", map[string]int{"k2": 2, "k4": 4}, small, nil, notK3)
	wantList(t, tx, "a", map[string]int{"k1": 100, "k2": 2, "k3": 3, "k4": 4}, nil)
}

func TestListResultBelongsToTheCaller(t *testing.T) {
	tx, _ := newTx(map[id]int{a("k"): 1})
	got, err := tx.List("a")
	if err != nil {
		t.Fatal(err)
	}
	got["k"], got["other"] = 5, 6
	wantList(t, tx, "a", map[string]int{"k": 1})
	wantGet(t, tx, a("k"), 1, true)
	wantGet(t, tx, a("other"), 0, false)
	wantChanges(t, tx)
}

// SQL backends pay a query for each read, so nothing may be read twice.
func TestBackendIsReadOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(tx *Tx[int])
		want []string
	}{
		{"every use of one key", func(tx *Tx[int]) {
			wantGet(t, tx, a("k"), 1, true)
			wantSet(t, tx, a("k"), 2, store.SetUpdated)
			wantDelete(t, tx, a("k"), 2, true)
			wantGet(t, tx, a("k"), 0, false)
		}, []string{"Get a/k", "Prepare a", "Same"}},
		{"a missing key", func(tx *Tx[int]) {
			wantGet(t, tx, a("none"), 0, false)
			wantDelete(t, tx, a("none"), 0, false)
		}, []string{"Get a/none"}},
		{"keys of a listed kind", func(tx *Tx[int]) {
			wantList(t, tx, "a", map[string]int{"k": 1})
			wantList(t, tx, "a", map[string]int{"k": 1})
			wantGet(t, tx, a("k"), 1, true)
			wantGet(t, tx, a("none"), 0, false)
		}, []string{"List a"}},
		{"an empty kind", func(tx *Tx[int]) {
			wantList(t, tx, "empty", map[string]int{})
			wantList(t, tx, "empty", map[string]int{})
			wantGet(t, tx, id{"empty", "k"}, 0, false)
		}, []string{"List empty"}},
		{"another kind", func(tx *Tx[int]) {
			wantList(t, tx, "a", map[string]int{"k": 1})
			wantGet(t, tx, id{"b", "k"}, 0, false)
		}, []string{"List a", "Get b/k"}},
	} {
		tx, f := newTx(map[id]int{a("k"): 1})
		tc.run(tx)
		if !slices.Equal(f.calls, tc.want) {
			t.Errorf("%s: backend calls %q, want %q", tc.name, f.calls, tc.want)
		}
	}
}

func TestChangesAreNet(t *testing.T) {
	set := func(v int) func(*Tx[int]) { return func(tx *Tx[int]) { _, _ = tx.Set("a", "k", v) } }
	del := func(tx *Tx[int]) { _, _, _ = tx.Delete("a", "k") }
	get := func(tx *Tx[int]) { _, _, _ = tx.Get("a", "k") }
	type steps = []func(*Tx[int])
	for _, tc := range []struct {
		name            string
		absent, present steps
		want            []string
	}{
		{name: "read only", present: steps{get}},
		{name: "set to the same", present: steps{set(1)}},
		{name: "update", present: steps{set(2)}, want: []string{"update a/k 2"}},
		{name: "last update wins", present: steps{set(2), set(3)}, want: []string{"update a/k 3"}},
		{name: "changed back", present: steps{set(2), set(1)}},
		{name: "delete gives the stored value", present: steps{set(2), del}, want: []string{"delete a/k 1"}},
		{name: "deleted and restored", present: steps{del, set(1)}},
		{name: "deleted and replaced", present: steps{del, set(2)}, want: []string{"update a/k 2"}},
		{name: "deleted, replaced, deleted", present: steps{del, set(2), del}, want: []string{"delete a/k 1"}},
		{name: "create", absent: steps{set(1)}, want: []string{"create a/k 1"}},
		{name: "create then update", absent: steps{set(1), set(2)}, want: []string{"create a/k 2"}},
		{name: "created and deleted", absent: steps{set(1), del}},
		{name: "created again", absent: steps{set(1), del, set(2)}, want: []string{"create a/k 2"}},
		{name: "delete of nothing", absent: steps{del}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, run := map[id]int{}, tc.absent
			if tc.present != nil {
				data[a("k")], run = 1, tc.present
			}
			tx, _ := newTx(data)
			for _, step := range run {
				step(tx)
			}
			wantChanges(t, tx, tc.want...)
		})
	}
}

func TestChangesFollowTheFirstWrite(t *testing.T) {
	tx, _ := newTx(map[id]int{a("read"): 1, a("undone"): 1, a("same"): 1, a("gone"): 1})
	wantGet(t, tx, a("late"), 0, false) // a read or an ignored write takes no place
	wantSet(t, tx, a("same"), 1, store.SetUnchanged)
	wantSet(t, tx, a("first"), 1, store.SetCreated)
	wantSet(t, tx, a("undone"), 2, store.SetUpdated)
	wantSet(t, tx, id{"b", "x"}, 1, store.SetCreated)
	wantDelete(t, tx, a("gone"), 1, true)
	wantSet(t, tx, a("late"), 1, store.SetCreated)
	wantSet(t, tx, a("undone"), 1, store.SetUpdated)
	wantSet(t, tx, a("same"), 2, store.SetUpdated)
	wantSet(t, tx, a("first"), 2, store.SetUpdated)
	want := []string{"create a/first 2", "create b/x 1", "delete a/gone 1", "create a/late 1", "update a/same 2"}
	wantChanges(t, tx, want...)
	wantChanges(t, tx, want...) // asking does not alter the answer
}

// A CompareFn may treat different values as the same.
func TestCustomSame(t *testing.T) {
	tx, f := newTx(map[id]int{a("k"): 10, a("back"): 10})
	f.same = func(prev, next int) bool { return prev/10 == next/10 }
	wantSet(t, tx, a("k"), 11, store.SetUnchanged)
	wantGet(t, tx, a("k"), 10, true) // an unchanged Set keeps the old value
	wantSet(t, tx, a("back"), 20, store.SetUpdated)
	wantSet(t, tx, a("back"), 15, store.SetUpdated)
	wantChanges(t, tx) // 15 counts as the stored 10
}

func TestErrTxDone(t *testing.T) {
	tx, f := newTx(map[id]int{a("k"): 1})
	wantGet(t, tx, a("k"), 1, true)
	tx.End()
	f.calls = nil
	// An invalid name must not hide that the transaction is over.
	for _, kind := range []string{"a", ""} {
		wantAllFail(t, tx, kind, "k", store.ErrTxDone)
	}
	if len(f.calls) != 0 {
		t.Errorf("a finished transaction called the backend: %q", f.calls)
	}
}

func TestInvalidNames(t *testing.T) {
	tx, f := newTx(nil)
	wantAllFail(t, tx, "", "k", store.ErrKindRequired)
	long := strings.Repeat("x", store.MaxKeyLen+1)
	want := store.CheckName("a", long)
	if want == nil {
		t.Fatal("CheckName accepts a key over MaxKeyLen")
	}
	if res, err := tx.Set("a", long, 1); res != store.SetUnchanged || err == nil || err.Error() != want.Error() {
		t.Errorf("Set with a long key = %v, %v, want %v", res, err, want)
	}
	if len(f.calls) != 0 {
		t.Errorf("an invalid name reached the backend: %q", f.calls)
	}
	wantChanges(t, tx)
}

func wantAllFail(t *testing.T, tx *Tx[int], kind, key string, want error) {
	t.Helper()
	if v, ok, err := tx.Get(kind, key); v != 0 || ok || !errors.Is(err, want) {
		t.Errorf("Get(%q) = %d, %v, %v, want %v", kind, v, ok, err, want)
	}
	if m, err := tx.List(kind); m != nil || !errors.Is(err, want) {
		t.Errorf("List(%q) = %v, %v, want %v", kind, m, err, want)
	}
	if res, err := tx.Set(kind, key, 7); res != store.SetUnchanged || !errors.Is(err, want) {
		t.Errorf("Set(%q) = %v, %v, want %v", kind, res, err, want)
	}
	if existed, prev, err := tx.Delete(kind, key); existed || prev != 0 || !errors.Is(err, want) {
		t.Errorf("Delete(%q) = %v, %d, %v, want %v", kind, existed, prev, err, want)
	}
}

// fn may handle an error and go on, so a failed call must leave no trace and
// must work once the backend does.
func TestBackendErrors(t *testing.T) {
	for _, tc := range []struct {
		fail string
		call func(tx *Tx[int]) (zero bool, err error)
	}{
		{"Get", func(tx *Tx[int]) (bool, error) { v, ok, err := tx.Get("a", "k"); return v == 0 && !ok, err }},
		{"Get", func(tx *Tx[int]) (bool, error) { ok, v, err := tx.Delete("a", "k"); return v == 0 && !ok, err }},
		{"Get", func(tx *Tx[int]) (bool, error) {
			res, err := tx.Set("a", "k", 2)
			return res == store.SetUnchanged, err
		}},
		{"Prepare", func(tx *Tx[int]) (bool, error) {
			res, err := tx.Set("a", "k", 2)
			return res == store.SetUnchanged, err
		}},
		{"Same", func(tx *Tx[int]) (bool, error) {
			res, err := tx.Set("a", "k", 2)
			return res == store.SetUnchanged, err
		}},
		{"List", func(tx *Tx[int]) (bool, error) { m, err := tx.List("a"); return m == nil, err }},
	} {
		tx, f := newTx(map[id]int{a("k"): 1})
		f.fail = tc.fail
		if zero, err := tc.call(tx); !zero || !errors.Is(err, errBackend) {
			t.Errorf("%s fails: zero result %v, error %v", tc.fail, zero, err)
		}
		f.fail = ""
		wantChanges(t, tx)
		wantGet(t, tx, a("k"), 1, true)
		wantList(t, tx, "a", map[string]int{"k": 1})
		if _, err := tc.call(tx); err != nil {
			t.Errorf("%s works again: %v", tc.fail, err)
		}
	}
}

func TestChangesReportsCompareError(t *testing.T) {
	tx, f := newTx(map[id]int{a("k"): 1})
	wantSet(t, tx, a("new"), 1, store.SetCreated)
	wantSet(t, tx, a("k"), 2, store.SetUpdated)
	f.fail = "Same"
	// One write was compared by Set. Only a second one needs another look.
	wantChanges(t, tx, "create a/new 1", "update a/k 2")
	f.fail = ""
	wantSet(t, tx, a("k"), 3, store.SetUpdated)
	f.fail = "Same"
	if cs, err := tx.Changes(); cs != nil || !errors.Is(err, errBackend) {
		t.Errorf("Changes = %v, %v, want %v", cs, err, errBackend)
	}
}

// Like Store.Set, tx.Set replaces a value that cannot be decoded. Everything
// that needs the old value fails.
func TestUndecodableValue(t *testing.T) {
	newBad := func() (*Tx[int], *fake) {
		tx, f := newTx(nil)
		f.bad = map[id]bool{a("k"): true}
		return tx, f
	}
	wantUnreadable := func(t *testing.T, tx *Tx[int]) {
		t.Helper()
		if v, ok, err := tx.Get("a", "k"); v != 0 || ok || !errors.Is(err, errDecode) {
			t.Errorf("Get = %d, %v, %v, want %v", v, ok, err, errDecode)
		}
		if existed, prev, err := tx.Delete("a", "k"); existed || prev != 0 || !errors.Is(err, errDecode) {
			t.Errorf("Delete = %v, %d, %v, want %v", existed, prev, err, errDecode)
		}
	}
	t.Run("replaced", func(t *testing.T) {
		tx, _ := newBad()
		wantSet(t, tx, a("k"), 1, store.SetUpdated)
		wantGet(t, tx, a("k"), 1, true)
		wantChanges(t, tx, "update a/k 1")
		wantSet(t, tx, a("k"), 2, store.SetUpdated)
		wantChanges(t, tx, "update a/k 2")
	})
	t.Run("replaced after a failed read", func(t *testing.T) {
		tx, _ := newBad()
		wantUnreadable(t, tx)
		wantUnreadable(t, tx)
		wantChanges(t, tx)
		wantSet(t, tx, a("k"), 1, store.SetUpdated)
		wantGet(t, tx, a("k"), 1, true)
		wantChanges(t, tx, "update a/k 1")
	})
	t.Run("still unreadable after a failed Set", func(t *testing.T) {
		tx, f := newBad()
		f.fail = "Same" // as with a CompareFn, which has to decode the old value
		if res, err := tx.Set("a", "k", 1); res != store.SetUnchanged || !errors.Is(err, errBackend) {
			t.Errorf("Set = %v, %v, want %v", res, err, errBackend)
		}
		wantUnreadable(t, tx)
		wantChanges(t, tx)
	})
	t.Run("replaced and deleted", func(t *testing.T) {
		tx, _ := newBad()
		wantSet(t, tx, a("k"), 1, store.SetUpdated)
		wantDelete(t, tx, a("k"), 1, true)
		wantGet(t, tx, a("k"), 0, false)
		if cs, err := tx.Changes(); cs != nil || !errors.Is(err, errDecode) {
			t.Errorf("Changes = %v, %v, want %v", cs, err, errDecode)
		}
		wantSet(t, tx, a("k"), 2, store.SetCreated)
		wantChanges(t, tx, "update a/k 2")
	})
}

// model is a transaction written the obvious way: it copies the whole store.
type model struct {
	orig, cur map[id]int
	order     []id
}

func (m *model) wrote(i id) {
	if !slices.Contains(m.order, i) {
		m.order = append(m.order, i)
	}
}

func (m *model) changes() []string {
	out := []string{}
	for _, i := range m.order {
		was, existed := m.orig[i]
		is, exists := m.cur[i]
		switch {
		case existed && exists && was != is:
			out = append(out, fmt.Sprintf("update %s/%s %d", i.kind, i.key, is))
		case !existed && exists:
			out = append(out, fmt.Sprintf("create %s/%s %d", i.kind, i.key, is))
		case existed && !exists:
			out = append(out, fmt.Sprintf("delete %s/%s %d", i.kind, i.key, was))
		}
	}
	return out
}

const nOps = 5

// step runs one operation on both, which must agree on the result.
func (m *model) step(t *testing.T, tx *Tx[int], op int, i id) {
	t.Helper()
	was, exists := m.cur[i]
	switch op {
	case 0, 1:
		want := store.SetCreated
		if exists {
			want = store.SetUpdated
		}
		if exists && was == op {
			want = store.SetUnchanged
		} else {
			m.cur[i] = op
			m.wrote(i)
		}
		wantSet(t, tx, i, op, want)
	case 2:
		if exists {
			delete(m.cur, i)
			m.wrote(i)
		}
		wantDelete(t, tx, i, was, exists)
	case 3:
		wantGet(t, tx, i, was, exists)
	case 4:
		want := map[string]int{}
		for j, v := range m.cur {
			if j.kind == i.kind {
				want[j.key] = v
			}
		}
		wantList(t, tx, i.kind, want)
	}
}

// Every sequence of up to 5 operations on one key.
func TestEverySequence(t *testing.T) {
	const length = 5
	total := 1
	for range length {
		total *= nOps
	}
	for _, data := range []map[id]int{{}, {a("k"): 0}} {
		for seq := range total {
			tx, _ := newTx(data)
			m := &model{orig: data, cur: maps.Clone(data)}
			ops := make([]int, length)
			for i, s := 0, seq; i < length; i, s = i+1, s/nOps {
				ops[i] = s % nOps
				m.step(t, tx, ops[i], a("k"))
			}
			wantChanges(t, tx, m.changes()...)
			if t.Failed() {
				t.Fatalf("store %v, operations %v", data, ops)
			}
		}
	}
}

func TestRandomTransactions(t *testing.T) {
	for seed := range uint64(2000) {
		r := rand.New(rand.NewPCG(seed, 1))
		pick := func() id { return id{string(rune('a' + r.IntN(3))), string(rune('p' + r.IntN(4)))} }
		data := map[id]int{}
		for range r.IntN(8) {
			data[pick()] = r.IntN(2)
		}
		tx, f := newTx(data)
		m := &model{orig: maps.Clone(data), cur: maps.Clone(data)}
		for range 40 {
			m.step(t, tx, r.IntN(nOps), pick())
		}
		wantChanges(t, tx, m.changes()...)

		// Applied to the store, the changes must give what the transaction showed.
		cs, _ := tx.Changes()
		for _, c := range cs {
			if c.Type == store.EventTypeDelete {
				delete(f.data, id{c.Kind, c.Key})
			} else {
				f.data[id{c.Kind, c.Key}] = c.Entry.Value
			}
		}
		if !maps.Equal(f.data, m.cur) {
			t.Errorf("store after commit %v, want %v", f.data, m.cur)
		}
		if t.Failed() {
			t.Fatalf("seed %d", seed)
		}
	}
}

func TestEventsCarryTheChange(t *testing.T) {
	Events(nil, func(string, ...*store.Event[int]) { t.Error("published nothing") })
	var got []store.Event[int]
	Events([]Change[int]{
		{"a", "new", store.EventTypeCreate, entry(1)},
		{"a", "gone", store.EventTypeDelete, entry(2)},
	}, func(_ string, evs ...*store.Event[int]) {
		for _, ev := range evs {
			got = append(got, *ev)
		}
	})
	want := []store.Event[int]{
		{Kind: "a", Name: "new", EventType: store.EventTypeCreate, Object: 1},
		{Kind: "a", Name: "gone", EventType: store.EventTypeDelete, Object: 2},
	}
	if !slices.Equal(got, want) {
		t.Errorf("events %+v, want %+v", got, want)
	}
}

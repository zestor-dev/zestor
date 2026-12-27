package gomap

import (
	"container/heap"
	"slices"
	"testing"

	"github.com/zestor-dev/zestor/store"
)

// Paging only pushes and replaces the root. Pop completes heap.Interface, so
// check that both heaps are max-heaps all the way down.
func TestPageHeapsPopGreatestFirst(t *testing.T) {
	keys := &maxStrings{}
	rows := &kindHeap[int]{}
	for _, k := range []string{"b", "d", "a", "c"} {
		heap.Push(keys, k)
		heap.Push(rows, store.KindValue[int]{Kind: k, Key: "1"})
		heap.Push(rows, store.KindValue[int]{Kind: k, Key: "2"})
	}
	var gotKeys, gotRows []string
	for keys.Len() > 0 {
		gotKeys = append(gotKeys, heap.Pop(keys).(string))
	}
	for rows.Len() > 0 {
		r := heap.Pop(rows).(store.KindValue[int])
		gotRows = append(gotRows, r.Kind+r.Key)
	}
	if want := []string{"d", "c", "b", "a"}; !slices.Equal(gotKeys, want) {
		t.Errorf("keys %q, want %q", gotKeys, want)
	}
	if want := []string{"d2", "d1", "c2", "c1", "b2", "b1", "a2", "a1"}; !slices.Equal(gotRows, want) {
		t.Errorf("rows %q, want %q", gotRows, want)
	}
}

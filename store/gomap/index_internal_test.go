package gomap

import (
	"math"
	"slices"
	"testing"
)

func TestKindIndexInsertKeepsOrderAndIgnoresDuplicate(t *testing.T) {
	var idx kindIndex
	for _, key := range []string{"c", "a", "b", "a", ""} {
		idx.insert(key)
	}
	if !slices.Equal(idx.keys, []string{"", "a", "b", "c"}) {
		t.Fatalf("keys = %#v, want empty, a, b, c", idx.keys)
	}
}

func TestKindIndexInsertManyMergesSortedKeys(t *testing.T) {
	idx := kindIndex{keys: []string{"b", "d"}}
	idx.insertMany([]string{"a", "c", "d", "e"})
	if !slices.Equal(idx.keys, []string{"a", "b", "c", "d", "e"}) {
		t.Fatalf("keys = %#v, want [a b c d e]", idx.keys)
	}
	idx.insertMany(nil)
	if !slices.Equal(idx.keys, []string{"a", "b", "c", "d", "e"}) {
		t.Fatalf("empty insertMany changed keys: %#v", idx.keys)
	}

	var empty kindIndex
	empty.insertMany([]string{"y", "z"})
	if !slices.Equal(empty.keys, []string{"y", "z"}) {
		t.Fatalf("insertMany into empty = %#v", empty.keys)
	}

	tail := kindIndex{keys: []string{"a", "b"}}
	tail.insertMany([]string{"c", "d"})
	if !slices.Equal(tail.keys, []string{"a", "b", "c", "d"}) {
		t.Fatalf("append merge = %#v, want [a b c d]", tail.keys)
	}
}

func TestKindIndexDeleteMany(t *testing.T) {
	for _, tt := range []struct{ del, want []string }{
		{nil, []string{"a", "b", "c", "d"}},
		{[]string{"a", "d"}, []string{"b", "c"}},
		{[]string{"0", "b", "bb", "c", "z"}, []string{"a", "d"}},
		{[]string{"a", "b", "c", "d"}, nil},
	} {
		idx := kindIndex{keys: []string{"a", "b", "c", "d"}}
		idx.deleteMany(tt.del)
		if !slices.Equal(idx.keys, tt.want) {
			t.Errorf("deleteMany(%q) left %q, want %q", tt.del, idx.keys, tt.want)
		}
	}
}

func TestKindIndexDeleteMissingIsNoop(t *testing.T) {
	idx := kindIndex{keys: []string{"a", "c"}}
	idx.delete("b")
	idx.delete("a")
	if !slices.Equal(idx.keys, []string{"c"}) {
		t.Fatalf("keys = %#v, want [c]", idx.keys)
	}
	idx.delete("c")
	if len(idx.keys) != 0 {
		t.Fatalf("keys = %#v, want empty", idx.keys)
	}
}

func TestKindIndexPage(t *testing.T) {
	idx := kindIndex{}
	for _, key := range []string{"", "a", "b", "c"} {
		idx.insert(key)
	}

	if got := idx.page(nil, 2); !slices.Equal(got, []string{"", "a"}) {
		t.Fatalf("first page = %#v", got)
	}

	empty := ""
	if got := idx.page(&empty, 10); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("after empty key = %#v", got)
	}

	hole := "aa"
	if got := idx.page(&hole, 10); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("after missing key = %#v", got)
	}

	last := "c"
	if got := idx.page(&last, 10); got != nil {
		t.Fatalf("after last key = %#v, want nil", got)
	}

	afterEnd := "z"
	if got := idx.page(&afterEnd, 10); got != nil {
		t.Fatalf("after end = %#v, want nil", got)
	}

	if got := idx.page(nil, 100); !slices.Equal(got, []string{"", "a", "b", "c"}) {
		t.Fatalf("limit past end = %#v", got)
	}

	after := "a"
	if got := idx.page(&after, math.MaxInt); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("MaxInt after cursor = %#v, want [b c]", got)
	}
}

func TestKindIndexPageCloneDoesNotAlias(t *testing.T) {
	idx := kindIndex{keys: []string{"a", "b"}}
	got := idx.page(nil, 2)
	got[0] = "mutated"
	if idx.keys[0] != "a" {
		t.Fatalf("page result aliases the index: %#v", idx.keys)
	}
}

func TestKindIndexEmpty(t *testing.T) {
	var idx kindIndex
	if got := idx.page(nil, 5); got != nil {
		t.Fatalf("empty page = %#v, want nil", got)
	}
	after := "a"
	if got := idx.page(&after, 5); got != nil {
		t.Fatalf("empty page after cursor = %#v, want nil", got)
	}
}

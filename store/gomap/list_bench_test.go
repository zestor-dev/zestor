package gomap

import (
	"fmt"
	"testing"
)

// Linked list kept in key order. The map can find an existing key's node, but
// a page cursor may be a missing key, so a seek still walks the list.
type listNode struct {
	key  string
	next *listNode
}

func buildLinked(n int) (*listNode, map[string]*listNode) {
	nodes := make(map[string]*listNode, n)
	var head *listNode
	for i := n - 1; i >= 0; i-- {
		key := fmt.Sprintf("k%05d", i)
		node := &listNode{key: key, next: head}
		head = node
		nodes[key] = node
	}
	return head, nodes
}

func pageLinked(head *listNode, after string, limit int) []string {
	out := make([]string, 0, limit)
	for n := head; n != nil && len(out) < limit; n = n.next {
		if n.key > after {
			out = append(out, n.key)
		}
	}
	return out
}

func buildSlice(n int) []string {
	keys := make([]string, n)
	for i := range n {
		keys[i] = fmt.Sprintf("k%05d", i)
	}
	return keys
}

func BenchmarkSeekPageLinked10k(b *testing.B) {
	head, _ := buildLinked(10_000)
	after := "k05000"
	b.ReportAllocs()
	for b.Loop() {
		got := pageLinked(head, after, 100)
		if len(got) != 100 {
			b.Fatalf("len=%d", len(got))
		}
	}
}

func BenchmarkSeekPageSlice10k(b *testing.B) {
	keys := buildSlice(10_000)
	idx := &kindIndex{keys: keys}
	after := "k05000"
	b.ReportAllocs()
	for b.Loop() {
		got := idx.page(&after, 100)
		if len(got) != 100 {
			b.Fatalf("len=%d", len(got))
		}
	}
}

package gomap_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

func TestWritesRejectLongNames(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewMemStore[int](store.StoreOptions[int]{})
	defer s.Close()
	// Two bytes per character: the limits count bytes.
	maxKind := strings.Repeat("é", store.MaxKindLen/2)
	maxKey := strings.Repeat("é", store.MaxKeyLen/2)

	if _, err := s.Set(ctx, maxKind, maxKey, 1); err != nil {
		t.Fatalf("Set at the limits: %v", err)
	}
	if err := s.SetMany(ctx, maxKind, map[string]int{maxKey: 2}); err != nil {
		t.Fatalf("SetMany at the limits: %v", err)
	}
	for name, err := range map[string]error{
		"Set kind":           second(s.Set(ctx, maxKind+"x", "a", 1)),
		"Set key":            second(s.Set(ctx, "k", maxKey+"x", 1)),
		"SetMany kind":       s.SetMany(ctx, maxKind+"x", map[string]int{"a": 1}),
		"SetMany empty kind": s.SetMany(ctx, maxKind+"x", nil),
		"SetMany key":        s.SetMany(ctx, "k", map[string]int{"a": 1, maxKey + "x": 1}),
	} {
		if !errors.Is(err, store.ErrNameTooLong) {
			t.Errorf("%s over the limit returned %v, want ErrNameTooLong", name, err)
		}
	}
	if n, err := s.Count(ctx, "k"); err != nil || n != 0 {
		t.Errorf("Count = %d, %v after rejected writes, want 0", n, err)
	}
}

func second(_ store.SetResult, err error) error { return err }

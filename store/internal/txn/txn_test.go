package txn

import (
	"slices"
	"testing"

	"github.com/zestor-dev/zestor/store"
)

func TestEventsKeepWriteOrderAcrossKinds(t *testing.T) {
	var got []string
	Events([]Change[int]{
		{Kind: "a", Key: "1"}, {Kind: "a", Key: "2"}, {Kind: "b", Key: "3"}, {Kind: "a", Key: "4"},
	}, func(kind string, evs ...*store.Event[int]) {
		call := kind + ":"
		for _, ev := range evs {
			call += ev.Name
		}
		got = append(got, call)
	})
	if want := []string{"a:12", "b:3", "a:4"}; !slices.Equal(got, want) {
		t.Errorf("published %q, want %q", got, want)
	}
}

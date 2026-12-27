package watchhub

import (
	"context"
	"errors"
	"testing"

	"github.com/zestor-dev/zestor/store"
)

// spin is a package variable so that the compiler keeps the delay loop.
var spin int

// An event published before Fail is delivered before the error, also when both
// arrive while the delivery goroutine is between two of its steps. The delay
// moves the two calls across that window.
func TestFailRacesWithDelivery(t *testing.T) {
	boom := errors.New("boom")
	for i := range 80_000 {
		h := New[int]()
		ch, err := h.Subscribe(context.Background(), "k", nil, Hooks[int]{})
		if err != nil {
			t.Fatal(err)
		}
		for range i % 4000 {
			spin++
		}
		h.Publish("k", &store.Event[int]{Kind: "k", Name: "a", EventType: store.EventTypeCreate})
		h.Fail("k", boom)
		if ev := <-ch; ev.EventType != store.EventTypeCreate {
			t.Fatalf("round %d: got %s before the published event", i, ev.EventType)
		}
		if ev := <-ch; !errors.Is(ev.Err, boom) {
			t.Fatalf("round %d: terminal event is %+v", i, ev)
		}
		h.Close()
	}
}

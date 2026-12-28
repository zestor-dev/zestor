package conformance

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"

	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/remote"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

type message = *wrapperspb.StringValue

// serveMessages returns a gomap store of messages, set up as the documentation
// says, and a remote client of it.
func serveMessages(t *testing.T) (local, client store.Store[message]) {
	t.Helper()
	local = gomap.NewMemStore(store.StoreOptions[message]{CompareFn: codec.ProtoEqual[message]})
	_, h := remote.NewHandler(local, &codec.Protobuf{})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _ = local.Close() })
	return local, remote.NewClient[message](srv.URL, &codec.Protobuf{}, remote.WithHTTPClient(srv.Client()))
}

// Encoding a stored message changes its internal state, which is not a change
// of its value.
func TestProtobufReadThenSet(t *testing.T) {
	ctx := t.Context()
	local, client := serveMessages(t)
	if _, err := local.Set(ctx, "k", "a", wrapperspb.String("x")); err != nil {
		t.Fatal(err)
	}
	ch, err := local.Watch(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	unchanged := func(when string, s store.Store[message]) {
		t.Helper()
		if res, err := s.Set(ctx, "k", "a", wrapperspb.String("x")); err != nil || res != store.SetUnchanged {
			t.Errorf("%s: Set of an equal message returned %v, %v, want unchanged", when, res, err)
		}
	}
	unchanged("before a remote Get", local)
	if v, ok, err := client.Get(ctx, "k", "a"); err != nil || !ok || v.GetValue() != "x" {
		t.Fatalf("Get = %v, %v, %v", v, ok, err)
	}
	unchanged("after a remote Get", local)
	unchanged("through the client", client)

	// The next event is the real change, so nothing was sent before it.
	if res, err := local.Set(ctx, "k", "a", wrapperspb.String("y")); err != nil || res != store.SetUpdated {
		t.Fatalf("Set of a different message returned %v, %v, want updated", res, err)
	}
	if ev := <-ch; ev.Object.GetValue() != "y" {
		t.Errorf("an equal message sent an event: %v", ev)
	}
}

// Under -race: comparing a stored message while it is being encoded.
func TestConcurrentProtobuf(t *testing.T) {
	ctx := context.Background()
	local, client := serveMessages(t)
	if _, err := local.Set(ctx, "k", "a", wrapperspb.String("x")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				if _, _, err := client.Get(ctx, "k", "a"); err != nil {
					t.Error(err)
				}
			}
		})
		wg.Go(func() {
			for range 100 {
				if res, err := local.Set(ctx, "k", "a", wrapperspb.String("x")); err != nil || res != store.SetUnchanged {
					t.Errorf("Set returned %v, %v, want unchanged", res, err)
				}
			}
		})
	}
	wg.Wait()
}

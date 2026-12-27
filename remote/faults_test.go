package remote

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/zestor-dev/zestor/codec"
	storev1 "github.com/zestor-dev/zestor/remote/gen/zestor/store/v1"
	"github.com/zestor-dev/zestor/remote/gen/zestor/store/v1/storev1connect"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

// calls has every method of the client, on key "a" of kind "k".
func calls(c *Client[int]) map[string]func(ctx context.Context) error {
	return map[string]func(ctx context.Context) error{
		"Get":        func(ctx context.Context) error { _, _, err := c.Get(ctx, "k", "a"); return err },
		"List":       func(ctx context.Context) error { _, err := c.List(ctx, "k"); return err },
		"Count":      func(ctx context.Context) error { _, err := c.Count(ctx, "k"); return err },
		"Keys":       func(ctx context.Context) error { _, err := c.Keys(ctx, "k"); return err },
		"Values":     func(ctx context.Context) error { _, err := c.Values(ctx, "k"); return err },
		"GetAll":     func(ctx context.Context) error { _, err := c.GetAll(ctx); return err },
		"ListPage":   func(ctx context.Context) error { _, _, err := c.ListPage(ctx, "k", "", 5); return err },
		"KeysPage":   func(ctx context.Context) error { _, _, err := c.KeysPage(ctx, "k", "", 5); return err },
		"GetAllPage": func(ctx context.Context) error { _, _, err := c.GetAllPage(ctx, nil, 5); return err },
		"Watch": func(ctx context.Context) error {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			_, err := c.Watch(ctx, "k")
			return err
		},
		"Set":     func(ctx context.Context) error { _, err := c.Set(ctx, "k", "a", 2); return err },
		"SetMany": func(ctx context.Context) error { return c.SetMany(ctx, "k", map[string]int{"a": 2}) },
		"SetFn": func(ctx context.Context) error {
			_, err := c.SetFn(ctx, "k", "a", func(int) (int, error) { return 2, nil })
			return err
		},
		"Delete": func(ctx context.Context) error { _, _, err := c.Delete(ctx, "k", "a"); return err },
	}
}

// brokenStore fails every call. Without paging, the handler has to page itself.
type brokenStore struct{ err error }

func (b brokenStore) Get(context.Context, string, string) (int, bool, error) { return 0, false, b.err }
func (b brokenStore) List(context.Context, string, ...store.FilterFunc[int]) (map[string]int, error) {
	return nil, b.err
}
func (b brokenStore) Count(context.Context, string) (int, error)     { return 0, b.err }
func (b brokenStore) Keys(context.Context, string) ([]string, error) { return nil, b.err }
func (b brokenStore) Values(context.Context, string) ([]store.KeyValue[int], error) {
	return nil, b.err
}
func (b brokenStore) GetAll(context.Context) (map[string]map[string]int, error) { return nil, b.err }
func (b brokenStore) Set(context.Context, string, string, int) (store.SetResult, error) {
	return 0, b.err
}
func (b brokenStore) SetFn(context.Context, string, string, func(int) (int, error)) (bool, error) {
	return false, b.err
}
func (b brokenStore) SetMany(context.Context, string, map[string]int) error { return b.err }
func (b brokenStore) Delete(context.Context, string, string) (bool, int, error) {
	return false, 0, b.err
}
func (b brokenStore) Watch(context.Context, string, ...store.WatchOption[int]) (<-chan *store.Event[int], error) {
	return nil, b.err
}
func (b brokenStore) Close() error { return nil }

// brokenPager is a brokenStore that implements store.Pager.
type brokenPager struct{ brokenStore }

func (b brokenPager) ListPage(context.Context, string, *string, int) ([]store.KeyValue[int], error) {
	return nil, b.err
}
func (b brokenPager) KeysPage(context.Context, string, *string, int) ([]string, error) {
	return nil, b.err
}
func (b brokenPager) GetAllPage(context.Context, *store.PageCursor, int) ([]store.KindValue[int], error) {
	return nil, b.err
}

func serve(t *testing.T, h http.Handler, c codec.Codec, opts ...Option) *Client[int] {
	t.Helper()
	srv := httptest.NewServer(h)
	client := NewClient[int](srv.URL, c, opts...)
	t.Cleanup(func() {
		_ = client.Close()
		srv.CloseClientConnections()
		srv.Close()
	})
	return client
}

func serveStore(t *testing.T, s store.Store[int], server, client codec.Codec, opts ...Option) *Client[int] {
	t.Helper()
	_, h := NewHandler(s, server, opts...)
	return serve(t, h, client, opts...)
}

// Every method reports the store's error, and errors.Is still recognizes it.
func TestStoreErrorsKeepTheirIdentity(t *testing.T) {
	errApp := errors.New("application error")
	for _, want := range []error{
		store.ErrClosed, store.ErrKindRequired, store.ErrKeyNotFound, store.ErrNameTooLong,
		store.ErrWatchOverflow, store.ErrDecode, errApp, context.Canceled, context.DeadlineExceeded,
	} {
		for name, s := range map[string]store.Store[int]{
			"plain": brokenStore{want}, "pager": brokenPager{brokenStore{want}},
		} {
			c := serveStore(t, s, &codec.JSON{}, &codec.JSON{}, WithErrors(errApp))
			for method, call := range calls(c) {
				err := call(context.Background())
				if err == nil {
					t.Errorf("%s/%s: %s hid %q", want, name, method, want)
				}
				// The caller's own context is fine, so the server's context
				// errors arrive as RPC errors with the matching code.
				switch want {
				case context.Canceled:
					if connect.CodeOf(err) != connect.CodeCanceled {
						t.Errorf("%s: %s = %v", want, method, err)
					}
				case context.DeadlineExceeded:
					if connect.CodeOf(err) != connect.CodeDeadlineExceeded {
						t.Errorf("%s: %s = %v", want, method, err)
					}
				default:
					if !errors.Is(err, want) || !strings.Contains(err.Error(), want.Error()) {
						t.Errorf("%s: %s = %v", want, method, err)
					}
				}
			}
		}
	}
	// An error nobody registered arrives as its message.
	c := serveStore(t, brokenStore{errApp}, &codec.JSON{}, &codec.JSON{})
	if _, err := c.Count(context.Background(), "k"); err == nil || err.Error() != errApp.Error() || errors.Is(err, errApp) {
		t.Errorf("unregistered error = %v", err)
	}
}

// halfCodec fails one direction.
type halfCodec struct {
	codec.JSON
	noMarshal, noUnmarshal bool
}

var errCodec = errors.New("broken codec")

func (c *halfCodec) Marshal(v any) ([]byte, error) {
	if c.noMarshal {
		return nil, errCodec
	}
	return c.JSON.Marshal(v)
}

func (c *halfCodec) Unmarshal(b []byte, v any) error {
	if c.noUnmarshal {
		return errCodec
	}
	return c.JSON.Unmarshal(b, v)
}

// A codec that fails, on either side, is reported by every method that moves a
// value, and nothing is written.
func TestCodecErrors(t *testing.T) {
	ok := &codec.JSON{}
	noEnc, noDec := &halfCodec{noMarshal: true}, &halfCodec{noUnmarshal: true}
	reads := "Get List Values GetAll ListPage GetAllPage SetFn"
	for name, tc := range map[string]struct {
		server, client codec.Codec
		fail           string
	}{
		"server cannot encode": {noEnc, ok, reads},
		"client cannot decode": {ok, noDec, reads},
		"server cannot decode": {noDec, ok, "Set SetMany SetFn"},
		"client cannot encode": {ok, noEnc, "Set SetMany SetFn"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, method := range strings.Fields(tc.fail) {
				s := gomap.NewMemStore(store.StoreOptions[int]{})
				if _, err := s.Set(context.Background(), "k", "a", 1); err != nil {
					t.Fatal(err)
				}
				c := serveStore(t, s, tc.server, tc.client)
				if err := calls(c)[method](context.Background()); err == nil || !strings.Contains(err.Error(), errCodec.Error()) {
					t.Errorf("%s = %v", method, err)
				}
				if v, _, _ := s.Get(context.Background(), "k", "a"); v != 1 {
					t.Errorf("%s stored %d", method, v)
				}
			}
		})
	}
}

// watchEnd reads ch until its terminal error.
func watchEnd(t *testing.T, ch <-chan *store.Event[int]) (events int, err error) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return events, nil
			}
			if ev.EventType == store.EventTypeError {
				return events, ev.Err
			}
			events++
		case <-deadline:
			t.Fatal("the watch did not end")
		}
	}
}

func TestWatchCodecErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		server, client codec.Codec
		want           error
	}{
		"server cannot encode": {&halfCodec{noMarshal: true}, &codec.JSON{}, ErrDisconnected},
		"client cannot decode": {&codec.JSON{}, &halfCodec{noUnmarshal: true}, store.ErrDecode},
	} {
		s := gomap.NewMemStore(store.StoreOptions[int]{})
		c := serveStore(t, s, tc.server, tc.client)
		ch, err := c.Watch(t.Context(), "k")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Set(context.Background(), "k", "a", 1); err != nil {
			t.Fatal(err)
		}
		if n, err := watchEnd(t, ch); n != 0 || !errors.Is(err, tc.want) {
			t.Errorf("%s: %d events, then %v; want %v", name, n, err, tc.want)
		}
	}
}

// oddServer answers in ways NewHandler never does, as a server of another
// version or language might.
type oddServer struct {
	storev1connect.UnimplementedStoreServiceHandler
	watch []*storev1.WatchResponse
}

func (oddServer) Set(context.Context, *connect.Request[storev1.SetRequest]) (*connect.Response[storev1.SetResponse], error) {
	return connect.NewResponse(&storev1.SetResponse{Result: 99}), nil
}

func (o oddServer) Watch(_ context.Context, _ *connect.Request[storev1.WatchRequest], s *connect.ServerStream[storev1.WatchResponse]) error {
	for _, m := range o.watch {
		if err := s.Send(m); err != nil {
			return err
		}
	}
	return nil
}

func TestUnexpectedServerAnswers(t *testing.T) {
	ctx := context.Background()
	open := func(watch ...*storev1.WatchResponse) *Client[int] {
		_, h := storev1connect.NewStoreServiceHandler(oddServer{watch: watch})
		return serve(t, h, &codec.JSON{})
	}
	subscribed := &storev1.WatchResponse{Message: &storev1.WatchResponse_Subscribed{Subscribed: &storev1.Subscribed{}}}
	event := func(typ storev1.EventType) *storev1.WatchResponse {
		return &storev1.WatchResponse{Message: &storev1.WatchResponse_Event{
			Event: &storev1.Event{Type: typ, Key: "a", Value: []byte("1")},
		}}
	}
	create := storev1.EventType_EVENT_TYPE_CREATE

	if _, err := open().Set(ctx, "k", "a", 1); err == nil {
		t.Error("an unknown set result was accepted")
	}
	if _, err := open().Watch(ctx, "k"); !errors.Is(err, ErrDisconnected) {
		t.Errorf("stream that ends at once: %v", err)
	}
	if _, err := open(event(create)).Watch(ctx, "k"); err == nil {
		t.Error("an event before the subscription was accepted")
	}
	for name, tc := range map[string]struct {
		last *storev1.WatchResponse
		want error
	}{
		"stream just ends":   {event(create), ErrDisconnected},
		"unknown event type": {event(99), store.ErrDecode},
	} {
		ch, err := open(subscribed, event(create), tc.last).Watch(ctx, "k")
		if err != nil {
			t.Fatal(err)
		}
		if n, err := watchEnd(t, ch); n < 1 || !errors.Is(err, tc.want) {
			t.Errorf("%s: %d events, then %v; want %v", name, n, err, tc.want)
		}
	}
}

// What a client of another language can send and Client does not.
func TestBadRequests(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewMemStore(store.StoreOptions[int]{})
	_, h := NewHandler(s, &codec.JSON{})
	srv := httptest.NewServer(h)
	defer srv.Close()
	rpc := storev1connect.NewStoreServiceClient(srv.Client(), srv.URL)

	one := &storev1.Entry{Key: "a", Value: []byte("1")}
	_, err := rpc.SetMany(ctx, connect.NewRequest(&storev1.SetManyRequest{Kind: "k", Entries: []*storev1.Entry{one, one}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("repeated key: %v", err)
	}
	if _, err := s.Set(ctx, "k", "a", 1); err != nil {
		t.Fatal(err)
	}
	_, err = rpc.CompareAndSet(ctx, connect.NewRequest(&storev1.CompareAndSetRequest{
		Kind: "k", Key: "a", Expected: []byte("{"), Value: []byte("2"),
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("undecodable expected value: %v", err)
	}
	stream, err := rpc.Watch(ctx, connect.NewRequest(&storev1.WatchRequest{Kind: "k", EventTypes: []storev1.EventType{99}}))
	if err == nil {
		stream.Receive()
		err = stream.Err()
	}
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("unknown event type: %v", err)
	}
	if v, _, _ := s.Get(ctx, "k", "a"); v != 1 {
		t.Errorf("a refused request stored %d", v)
	}
}

func TestClosedOrCancelledClient(t *testing.T) {
	s := gomap.NewMemStore(store.StoreOptions[int]{})
	c := serveStore(t, s, &codec.JSON{}, &codec.JSON{})
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, call := range calls(c) {
		if err := call(cancelled); !errors.Is(err, context.Canceled) {
			t.Errorf("%s with a cancelled context = %v", name, err)
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for name, call := range calls(c) {
		if err := call(context.Background()); !errors.Is(err, store.ErrClosed) {
			t.Errorf("%s after Close = %v", name, err)
		}
	}
}

// A call that is waiting for the server returns its own context's error.
func TestDeadlineDuringCall(t *testing.T) {
	release := make(chan struct{})
	c := serve(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-release
	}), &codec.JSON{})
	defer close(release)
	for name, call := range calls(c) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		if err := call(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s = %v", name, err)
		}
		cancel()
	}
}

func TestPageLimits(t *testing.T) {
	c := NewClient[int]("http://unused.invalid", &codec.JSON{})
	for _, limit := range []int{-1, 0, 1 << 31} {
		_, _, err1 := c.ListPage(context.Background(), "k", "", limit)
		_, _, err2 := c.KeysPage(context.Background(), "k", "", limit)
		_, _, err3 := c.GetAllPage(context.Background(), nil, limit)
		for _, err := range []error{err1, err2, err3} {
			if !errors.Is(err, store.ErrPageLimit) {
				t.Errorf("limit %d: %v", limit, err)
			}
		}
	}
}

type otherTransport struct{ http.RoundTripper }

// An application that replaced the default transport, to trace calls say, must
// not have it bypassed.
func TestDefaultClientRespectsReplacedTransport(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	http.DefaultTransport = otherTransport{old}
	if defaultHTTPClient() != http.DefaultClient {
		t.Error("http.DefaultTransport was bypassed")
	}
	http.DefaultTransport = old
	http.DefaultClient.Transport = otherTransport{old}
	defer func() { http.DefaultClient.Transport = nil }()
	if defaultHTTPClient() != http.DefaultClient {
		t.Error("http.DefaultClient.Transport was bypassed")
	}
}

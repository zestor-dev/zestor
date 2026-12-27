package remote_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/remote"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

// countingServer serves a store and counts connections opened and closed.
func countingServer(t *testing.T, h http.Handler) (url string, opened, closed *atomic.Int64) {
	opened, closed = new(atomic.Int64), new(atomic.Int64)
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			opened.Add(1)
		case http.StateClosed:
			closed.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL, opened, closed
}

func TestConcurrentCallsReuseConnections(t *testing.T) {
	const workers, calls = 16, 100
	s := gomap.NewMemStore(store.StoreOptions[int]{})
	defer s.Close()
	_, h := remote.NewHandler(s, &codec.JSON{})
	url, opened, closed := countingServer(t, h)
	c := remote.NewClient[int](url, &codec.JSON{})
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range calls {
				if _, err := c.Set(context.Background(), "k", fmt.Sprint(w), i); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	// A few more than one per worker: net/http may dial while a connection is
	// about to become free.
	if n := opened.Load(); n > 3*workers {
		t.Errorf("%d calls opened %d connections", workers*calls, n)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); closed.Load() != opened.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("Close left %d of %d connections open", opened.Load()-closed.Load(), opened.Load())
		}
	}
}

type recorder struct {
	mu   sync.Mutex
	enc  []string
	next http.RoundTripper
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.next.RoundTrip(req)
	if err == nil {
		r.mu.Lock()
		r.enc = append(r.enc, resp.Header.Get("Content-Encoding"))
		r.mu.Unlock()
	}
	return resp, err
}

func TestOnlyLargeMessagesAreCompressed(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewMemStore(store.StoreOptions[string]{})
	defer s.Close()
	for k, n := range map[string]int{"small": 10, "large": 10_000} {
		if _, err := s.Set(ctx, "k", k, strings.Repeat("x", n)); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		opts []remote.Option
		want string
	}{
		"default":  {nil, ",gzip"},
		"override": {[]remote.Option{remote.WithHandlerOptions(connect.WithCompressMinBytes(0))}, "gzip,gzip"},
	} {
		t.Run(name, func(t *testing.T) {
			_, h := remote.NewHandler(s, &codec.JSON{}, tc.opts...)
			srv := httptest.NewServer(h)
			defer srv.Close()
			rec := &recorder{next: srv.Client().Transport}
			c := remote.NewClient[string](srv.URL, &codec.JSON{}, remote.WithHTTPClient(&http.Client{Transport: rec}))
			defer c.Close()
			for _, k := range []string{"small", "large"} {
				if v, ok, err := c.Get(ctx, "k", k); err != nil || !ok || v == "" {
					t.Fatalf("Get %s = %d bytes, %v, %v", k, len(v), ok, err)
				}
			}
			if got := strings.Join(rec.enc, ","); got != tc.want {
				t.Errorf("encodings %q, want %q", got, tc.want)
			}
		})
	}
}

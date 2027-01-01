package raft

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/zestor-dev/zestor/remote"
	"github.com/zestor-dev/zestor/store"
)

// This is what a node does for clients, see Dial. Their connections carry
// HTTP/2 with the protocol of the remote package, and two more requests: one asks
// whether the node leads, the other is about sessions, see session.go.

const (
	leaderPath = "/leader"
	// replayHeader tells how many events of a watch are the state it starts with.
	replayHeader = "Zestor-Replay"
)

// place is the answer to leaderPath.
type place struct {
	Leads   bool
	Members []string // host:port
}

// remoteErrors are the errors that a client can tell apart.
func remoteErrors(own []error) remote.Option {
	return remote.WithErrors(append([]error{ErrNotLeader, ErrUncertain, ErrTooLarge, ErrLocked}, own...)...)
}

func h2() *http.Protocols {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true) // the connection is encrypted already, if at all
	return p
}

// serveClients answers on l until the returned function is called.
func (s *Store[T]) serveClients(l net.Listener, c Config, out io.Writer) (stop func()) {
	_, h := remote.NewHandler[T](served[T]{s: s}, s.codec, remoteErrors(c.Errors),
		// CompareAndSet carries two values.
		remote.WithHandlerOptions(connect.WithReadMaxBytes(2*s.maxEntry+1<<20), connect.WithCompressMinBytes(1024)))
	m := http.NewServeMux()
	m.HandleFunc(leaderPath, func(w http.ResponseWriter, _ *http.Request) {
		p := place{Leads: s.leading() != nil}
		for _, m := range s.members() {
			p.Members = append(p.Members, hostOf(m.Address))
		}
		_ = json.NewEncoder(w).Encode(p)
	})
	m.HandleFunc(sessionPath, s.handleSession(lockErrors(c.Errors)))
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), headerKey{}, w.Header())))
	})
	srv := &http.Server{
		Handler:   m,
		Protocols: h2(),
		ErrorLog:  log.New(out, "raft-clients: ", 0),
		// Ends the watches of clients that are gone without a sign.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 15 * time.Second},
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(l) }()
	return func() {
		// The writes are done, but some answers may still be on their way.
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = srv.Close()
		<-done
	}
}

type headerKey struct{}

// served is the store as clients see it: only the leader answers, and nothing
// it reads is out of date.
//
// ErrNotLeader from here means that nothing was written, and that the client
// should look for the leader. So a node that is closed or has failed says the
// same.
type served[T any] struct{ s *Store[T] }

func (v served[T]) enter(ctx context.Context) error {
	err := v.s.canWrite(ctx)
	if err != nil && ctx.Err() == nil {
		return refused(err)
	}
	return err
}

func refused(err error) error {
	if errors.Is(err, ErrNotLeader) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrNotLeader, err)
}

// closedHere keeps a client from taking the end of this node for its own.
func closedHere(err error) error {
	if errors.Is(err, store.ErrClosed) {
		return refused(err)
	}
	return err
}

// current makes sure that what is in memory is the latest state.
func (v served[T]) current(ctx context.Context) error {
	if err := v.enter(ctx); err != nil {
		return err
	}
	if _, err := v.s.confirm(ctx); err != nil && ctx.Err() == nil {
		return refused(err)
	}
	return ctx.Err()
}

// wrote translates the outcome of a write that enter allowed.
func (v served[T]) wrote(err error) error {
	failed := v.s.Err()
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrUncertain), failed != nil && errors.Is(err, failed):
		// Without the error of the context, which would hide this one.
		return fmt.Errorf("%w%s", ErrUncertain, strings.TrimPrefix(err.Error(), ErrUncertain.Error()))
	}
	return closedHere(err)
}

// read runs fn on the latest state.
func read[T, R any](v served[T], ctx context.Context, fn func() (R, error)) (R, error) {
	if err := v.current(ctx); err != nil {
		var zero R
		return zero, err
	}
	r, err := fn()
	return r, closedHere(err)
}

func (v served[T]) Get(ctx context.Context, kind, key string) (val T, ok bool, err error) {
	val, err = read(v, ctx, func() (T, error) {
		var err error
		val, ok, err = v.s.Get(ctx, kind, key)
		return val, err
	})
	return val, ok, err
}

func (v served[T]) List(ctx context.Context, kind string, f ...store.FilterFunc[T]) (map[string]T, error) {
	return read(v, ctx, func() (map[string]T, error) { return v.s.List(ctx, kind, f...) })
}

func (v served[T]) Count(ctx context.Context, kind string) (int, error) {
	return read(v, ctx, func() (int, error) { return v.s.Count(ctx, kind) })
}

func (v served[T]) Keys(ctx context.Context, kind string) ([]string, error) {
	return read(v, ctx, func() ([]string, error) { return v.s.Keys(ctx, kind) })
}

func (v served[T]) Values(ctx context.Context, kind string) ([]store.KeyValue[T], error) {
	return read(v, ctx, func() ([]store.KeyValue[T], error) { return v.s.Values(ctx, kind) })
}

func (v served[T]) GetAll(ctx context.Context) (map[string]map[string]T, error) {
	return read(v, ctx, func() (map[string]map[string]T, error) { return v.s.GetAll(ctx) })
}

func (v served[T]) Set(ctx context.Context, kind, key string, val T) (store.SetResult, error) {
	if err := v.enter(ctx); err != nil {
		return store.SetUnchanged, err
	}
	res, err := v.s.Set(ctx, kind, key, val)
	return res, v.wrote(err)
}

func (v served[T]) SetMany(ctx context.Context, kind string, vals map[string]T) error {
	if err := v.enter(ctx); err != nil {
		return err
	}
	return v.wrote(v.s.SetMany(ctx, kind, vals))
}

func (v served[T]) SetFn(ctx context.Context, kind, key string, fn func(T) (T, error)) (bool, error) {
	if err := v.enter(ctx); err != nil {
		return false, err
	}
	changed, err := v.s.SetFn(ctx, kind, key, fn)
	return changed, v.wrote(err)
}

func (v served[T]) Delete(ctx context.Context, kind, key string) (bool, T, error) {
	if err := v.enter(ctx); err != nil {
		var zero T
		return false, zero, err
	}
	existed, prev, err := v.s.Delete(ctx, kind, key)
	return existed, prev, v.wrote(err)
}

// Watch ends when this node stops leading, as its events may come late then. A
// client asks for all events, with the state first, to be able to tell what it
// missed after it changed nodes. The header lets it know where that state ends.
func (v served[T]) Watch(ctx context.Context, kind string, opts ...store.WatchOption[T]) (_ <-chan *store.Event[T], err error) {
	defer func() { err = closedHere(err) }()
	if err := v.current(ctx); err != nil {
		return nil, err
	}
	s := v.s
	if err := s.enter(ctx); err != nil {
		return nil, err
	}
	defer s.life.RUnlock()
	// No write is on its way while this is held, so the state that is counted
	// is the one that the watch starts with.
	if err := s.ops.Acquire(ctx, exclusive); err != nil {
		return nil, err
	}
	defer s.ops.Release(exclusive)
	l := s.leading()
	if l == nil {
		return nil, s.notLeader()
	}
	n, err := s.Count(ctx, kind)
	if err != nil {
		return nil, err
	}
	if h, ok := ctx.Value(headerKey{}).(http.Header); ok {
		h.Set(replayHeader, strconv.Itoa(n))
	}
	ctx, cancel := context.WithCancel(ctx)
	ch, err := s.Watch(ctx, kind, opts...)
	if err != nil {
		cancel()
		return nil, err
	}
	stop := context.AfterFunc(l.ctx, cancel)
	context.AfterFunc(ctx, func() { stop() })
	return ch, nil
}

func (served[T]) Close() error { return nil }

// clients is the part of a mux that hands connections to an HTTP server.
type clients struct {
	m    *mux
	done chan struct{}
	once sync.Once
}

func (c *clients) Accept() (net.Conn, error) {
	select {
	case conn := <-c.m.clients:
		// Hide a tls.Conn, or the server expects it to have agreed on HTTP/2.
		return struct{ net.Conn }{conn}, nil
	case <-c.done:
		return nil, net.ErrClosed
	case <-c.m.done:
		return nil, net.ErrClosed
	}
}

func (c *clients) Close() error   { c.once.Do(func() { close(c.done) }); return nil }
func (c *clients) Addr() net.Addr { return c.m.Addr() }

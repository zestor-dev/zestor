package raft

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/remote"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/internal/watchhub"
)

// ClientConfig configures Dial.
type ClientConfig struct {
	// Peers are host:port addresses of members. One that works is enough: the
	// client learns of the others.
	Peers []string
	TLS   *tls.Config // as for the members, which must accept its certificate
	Codec codec.Codec // the same as that of the members; JSON if nil

	// Errors are the ones, such as those of validators, that errors.Is finds in
	// what the client returns. The same as Config.Errors.
	Errors []error
}

// Client is a store.Store for a process that is not a member of the cluster. It
// keeps no data: the leader answers every call, and the client finds it.
//
// Reads return the latest state. While there is no leader, calls wait for one,
// so give them a context that ends.
//
// A write returns ErrUncertain if it was sent and its outcome is unknown, for
// example because the connection broke. It is not sent again.
type Client[T any] struct {
	codec codec.Codec
	http  *http.Client
	opts  []remote.Option
	errs  []error
	first []string        // members from the configuration
	base  context.Context // ends with Close
	stop  context.CancelFunc

	mu      sync.Mutex
	closed  bool
	calls   sync.WaitGroup
	nodes   map[string]*remote.Client[T] // by host
	members []string                     // as far as the last leader told
	leader  string                       // host, or "" if it has to be found
	search  *search
}

var _ store.Store[int] = (*Client[int])(nil)

const (
	dialTimeout = 3 * time.Second
	askTimeout  = 2 * time.Second
	minPause    = 10 * time.Millisecond
	maxPause    = 200 * time.Millisecond
)

// Dial returns a client. It connects when it is first used.
//
// The members can use a client too, to write while they do not lead.
func Dial[T any](c ClientConfig) (*Client[T], error) {
	if len(c.Peers) == 0 {
		return nil, errors.New("raft: Peers is required")
	}
	for _, p := range c.Peers {
		if _, _, err := net.SplitHostPort(p); err != nil {
			return nil, fmt.Errorf("raft: %q is not host:port: %w", p, err)
		}
	}
	if c.Codec == nil {
		c.Codec = &codec.JSON{}
	}
	base, stop := context.WithCancel(context.Background())
	hc := &http.Client{Transport: tracer{&http.Transport{
		DialContext: func(ctx context.Context, _, host string) (net.Conn, error) { return dialClient(ctx, c.TLS, host) },
		Protocols:   h2(),
		// Notice a node that is gone without a sign.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 2 * time.Second, PingTimeout: 3 * time.Second, WriteByteTimeout: 5 * time.Second},
	}}}
	return &Client[T]{
		codec: c.Codec, http: hc, errs: slices.Clone(c.Errors), first: slices.Clone(c.Peers), base: base, stop: stop,
		opts:  []remote.Option{remote.WithHTTPClient(hc), remoteErrors(c.Errors)},
		nodes: map[string]*remote.Client[T]{},
	}, nil
}

func dialClient(ctx context.Context, t *tls.Config, host string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	// So that a ping does not wait behind much that was written before it.
	_ = c.(*net.TCPConn).SetWriteBuffer(sendBuffer)
	if t != nil {
		if t.ServerName == "" && !t.InsecureSkipVerify {
			t = t.Clone()
			t.ServerName, _, _ = net.SplitHostPort(host)
		}
		tc := tls.Client(c, t)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = c.Close()
			return nil, err
		}
		c = tc
	}
	_ = c.SetWriteDeadline(time.Now().Add(dialTimeout))
	if err := writeFrame(c, []byte{kindClient}, nil); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, c.SetWriteDeadline(time.Time{})
}

// ---- finding the leader

// search asks all members until one says that it leads. It runs while a call
// waits for it.
type search struct {
	done    chan struct{} // closed when the leader is found
	ctx     context.Context
	stop    context.CancelFunc
	waiting int
	asked   map[string]bool
}

// node returns the leader, as far as is known, and waits until one is.
func (c *Client[T]) node(ctx context.Context) (*remote.Client[T], string, error) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, "", store.ErrClosed
		}
		if h := c.leader; h != "" {
			n := c.nodes[h]
			if n == nil {
				n = remote.NewClient[T]("http://"+h, c.codec, c.opts...)
				c.nodes[h] = n
			}
			c.mu.Unlock()
			return n, h, nil
		}
		s := c.search
		if s == nil {
			s = &search{done: make(chan struct{}), asked: map[string]bool{}}
			s.ctx, s.stop = context.WithCancel(c.base)
			c.search = s
			c.ask(s, c.first)
			c.ask(s, c.members)
		}
		s.waiting++
		c.mu.Unlock()
		var err error
		select {
		case <-s.done:
		case <-c.base.Done():
			err = store.ErrClosed
		case <-ctx.Done():
			err = ctx.Err()
		}
		c.mu.Lock()
		if s.waiting--; s.waiting == 0 && c.search == s {
			s.stop()
			c.search = nil
		}
		c.mu.Unlock()
		if err != nil {
			return nil, "", err
		}
	}
}

// ask starts to poll the hosts that are not polled yet. Each has its own
// goroutine, so that one that does not answer holds up nobody. Called with mu
// held.
func (c *Client[T]) ask(s *search, hosts []string) {
	for _, h := range hosts {
		if s.asked[h] {
			continue
		}
		s.asked[h] = true
		go func() {
			for pause := minPause; ; pause = min(2*pause, maxPause) {
				if p, err := c.probe(s.ctx, h); err == nil && c.learn(s, h, p) {
					return
				}
				select {
				case <-time.After(pause):
				case <-s.ctx.Done():
					return
				}
			}
		}()
	}
}

func (c *Client[T]) probe(ctx context.Context, host string) (p place, err error) {
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+leaderPath, nil)
	if err != nil {
		return p, err
	}
	resp, err := c.http.Do(r)
	if err != nil {
		return p, err
	}
	defer func() { _ = resp.Body.Close() }()
	return p, json.NewDecoder(resp.Body).Decode(&p)
}

// learn reports whether the search is over.
func (c *Client[T]) learn(s *search, host string, p place) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.search != s {
		return true
	}
	if !p.Leads {
		c.ask(s, p.Members)
		return false
	}
	c.leader, c.members, c.search = host, p.Members, nil
	s.stop()
	close(s.done)
	return true
}

func (c *Client[T]) forget(host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.leader == host {
		c.leader = ""
	}
}

// ---- calls

// call is what the transport learns about one attempt.
type call struct {
	host   string
	sent   atomic.Bool // a write may have reached the node
	replay atomic.Int64
}

type callKey struct{}

// tracer notes in the call of a request whether it was sent. SetFn makes
// several requests: what counts is the last one.
type tracer struct{ *http.Transport }

func (t tracer) RoundTrip(r *http.Request) (*http.Response, error) {
	c, ok := r.Context().Value(callKey{}).(*call)
	if !ok {
		return t.Transport.RoundTrip(r)
	}
	c.sent.Store(false)
	switch r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:] {
	case "Set", "SetMany", "CompareAndSet", "Delete":
		r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { c.sent.Store(true) },
		}))
	}
	resp, err := t.Transport.RoundTrip(r)
	if err == nil {
		if n, err := strconv.ParseInt(resp.Header.Get(replayHeader), 10, 64); err == nil {
			c.replay.Store(n)
		}
	}
	return resp, err
}

func (c *Client[T]) enter(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return store.ErrClosed
	}
	c.calls.Add(1)
	return nil
}

// do runs fn with the leader, and again if that did nothing. A write that was
// sent is only repeated if the node says that it wrote nothing.
func (c *Client[T]) do(ctx context.Context, fn func(ctx context.Context, n *remote.Client[T]) error) error {
	if err := c.enter(ctx); err != nil {
		return err
	}
	defer c.calls.Done()
	for pause := minPause; ; pause = min(2*pause, maxPause) {
		n, host, err := c.node(ctx)
		if err != nil {
			return err
		}
		t := &call{host: host}
		again, err := c.sort(ctx, t, fn(context.WithValue(ctx, callKey{}, t), n))
		if !again {
			return err
		}
		c.forget(host)
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return ctx.Err()
		case <-c.base.Done():
			return store.ErrClosed
		}
	}
}

// sort turns the error of an attempt into the one to return, or reports that
// another attempt is due.
func (c *Client[T]) sort(ctx context.Context, t *call, err error) (again bool, _ error) {
	var own fnError
	if err == nil || errors.As(err, &own) {
		return false, own.error
	}
	unsure := func(err error) error {
		if t.sent.Load() {
			return fmt.Errorf("%w: %w", ErrUncertain, err)
		}
		return err
	}
	if ctx.Err() != nil {
		return false, unsure(ctx.Err())
	}
	var ce *connect.Error
	switch {
	case errors.Is(err, ErrNotLeader):
		return true, nil
	case !errors.As(err, &ce):
		return false, err // the node's answer
	case !connect.IsWireError(err):
		// The connection failed.
		return !t.sent.Load(), unsure(err)
	}
	switch ce.Code() {
	case connect.CodeResourceExhausted:
		return false, fmt.Errorf("%w: %w", ErrTooLarge, err)
	case connect.CodeDeadlineExceeded: // the node noticed first
		return false, unsure(context.DeadlineExceeded)
	case connect.CodeCanceled:
		return false, unsure(err)
	}
	return false, err
}

// fnError marks an error of the caller's own function, which could otherwise be
// mistaken for one of the node.
type fnError struct{ error }

// get runs a call that returns a value.
func get[T, R any](c *Client[T], ctx context.Context, fn func(ctx context.Context, n *remote.Client[T]) (R, error)) (r R, err error) {
	err = c.do(ctx, func(ctx context.Context, n *remote.Client[T]) (err error) {
		r, err = fn(ctx, n)
		return err
	})
	return r, err
}

func (c *Client[T]) Get(ctx context.Context, kind, key string) (v T, ok bool, err error) {
	err = c.do(ctx, func(ctx context.Context, n *remote.Client[T]) (err error) {
		v, ok, err = n.Get(ctx, kind, key)
		return err
	})
	return v, ok, err
}

func (c *Client[T]) List(ctx context.Context, kind string, filter ...store.FilterFunc[T]) (map[string]T, error) {
	return get(c, ctx, func(ctx context.Context, n *remote.Client[T]) (map[string]T, error) {
		return n.List(ctx, kind, filter...)
	})
}

func (c *Client[T]) Count(ctx context.Context, kind string) (int, error) {
	return get(c, ctx, func(ctx context.Context, n *remote.Client[T]) (int, error) { return n.Count(ctx, kind) })
}

func (c *Client[T]) Keys(ctx context.Context, kind string) ([]string, error) {
	return get(c, ctx, func(ctx context.Context, n *remote.Client[T]) ([]string, error) { return n.Keys(ctx, kind) })
}

func (c *Client[T]) Values(ctx context.Context, kind string) ([]store.KeyValue[T], error) {
	return get(c, ctx, func(ctx context.Context, n *remote.Client[T]) ([]store.KeyValue[T], error) {
		return n.Values(ctx, kind)
	})
}

func (c *Client[T]) GetAll(ctx context.Context) (map[string]map[string]T, error) {
	return get(c, ctx, func(ctx context.Context, n *remote.Client[T]) (map[string]map[string]T, error) { return n.GetAll(ctx) })
}

func (c *Client[T]) Set(ctx context.Context, kind, key string, v T) (store.SetResult, error) {
	return get(c, ctx, func(ctx context.Context, n *remote.Client[T]) (store.SetResult, error) {
		return n.Set(ctx, kind, key, v)
	})
}

func (c *Client[T]) SetMany(ctx context.Context, kind string, values map[string]T) error {
	return c.do(ctx, func(ctx context.Context, n *remote.Client[T]) error { return n.SetMany(ctx, kind, values) })
}

func (c *Client[T]) Delete(ctx context.Context, kind, key string) (existed bool, prev T, err error) {
	err = c.do(ctx, func(ctx context.Context, n *remote.Client[T]) (err error) {
		existed, prev, err = n.Delete(ctx, kind, key)
		return err
	})
	return existed, prev, err
}

// SetFn runs fn in this process, on the value it read. If the value has changed
// when the result arrives at the leader, or another node leads by then, it
// starts over, so fn may run more than once.
func (c *Client[T]) SetFn(ctx context.Context, kind, key string, fn func(v T) (T, error)) (bool, error) {
	return get(c, ctx, func(ctx context.Context, n *remote.Client[T]) (bool, error) {
		return n.SetFn(ctx, kind, key, func(v T) (T, error) {
			v, err := fn(v)
			if err != nil {
				err = fnError{err}
			}
			return v, err
		})
	})
}

// Close ends the watches, and waits for calls that were sent. It does not stop
// the members.
func (c *Client[T]) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.stop()
	c.calls.Wait()
	c.http.CloseIdleConnections()
	return nil
}

// ---- watches

// Watch goes on when another node becomes the leader: it then sends what changed
// in between, so nothing is lost, but several changes of a key may arrive as
// one. A key that was deleted and created again in between arrives as an update,
// even if WithEventTypes leaves updates out, which means not at all. To find the
// changes, the client fetches the whole kind each time it connects, and keeps a
// copy of it.
//
// It ends like the watch of any other store, if ctx ends, the consumer falls
// behind, or the client is closed. While there is no leader it is silent.
func (c *Client[T]) Watch(ctx context.Context, kind string, opts ...store.WatchOption[T]) (<-chan *store.Event[T], error) {
	w := &watch[T]{c: c, kind: kind, ctx: ctx, seen: map[string][]byte{}, out: make(chan *store.Event[T], 1), pause: minPause}
	for _, o := range opts {
		if o != nil {
			o(&w.cfg)
		}
	}
	if err := c.enter(ctx); err != nil {
		return nil, err
	}
	// The caller learns of every change after this returns, so what they are
	// compared with has to be complete by then.
	in, err := w.connect()
	if err != nil {
		c.calls.Done()
		return nil, err
	}
	go w.run(in)
	return w.out, nil
}

// filteredBuffer is the least buffer of a watch at the node if the consumer
// does not want every event. The client needs them all, and a burst of others
// must not end the watch.
const filteredBuffer = 1 << 16

// errBroken ends the events of one source, but not the watch.
var errBroken = errors.New("raft: the watch of the node ended")

type watch[T any] struct {
	c     *Client[T]
	kind  string
	ctx   context.Context
	cfg   store.WatchCfg[T]
	out   chan *store.Event[T]
	pause time.Duration // before the next source

	seen   map[string][]byte // the state at the last event, encoded
	synced bool              // seen holds a state
}

// source is the watch of one node.
type source[T any] struct {
	ch    <-chan *store.Event[T]
	state int               // events that are the state at the start, and come first
	diff  []*store.Event[T] // what that state changes for the consumer
	end   context.CancelFunc
}

func (w *watch[T]) wants(et store.EventType) bool {
	_, ok := w.cfg.EventTypes[et]
	return ok || w.cfg.EventTypes == nil
}

func (w *watch[T]) open() (source[T], error) {
	opts := []store.WatchOption[T]{store.WithInitialReplay[T]()}
	size := w.cfg.BufferSize
	if w.wants(store.EventTypeCreate) && w.wants(store.EventTypeUpdate) && w.wants(store.EventTypeDelete) {
		if w.cfg.Coalesce {
			opts = append(opts, store.WithCoalescing[T]())
		}
	} else {
		// Merged here only, after the filter: an event that the node merged may
		// be of another type than those it stands for.
		size = max(size, filteredBuffer)
	}
	if size > 0 {
		opts = append(opts, store.WithBufferSize[T](size))
	}
	var in source[T]
	err := w.c.do(w.ctx, func(ctx context.Context, n *remote.Client[T]) error {
		ctx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(w.c.base, cancel)
		ch, err := n.Watch(ctx, w.kind, opts...)
		if err != nil {
			stop()
			cancel()
			if w.c.base.Err() != nil {
				return store.ErrClosed // and not that ctx, which Close ended, was cancelled
			}
			return err
		}
		in = source[T]{ch: ch, state: int(ctx.Value(callKey{}).(*call).replay.Load()), end: func() { stop(); cancel() }}
		return nil
	})
	return in, err
}

// connect returns a source whose state has arrived. Nothing is done with a state
// that breaks off.
func (w *watch[T]) connect() (source[T], error) {
	for {
		in, err := w.open()
		if err != nil {
			return in, err
		}
		state := make([]*store.Event[T], 0, in.state)
		for err == nil && len(state) < in.state {
			var ev *store.Event[T]
			if ev, err = w.next(in); err == nil {
				state = append(state, ev)
			}
		}
		if err == nil {
			in.diff = w.diff(state)
			return in, nil
		}
		in.end()
		if err != errBroken {
			return in, err
		}
		w.wait()
	}
}

// wait keeps a source that always breaks from being tried all the time.
func (w *watch[T]) wait() {
	select {
	case <-time.After(w.pause):
	case <-w.ctx.Done():
	case <-w.c.base.Done():
	}
	w.pause = min(2*w.pause, maxPause)
}

// next returns errBroken if the source has ended, or the error that ends the
// watch as well.
func (w *watch[T]) next(in source[T]) (*store.Event[T], error) {
	ev, ok := <-in.ch
	switch {
	case !ok:
		return nil, errBroken
	case ev.EventType != store.EventTypeError:
		return ev, nil
	case errors.Is(ev.Err, remote.ErrDisconnected), errors.Is(ev.Err, store.ErrClosed), errors.Is(ev.Err, ErrNotLeader),
		// The connection was too slow, not the consumer.
		errors.Is(ev.Err, store.ErrWatchOverflow) && w.cfg.Coalesce:
		return nil, errBroken
	}
	return nil, ev.Err
}

// diff replaces what was seen by a new state, and returns the events that tell
// the consumer.
func (w *watch[T]) diff(state []*store.Event[T]) (diff []*store.Event[T]) {
	got := make(map[string]bool, len(state))
	for _, ev := range state {
		got[ev.Name] = true
		prev, known := w.seen[ev.Name]
		raw := w.note(ev)
		if !w.synced {
			if w.cfg.Initial {
				diff = append(diff, ev)
			}
			continue
		}
		if known && raw != nil && bytes.Equal(prev, raw) {
			continue
		}
		ev.Replay = false
		if known {
			ev.EventType = store.EventTypeUpdate
		}
		diff = append(diff, ev)
	}
	for _, k := range slices.Sorted(maps.Keys(w.seen)) {
		if got[k] {
			continue
		}
		ev := &store.Event[T]{Kind: w.kind, Name: k, EventType: store.EventTypeDelete}
		_ = w.c.codec.Unmarshal(w.seen[k], &ev.Object)
		delete(w.seen, k)
		diff = append(diff, ev)
	}
	w.synced = true
	return diff
}

// note keeps what the event says. It is encoded, as the consumer may change
// the value it gets.
func (w *watch[T]) note(ev *store.Event[T]) []byte {
	if ev.EventType == store.EventTypeDelete {
		delete(w.seen, ev.Name)
		return nil
	}
	raw, _ := w.c.codec.Marshal(ev.Object) // nil only makes a later event superfluous
	w.seen[ev.Name] = raw
	return raw
}

// run owns out.
func (w *watch[T]) run(in source[T]) {
	defer w.c.calls.Done()
	defer close(w.out)
	var err error
	for err == nil {
		start := time.Now()
		if err = w.serve(in); err != errBroken {
			break
		}
		if time.Since(start) > time.Second {
			w.pause = minPause
		}
		w.wait()
		in, err = w.connect()
	}
	if w.ctx.Err() != nil {
		return
	}
	end := &store.Event[T]{Kind: w.kind, EventType: store.EventTypeError, Err: err}
	select {
	case w.out <- end:
	case <-w.ctx.Done():
	case <-w.c.base.Done(): // Close does not wait for the consumer
		end.Err = store.ErrClosed
		select {
		case w.out <- end:
		default:
		}
	}
}

// serve sends the consumer what comes from in, until that ends. The events pass
// through a hub, as in any other store. It filters them, and then buffers or
// merges them, while seen follows all of them.
func (w *watch[T]) serve(in source[T]) error {
	hub, fed := watchhub.New[T](), make(chan struct{})
	cfg := w.cfg
	cfg.Initial = false
	events, err := hub.Subscribe(w.ctx, w.kind, &cfg, watchhub.Hooks[T]{})
	if err != nil {
		in.end()
		return err
	}
	go func() {
		defer close(fed)
		for {
			ev, err := w.next(in)
			if err != nil {
				hub.Fail(w.kind, err)
				return
			}
			w.note(ev)
			hub.Publish(w.kind, ev)
		}
	}()
	defer func() { in.end(); <-fed; hub.Close() }()
	// These do not count towards the buffer, however many they are.
	for i, ev := range in.diff {
		in.diff[i] = nil
		if w.wants(ev.EventType) && !w.send(ev) {
			return errBroken
		}
	}
	for ev := range events {
		if ev.EventType == store.EventTypeError {
			return ev.Err
		}
		if !w.send(ev) {
			break
		}
	}
	return errBroken // or ctx ended, or the client is closed
}

func (w *watch[T]) send(ev *store.Event[T]) bool {
	select {
	case w.out <- ev:
		return true
	case <-w.ctx.Done():
	case <-w.c.base.Done():
	}
	return false
}

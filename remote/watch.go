package remote

import (
	"context"
	"fmt"
	"sync"

	"connectrpc.com/connect"

	"github.com/zestor-dev/zestor/internal/coalesce"
	storev1 "github.com/zestor-dev/zestor/remote/gen/zestor/store/v1"
	"github.com/zestor-dev/zestor/store"
)

// Watch subscribes on the server and returns once the server confirms the
// subscription, so every write after Watch returns is delivered.
//
// The server and its connection buffer events the consumer has not read yet,
// so the client reads the stream as fast as it arrives and applies BufferSize
// itself. Replayed events do not count, as with a local store.
//
// With Coalesce both sides merge: the server when the connection is slow, the
// client when the consumer is.
func (c *Client[T]) Watch(ctx context.Context, kind string, opts ...store.WatchOption[T]) (<-chan *store.Event[T], error) {
	if err := c.guard(ctx); err != nil {
		return nil, err
	}
	defer c.done()

	cfg := &store.WatchCfg[T]{}
	for _, o := range opts {
		if o != nil {
			o(cfg)
		}
	}
	req := &storev1.WatchRequest{Kind: kind, InitialReplay: cfg.Initial, Coalesce: cfg.Coalesce}
	if cfg.BufferSize > 0 {
		req.BufferSize = int32(min(cfg.BufferSize, 1<<31-1))
	}
	for et := range cfg.EventTypes {
		if pt := eventTypeToProto(et); pt != storev1.EventType_EVENT_TYPE_UNSPECIFIED {
			req.EventTypes = append(req.EventTypes, pt)
		}
	}
	// A filter was set but names no data event: it is empty, or asks only for
	// the error type. An empty list would mean all types to the server;
	// UNSPECIFIED matches none. A nil map means no filter was set.
	if cfg.EventTypes != nil && len(req.EventTypes) == 0 {
		req.EventTypes = []storev1.EventType{storev1.EventType_EVENT_TYPE_UNSPECIFIED}
	}

	streamCtx, cancel := context.WithCancel(ctx)
	stream, err := c.rpc.Watch(streamCtx, connect.NewRequest(req))
	if err != nil {
		cancel()
		return nil, c.fail(ctx, err)
	}
	if !stream.Receive() {
		err := stream.Err()
		cancel()
		_ = stream.Close()
		if err == nil {
			err = ErrDisconnected
		}
		return nil, c.fail(ctx, err)
	}
	if stream.Msg().GetSubscribed() == nil {
		cancel()
		_ = stream.Close()
		return nil, fmt.Errorf("remote watch: server sent %T before confirming the subscription", stream.Msg().GetMessage())
	}

	capacity := cfg.BufferSize
	if capacity <= 0 {
		capacity = store.DefaultWatchBufferSize
	}
	w := &watch[T]{
		client:   c,
		kind:     kind,
		ctx:      ctx,
		cancel:   cancel,
		stream:   stream,
		capacity: capacity,
		out:      make(chan *store.Event[T], 1),
		notify:   make(chan struct{}, 1),
		stop:     make(chan struct{}),
	}

	if cfg.Coalesce {
		w.coalesce = true
		w.wants = func(et store.EventType) bool {
			_, ok := cfg.EventTypes[et]
			return ok || cfg.EventTypes == nil
		}
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		cancel()
		_ = stream.Close()
		return nil, store.ErrClosed
	}
	c.watches[w] = struct{}{}
	c.mu.Unlock()

	w.wg.Add(2)
	go w.receive()
	go w.deliver()
	go func() {
		w.wg.Wait()
		c.mu.Lock()
		delete(c.watches, w)
		c.mu.Unlock()
	}()
	return w.out, nil
}

type queued[T any] struct {
	ev   *store.Event[T]
	live bool
}

type watch[T any] struct {
	client *Client[T]
	kind   string
	ctx    context.Context
	cancel context.CancelFunc
	stream *connect.ServerStreamForClient[storev1.WatchResponse]

	capacity int
	coalesce bool
	// wants reports whether the consumer asked for a type of event. It is set
	// only when coalesce is.
	wants func(store.EventType) bool
	// out is written to and closed only by deliver.
	out      chan *store.Event[T]
	notify   chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup

	mu sync.Mutex
	// queue holds events received and not yet taken for delivery. sending is
	// the event deliver is currently handing to the consumer. live and replay
	// count events that have not yet been sent, including sending. Those
	// counts make overflow and replay checks O(1): scanning the queue on
	// every delivery made a delayed snapshot cost grow with n².
	queue   []queued[T]
	sending *queued[T]
	live    int
	replay  int
	// merged holds the live events from the moment a coalescing watch goes over
	// capacity until the consumer has taken all of them. queue then holds only
	// replayed events, which go first.
	merged *coalesce.Queue[T]
	// ended is set once no more events will be queued. end is the terminal
	// event to deliver after the queue, or nil when the consumer cancelled.
	ended bool
	end   *store.Event[T]
}

func (w *watch[T]) wake() {
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

// push queues ev for delivery. deliver decides when to overflow or to start
// merging, after it has released the count for events already sent. push
// reports whether receiving should continue.
func (w *watch[T]) push(ev *store.Event[T]) bool {
	w.mu.Lock()
	defer w.wake()
	defer w.mu.Unlock()
	if w.ended {
		return false
	}
	if w.merged != nil && !ev.Replay {
		w.merge(ev)
		return true
	}
	if ev.Replay {
		w.replay++
	} else {
		w.live++
	}
	w.queue = append(w.queue, queued[T]{ev: ev, live: !ev.Replay})
	return true
}

// replaying reports whether a snapshot event is still waiting to be sent.
// Live events that arrive during replay stay queued behind it, and must not
// overflow the watch until that snapshot has been delivered.
func (w *watch[T]) replaying() bool {
	return w.replay > 0
}

// merge adds a live event to merged. It counts only if it takes a new place.
func (w *watch[T]) merge(ev *store.Event[T]) {
	before := w.merged.Len()
	w.merged.Add(ev)
	w.live += w.merged.Len() - before
}

// admitMerge starts merging when live events not yet sent exceed capacity. It
// also does so during replay, or the backlog could grow without limit behind a
// snapshot nobody reads. Only deliver calls it.
func (w *watch[T]) admitMerge() {
	if w.merged != nil || w.live <= w.capacity {
		return
	}
	w.merged = coalesce.New[T](w.wants)
	w.live = 0
	if w.sending != nil && w.sending.live {
		w.live = 1
	}
	var replay []queued[T]
	for _, q := range w.queue {
		if q.live {
			w.merge(q.ev)
		} else {
			replay = append(replay, q)
		}
	}
	w.queue = replay
}

// next takes the oldest event waiting for delivery, or returns nil.
func (w *watch[T]) next() *queued[T] {
	if len(w.queue) > 0 {
		q := w.queue[0]
		w.queue[0] = queued[T]{}
		w.queue = w.queue[1:]
		return &q
	}
	if w.merged == nil {
		return nil
	}
	ev := w.merged.Next()
	if w.merged.Len() == 0 {
		w.merged = nil
	}
	return &queued[T]{ev: ev, live: true}
}

// admitOverflow ends the watch when live events not yet sent exceed capacity.
// Only deliver calls it.
func (w *watch[T]) admitOverflow() bool {
	if w.live <= w.capacity {
		return false
	}
	// Keep the live events already accepted, up to capacity. Drop the rest
	// and deliver overflow after that backlog, matching a local store.
	keep := w.capacity
	if w.sending != nil && w.sending.live {
		keep--
	}
	kept := 0
	n := 0
	for _, q := range w.queue {
		if q.live {
			if kept >= keep {
				continue
			}
			kept++
		}
		w.queue[n] = q
		n++
	}
	for i := n; i < len(w.queue); i++ {
		w.queue[i] = queued[T]{}
	}
	w.queue = w.queue[:n]
	w.live = kept
	if w.sending != nil && w.sending.live {
		w.live++
	}
	w.ended = true
	w.end = w.errorEvent(store.ErrWatchOverflow)
	// Do not cancel here. deliver still has to send the kept backlog and the
	// overflow event; cancelling now can close the watch before those go out.
	return true
}

// finish ends the watch after the events already queued. A nil err means the
// consumer cancelled, which sends no event.
func (w *watch[T]) finish(err error) {
	w.mu.Lock()
	if !w.ended {
		w.ended = true
		if err != nil {
			w.end = w.errorEvent(err)
		}
	}
	w.mu.Unlock()
	w.wake()
}

func (w *watch[T]) errorEvent(err error) *store.Event[T] {
	return &store.Event[T]{Kind: w.kind, EventType: store.EventTypeError, Err: err}
}

func (w *watch[T]) receive() {
	defer w.wg.Done()
	defer func() { _ = w.stream.Close() }()
	for w.stream.Receive() {
		switch m := w.stream.Msg().GetMessage().(type) {
		case *storev1.WatchResponse_Event:
			ev, err := w.decode(m.Event)
			if err != nil {
				w.finish(err)
				return
			}
			if !w.push(ev) {
				return
			}
		case *storev1.WatchResponse_Failure:
			w.finish(fromFailure(m.Failure, w.client.known))
			return
		}
	}
	select {
	case <-w.stop:
		// Close is ending the watch. deliver sees stop and reports ErrClosed;
		// marking the watch ended here could let it exit without doing so.
		return
	default:
	}
	if w.ctx.Err() != nil {
		w.finish(nil)
		return
	}
	err := w.stream.Err()
	if err == nil {
		w.finish(ErrDisconnected)
		return
	}
	w.finish(fmt.Errorf("%w: %v", ErrDisconnected, err))
}

func (w *watch[T]) decode(e *storev1.Event) (*store.Event[T], error) {
	et, ok := eventTypeFromProto(e.GetType())
	if !ok {
		return nil, fmt.Errorf("%w: unknown event type %v for %s/%s", store.ErrDecode, e.GetType(), w.kind, e.GetKey())
	}
	var v T
	if err := unmarshalAs(w.client.codec, e.GetValue(), &v); err != nil {
		return nil, fmt.Errorf("%w: %s/%s: %v", store.ErrDecode, w.kind, e.GetKey(), err)
	}
	return &store.Event[T]{Kind: w.kind, Name: e.GetKey(), EventType: et, Object: v, Replay: e.GetReplay()}, nil
}

// deliver owns out for its entire lifetime and is the only goroutine that
// writes to or closes it.
func (w *watch[T]) deliver() {
	defer w.wg.Done()
	defer close(w.out)
	defer w.cancel()
	for {
		w.mu.Lock()
		// Replay does not count against BufferSize. Checking overflow while
		// snapshot events are still queued would drop the rest of the replay
		// if live writes arrived before the consumer started reading.
		if w.coalesce {
			w.admitMerge()
		} else if !w.ended && !w.replaying() {
			w.admitOverflow()
		}
		// Drain events already received even after the stream ends. finish
		// keeps that queue for every terminal error, including overflow sent
		// by the server. Client-side overflow clears the queue itself.
		if w.sending == nil {
			w.sending = w.next()
		}
		sending := w.sending
		ended := w.ended
		end := w.end
		w.mu.Unlock()

		if sending != nil {
			select {
			case w.out <- sending.ev:
				w.mu.Lock()
				if w.sending.live {
					w.live--
				} else {
					w.replay--
				}
				w.sending = nil
				w.mu.Unlock()
			case <-w.notify:
			case <-w.ctx.Done():
				return
			case <-w.stop:
				w.reportClosed()
				return
			}
			continue
		}
		if ended {
			if end != nil {
				select {
				case w.out <- end:
				case <-w.ctx.Done():
				case <-w.stop:
					w.reportClosed()
				}
			}
			return
		}

		select {
		case <-w.notify:
		case <-w.ctx.Done():
			return
		case <-w.stop:
			w.reportClosed()
			return
		}
	}
}

// reportClosed delivers ErrClosed to a consumer that is waiting. The send
// does not block, so Close cannot hang on a consumer that is not reading.
func (w *watch[T]) reportClosed() {
	if w.ctx.Err() != nil {
		return
	}
	select {
	case w.out <- w.errorEvent(store.ErrClosed):
	default:
	}
}

// close ends the watch for Client.Close and waits for its goroutines.
func (w *watch[T]) close() {
	w.stopOnce.Do(func() { close(w.stop) })
	w.cancel()
	w.wg.Wait()
}

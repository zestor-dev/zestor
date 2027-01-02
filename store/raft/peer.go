package raft

import (
	"cmp"
	"context"
	crand "crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
)

// A raft member must remember its votes and its log for as long as it is a
// member. One that lost its directory and carries on under its old identity
// can elect a leader that lacks acknowledged writes. So every directory gets a
// random identity when it is first used, and a member's address in the cluster
// is "host:port#identity". Calls meant for another identity are refused, which
// leaves a node that lost its directory without a vote until the leader has
// replaced the old member by the new one.

var identityKey = []byte("zestor/identity")

func identity(s raft.StableStore) (string, error) {
	b, err := s.Get(identityKey)
	if err == nil && len(b) > 0 {
		return string(b), nil
	}
	if err != nil && err.Error() != "not found" { // the library compares it like this too
		return "", err
	}
	id := crand.Text()
	return id, s.Set(identityKey, []byte(id))
}

func fullAddr(host, identity string) string { return host + "#" + identity }

func hostOf(a raft.ServerAddress) string {
	host, _, _ := strings.Cut(string(a), "#")
	return host
}

// sameNode tells whether both addresses are of a node with the same data, which
// may have moved to another host.
func sameNode(a, b raft.ServerAddress) bool {
	_, x, _ := strings.Cut(string(a), "#")
	_, y, _ := strings.Cut(string(b), "#")
	return x == y
}

// message is a question from one node to another, outside of raft.
type message struct {
	Op string // probe, join, or sync
	ID string // who asks
}

type answer struct {
	ID     string
	Addr   string // full address of the node that answers
	Formed bool   // it knows of a cluster
	Term   uint64
	Index  uint64
	Err    string
}

// peers carries messages. The network and the simulated one in the tests
// implement it.
type peers interface {
	call(ctx context.Context, host string, m message) (answer, error)
	handle(func(message) answer)
}

func (s *Store[T]) answer(m message) answer {
	ctx, cancel := context.WithTimeout(s.base, callTimeout)
	defer cancel()
	a := answer{ID: s.id, Addr: string(s.addr), Term: s.r.CurrentTerm()}
	var err error
	switch m.Op {
	case "probe":
		conf := s.members()
		a.Formed = len(conf) > 0
	case "join":
		if host, ok := s.peerHosts[m.ID]; ok {
			err = s.admit(ctx, m.ID, host)
		} else {
			err = fmt.Errorf("raft: %q is not in Peers", m.ID)
		}
	case "sync":
		a.Index, err = s.confirm(ctx)
	default:
		err = fmt.Errorf("raft: unknown request %q", m.Op)
	}
	if err != nil {
		a.Err = err.Error()
	}
	return a
}

const (
	callTimeout = 5 * time.Second
	syncTimeout = 2 * time.Second // for what takes one round trip
	probePause  = 50 * time.Millisecond
)

func (s *Store[T]) members() []raft.Server {
	return s.r.GetConfiguration().Configuration().Servers
}

// join runs on a node without data until it is part of a cluster: either the
// new one that all the nodes in Peers form, or the one that exists.
func (s *Store[T]) join() {
	hosts := maps.Clone(s.peerHosts)
	delete(hosts, s.id)
	first := slices.Min(slices.Collect(maps.Keys(s.peerHosts)))
	for len(s.members()) == 0 {
		got := s.askAll(hosts, message{Op: "probe", ID: s.id})
		formed := map[string]string{}
		for id, a := range got {
			if a.Formed {
				formed[id] = hosts[id]
			}
		}
		switch {
		case len(formed) > 0:
			// Only the leader acts on it, and only if this node is not a
			// member yet. A member just waits for the leader's log.
			s.askAll(formed, message{Op: "join", ID: s.id})
		case len(got) == len(hosts) && s.id == first:
			// Nobody has data, and one node decides who the members are. A
			// node that does not answer might have data, so all must.
			conf := raft.Configuration{Servers: []raft.Server{{ID: raft.ServerID(s.id), Address: s.addr}}}
			for id, a := range got {
				conf.Servers = append(conf.Servers, raft.Server{ID: raft.ServerID(id), Address: raft.ServerAddress(a.Addr)})
			}
			slices.SortFunc(conf.Servers, func(a, b raft.Server) int { return cmp.Compare(a.ID, b.ID) })
			_ = s.r.BootstrapCluster(conf).Error() // if it fails, this is tried again
		}
		select {
		case <-s.done:
			return
		case <-time.After(s.retry):
		}
		if s.Err() != nil {
			return
		}
	}
}

func (s *Store[T]) askAll(hosts map[string]string, m message) map[string]answer {
	var mu sync.Mutex
	var wg sync.WaitGroup
	got := map[string]answer{}
	for id, host := range hosts {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(s.base, callTimeout)
			defer cancel()
			if a, err := s.net.call(ctx, host, m); err == nil && a.ID == id {
				mu.Lock()
				got[id] = a
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return got
}

// shared runs ask for all the calls that wait for it. One that is running does
// not count for a new call, as its answer may be from before: that call shares
// the next one.
type shared struct {
	ask  func() (uint64, error)
	busy sync.Mutex
	mu   sync.Mutex
	next *round // not started yet
}

type round struct {
	done  chan struct{}
	index uint64
	err   error
}

func (s *shared) do(ctx context.Context) (uint64, error) {
	s.mu.Lock()
	r := s.next
	if r == nil {
		r = &round{done: make(chan struct{})}
		s.next = r
		go func() {
			s.busy.Lock()
			defer s.busy.Unlock()
			s.mu.Lock()
			s.next = nil
			s.mu.Unlock()
			r.index, r.err = s.ask()
			close(r.done)
		}()
	}
	s.mu.Unlock()
	select {
	case <-r.done:
		return r.index, r.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// confirm returns the last entry applied, once a majority confirmed that this
// node still leads. Every write acknowledged before the call is at or below it.
//
// raft.VerifyLeader does not do: it counts any reply that arrives after the
// call, so a leader that was suspended can take one from before for a yes.
func (s *Store[T]) confirm(ctx context.Context) (uint64, error) { return s.confirms.do(ctx) }

// askLeader has the leader confirm, and returns the same.
func (s *Store[T]) askLeader() (uint64, error) {
	addr, _ := s.r.LeaderWithID()
	if addr == "" {
		return 0, errors.New("none is known")
	}
	ctx, cancel := context.WithTimeout(s.base, syncTimeout)
	defer cancel()
	a, err := s.net.call(ctx, hostOf(addr), message{Op: "sync", ID: s.id})
	if err == nil && a.Err != "" {
		err = errors.New(a.Err)
	}
	return a.Index, err
}

// confirmNow asks the members for their term. To elect another leader, a
// majority had to move to a later term first, and none goes back.
func (s *Store[T]) confirmNow() (uint64, error) {
	l := s.leading()
	if l == nil {
		return 0, s.notLeader()
	}
	return s.confirmLead(l, syncTimeout)
}

func (s *Store[T]) confirmLead(l *leadership, limit time.Duration) (uint64, error) {
	ctx, cancel := context.WithTimeout(l.ctx, limit)
	defer cancel()
	members := s.members()
	votes := make(chan bool, len(members))
	for _, m := range members {
		if string(m.ID) == s.id && sameNode(m.Address, s.addr) { // maybe under the address it had before
			// It may have voted for another leader, and only hear of it as such
			// in a moment.
			votes <- s.r.CurrentTerm() <= l.term
			continue
		}
		go func() {
			a, err := s.probe(ctx, hostOf(m.Address))
			votes <- err == nil && a.Addr == string(m.Address) && a.Term <= l.term
		}()
	}
	yes := 0
	for range members {
		select {
		case v := <-votes:
			if v {
				yes++
			}
		case <-ctx.Done():
			return 0, s.notLeader()
		}
		if yes > len(members)/2 {
			if s.leading() != l {
				break
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.index, nil
		}
	}
	return 0, s.notLeader()
}

// probe asks one member, after any earlier question to it is done. ctx limits
// only the wait for that: cancelling a question that was sent would cost its
// connection, and the slowest member gets one with every confirmation.
func (s *Store[T]) probe(ctx context.Context, host string) (answer, error) {
	s.mu.Lock()
	turn := s.turns[host]
	if turn == nil {
		turn = make(chan struct{}, 1)
		s.turns[host] = turn
	}
	s.mu.Unlock()
	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return answer{}, ctx.Err()
	}
	own, cancel := context.WithTimeout(s.base, syncTimeout)
	defer cancel()
	a, err := s.net.call(own, host, message{Op: "probe", ID: s.id})
	if err == nil {
		<-turn
	} else { // do not hammer a node that is down
		time.AfterFunc(probePause, func() { <-turn })
	}
	return a, err
}

// admit makes the node now at host the member called id. A member of that name
// with another identity has lost its data; it is removed first, as raft can
// only change one member at a time. One that only moved gets its new address.
func (s *Store[T]) admit(ctx context.Context, id, host string) error {
	if err := s.admitting.Acquire(ctx, 1); err != nil {
		return err
	}
	defer s.admitting.Release(1)
	l := s.leading()
	if l == nil {
		return s.notLeader()
	}
	a, err := s.net.call(ctx, host, message{Op: "probe", ID: s.id})
	if err != nil {
		return err
	}
	if a.ID != id {
		return fmt.Errorf("raft: the node at %s is %q, not %q", host, a.ID, id)
	}
	for _, m := range s.members() {
		if string(m.ID) != id {
			continue
		}
		if string(m.Address) == a.Addr {
			// That may be from a change that is not committed, and can still be
			// undone by another leader. A later entry of this one settles it.
			err := s.changed(ctx, func(limit time.Duration) raft.Future { return s.r.Barrier(limit) })
			if err == nil && s.leading() != l {
				return s.notLeader()
			}
			return err
		}
		if sameNode(m.Address, raft.ServerAddress(a.Addr)) {
			break
		}
		if err := s.RemovePeer(ctx, id); err != nil {
			return err
		}
	}
	return s.changed(ctx, func(limit time.Duration) raft.Future {
		return s.r.AddVoter(raft.ServerID(id), raft.ServerAddress(a.Addr), 0, limit)
	})
}

// ---- network

// mux shares one listener between raft, the messages above, and clients. A
// connection starts with its kind and a length-prefixed string: the full address
// it is meant for, a message, or for a client nothing.
type mux struct {
	net.Listener
	tls  *tls.Config
	addr string
	ch   chan net.Conn
	// clients takes the connections of clients, which it owns from then on.
	clients chan net.Conn
	allow   func(Role, tls.ConnectionState) error
	done    chan struct{}
	once    sync.Once
	ctx     context.Context // ends with Close
	stop    context.CancelFunc

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	idle  map[string][]idleConn  // for messages, by host
	raft  map[*raftConn]struct{} // that this node opened

	patience time.Duration // for the reply to a small request of raft
	fn       func(message) answer
}

type idleConn struct {
	net.Conn
	since time.Time
}

const (
	maxIdle     = 4 // per host
	idleTimeout = 30 * time.Second
	slowLink    = 256 << 10              // bytes per second
	slowDisk    = 1 << 20                // the same, for a node to handle what it received
	sendBuffer  = 256 << 10              // of a connection of raft; the system may double it
	chunk       = 64 << 10               // has to be sent within callTimeout
	keptTimeout = 500 * time.Millisecond // for an answer on a kept connection

	kindRaft    = 'R'
	kindMessage = 'M'
	kindClient  = 'C'
	maxFrame    = 1 << 14
)

func newMux(l net.Listener, c *tls.Config, addr string, allow func(Role, tls.ConnectionState) error) *mux {
	m := &mux{allow: allow, Listener: l, tls: c, addr: addr, ch: make(chan net.Conn), clients: make(chan net.Conn), done: make(chan struct{}), conns: map[net.Conn]struct{}{}, idle: map[string][]idleConn{}, raft: map[*raftConn]struct{}{}, patience: 2 * time.Second}
	m.ctx, m.stop = context.WithCancel(context.Background())
	go m.accept()
	return m
}

func (m *mux) accept() {
	for {
		c, err := m.Listener.Accept()
		if err == nil {
			go m.route(m.track(c))
			continue
		}
		select {
		case <-m.done:
			return
		case <-time.After(10 * time.Millisecond): // such as too many open files
		}
	}
}

// tracked connections are closed with the mux. Raft leaves the ones it
// accepted open.
type tracked struct {
	net.Conn
	m *mux
}

func (t *tracked) Close() error {
	t.m.mu.Lock()
	delete(t.m.conns, t.Conn)
	t.m.mu.Unlock()
	return t.Conn.Close()
}

// release returns the connection, which is no longer closed with the mux.
func (t *tracked) release() net.Conn {
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	delete(t.m.conns, t.Conn)
	return t.Conn
}

// allowed asks Config.Allow. By now the TLS handshake is done.
func (m *mux) allowed(c net.Conn, kind byte) bool {
	if m.allow == nil {
		return true
	}
	role := RoleMember
	if kind == kindClient {
		role = RoleClient
	}
	t, ok := c.(*tracked).Conn.(*tls.Conn)
	return ok && m.allow(role, t.ConnectionState()) == nil
}

func (m *mux) track(c net.Conn) net.Conn {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.done:
		_ = c.Close()
	default:
		m.conns[c] = struct{}{}
	}
	return &tracked{c, m}
}

func (m *mux) route(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(2 * callTimeout))
	kind := make([]byte, 1)
	if _, err := io.ReadFull(c, kind); err != nil {
		_ = c.Close()
		return
	}
	b, err := readFrame(c)
	if err == nil && !m.allowed(c, kind[0]) {
		err = errors.New("not allowed")
	}
	if err == nil && kind[0] == kindClient {
		_ = c.SetDeadline(time.Time{})
		select {
		case m.clients <- c.(*tracked).release():
			return
		case <-m.done:
		}
	}
	if err == nil && kind[0] == kindRaft && string(b) == m.addr {
		_ = c.SetDeadline(time.Time{})
		select {
		case m.ch <- c:
			return
		case <-m.done:
		}
	}
	for err == nil && kind[0] == kindMessage {
		m.mu.Lock()
		fn := m.fn
		m.mu.Unlock()
		var q message
		if fn == nil || json.Unmarshal(b, &q) != nil {
			break
		}
		out, _ := json.Marshal(fn(q))
		_ = c.SetDeadline(time.Now().Add(2 * idleTimeout))
		if writeFrame(c, nil, out) != nil {
			break
		}
		b, err = readFrame(c) // the next one on this connection
	}
	_ = c.Close()
}

func readFrame(r io.Reader) ([]byte, error) {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(n[:])
	if size > maxFrame {
		return nil, errCorrupt
	}
	b := make([]byte, size)
	_, err := io.ReadFull(r, b)
	return b, err
}

func writeFrame(w io.Writer, kind, b []byte) error {
	_, err := w.Write(append(binary.BigEndian.AppendUint32(kind, uint32(len(b))), b...))
	return err
}

func (m *mux) Accept() (net.Conn, error) {
	select {
	case c := <-m.ch:
		return c, nil
	case <-m.done:
		return nil, net.ErrClosed
	}
}

func (m *mux) Close() error {
	var err error
	m.once.Do(func() {
		close(m.done)
		m.stop()
		err = m.Listener.Close()
		m.dropAccepted()
		m.mu.Lock()
		defer m.mu.Unlock()
		for c := range m.raft {
			_ = c.Conn.Close()
		}
		clear(m.raft)
	})
	return err
}

// dropAccepted ends the connections from other nodes, which connect again.
func (m *mux) dropAccepted() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for c := range m.conns {
		_ = c.Close()
	}
}

// Addr is the full address, whose host may be a name.
func (m *mux) Addr() net.Addr { return nameAddr(m.addr) }

type nameAddr string

func (nameAddr) Network() string  { return "tcp" }
func (a nameAddr) String() string { return string(a) }

func (m *mux) dial(ctx context.Context, host string) (net.Conn, error) {
	if m.tls != nil {
		return (&tls.Dialer{Config: m.tls}).DialContext(ctx, "tcp", host)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", host)
}

// Dial implements raft.StreamLayer.
func (m *mux) Dial(a raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(m.ctx, timeout)
	defer cancel()
	c, err := m.dial(ctx, hostOf(a))
	if err != nil {
		return nil, err
	}
	raw := c
	if t, ok := c.(*tls.Conn); ok {
		raw = t.NetConn()
	}
	if t, ok := raw.(*net.TCPConn); ok { // so that what was written is not far from sent
		_ = t.SetWriteBuffer(sendBuffer)
	}
	_ = c.SetWriteDeadline(time.Now().Add(timeout))
	if err := writeFrame(c, []byte{kindRaft}, []byte(a)); err != nil {
		_ = c.Close()
		return nil, err
	}
	r := &raftConn{Conn: c, m: m, to: a}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		_ = c.Close()
		return nil, net.ErrClosed
	}
	m.raft[r] = struct{}{}
	return r, c.SetWriteDeadline(time.Time{})
}

// raftConn is a connection that raft opened. It carries one request at a time.
//
// Raft allows 10 seconds for a request and its reply. That is too short for a
// large one on a slow link, which raft would then repeat for ever. And it is
// long if the network has dropped a connection without a sign: nothing is
// written meanwhile, and raft keeps several, which it would try one after the
// other. So raft's limit is not used. A request may take as long as it makes
// progress, the wait for the reply depends on how much was sent, and the first
// connection to time out ends the unused ones to the same node.
type raftConn struct {
	net.Conn
	m    *mux
	to   raft.ServerAddress
	busy atomic.Bool // a request was sent, and no reply has come

	sent int       // bytes of the current request
	at   time.Time // when the last of them were sent
}

// SetDeadline is what raft calls before a request.
func (c *raftConn) SetDeadline(time.Time) error { return c.Conn.SetDeadline(time.Time{}) }

func (c *raftConn) Write(b []byte) (n int, err error) {
	if !c.busy.Swap(true) {
		c.sent = 0
	}
	for n < len(b) && err == nil {
		var k int
		_ = c.Conn.SetWriteDeadline(time.Now().Add(max(c.m.patience, callTimeout)))
		k, err = c.Conn.Write(b[n:min(n+chunk, len(b))])
		n += k
	}
	c.sent, c.at = c.sent+n, time.Now()
	c.check(err)
	return n, err
}

func (c *raftConn) Read(b []byte) (int, error) {
	if c.busy.Load() {
		// What is still on its way, then the work of the other node, which
		// usually stores it.
		wait := time.Duration(min(c.sent, 2*sendBuffer))*time.Second/slowLink + time.Duration(c.sent)*time.Second/slowDisk
		_ = c.Conn.SetReadDeadline(c.at.Add(c.m.patience + wait))
	}
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.busy.Store(false)
	}
	c.check(err)
	return n, err
}

func (c *raftConn) check(err error) {
	var e net.Error
	if !errors.As(err, &e) || !e.Timeout() {
		return
	}
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	for o := range c.m.raft {
		if o != c && o.to == c.to && !o.busy.Load() {
			go o.Close()
		}
	}
}

func (c *raftConn) Close() error {
	c.m.mu.Lock()
	delete(c.m.raft, c)
	c.m.mu.Unlock()
	return c.Conn.Close()
}

func (m *mux) handle(fn func(message) answer) { m.mu.Lock(); m.fn = fn; m.mu.Unlock() }

// call asks the node at host. A connection kept from an earlier call may be
// dead, with or without a sign of it. The question, which does no harm when it
// is asked twice, is then asked again on a new one.
func (m *mux) call(ctx context.Context, host string, q message) (answer, error) {
	b, err := json.Marshal(q)
	if err != nil {
		return answer{}, err
	}
	if c := m.kept(host); c != nil {
		first, cancel := context.WithTimeout(ctx, keptTimeout)
		a, err := m.ask(first, c, host, nil, b)
		cancel()
		if err == nil || ctx.Err() != nil {
			return a, err
		}
		m.forget(host) // the others are no better
	}
	c, err := m.dial(ctx, host)
	if err != nil {
		return answer{}, err
	}
	return m.ask(ctx, m.track(c), host, []byte{kindMessage}, b)
}

func (m *mux) ask(ctx context.Context, c net.Conn, host string, kind, q []byte) (a answer, err error) {
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	if err = writeFrame(c, kind, q); err == nil {
		var b []byte
		if b, err = readFrame(c); err == nil {
			err = json.Unmarshal(b, &a)
		}
	}
	if !stop() || err != nil {
		_ = c.Close()
		return a, errors.Join(err, ctx.Err())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.idle[host]) < maxIdle {
		m.idle[host] = append(m.idle[host], idleConn{c, time.Now()})
	} else {
		go c.Close()
	}
	return a, nil
}

func (m *mux) forget(host string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.idle[host] {
		go c.Close()
	}
	delete(m.idle, host)
}

func (m *mux) kept(host string) net.Conn {
	m.mu.Lock()
	defer m.mu.Unlock()
	for l := m.idle[host]; len(l) > 0; {
		c := l[len(l)-1]
		l = l[:len(l)-1]
		m.idle[host] = l
		if time.Since(c.since) < idleTimeout {
			return c.Conn
		}
		go c.Close()
	}
	return nil
}

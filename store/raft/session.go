package raft

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/zestor-dev/zestor/store"
)

// A session owns keys, its locks, and they are deleted when it ends. Which
// sessions there are and what they own is replicated. When they end is not: the
// leader alone keeps the time, in memory, so a sign of life writes nothing.
//
// Two holders never overlap, as the leader waits longer than the client:
//
//   - The client gives up when 3/4 of the TTL have passed since it sent the last
//     sign of life that was answered. The leader waits for all of it, and
//     starts when it answers, which is later. The rest is for clocks that do not
//     run alike, and for the holder to stop.
//   - A new leader gives every session its whole TTL again. The one before only
//     answers once a majority confirmed, after the question had arrived, that it
//     still leads. So the time of the new one starts after that was sent.
//   - Once the leader decided to end a session, it accepts no sign of life any
//     more in that term, and the decision is void in any other.

var (
	// ErrSessionEnded means that the session is over, and its locks with it.
	ErrSessionEnded = errors.New("raft: the session has ended")
	// ErrLocked means that a key belongs to a session, which alone can change
	// it. Nothing was written.
	ErrLocked = errors.New("raft: the key is locked")
)

const (
	minTTL = time.Second
	maxTTL = 24 * time.Hour
)

func checkTTL(d time.Duration) error {
	if d < minTTL || d > maxTTL {
		return fmt.Errorf("raft: a TTL of %v is not between %v and %v", d, minTTL, maxTTL)
	}
	return nil
}

type session struct {
	ttl time.Duration
	// A client sends one batch of operations at a time, and again if it gets no
	// answer. seq is that of the last one, and codes is its outcome: a batch
	// that arrives once more changes nothing and has the same outcome, and one
	// from before, which was delayed, is ignored.
	seq   uint64
	codes []byte
	keys  map[id]struct{}

	// Only the leader uses these.
	until time.Time
	ended uint64 // the term in which it was decided to end it
}

// The outcome of an operation on a lock.
const (
	notDone  byte = iota // another has it, or for an unlock, this session has not
	acquired             // and did not have it before
	kept                 // had it already
	released
)

// ---- state machine

// applyLocks runs the operations of a session in order. The store only sees
// what they come to.
func (s *Store[T]) applyLocks(c command, res *result[T]) error {
	x := s.sessions[c.Session]
	switch {
	case x == nil:
		res.err = ErrSessionEnded
		return nil
	case c.Seq == x.seq:
		res.codes = x.codes
		return nil
	case c.Seq < x.seq:
		res.err = ErrUncertain // nobody waits for it
		return nil
	}
	codes := make([]byte, len(c.Ops))
	owns := map[id]bool{} // where that changed
	at := map[id]int{}
	var ops []op
	for i, o := range c.Ops {
		k := id{o.Kind, o.Key}
		mine, changed := owns[k]
		_, exists := s.raw[k.kind][k.key]
		if !changed {
			mine = s.owner[k] == c.Session
		} else {
			exists = mine
		}
		switch {
		case k.kind == "": // refused by the leader
			continue
		case o.Del && mine:
			codes[i] = released
		case !o.Del && mine:
			codes[i] = kept
		case !o.Del && !exists:
			codes[i] = acquired
		default:
			continue
		}
		owns[k] = !o.Del
		if j, ok := at[k]; ok {
			ops[j] = o
			continue
		}
		at[k] = len(ops)
		ops = append(ops, o)
	}
	if err := s.apply(ops, false, &result[T]{}); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, mine := range owns {
		if mine {
			s.owner[k], x.keys[k] = c.Session, struct{}{}
		} else {
			delete(s.owner, k)
			delete(x.keys, k)
		}
	}
	x.seq, x.codes, res.codes = c.Seq, codes, codes
	return nil
}

func (s *Store[T]) applyOpen(index uint64, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[index] = &session{ttl: ttl, keys: map[id]struct{}{}, until: time.Now().Add(ttl)}
}

func (s *Store[T]) applyEnd(ids []uint64) error {
	var ops []op
	for _, n := range ids {
		if x := s.sessions[n]; x != nil {
			for k := range x.keys {
				ops = append(ops, op{Kind: k.kind, Key: k.key, Del: true})
			}
		}
	}
	sortOps(ops) // every node sends the same events
	if err := s.apply(ops, false, &result[T]{}); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range ops {
		delete(s.owner, id{o.Kind, o.Key})
	}
	for _, n := range ids {
		delete(s.sessions, n)
	}
	return nil
}

// locked returns an error if ops, which are of no session, touch a lock.
func (s *Store[T]) locked(ops []op) error {
	if len(s.owner) == 0 {
		return nil
	}
	for _, o := range ops {
		if s.owner[id{o.Kind, o.Key}] != 0 {
			return fmt.Errorf("%w: %s/%s", ErrLocked, o.Kind, o.Key)
		}
	}
	return nil
}

func sortOps(ops []op) {
	slices.SortFunc(ops, func(a, b op) int { return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Key, b.Key)) })
}

// saved is a session in a snapshot, where the owner is noted with every key.
type saved struct {
	ID, Seq uint64
	TTL     time.Duration
	Codes   []byte
}

// savedSessions is called with mu held.
func (s *Store[T]) savedSessions() []saved {
	var l []saved
	for _, n := range slices.Sorted(maps.Keys(s.sessions)) {
		x := s.sessions[n]
		l = append(l, saved{ID: n, Seq: x.seq, TTL: x.ttl, Codes: x.codes})
	}
	return l
}

// restoreSessions is called with mu held.
func (s *Store[T]) restoreSessions(c command) {
	s.sessions, s.owner = map[uint64]*session{}, map[id]uint64{}
	for _, v := range c.Sessions {
		s.sessions[v.ID] = &session{ttl: v.TTL, seq: v.Seq, codes: v.Codes, keys: map[id]struct{}{}}
	}
	for _, o := range c.Ops {
		if x := s.sessions[o.Owner]; x != nil {
			k := id{o.Kind, o.Key}
			s.owner[k], x.keys[k] = o.Owner, struct{}{}
		}
	}
}

// ---- the leader

// renewAll gives every session its whole TTL. Called with mu held, when this
// node starts to lead. What was decided in the same term stands.
func (s *Store[T]) renewAll() {
	now := time.Now()
	for _, x := range s.sessions {
		x.until = now.Add(x.ttl)
	}
}

// expire ends the sessions that gave no sign of life, as long as l lasts.
func (s *Store[T]) expire(l *leadership) {
	for {
		ids, wait := s.expired(l)
		if len(ids) > 0 {
			if s.write(l.ctx, command{Term: l.term, End: ids}).err == nil {
				continue
			}
			wait = 50 * time.Millisecond
		}
		select {
		case <-l.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// expired decides which sessions end, and how long there is nothing to decide:
// until the first one is due, or one that does not exist yet could be.
func (s *Store[T]) expired(l *leadership) (ids []uint64, wait time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wait = minTTL
	if s.lead != l {
		return nil, wait
	}
	now := time.Now()
	for n, x := range s.sessions {
		left := x.until.Sub(now)
		if left > 0 && x.ended != l.term {
			wait = min(wait, left)
			continue
		}
		x.ended = l.term
		ids = append(ids, n)
	}
	slices.Sort(ids)
	return ids, wait
}

// renew notes a sign of life of session n.
func (s *Store[T]) renew(ctx context.Context, n uint64) error {
	l := s.leading()
	if l == nil {
		return s.notLeader()
	}
	if _, err := s.confirm(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lead != l {
		return ErrNotLeader
	}
	x := s.sessions[n]
	if x == nil || x.ended == l.term {
		return ErrSessionEnded
	}
	x.until = time.Now().Add(x.ttl)
	return nil
}

// ---- what clients ask

const sessionPath = "/session"

// sessionCall is a request about a session: to open it, to renew it, to end it,
// or to run the operations with number Seq.
type sessionCall struct {
	Do  string
	ID  uint64        `json:",omitempty"`
	TTL time.Duration `json:",omitempty"`
	Seq uint64        `json:",omitempty"`
	Ops []lockOp      `json:",omitempty"`
}

type lockOp struct {
	Kind, Key string
	Raw       []byte `json:",omitempty"`
	Unlock    bool   `json:",omitempty"`
}

type sessionAnswer struct {
	ID    uint64 `json:",omitempty"`
	Ended bool   `json:",omitempty"`
	// Most is how many bytes of operations fit into one entry, told when a
	// session is opened.
	Most int `json:",omitempty"`
	// Retry is set if the question should be asked again, maybe of another node.
	Retry string `json:",omitempty"`
	// Results can be fewer than the operations, which are then to be sent again
	// from there, with the next number.
	Results []lockResult `json:",omitempty"`
}

type lockResult struct {
	Code byte   `json:",omitempty"`
	Err  string `json:",omitempty"`
	Is   string `json:",omitempty"` // the text of a known error that Err is
}

func (s *Store[T]) handleSession(known []error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var q sessionCall
		// Values are a third larger in JSON, and names up to six times. This is
		// enough for any batch, so what exceeds it is a single operation.
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(2*s.maxEntry+8*maxBatchBytes))).Decode(&q)
		var big *http.MaxBytesError
		switch {
		case errors.As(err, &big):
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		case err != nil:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		a, err := s.session(r.Context(), q, known)
		if errors.Is(err, ErrSessionEnded) {
			a = sessionAnswer{Ended: true}
		} else if err != nil {
			a = sessionAnswer{Retry: err.Error()}
		}
		_ = json.NewEncoder(w).Encode(a)
	}
}

func (s *Store[T]) session(ctx context.Context, q sessionCall, known []error) (a sessionAnswer, err error) {
	switch q.Do {
	case "renew":
		return a, s.renew(ctx, q.ID)
	case "end":
		return a, s.write(ctx, command{End: []uint64{q.ID}}).err
	case "open":
		if checkTTL(q.TTL) != nil {
			return a, ErrSessionEnded
		}
		res := s.write(ctx, command{Open: q.TTL})
		return sessionAnswer{ID: res.index, Most: s.maxEntry}, res.err
	}
	if err := s.canWrite(ctx); err != nil {
		return a, err
	}
	c := command{Session: q.ID, Seq: q.Seq}
	errs := make([]error, 0, len(q.Ops))
	size := 128
	for _, l := range q.Ops {
		o, err := s.lockOp(l)
		if n := o.size(); err == nil && 128+n > s.maxEntry {
			o, err = op{}, fmt.Errorf("%w: %d bytes, max %d", ErrTooLarge, n, s.maxEntry)
		}
		if size += o.size(); size > s.maxEntry && len(errs) > 0 {
			break
		}
		// One that is refused takes its place without a kind.
		c.Ops, errs = append(c.Ops, o), append(errs, err)
	}
	res := s.write(ctx, c)
	if res.err != nil {
		return a, res.err
	}
	for i, code := range res.codes {
		r := lockResult{Code: code}
		if i < len(errs) && errs[i] != nil {
			r.Err = errs[i].Error()
			for _, k := range known {
				if errors.Is(errs[i], k) {
					r.Is = k.Error()
					break
				}
			}
		}
		a.Results = append(a.Results, r)
	}
	return a, nil
}

// lockOp checks what a client sent.
func (s *Store[T]) lockOp(l lockOp) (op, error) {
	if l.Kind == "" {
		return op{}, store.ErrKindRequired
	}
	if err := store.CheckName(l.Kind, l.Key); err != nil {
		return op{}, err
	}
	if l.Unlock {
		return op{Kind: l.Kind, Key: l.Key, Del: true}, nil
	}
	var v T
	if err := s.codec.Unmarshal(l.Raw, &v); err != nil {
		return op{}, fmt.Errorf("%w: %v", store.ErrDecode, err)
	}
	raw, err := s.prepare(l.Kind, v)
	if err != nil {
		return op{}, err
	}
	return op{Kind: l.Kind, Key: l.Key, Raw: raw}, nil
}

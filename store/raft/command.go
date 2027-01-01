package raft

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// op is one write. Values are kept encoded, so a node that runs an older T
// still stores and compares exactly what the others do.
type op struct {
	Kind, Key string
	Raw       []byte
	Del       bool
	Owner     uint64 // the session it belongs to; in snapshots only
}

// size is what the op takes at most when it is encoded.
func (o op) size() int { return len(o.Kind) + len(o.Key) + len(o.Raw) + 32 }

// command is one log entry: writes that are applied together. No ops at all is
// how a new leader learns that it has applied everything before its term.
type command struct {
	Term uint64 // if set, apply only when the entry was logged in this term
	Ops  []op

	// See session.go. At most one of the first three is used.
	Session  uint64        // Ops are of this session
	Open     time.Duration // starts a session with this TTL, and the index of the entry as its ID
	End      []uint64      // ends these sessions
	Seq      uint64        // number of Ops within Session
	Sessions []saved       // in snapshots only
}

const formatVersion = 1

var errCorrupt = errors.New("raft: corrupt or unknown encoding")

func appendBytes[S string | []byte](b []byte, s S) []byte {
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

func (c command) encode() []byte {
	n := 64 + 10*len(c.End)
	for _, o := range c.Ops {
		n += o.size()
	}
	b := append(make([]byte, 0, n), formatVersion)
	for _, v := range []uint64{c.Term, c.Session, c.Seq, uint64(c.Open), uint64(len(c.End))} {
		b = binary.AppendUvarint(b, v)
	}
	for _, v := range c.End {
		b = binary.AppendUvarint(b, v)
	}
	b = binary.AppendUvarint(b, uint64(len(c.Sessions)))
	for _, s := range c.Sessions {
		b = binary.AppendUvarint(b, s.ID)
		b = binary.AppendUvarint(b, s.Seq)
		b = binary.AppendUvarint(b, uint64(s.TTL))
		b = appendBytes(b, s.Codes)
	}
	b = binary.AppendUvarint(b, uint64(len(c.Ops)))
	for _, o := range c.Ops {
		switch {
		case o.Del:
			b = append(b, 1)
		case o.Owner != 0:
			b = binary.AppendUvarint(append(b, 2), o.Owner)
		default:
			b = append(b, 0)
		}
		b = appendBytes(b, o.Kind)
		b = appendBytes(b, o.Key)
		if !o.Del {
			b = appendBytes(b, o.Raw)
		}
	}
	return b
}

type reader struct {
	b   []byte
	err error
}

func (r *reader) uvarint() uint64 {
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.err, r.b = errCorrupt, nil
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *reader) byte() byte {
	if len(r.b) == 0 {
		r.err = errCorrupt
		return 0
	}
	c := r.b[0]
	r.b = r.b[1:]
	return c
}

func (r *reader) bytes() []byte {
	n := r.uvarint()
	if n > uint64(len(r.b)) {
		r.err, r.b = errCorrupt, nil
		return nil
	}
	s := r.b[:n:n]
	r.b = r.b[n:]
	return s
}

func decodeCommand(b []byte) (command, error) {
	r := &reader{b: b}
	if v := r.byte(); v != formatVersion {
		return command{}, fmt.Errorf("%w: version %d", errCorrupt, v)
	}
	c := command{Term: r.uvarint(), Session: r.uvarint(), Seq: r.uvarint(), Open: time.Duration(r.uvarint())}
	for n := r.uvarint(); n > 0 && r.err == nil; n-- {
		c.End = append(c.End, r.uvarint())
	}
	for n := r.uvarint(); n > 0 && r.err == nil; n-- {
		c.Sessions = append(c.Sessions, saved{ID: r.uvarint(), Seq: r.uvarint(), TTL: time.Duration(r.uvarint()), Codes: bytes.Clone(r.bytes())})
	}
	for n := r.uvarint(); n > 0 && r.err == nil; n-- {
		o := op{}
		switch r.byte() {
		case 0:
		case 1:
			o.Del = true
		case 2:
			o.Owner = r.uvarint()
		default:
			return command{}, errCorrupt
		}
		o.Kind, o.Key = string(r.bytes()), string(r.bytes())
		if !o.Del {
			o.Raw = r.bytes()
		}
		c.Ops = append(c.Ops, o)
	}
	if r.err == nil && len(r.b) > 0 {
		r.err = errCorrupt
	}
	if r.err != nil {
		return command{}, r.err
	}
	return c, nil
}

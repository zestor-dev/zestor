package raft

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// op is one write. Values are kept encoded, so a node that runs an older T
// still stores and compares exactly what the others do.
type op struct {
	Kind, Key string
	Raw       []byte
	Del       bool
}

// command is one log entry: writes that are applied together. No ops at all is
// how a new leader learns that it has applied everything before its term.
type command struct {
	Term uint64 // if set, apply only when the entry was logged in this term
	Ops  []op
}

const formatVersion = 1

var errCorrupt = errors.New("raft: corrupt or unknown encoding")

func appendBytes[S string | []byte](b []byte, s S) []byte {
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

func (c command) encode() []byte {
	n := 32
	for _, o := range c.Ops {
		n += len(o.Kind) + len(o.Key) + len(o.Raw) + 16
	}
	b := append(make([]byte, 0, n), formatVersion)
	b = binary.AppendUvarint(b, c.Term)
	b = binary.AppendUvarint(b, uint64(len(c.Ops)))
	for _, o := range c.Ops {
		flag := byte(0)
		if o.Del {
			flag = 1
		}
		b = append(b, flag)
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
	c := command{Term: r.uvarint()}
	for n := r.uvarint(); n > 0 && r.err == nil; n-- {
		o := op{}
		switch r.byte() {
		case 0:
		case 1:
			o.Del = true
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

// Package snowflake generates time-ordered 63-bit ids:
// 41 bits of milliseconds since 2026-01-01T00:00:00Z, 10 bits node id and a
// 12-bit sequence.
package snowflake

import (
	"fmt"
	"strconv"
	"sync"
	"time"
)

// Epoch is the zero time of the id timestamp.
var Epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const (
	nodeBits = 10
	seqBits  = 12
	maxNode  = 1<<nodeBits - 1
	maxSeq   = 1<<seqBits - 1
	// Width of the zero-padded decimal form.
	Width = 20
)

// Generator produces strictly increasing ids, also when the wall clock goes
// backwards (it keeps using the last timestamp and borrows from the future
// when the sequence is exhausted).
type Generator struct {
	mu   sync.Mutex
	node int64
	last int64 // ms since Epoch
	seq  int64
	now  func() time.Time
}

// New returns a generator for node 0..1023.
func New(node int) (*Generator, error) {
	if node < 0 || node > maxNode {
		return nil, fmt.Errorf("snowflake: node %d out of range 0..%d", node, maxNode)
	}
	return &Generator{node: int64(node), last: -1, now: time.Now}, nil
}

// Next returns the next id.
func (g *Generator) Next() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	ms := g.now().Sub(Epoch).Milliseconds()
	if ms < 0 {
		ms = 0
	}
	if ms <= g.last {
		g.seq++
		if g.seq > maxSeq {
			g.last++
			g.seq = 0
		}
	} else {
		g.last = ms
		g.seq = 0
	}
	return g.last<<(nodeBits+seqBits) | g.node<<seqBits | g.seq
}

// Format renders an id as a 20-digit zero-padded decimal string, so that
// lexical order equals numeric order.
func Format(id int64) string {
	s := strconv.FormatInt(id, 10)
	if len(s) >= Width {
		return s
	}
	return "00000000000000000000"[:Width-len(s)] + s
}

// Parse parses the decimal form.
func Parse(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id < 0 {
		return 0, fmt.Errorf("snowflake: invalid id %q", s)
	}
	return id, nil
}

// Time returns the timestamp encoded in an id.
func Time(id int64) time.Time {
	return Epoch.Add(time.Duration(id>>(nodeBits+seqBits)) * time.Millisecond)
}

// Node returns the node id encoded in an id.
func Node(id int64) int { return int(id >> seqBits & maxNode) }

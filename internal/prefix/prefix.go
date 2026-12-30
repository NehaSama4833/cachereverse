// Package prefix is the router's guess of what each backend has in its prefix
// cache.
//
// A prompt is cut into fixed size blocks and each block is hashed together
// with everything before it, so two prompts share a hash at position i only if
// they are equal up to the end of block i. Each backend gets an LRU set of the
// hashes recently sent to it. This is the same approach as the approximate
// prefix cache in llm-d's router, on bytes where that one uses tokens.
//
// It is only a guess: the router never asks the backend what it kept.
package prefix

import (
	"container/list"
	"encoding/binary"
	"hash/maphash"
)

// Index is not safe for concurrent use. The router holds its own lock.
type Index struct {
	blockSize int
	capacity  int // blocks remembered per backend
	maxBlocks int // blocks hashed per prompt
	seed      maphash.Seed
	backends  []lru
}

type lru struct {
	order *list.List // most recently used first; values are hashes
	at    map[uint64]*list.Element
}

func New(backends, blockSize, capacity int) *Index {
	x := &Index{blockSize: max(blockSize, 1), capacity: max(capacity, 1), maxBlocks: 4096,
		seed: maphash.MakeSeed(), backends: make([]lru, backends)}
	for i := range x.backends {
		x.Forget(i)
	}
	return x
}

// Hashes returns one chained hash per whole block of prompt. A last partial
// block is left out.
func (x *Index) Hashes(prompt []byte) []uint64 {
	n := min(len(prompt)/x.blockSize, x.maxBlocks)
	out := make([]uint64, n)
	var h maphash.Hash
	h.SetSeed(x.seed)
	var prev [8]byte
	for i := range n {
		h.Reset()
		h.Write(prev[:])
		h.Write(prompt[i*x.blockSize : (i+1)*x.blockSize])
		out[i] = h.Sum64()
		binary.LittleEndian.PutUint64(prev[:], out[i])
	}
	return out
}

// Match returns how many leading blocks the backend is believed to hold. It
// does not change what is remembered.
func (x *Index) Match(backend int, hashes []uint64) int {
	at := x.backends[backend].at
	for i, h := range hashes {
		if _, ok := at[h]; !ok {
			return i
		}
	}
	return len(hashes)
}

// Record notes that a prompt was sent to a backend. Blocks are touched last
// first, so that the start of a prompt is the last to be evicted: a prefix
// with its head gone is worth nothing.
func (x *Index) Record(backend int, hashes []uint64) {
	l := &x.backends[backend]
	for i := len(hashes) - 1; i >= 0; i-- {
		if e, ok := l.at[hashes[i]]; ok {
			l.order.MoveToFront(e)
		} else {
			l.at[hashes[i]] = l.order.PushFront(hashes[i])
		}
	}
	for l.order.Len() > x.capacity {
		delete(l.at, l.order.Remove(l.order.Back()).(uint64))
	}
}

// Forget drops everything known about a backend, which may have restarted.
func (x *Index) Forget(backend int) {
	x.backends[backend] = lru{order: list.New(), at: map[uint64]*list.Element{}}
}

func (x *Index) Len(backend int) int { return x.backends[backend].order.Len() }

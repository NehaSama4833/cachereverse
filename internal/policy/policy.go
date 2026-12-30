// Package policy picks a backend for a request. The first four mirror the
// policies in the Routewise simulator.
package policy

import (
	"fmt"
	"math"
)

// Candidate is what the router knows about one usable backend when a request
// arrives.
type Candidate struct {
	ID       int
	Inflight int
	Matched  int // leading blocks of this prompt believed cached there
}

type Request struct {
	Blocks     int // whole blocks in the prompt
	BlockBytes int
}

// Policy returns an index into candidates, which is never empty and is ordered
// by ID. Calls are serialised by the router.
type Policy interface {
	Pick(candidates []Candidate, r Request) int
}

type Config struct {
	// For prefix-load-aware: how the router prices a choice.
	TokensPerSecond float64 // prefill speed of one backend
	RequestSeconds  float64 // guess of the time one queued request costs
	Slots           int     // requests a backend serves at once
	// For prefix-bounded: how far above the mean load a backend may go.
	LoadFactor float64
}

var Names = []string{"round-robin", "least-inflight", "prefix-greedy", "prefix-load-aware", "prefix-bounded"}

func New(name string, c Config) (Policy, error) {
	switch name {
	case "round-robin":
		return &roundRobin{}, nil
	case "least-inflight":
		return leastInflight{}, nil
	case "prefix-greedy":
		return prefixGreedy{}, nil
	case "prefix-load-aware":
		if c.TokensPerSecond <= 0 || c.Slots <= 0 || c.RequestSeconds < 0 {
			return nil, fmt.Errorf("prefix-load-aware needs a prefill speed, slots and a request time")
		}
		return loadAware{c}, nil
	case "prefix-bounded":
		if c.LoadFactor < 1 {
			return nil, fmt.Errorf("prefix-bounded needs a load factor of at least 1")
		}
		return bounded{c.LoadFactor}, nil
	}
	return nil, fmt.Errorf("unknown policy %q (have %v)", name, Names)
}

// best returns the first index for which no other is better.
func best(c []Candidate, better func(a, b Candidate) bool) int {
	at := 0
	for i := 1; i < len(c); i++ {
		if better(c[i], c[at]) {
			at = i
		}
	}
	return at
}

type roundRobin struct{ next int }

// Pick takes the first backend at or after the next ID, so that a backend
// dropping out does not shift everyone's turn.
func (p *roundRobin) Pick(c []Candidate, _ Request) int {
	at := 0
	for i, x := range c {
		if x.ID >= p.next {
			at = i
			break
		}
	}
	p.next = c[at].ID + 1
	return at
}

type leastInflight struct{}

func (leastInflight) Pick(c []Candidate, _ Request) int {
	return best(c, func(a, b Candidate) bool { return a.Inflight < b.Inflight })
}

type prefixGreedy struct{}

func (prefixGreedy) Pick(c []Candidate, _ Request) int {
	return best(c, func(a, b Candidate) bool {
		return a.Matched > b.Matched || a.Matched == b.Matched && a.Inflight < b.Inflight
	})
}

// loadAware picks the lowest estimated time to first token: waiting for the
// requests ahead, plus reading the part of the prompt that is not cached.
type loadAware struct{ c Config }

func (p loadAware) Pick(c []Candidate, r Request) int {
	cost := func(x Candidate) float64 {
		uncached := float64((r.Blocks-x.Matched)*r.BlockBytes) / 4 // about 4 bytes a token
		return float64(x.Inflight)/float64(p.c.Slots)*p.c.RequestSeconds + uncached/p.c.TokensPerSecond
	}
	return best(c, func(a, b Candidate) bool { return cost(a) < cost(b) })
}

// bounded is prefix-greedy among backends that are not already well above the
// mean load, the rule of consistent hashing with bounded loads.
type bounded struct{ factor float64 }

func (p bounded) Pick(c []Candidate, r Request) int {
	total := 1 // the request being placed
	for _, x := range c {
		total += x.Inflight
	}
	limit := int(math.Ceil(p.factor * float64(total) / float64(len(c))))
	at := -1
	for i, x := range c {
		if x.Inflight >= limit {
			continue
		}
		if at < 0 || x.Matched > c[at].Matched || x.Matched == c[at].Matched && x.Inflight < c[at].Inflight {
			at = i
		}
	}
	// limit is above the mean, so someone is always below it.
	return at
}

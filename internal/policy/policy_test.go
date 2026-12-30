package policy

import (
	"math/rand/v2"
	"testing"
)

func pick(t *testing.T, name string, c []Candidate, r Request) int {
	t.Helper()
	p, err := New(name, Config{TokensPerSecond: 400, RequestSeconds: 1, Slots: 4, LoadFactor: 1.25})
	if err != nil {
		t.Fatal(err)
	}
	return c[p.Pick(c, r)].ID
}

func TestRoundRobinSkipsMissingBackendsWithoutShifting(t *testing.T) {
	p, _ := New("round-robin", Config{})
	all := []Candidate{{ID: 0}, {ID: 1}, {ID: 2}}
	without1 := []Candidate{{ID: 0}, {ID: 2}}
	var got []int
	for _, c := range [][]Candidate{all, all, all, all, without1, without1, all} {
		got = append(got, c[p.Pick(c, Request{})].ID)
	}
	want := []int{0, 1, 2, 0, 2, 0, 1}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

func TestHandWorkedChoices(t *testing.T) {
	// A hot backend holds the whole prompt, an idle one holds nothing.
	c := []Candidate{{ID: 0, Inflight: 6, Matched: 10}, {ID: 1, Inflight: 0, Matched: 0}, {ID: 2, Inflight: 1, Matched: 0}}
	small := Request{Blocks: 10, BlockBytes: 64} // 160 tokens, 0.4 s to read
	large := Request{Blocks: 10, BlockBytes: 2048}
	for _, x := range []struct {
		name string
		r    Request
		want int
	}{
		{"least-inflight", small, 1},
		{"prefix-greedy", small, 0},
		// Waiting behind 6 costs 1.5 s, reading 160 tokens costs 0.4 s.
		{"prefix-load-aware", small, 1},
		// Reading 5120 tokens costs 12.8 s, so it is worth waiting.
		{"prefix-load-aware", large, 0},
		// Mean load with this request is 8/3, limit ceil(3.33) = 4: 0 is over.
		{"prefix-bounded", small, 1},
	} {
		if got := pick(t, x.name, c, x.r); got != x.want {
			t.Errorf("%s: picked %d, want %d", x.name, got, x.want)
		}
	}
}

func TestBoundedNeverExceedsItsLimit(t *testing.T) {
	p, _ := New("prefix-bounded", Config{LoadFactor: 1.25})
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		c := make([]Candidate, 1+rng.IntN(6))
		total := 1
		for i := range c {
			c[i] = Candidate{ID: i, Inflight: rng.IntN(20), Matched: rng.IntN(5)}
			total += c[i].Inflight
		}
		at := p.Pick(c, Request{Blocks: 5, BlockBytes: 64})
		if at < 0 {
			t.Fatalf("nobody picked from %v", c)
		}
		if float64(c[at].Inflight) >= 1.25*float64(total)/float64(len(c))+1 {
			t.Fatalf("picked an overloaded backend: %v from %v", c[at], c)
		}
	}
}

func TestBadSettings(t *testing.T) {
	for _, x := range []struct {
		name string
		c    Config
	}{{"prefix-load-aware", Config{}}, {"prefix-bounded", Config{LoadFactor: 0.5}}, {"random", Config{}}} {
		if _, err := New(x.name, x.c); err == nil {
			t.Errorf("%s %+v accepted", x.name, x.c)
		}
	}
}

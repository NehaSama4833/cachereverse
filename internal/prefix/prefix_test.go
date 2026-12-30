package prefix

import (
	"strings"
	"testing"
)

func TestMatchIsTheSharedPrefix(t *testing.T) {
	x := New(2, 4, 100)
	a := x.Hashes([]byte("aaaabbbbccccdd"))
	if len(a) != 3 {
		t.Fatalf("a partial block must not count: %d hashes", len(a))
	}
	x.Record(0, a)
	cases := map[string]int{
		"aaaabbbbcccc": 3, "aaaabbbbXXXX": 2, "aaaaXXXXcccc": 1,
		// The same block later in the prompt is not the same prefix.
		"XXXXbbbbcccc": 0, "bbbb": 0, "aaa": 0,
	}
	for prompt, want := range cases {
		if got := x.Match(0, x.Hashes([]byte(prompt))); got != want {
			t.Errorf("%q: matched %d, want %d", prompt, got, want)
		}
	}
	if got := x.Match(1, a); got != 0 {
		t.Errorf("other backend matched %d", got)
	}
}

func TestEvictionKeepsTheHead(t *testing.T) {
	x := New(1, 1, 4)
	long := x.Hashes([]byte("abcdefgh"))
	x.Record(0, long)
	if got := x.Match(0, long); got != 4 {
		t.Fatalf("kept %d leading blocks, want 4", got)
	}
	other := x.Hashes([]byte("zy"))
	x.Record(0, other)
	if x.Match(0, long) != 2 || x.Match(0, other) != 2 || x.Len(0) != 4 {
		t.Errorf("long %d other %d size %d", x.Match(0, long), x.Match(0, other), x.Len(0))
	}
}

func TestForgetAndLimits(t *testing.T) {
	x := New(1, 2, 10)
	h := x.Hashes([]byte(strings.Repeat("q", 20000)))
	if len(h) != x.maxBlocks {
		t.Errorf("%d hashes", len(h))
	}
	x.Record(0, h)
	x.Forget(0)
	if x.Match(0, h) != 0 || x.Len(0) != 0 {
		t.Error("still remembered")
	}
}

package http1

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func read(s string) (*Request, string, error) {
	br := bufio.NewReader(strings.NewReader(s))
	r, err := ReadRequest(br, DefaultLimits)
	if err != nil {
		return nil, "", err
	}
	body, err := io.ReadAll(r.Body)
	return r, string(body), err
}

func TestGoodRequests(t *testing.T) {
	cases := []struct{ name, in, method, target, body string }{
		{"get", "GET /health HTTP/1.1\r\nHost: a\r\n\r\n", "GET", "/health", ""},
		{"length", "POST /completion HTTP/1.1\r\nHost: a\r\nContent-Length: 5\r\n\r\nhello", "POST", "/completion", "hello"},
		{"chunked", "POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: Chunked\r\n\r\n3\r\nabc\r\nA;x=y\r\n0123456789\r\n0\r\nX-T: 1\r\n\r\n", "POST", "/", "abc0123456789"},
		{"1.0 without host", "GET / HTTP/1.0\r\n\r\n", "GET", "/", ""},
		{"blank line first", "\r\nGET / HTTP/1.1\r\nHost: a\r\n\r\n", "GET", "/", ""},
		{"options star", "OPTIONS * HTTP/1.1\r\nHost: a\r\n\r\n", "OPTIONS", "*", ""},
	}
	for _, c := range cases {
		r, body, err := read(c.in)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if r.Method != c.method || r.Target != c.target || body != c.body {
			t.Errorf("%s: got %s %s %q", c.name, r.Method, r.Target, body)
		}
	}
}

// Each of these is read differently by some pair of servers, or is a plain
// violation. All must be refused.
func TestRefusedRequests(t *testing.T) {
	const h = "POST / HTTP/1.1\r\nHost: a\r\n"
	cases := []struct {
		name, in string
		status   int
	}{
		{"both framings", h + "Content-Length: 4\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n", 400},
		{"two lengths", h + "Content-Length: 1\r\nContent-Length: 2\r\n\r\nab", 400},
		{"same length twice", h + "Content-Length: 1\r\nContent-Length: 1\r\n\r\na", 400},
		{"length list", h + "Content-Length: 1, 1\r\n\r\na", 400},
		{"signed length", h + "Content-Length: +1\r\n\r\na", 400},
		{"hex length", h + "Content-Length: 0x1\r\n\r\na", 400},
		{"huge length", h + "Content-Length: 99999999999999999999\r\n\r\n", 400},
		{"space before colon", h + "Content-Length : 1\r\n\r\na", 400},
		{"folded header", h + "X-A: 1\r\n Transfer-Encoding: chunked\r\n\r\n", 400},
		{"bare LF", "GET / HTTP/1.1\nHost: a\n\n", 400},
		{"CR in value", h + "X-A: 1\rTransfer-Encoding: chunked\r\n\r\n", 400},
		{"NUL in value", h + "X-A: \x00\r\n\r\n", 400},
		{"other coding", h + "Transfer-Encoding: gzip, chunked\r\n\r\n0\r\n\r\n", 501},
		{"two codings", h + "Transfer-Encoding: chunked\r\nTransfer-Encoding: identity\r\n\r\n", 501},
		{"coding in 1.0", "POST / HTTP/1.0\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n", 400},
		{"no host", "GET / HTTP/1.1\r\n\r\n", 400},
		{"two hosts", "GET / HTTP/1.1\r\nHost: a\r\nHost: b\r\n\r\n", 400},
		{"space in target", "GET /a b HTTP/1.1\r\nHost: a\r\n\r\n", 400},
		{"absolute form", "GET http://x/ HTTP/1.1\r\nHost: a\r\n\r\n", 400},
		{"broken escape", "GET /a%2 HTTP/1.1\r\nHost: a\r\n\r\n", 400},
		{"version 2", "GET / HTTP/2.0\r\nHost: a\r\n\r\n", 505},
		{"bad method", "G(T / HTTP/1.1\r\nHost: a\r\n\r\n", 400},
		{"long line", "GET /" + strings.Repeat("a", 9000) + " HTTP/1.1\r\nHost: a\r\n\r\n", 431},
		{"many fields", h + strings.Repeat("X: 1\r\n", 200) + "\r\n", 431},
		{"signed chunk size", h + "Transfer-Encoding: chunked\r\n\r\n+1\r\na\r\n0\r\n\r\n", 400},
		{"chunk size with space", h + "Transfer-Encoding: chunked\r\n\r\n1 \r\na\r\n0\r\n\r\n", 400},
		{"chunk too long for its size", h + "Transfer-Encoding: chunked\r\n\r\n1\r\nab\r\n0\r\n\r\n", 400},
		{"chunk size overflow", h + "Transfer-Encoding: chunked\r\n\r\nffffffffffffffff\r\n", 400},
	}
	for _, c := range cases {
		_, _, err := read(c.in)
		var pe *Error
		if !errors.As(err, &pe) || pe.Status != c.status {
			t.Errorf("%s: got %v, want status %d", c.name, err, c.status)
		}
	}
}

func TestEndOfStream(t *testing.T) {
	if _, _, err := read(""); err != io.EOF {
		t.Errorf("clean end: %v", err)
	}
	full := "POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\n"
	for cut := 1; cut < len(full); cut++ {
		if _, _, err := read(full[:cut]); err != io.ErrUnexpectedEOF {
			t.Errorf("cut at %d: %v", cut, err)
		}
	}
}

func TestPipelinedRequests(t *testing.T) {
	br := bufio.NewReader(strings.NewReader(
		"POST /a HTTP/1.1\r\nHost: a\r\nContent-Length: 2\r\n\r\nxy" +
			"POST /b HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nz\r\n0\r\n\r\n" +
			"GET /c HTTP/1.1\r\nHost: a\r\n\r\n"))
	for _, want := range []string{"/a xy", "/b z", "/c "} {
		r, err := ReadRequest(br, DefaultLimits)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if got := r.Target + " " + string(body); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestResponseFraming(t *testing.T) {
	cases := []struct {
		name, method, in, body string
		closeDelimited         bool
	}{
		{"length", "GET", "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhiEXTRA", "hi", false},
		{"chunked", "GET", "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\nhi\r\n0\r\n\r\nEXTRA", "hi", false},
		{"until close", "GET", "HTTP/1.1 200 OK\r\n\r\nall of it", "all of it", true},
		{"head", "HEAD", "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n", "", false},
		{"204", "GET", "HTTP/1.1 204 No Content\r\n\r\n", "", false},
		{"304", "GET", "HTTP/1.1 304 Not Modified\r\nContent-Length: 9\r\n\r\n", "", false},
	}
	for _, c := range cases {
		r, err := ReadResponse(bufio.NewReader(strings.NewReader(c.in)), c.method, DefaultLimits)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != c.body || r.CloseDelimited != c.closeDelimited {
			t.Errorf("%s: body %q close=%v err %v", c.name, body, r.CloseDelimited, err)
		}
	}
	for _, in := range []string{
		"HTTP/2 200\r\n\r\n", "HTTP/1.1 20 OK\r\n\r\n", "HTTP/1.1 abc OK\r\n\r\n",
		"HTTP/1.1 200 OK\r\nContent-Length: 1\r\nTransfer-Encoding: chunked\r\n\r\n",
	} {
		if _, err := ReadResponse(bufio.NewReader(strings.NewReader(in)), "GET", DefaultLimits); err == nil {
			t.Errorf("accepted %q", in)
		}
	}
}

func TestStripHopByHop(t *testing.T) {
	h := Header{{"Host", "a"}, {"Connection", "keep-alive, X-Secret"}, {"x-secret", "1"},
		{"Keep-Alive", "5"}, {"Transfer-Encoding", "chunked"}, {"Accept", "*/*"}}
	h.StripHopByHop()
	if len(h) != 2 || h[0].Name != "Host" || h[1].Name != "Accept" {
		t.Errorf("left: %v", h)
	}
}

func TestChunkWriterRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	bw := bufio.NewWriter(&buf)
	cw := ChunkWriter{bw}
	for _, part := range []string{"one", "", "two", strings.Repeat("x", 70000)} {
		cw.Write([]byte(part))
	}
	cw.Close()
	br := bufio.NewReader(&buf)
	got, err := io.ReadAll(&chunkReader{br: br, lim: DefaultLimits})
	if err != nil || string(got) != "onetwo"+strings.Repeat("x", 70000) {
		t.Fatalf("len %d err %v", len(got), err)
	}
}

// Whatever this parser accepts, Go's net/http must accept too, and both must
// see the same method, target and body and stop at the same byte. Two parsers
// that disagree about where a request ends are what smuggling needs.
func FuzzAgainstNetHTTP(f *testing.F) {
	for _, s := range []string{
		"GET / HTTP/1.1\r\nHost: a\r\n\r\n",
		"POST /x HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\nabcGET /y",
		"POST /x HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n3;e\r\nabc\r\n0\r\nT: 1\r\n\r\nrest",
		"POST / HTTP/1.0\r\nContent-Length: 0\r\n\r\n",
		"OPTIONS * HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		mine := bufio.NewReader(bytes.NewReader(data))
		r, err := ReadRequest(mine, DefaultLimits)
		if err != nil {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		theirs := bufio.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\r\n"))))
		nr, err := http.ReadRequest(theirs)
		if err != nil {
			t.Fatalf("net/http refuses what was accepted: %v\n%q", err, data)
		}
		nbody, err := io.ReadAll(nr.Body)
		if err != nil {
			t.Fatalf("net/http cannot read the body: %v\n%q", err, data)
		}
		if nr.Method != r.Method || nr.RequestURI != r.Target || !bytes.Equal(nbody, body) {
			t.Fatalf("differs: %s %s %q against %s %s %q\n%q", r.Method, r.Target, body, nr.Method, nr.RequestURI, nbody, data)
		}
		restMine, _ := io.ReadAll(mine)
		restTheirs, _ := io.ReadAll(theirs)
		if !bytes.Equal(restMine, restTheirs) {
			t.Fatalf("request ends in different places: %q against %q\n%q", restMine, restTheirs, data)
		}
	})
}

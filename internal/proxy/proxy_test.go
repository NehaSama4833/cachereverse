package proxy

// Real TCP on both sides. Backends are net/http servers and the client is
// net/http or a raw connection, so the parser is checked against an
// independent implementation.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NehaSama4833/cachereverse/internal/policy"
)

func start(t *testing.T, policyName string, cfg Config, backends ...string) (*Server, string) {
	t.Helper()
	p, err := policy.New(policyName, policy.Config{TokensPerSecond: 400, RequestSeconds: 0.5, Slots: 4, LoadFactor: 1.25})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backends, cfg.Policy, cfg.PolicyName = backends, p, policyName
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		s.Shutdown(ctx)
		if err := <-served; err != nil {
			t.Error(err)
		}
	})
	return s, l.Addr().String()
}

func backendServer(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// named answers with its name and the body it was sent.
func named(t *testing.T, name string) string {
	return backendServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s:%s", name, body)
	})
}

// deadAddr is an address nothing listens on.
func deadAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	return l.Addr().String()
}

func webClient() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableCompression: true}, Timeout: 10 * time.Second}
}

func post(t *testing.T, c *http.Client, addr, path, body string) (*http.Response, string) {
	t.Helper()
	resp, err := c.Post("http://"+addr+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(got)
}

// raw writes a request and returns everything the proxy sends until it closes.
func raw(t *testing.T, addr, request string) string {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, request); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("after %q: %v", got, err)
	}
	return string(got)
}

func TestForwardsAndRewritesHeaders(t *testing.T) {
	var seen atomic.Pointer[http.Request]
	backend := backendServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen.Store(r)
		w.Header().Set("X-Reply", "yes")
		w.Header().Set("Keep-Alive", "timeout=5")
		w.WriteHeader(201)
		w.Write(body)
	})
	_, addr := start(t, "round-robin", Config{}, backend)
	req, _ := http.NewRequest("PUT", "http://"+addr+"/a/b%20c?q=1", strings.NewReader("payload"))
	req.Header.Set("Connection", "X-Private")
	req.Header.Set("X-Private", "secret")
	req.Header.Set("X-Kept", "1")
	resp, err := webClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	r := seen.Load()
	if resp.StatusCode != 201 || string(body) != "payload" || resp.Header.Get("X-Reply") != "yes" {
		t.Errorf("answer: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if r.Method != "PUT" || r.RequestURI != "/a/b%20c?q=1" || r.Host != backend {
		t.Errorf("backend saw %s %s host %s", r.Method, r.RequestURI, r.Host)
	}
	if r.Header.Get("X-Private") != "" || r.Header.Get("X-Kept") != "1" || r.Header.Get("X-Forwarded-For") != "127.0.0.1" {
		t.Errorf("backend headers: %v", r.Header)
	}
	if resp.Header.Get("Keep-Alive") != "" || resp.Header.Get("X-Cachereverse-Backend") != "0" {
		t.Errorf("client headers: %v", resp.Header)
	}
}

// The first piece of a response must reach the client while the backend is
// still producing the rest.
func TestStreamsWithoutBuffering(t *testing.T) {
	release := make(chan struct{})
	backend := backendServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, "data: last\n\n")
	})
	_, addr := start(t, "round-robin", Config{}, backend)
	resp, err := webClient().Get("http://" + addr + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil || line != "data: first\n" {
		t.Fatalf("%q %v", line, err)
	}
	close(release)
	rest, err := io.ReadAll(br)
	if err != nil || string(rest) != "\ndata: last\n\n" {
		t.Fatalf("%q %v", rest, err)
	}
}

func TestReusesBothConnections(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	backend := backendServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.RemoteAddr]++
		mu.Unlock()
		io.WriteString(w, "ok")
	})
	_, addr := start(t, "round-robin", Config{}, backend)
	c := webClient()
	for range 20 {
		post(t, c, addr, "/", "x")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 {
		t.Errorf("20 requests used %d backend connections", len(seen))
	}
}

// Closes each connection after one response without saying so, like a server
// whose idle timeout fired.
func TestRetriesAStaleConnection(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var served atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
					return
				}
				served.Add(1)
				io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			}()
		}
	}()
	_, addr := start(t, "round-robin", Config{}, l.Addr().String())
	c := webClient()
	for i := range 5 {
		if resp, body := post(t, c, addr, "/", ""); resp.StatusCode != 200 || body != "ok" {
			t.Fatalf("request %d: %d %q", i, resp.StatusCode, body)
		}
		time.Sleep(20 * time.Millisecond) // let the close arrive
	}
	if served.Load() != 5 {
		t.Errorf("backend served %d", served.Load())
	}
}

func TestHangUpReachesTheBackend(t *testing.T) {
	started, cancelled := make(chan struct{}, 2), make(chan struct{}, 2)
	backend := backendServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/midway" {
			io.WriteString(w, "start")
			w.(http.Flusher).Flush()
		}
		started <- struct{}{}
		select {
		case <-r.Context().Done():
			cancelled <- struct{}{}
		case <-time.After(5 * time.Second):
		}
	})
	s, addr := start(t, "round-robin", Config{}, backend)
	// Before the backend has answered, and in the middle of its answer.
	for _, path := range []string{"/waiting", "/midway"} {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", path)
		<-started
		c.Close()
		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: backend was not told", path)
		}
	}
	waitFor(t, func() bool { b := s.Stats().Backends[0]; return b.Inflight == 0 && b.Errors == 0 })
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("condition not reached")
		}
	}
}

func TestFailoverAndRecovery(t *testing.T) {
	dead := deadAddr(t)
	// A long interval: the first health check happens at once, and only the
	// failed connect can change anything after that.
	s, addr := start(t, "round-robin", Config{HealthInterval: time.Hour}, dead, named(t, "b"))
	c := webClient()
	for range 6 {
		if resp, body := post(t, c, addr, "/", "hi"); resp.StatusCode != 200 || body != "b:hi" {
			t.Fatalf("%d %q", resp.StatusCode, body)
		}
	}
	if s.Stats().Backends[0].Healthy {
		t.Error("dead backend still marked healthy")
	}

	// And it comes back once it is listening again.
	s2, addr2 := start(t, "round-robin", Config{HealthInterval: 20 * time.Millisecond}, dead, named(t, "c"))
	waitFor(t, func() bool { return !s2.Stats().Backends[0].Healthy })
	l, err := net.Listen("tcp", dead)
	if err != nil {
		t.Skipf("could not listen on the same port again: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "back") })}
	go srv.Serve(l)
	defer srv.Close()
	waitFor(t, func() bool { return s2.Stats().Backends[0].Healthy })
	got := map[string]bool{}
	for range 4 {
		_, body := post(t, c, addr2, "/", "")
		got[body] = true
	}
	if !got["back"] {
		t.Errorf("recovered backend got no requests: %v", got)
	}
}

func TestNoBackend(t *testing.T) {
	for _, interval := range []time.Duration{0, time.Hour} {
		_, addr := start(t, "least-inflight", Config{HealthInterval: interval}, deadAddr(t), deadAddr(t))
		c := webClient()
		for range 2 {
			if resp, _ := post(t, c, addr, "/", ""); resp.StatusCode != 503 {
				t.Errorf("status %d", resp.StatusCode)
			}
		}
	}
}

func TestBackendDyingMidResponseIsVisible(t *testing.T) {
	backend := backendServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sized" {
			w.Header().Set("Content-Length", "100")
		}
		io.WriteString(w, "part")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // drop the connection
	})
	s, addr := start(t, "round-robin", Config{}, backend)
	for _, path := range []string{"/chunked", "/sized"} {
		resp, err := webClient().Get("http://" + addr + path)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != io.ErrUnexpectedEOF || string(body) != "part" {
			t.Errorf("%s: a cut response looked complete: %q %v", path, body, err)
		}
	}
	waitFor(t, func() bool { return s.Stats().Backends[0].Errors == 2 })
}

func TestSlowBackendTimesOut(t *testing.T) {
	release := make(chan struct{})
	backend := backendServer(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	_, addr := start(t, "round-robin", Config{ResponseTimeout: 100 * time.Millisecond}, backend)
	if resp, _ := post(t, webClient(), addr, "/", ""); resp.StatusCode != 504 {
		t.Errorf("status %d", resp.StatusCode)
	}
}

func TestRefusedRequestsNeverReachABackend(t *testing.T) {
	var reached atomic.Int32
	backend := backendServer(t, func(w http.ResponseWriter, r *http.Request) { reached.Add(1) })
	_, addr := start(t, "round-robin", Config{MaxBody: 100, ReadTimeout: 200 * time.Millisecond}, backend)
	const head = "POST / HTTP/1.1\r\nHost: x\r\n"
	for _, c := range []struct{ name, send, status string }{
		{"smuggling", head + "Content-Length: 6\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\nGET /admin HTTP/1.1\r\nHost: x\r\n\r\n", "400"},
		{"too large", head + "Content-Length: 101\r\n\r\n" + strings.Repeat("a", 101), "413"},
		{"too large, chunked", head + "Transfer-Encoding: chunked\r\n\r\n65\r\n" + strings.Repeat("a", 101) + "\r\n0\r\n\r\n", "413"},
		{"bad chunk", head + "Transfer-Encoding: chunked\r\n\r\nzz\r\n", "400"},
		{"stalled headers", "GET / HTTP/1.1\r\nHo", "408"},
		{"stalled body", head + "Content-Length: 10\r\n\r\nabc", "408"},
		{"expectation", head + "Expect: a-pony\r\nContent-Length: 1\r\n\r\n", "417"},
	} {
		got := raw(t, addr, c.send)
		if !strings.HasPrefix(got, "HTTP/1.1 "+c.status) || strings.Count(got, "HTTP/1.1 ") != 1 {
			t.Errorf("%s: %q", c.name, got)
		}
	}
	if reached.Load() != 0 {
		t.Errorf("%d refused requests reached the backend", reached.Load())
	}
}

func TestExpectContinueAndChunkedUpload(t *testing.T) {
	_, addr := start(t, "round-robin", Config{}, named(t, "b"))
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(c, "POST / HTTP/1.1\r\nHost: x\r\nExpect: 100-continue\r\nTransfer-Encoding: chunked\r\n\r\n")
	br := bufio.NewReader(c)
	if line, err := br.ReadString('\n'); line != "HTTP/1.1 100 Continue\r\n" {
		t.Fatalf("%q %v", line, err)
	}
	br.ReadString('\n')
	io.WriteString(c, "2\r\nab\r\n1\r\nc\r\n0\r\n\r\n")
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(resp.Body); string(body) != "b:abc" {
		t.Errorf("%q", body)
	}
}

func TestPipeliningAndBodilessResponses(t *testing.T) {
	backend := backendServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/empty" {
			w.WriteHeader(204)
			return
		}
		w.Header().Set("Content-Length", "3")
		io.WriteString(w, "abc")
	})
	_, addr := start(t, "round-robin", Config{}, backend)
	got := raw(t, addr, "HEAD / HTTP/1.1\r\nHost: x\r\n\r\n"+
		"GET /empty HTTP/1.1\r\nHost: x\r\n\r\n"+
		"GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	br := bufio.NewReader(strings.NewReader(got))
	for i, want := range []struct {
		method string
		status int
		body   string
	}{{"HEAD", 200, ""}, {"GET", 204, ""}, {"GET", 200, "abc"}} {
		resp, err := http.ReadResponse(br, &http.Request{Method: want.method})
		if err != nil {
			t.Fatalf("response %d: %v in %q", i, err, got)
		}
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want.status || string(body) != want.body {
			t.Errorf("response %d: %d %q", i, resp.StatusCode, body)
		}
	}
}

func TestHTTP10ClientGetsNoChunks(t *testing.T) {
	backend := backendServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "one ")
		w.(http.Flusher).Flush()
		io.WriteString(w, "two")
	})
	_, addr := start(t, "round-robin", Config{}, backend)
	got := raw(t, addr, "GET / HTTP/1.0\r\n\r\n")
	head, body, _ := strings.Cut(got, "\r\n\r\n")
	if strings.Contains(head, "chunked") || body != "one two" {
		t.Errorf("%q", got)
	}
}

func TestSamePromptPrefixStaysOnOneBackend(t *testing.T) {
	_, addr := start(t, "prefix-greedy", Config{BlockBytes: 32}, named(t, "a"), named(t, "b"), named(t, "c"))
	c := webClient()
	system := []string{strings.Repeat("weather ", 40), strings.Repeat("cooking ", 40), strings.Repeat("physics ", 40)}
	home := map[int]string{}
	for round := range 5 {
		for i, sys := range system {
			body := fmt.Sprintf(`{"prompt": %q}`, sys+fmt.Sprintf("question %d", round))
			resp, _ := post(t, c, addr, "/completion", body)
			backend, matched := resp.Header.Get("X-Cachereverse-Backend"), resp.Header.Get("X-Cachereverse-Matched")
			switch {
			case round == 0:
				home[i] = backend
				if matched != "0/10" {
					t.Errorf("first sight of a prompt matched %s", matched)
				}
			case home[i] != backend || matched != "10/10":
				t.Errorf("round %d prompt %d: backend %s (home %s), matched %s", round, i, backend, home[i], matched)
			}
		}
	}
	// Greedy ties go to the least loaded, then the lowest ID, so with nothing
	// in flight all new prompts start on backend 0. That is its weakness.
	if home[0] != "0" || home[1] != "0" {
		t.Errorf("homes: %v", home)
	}
}

func TestChatMessagesAreRoutedByContent(t *testing.T) {
	a := prompt([]byte(`{"messages":[{"role":"system","content":"be brief"},{"role":"user","content":[{"type":"text","text":"hi"}]}]}`))
	if string(a) != "system\nbe brief\nuser\nhi\n" {
		t.Errorf("%q", a)
	}
	for _, body := range []string{"", "not json", `{"prompt":[1,2,3]}`, `[1]`} {
		if got := prompt([]byte(body)); len(got) != 0 {
			t.Errorf("%q gave %q", body, got)
		}
	}
}

func TestShutdownFinishesWorkAndDropsIdleClients(t *testing.T) {
	release := make(chan struct{})
	backend := backendServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			<-release
		}
		io.WriteString(w, "done")
	})
	s, addr := start(t, "round-robin", Config{}, backend)
	idle, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	// A connection that has had a request and is waiting for the next one.
	io.WriteString(idle, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	if _, err := http.ReadResponse(bufio.NewReader(idle), nil); err != nil {
		t.Fatal(err)
	}
	slow := make(chan string, 1)
	go func() {
		resp, err := webClient().Get("http://" + addr + "/slow")
		if err != nil {
			slow <- err.Error()
			return
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		slow <- string(body)
	}()
	// Request two is the slow one. Request one may still be counted for a
	// moment after its answer arrives.
	waitFor(t, func() bool { b := s.Stats().Backends[0]; return b.Requests == 2 && b.Inflight == 1 })
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done <- s.Shutdown(ctx)
	}()
	idle.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadAll(idle); err != nil {
		t.Errorf("idle client was not dropped: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("shutdown did not wait for the request in progress: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if got := <-slow; got != "done" {
		t.Errorf("request in progress got %q", got)
	}
	if err := <-done; err != nil {
		t.Errorf("shutdown: %v", err)
	}
}

func TestManyClientsAtOnce(t *testing.T) {
	for _, name := range policy.Names {
		t.Run(name, func(t *testing.T) {
			s, addr := start(t, name, Config{BlockBytes: 16, IndexBlocks: 20}, named(t, "a"), named(t, "b"), named(t, "c"))
			c := webClient()
			var wg sync.WaitGroup
			for w := range 24 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := range 30 {
						body := fmt.Sprintf(`{"prompt":%q}`, strings.Repeat(fmt.Sprintf("p%d ", w%5), 30)+fmt.Sprint(i))
						resp, err := c.Post("http://"+addr+"/completion", "application/json", strings.NewReader(body))
						if err != nil {
							t.Error(err)
							return
						}
						got, err := io.ReadAll(resp.Body)
						resp.Body.Close()
						if err != nil || !strings.HasSuffix(string(got), ":"+body) {
							t.Errorf("wrong answer %q %v", got, err)
							return
						}
					}
				}()
			}
			wg.Wait()
			waitFor(t, func() bool {
				total := uint64(0)
				for _, b := range s.Stats().Backends {
					if b.Inflight != 0 || b.Errors != 0 || b.IndexBlocks > 20 {
						return false
					}
					total += b.Requests
				}
				return total == 24*30
			})
		})
	}
}

// Package proxy is an HTTP/1.1 reverse proxy written directly on TCP, which
// routes LLM requests to the backend likely to have their prompt cached.
package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NehaSama4833/cachereverse/internal/http1"
	"github.com/NehaSama4833/cachereverse/internal/policy"
	"github.com/NehaSama4833/cachereverse/internal/prefix"
)

type Config struct {
	Backends   []string // host:port
	Policy     policy.Policy
	PolicyName string

	BlockBytes  int // prefix index block size
	IndexBlocks int // blocks remembered per backend
	MaxBody     int64

	IdleTimeout     time.Duration // client connection between requests
	ReadTimeout     time.Duration // a request's headers, then its body
	WriteTimeout    time.Duration // one write to a client or backend
	DialTimeout     time.Duration
	ResponseTimeout time.Duration // until a backend starts answering
	StreamTimeout   time.Duration // between pieces of a response

	HealthPath     string
	HealthInterval time.Duration // 0 turns health checks off

	Logger *slog.Logger
}

func (c *Config) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	set(&c.IdleTimeout, 60*time.Second)
	set(&c.ReadTimeout, 10*time.Second)
	set(&c.WriteTimeout, 30*time.Second)
	set(&c.DialTimeout, 2*time.Second)
	set(&c.ResponseTimeout, 120*time.Second)
	set(&c.StreamTimeout, 60*time.Second)
	if c.BlockBytes == 0 {
		c.BlockBytes = 256
	}
	if c.IndexBlocks == 0 {
		c.IndexBlocks = 1024
	}
	if c.MaxBody == 0 {
		c.MaxBody = 8 << 20
	}
	if c.HealthPath == "" {
		c.HealthPath = "/health"
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
}

type Server struct {
	cfg   Config
	index *prefix.Index

	mu       sync.Mutex // guards everything below, and each backend
	backends []*backend
	conns    map[net.Conn]bool // true while handling a request
	listener net.Listener
	closing  bool

	stop   context.CancelFunc
	health sync.WaitGroup
	active sync.WaitGroup
}

func New(cfg Config) (*Server, error) {
	cfg.defaults()
	if len(cfg.Backends) == 0 || cfg.Policy == nil {
		return nil, errors.New("proxy: need at least one backend and a policy")
	}
	s := &Server{cfg: cfg, conns: map[net.Conn]bool{},
		index: prefix.New(len(cfg.Backends), cfg.BlockBytes, cfg.IndexBlocks)}
	for i, addr := range cfg.Backends {
		if _, _, err := net.SplitHostPort(addr); err != nil {
			return nil, fmt.Errorf("proxy: backend %q: %w", addr, err)
		}
		s.backends = append(s.backends, &backend{id: i, addr: addr, healthy: true})
	}
	return s, nil
}

// Serve accepts connections until Shutdown.
func (s *Server) Serve(l net.Listener) error {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		cancel()
		return net.ErrClosed
	}
	s.listener, s.stop = l, cancel
	if s.cfg.HealthInterval > 0 {
		for _, b := range s.backends {
			s.health.Add(1)
			go s.checkHealth(ctx, b)
		}
	}
	s.mu.Unlock()
	for {
		c, err := l.Accept()
		if err != nil {
			s.mu.Lock()
			closing := s.closing
			s.mu.Unlock()
			if closing {
				return nil
			}
			return err
		}
		s.mu.Lock()
		if s.closing {
			s.mu.Unlock()
			c.Close()
			continue
		}
		s.conns[c] = false
		s.active.Add(1)
		s.mu.Unlock()
		go s.serveConn(c)
	}
}

// Shutdown stops accepting, lets requests in progress finish until ctx ends,
// then closes whatever is left.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	if s.listener != nil {
		s.listener.Close()
		s.stop()
	}
	for c, busy := range s.conns {
		if !busy {
			c.Close()
		}
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.active.Wait(); close(done) }()
	var err error
	select {
	case <-done:
	case <-ctx.Done():
		err = ctx.Err()
		s.mu.Lock()
		for c := range s.conns {
			c.Close()
		}
		s.mu.Unlock()
		<-done
	}
	s.health.Wait()
	s.mu.Lock()
	for _, b := range s.backends {
		b.closeIdle()
	}
	s.mu.Unlock()
	return err
}

// setBusy reports false if the connection should be dropped instead.
func (s *Server) setBusy(c net.Conn, busy bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conns[c] = busy
	return !s.closing
}

// client is one downstream connection.
type client struct {
	conn net.Conn
	br   *bufio.Reader
	bw   *bufio.Writer
	s    *Server
}

func (cl *client) armWrite() { cl.conn.SetWriteDeadline(time.Now().Add(cl.s.cfg.WriteTimeout)) }

// reply sends a response made by the proxy itself and reports whether the
// connection can carry on.
func (cl *client) reply(status int, contentType string, body []byte, keep bool) bool {
	h := http1.Header{{Name: "Content-Type", Value: contentType}, {Name: "Content-Length", Value: strconv.Itoa(len(body))}}
	if !keep {
		h.Add("Connection", "close")
	}
	cl.armWrite()
	http1.WriteResponseHead(cl.bw, status, "", h)
	cl.bw.Write(body)
	return cl.bw.Flush() == nil && keep
}

func (cl *client) fail(status int, why string, keep bool) bool {
	body, _ := json.Marshal(map[string]string{"error": why})
	return cl.reply(status, "application/json", body, keep)
}

// refuse answers a request that could not be read, then closes. The client may
// still be sending: closing with unread input resets the connection, which can
// destroy the answer before it is read.
func (cl *client) refuse(status int, why string) {
	cl.fail(status, why, false)
	if tcp, ok := cl.conn.(*net.TCPConn); ok {
		tcp.CloseWrite()
		cl.conn.SetReadDeadline(time.Now().Add(time.Second))
		io.Copy(io.Discard, io.LimitReader(cl.conn, 1<<20))
	}
}

func (s *Server) serveConn(c net.Conn) {
	cl := &client{conn: c, br: bufio.NewReaderSize(c, 16<<10), bw: bufio.NewWriterSize(c, 16<<10), s: s}
	defer func() {
		c.Close()
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		s.active.Done()
	}()
	for {
		if !s.setBusy(c, false) {
			return
		}
		c.SetReadDeadline(time.Now().Add(s.cfg.IdleTimeout))
		if _, err := cl.br.Peek(1); err != nil {
			return
		}
		if !s.setBusy(c, true) {
			return
		}
		if !cl.serveOne() {
			return
		}
	}
}

// serveOne handles one request and reports whether to wait for another.
func (cl *client) serveOne() bool {
	cfg := &cl.s.cfg
	cl.conn.SetReadDeadline(time.Now().Add(cfg.ReadTimeout))
	req, err := http1.ReadRequest(cl.br, http1.DefaultLimits)
	if err != nil {
		cl.readFailed(err)
		return false
	}
	keep := req.Minor == 1 && !req.Header.HasToken("Connection", "close")
	if expect := req.Header.Get("Expect"); expect != "" {
		if !strings.EqualFold(expect, "100-continue") {
			cl.refuse(417, "unsupported Expect")
			return false
		}
		if req.Minor == 1 && req.ContentLength != 0 && req.ContentLength <= cfg.MaxBody {
			cl.armWrite()
			cl.bw.WriteString("HTTP/1.1 100 Continue\r\n\r\n")
			if cl.bw.Flush() != nil {
				return false
			}
		}
	}
	if req.ContentLength > cfg.MaxBody {
		cl.refuse(413, "request body too large")
		return false
	}
	cl.conn.SetReadDeadline(time.Now().Add(cfg.ReadTimeout))
	body, err := io.ReadAll(io.LimitReader(req.Body, cfg.MaxBody+1))
	if err != nil {
		cl.readFailed(err)
		return false
	}
	if int64(len(body)) > cfg.MaxBody {
		cl.refuse(413, "request body too large")
		return false
	}
	cl.conn.SetReadDeadline(time.Time{})

	if strings.HasPrefix(req.Target, "/router/") {
		return cl.local(req, keep)
	}

	// While the request is with a backend, watch the client: if it goes
	// away, drop the backend connection so that generation stops.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watch := make(chan error, 1)
	go func() {
		_, err := cl.br.Peek(1) // returns on the next request, or on hang-up
		if err != nil {
			cancel()
		}
		watch <- err
	}()
	keep = cl.forward(ctx, req, body, keep)
	// The watcher owns the reader until it returns. The connection is idle
	// from here, which Shutdown needs to know.
	wait := cfg.IdleTimeout
	if !keep || !cl.s.setBusy(cl.conn, false) {
		keep = false
		wait = 0
	}
	cl.conn.SetReadDeadline(time.Now().Add(wait))
	return <-watch == nil && keep
}

func (cl *client) readFailed(err error) {
	var pe *http1.Error
	var ne net.Error
	switch {
	case errors.As(err, &pe):
		cl.refuse(pe.Status, pe.Msg)
	case errors.As(err, &ne) && ne.Timeout():
		cl.refuse(408, "timed out reading the request")
	}
}

// local serves the router's own endpoints.
func (cl *client) local(req *http1.Request, keep bool) bool {
	if req.Method != "GET" {
		return cl.fail(501, "only GET", keep)
	}
	switch req.Target {
	case "/router/stats":
		body, _ := json.Marshal(cl.s.Stats())
		return cl.reply(200, "application/json", body, keep)
	case "/router/health":
		for _, b := range cl.s.Stats().Backends {
			if b.Healthy {
				return cl.reply(200, "text/plain", []byte("ok\n"), keep)
			}
		}
		return cl.reply(503, "text/plain", []byte("no healthy backend\n"), keep)
	}
	return cl.fail(501, "no such router endpoint", keep)
}

type BackendStats struct {
	Addr        string `json:"addr"`
	Healthy     bool   `json:"healthy"`
	Inflight    int    `json:"inflight"`
	Requests    uint64 `json:"requests"`
	Errors      uint64 `json:"errors"`
	IndexBlocks int    `json:"index_blocks"`
}

type Stats struct {
	Policy   string         `json:"policy"`
	Backends []BackendStats `json:"backends"`
}

func (s *Server) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Stats{Policy: s.cfg.PolicyName}
	for _, b := range s.backends {
		out.Backends = append(out.Backends, BackendStats{b.addr, b.healthy, b.inflight, b.requests, b.errors, s.index.Len(b.id)})
	}
	return out
}

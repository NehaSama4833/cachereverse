package proxy

import (
	"bufio"
	"context"
	"errors"
	"net"
	"slices"
	"time"

	"github.com/NehaSama4833/cachereverse/internal/http1"
	"github.com/NehaSama4833/cachereverse/internal/policy"
)

const maxIdlePerBackend = 32

// backend's fields after addr are guarded by Server.mu.
type backend struct {
	id       int
	addr     string
	healthy  bool
	inflight int
	requests uint64
	errors   uint64
	idle     []*upstream
}

func (b *backend) closeIdle() {
	for _, u := range b.idle {
		u.conn.Close()
	}
	b.idle = nil
}

type upstream struct {
	conn   net.Conn
	br     *bufio.Reader
	bw     *bufio.Writer
	reused bool
}

func (u *upstream) armRead(d time.Duration) { u.conn.SetReadDeadline(time.Now().Add(d)) }

// choose asks the policy for a backend and books the request on it, in one
// step so that requests arriving together see each other.
func (s *Server) choose(hashes []uint64, tried []bool) (*backend, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var usable []policy.Candidate
	for _, b := range s.backends {
		if b.healthy && !tried[b.id] {
			usable = append(usable, policy.Candidate{ID: b.id, Inflight: b.inflight, Matched: s.index.Match(b.id, hashes)})
		}
	}
	if len(usable) == 0 {
		return nil, 0
	}
	c := usable[s.cfg.Policy.Pick(usable, policy.Request{Blocks: len(hashes), BlockBytes: s.cfg.BlockBytes})]
	b := s.backends[c.ID]
	b.inflight++
	b.requests++
	s.index.Record(b.id, hashes)
	return b, c.Matched
}

func (s *Server) done(b *backend, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b.inflight--
	if !ok {
		b.errors++
	}
}

// markDown takes a backend out until a health check passes. Without health
// checks there would be no way back, so it then stays in.
func (s *Server) markDown(b *backend, why error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.HealthInterval == 0 || !b.healthy {
		return
	}
	s.cfg.Logger.Warn("backend down", "backend", b.addr, "err", why)
	b.healthy = false
	b.closeIdle()
	s.index.Forget(b.id) // it may come back with an empty cache
}

func (s *Server) markUp(b *backend) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !b.healthy {
		s.cfg.Logger.Info("backend up", "backend", b.addr)
		b.healthy = true
	}
}

type dialError struct{ err error }

func (e *dialError) Error() string { return "connect: " + e.err.Error() }
func (e *dialError) Unwrap() error { return e.err }

func (s *Server) dial(ctx context.Context, addr string) (*upstream, error) {
	d := net.Dialer{Timeout: s.cfg.DialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return &upstream{conn: conn, br: bufio.NewReaderSize(conn, 16<<10), bw: bufio.NewWriterSize(conn, 16<<10)}, nil
}

func (s *Server) get(b *backend) *upstream {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(b.idle); n > 0 {
		u := b.idle[n-1]
		b.idle = slices.Delete(b.idle, n-1, n)
		return u
	}
	return nil
}

func (s *Server) put(b *backend, u *upstream) {
	u.reused = true
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || !b.healthy || len(b.idle) >= maxIdlePerBackend {
		u.conn.Close()
		return
	}
	b.idle = append(b.idle, u)
}

// errStale: a kept-alive connection turned out to be closed before the backend
// answered anything.
var errStale = errors.New("stale connection")

// exchange writes a request and reads the response head.
func (s *Server) exchange(ctx context.Context, u *upstream, h http1.Header, req *http1.Request, body []byte) (*http1.Response, error) {
	stop := context.AfterFunc(ctx, func() { u.conn.Close() })
	defer stop()
	u.conn.SetWriteDeadline(time.Now().Add(s.cfg.WriteTimeout))
	http1.WriteRequestHead(u.bw, req.Method, req.Target, h)
	u.bw.Write(body)
	err := u.bw.Flush()
	if err == nil {
		u.armRead(s.cfg.ResponseTimeout)
		_, err = u.br.Peek(1)
	}
	if err != nil {
		var ne net.Error
		if u.reused && ctx.Err() == nil && !(errors.As(err, &ne) && ne.Timeout()) {
			return nil, errStale
		}
		return nil, err
	}
	for {
		resp, err := http1.ReadResponse(u.br, req.Method, http1.DefaultLimits)
		if err != nil || resp.Status >= 200 {
			return resp, err
		}
		if resp.Status == 101 {
			return nil, errors.New("backend tried to switch protocols")
		}
	}
}

// roundTrip gets a connection and exchanges one request on it.
func (s *Server) roundTrip(ctx context.Context, b *backend, h http1.Header, req *http1.Request, body []byte) (*upstream, *http1.Response, error) {
	u := s.get(b)
	for {
		if u == nil {
			var err error
			if u, err = s.dial(ctx, b.addr); err != nil {
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				return nil, nil, &dialError{err}
			}
		}
		resp, err := s.exchange(ctx, u, h, req, body)
		if err == nil {
			return u, resp, nil
		}
		u.conn.Close()
		if !errors.Is(err, errStale) {
			return nil, nil, err
		}
		u = nil // once more, on a new connection
	}
}

func (s *Server) checkHealth(ctx context.Context, b *backend) {
	defer s.health.Done()
	for {
		if err := s.probe(ctx, b.addr); ctx.Err() != nil {
			return
		} else if err != nil {
			s.markDown(b, err)
		} else {
			s.markUp(b)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.cfg.HealthInterval):
		}
	}
}

func (s *Server) probe(ctx context.Context, addr string) error {
	u, err := s.dial(ctx, addr)
	if err != nil {
		return err
	}
	defer u.conn.Close()
	u.conn.SetDeadline(time.Now().Add(s.cfg.DialTimeout))
	http1.WriteRequestHead(u.bw, "GET", s.cfg.HealthPath, http1.Header{{Name: "Host", Value: addr}, {Name: "Connection", Value: "close"}})
	if err := u.bw.Flush(); err != nil {
		return err
	}
	resp, err := http1.ReadResponse(u.br, "GET", http1.DefaultLimits)
	if err != nil {
		return err
	}
	if resp.Status != 200 {
		return errors.New("health check answered " + resp.Reason)
	}
	return nil
}

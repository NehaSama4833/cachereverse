package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"

	"github.com/NehaSama4833/cachereverse/internal/http1"
)

// forward sends the request to a backend and relays the answer. It reports
// whether the client connection can carry another request.
//
// A request goes to another backend only if the first could not be connected
// to. It is sent twice to the same backend in one case: a kept-alive
// connection that closed without answering (see errStale).
func (cl *client) forward(ctx context.Context, req *http1.Request, body []byte, keep bool) bool {
	s := cl.s
	hashes := s.index.Hashes(prompt(body))
	tried := make([]bool, len(s.backends))
	for {
		b, matched := s.choose(hashes, tried)
		if b == nil {
			return cl.fail(503, "no healthy backend", keep)
		}
		tried[b.id] = true
		up, resp, err := s.roundTrip(ctx, b, cl.upstreamHeader(req, b, body), req, body)
		var de *dialError
		if errors.As(err, &de) {
			s.done(b, false)
			s.markDown(b, err)
			continue
		}
		if err != nil {
			gone := ctx.Err() != nil
			s.done(b, gone)
			if gone {
				return false
			}
			s.cfg.Logger.Warn("backend failed", "backend", b.addr, "err", err)
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return cl.fail(504, "backend timed out", keep)
			}
			return cl.fail(502, "bad answer from backend", keep)
		}

		// Closing the backend connection is how a hang-up is passed on.
		stop := context.AfterFunc(ctx, func() { up.conn.Close() })
		keep, complete, err := cl.relay(req, resp, up, keep, []http1.Field{
			{Name: "X-Cachereverse-Backend", Value: strconv.Itoa(b.id)},
			{Name: "X-Cachereverse-Matched", Value: fmt.Sprintf("%d/%d", matched, len(hashes))},
		})
		reusable := stop() && complete && !resp.CloseDelimited && resp.Minor == 1 &&
			!resp.Header.HasToken("Connection", "close") && up.br.Buffered() == 0
		var be *backendError
		clientGone := ctx.Err() != nil || err != nil && !errors.As(err, &be)
		s.done(b, complete || clientGone)
		if !complete && !clientGone {
			s.cfg.Logger.Warn("backend response cut short", "backend", b.addr, "err", err)
		}
		if reusable {
			s.put(b, up)
		} else {
			up.conn.Close()
		}
		return keep
	}
}

func (cl *client) upstreamHeader(req *http1.Request, b *backend, body []byte) http1.Header {
	h := append(http1.Header(nil), req.Header...)
	h.StripHopByHop()
	h.Del("Expect")
	h.Del("Content-Length")
	h.Set("Host", b.addr)
	if host, _, err := net.SplitHostPort(cl.conn.RemoteAddr().String()); err == nil {
		if prior := h.Get("X-Forwarded-For"); prior != "" {
			host = prior + ", " + host
		}
		h.Set("X-Forwarded-For", host)
	}
	if len(body) > 0 || req.Method == "POST" || req.Method == "PUT" || req.Method == "PATCH" {
		h.Add("Content-Length", strconv.Itoa(len(body)))
	}
	return h
}

// backendError marks a failure that was the backend's, not the client's.
type backendError struct{ err error }

func (e *backendError) Error() string { return e.err.Error() }
func (e *backendError) Unwrap() error { return e.err }

// relay copies a response to the client, passing each piece on as it arrives.
// complete is true if the whole response got through.
func (cl *client) relay(req *http1.Request, resp *http1.Response, up *upstream, keep bool, extra []http1.Field) (bool, bool, error) {
	h := append(http1.Header(nil), resp.Header...)
	h.StripHopByHop()
	h.Del("Content-Length")
	chunk := false
	switch {
	case resp.ContentLength >= 0:
		h.Add("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	case !resp.HasBody:
	case req.Minor == 1:
		chunk = true
		h.Add("Transfer-Encoding", "chunked")
	default:
		keep = false // HTTP/1.0: the close ends the body
	}
	h = append(h, extra...)
	if !keep {
		h.Add("Connection", "close")
	}
	cl.armWrite()
	http1.WriteResponseHead(cl.bw, resp.Status, resp.Reason, h)
	if err := cl.bw.Flush(); err != nil {
		return false, false, err
	}
	var out io.Writer = cl.bw
	if chunk {
		out = http1.ChunkWriter{W: cl.bw}
	}
	buf := make([]byte, 32<<10)
	for {
		up.armRead(cl.s.cfg.StreamTimeout)
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			cl.armWrite()
			if _, err := out.Write(buf[:n]); err != nil {
				return false, false, err
			}
			if err := cl.bw.Flush(); err != nil {
				return false, false, err
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			// Closing without the last chunk, or short of the length, tells
			// the client that the response is incomplete.
			return false, false, &backendError{rerr}
		}
	}
	if chunk {
		cl.armWrite()
		if err := (http1.ChunkWriter{W: cl.bw}).Close(); err != nil {
			return false, false, err
		}
	}
	return keep, true, nil
}

// Package http1 reads and writes HTTP/1.1 messages on a byte stream
// (RFC 9110 and RFC 9112).
//
// It is strict on purpose. A proxy that reads a message differently from the
// server behind it can be used to smuggle one request inside another, so
// anything ambiguous is refused instead of guessed at.
package http1

import (
	"bufio"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
)

type Limits struct {
	Line    int // request line, status line or one header line
	Headers int // all header lines together
	Fields  int
}

var DefaultLimits = Limits{Line: 8 << 10, Headers: 64 << 10, Fields: 100}

// Error is a malformed message. Status is what a server should answer.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return "http1: " + e.Msg }

func bad(msg string) error { return &Error{400, msg} }

type Request struct {
	Method string
	Target string
	Minor  int // the x in HTTP/1.x
	Header Header
	// ContentLength is -1 for a chunked body.
	ContentLength int64
	// Body is never nil. It must be read to the end before the next request
	// can be read from the same stream.
	Body io.Reader
}

type Response struct {
	Minor  int
	Status int
	Reason string
	Header Header
	// ContentLength is -1 if not known in advance.
	ContentLength int64
	// CloseDelimited: the body ends when the connection does.
	CloseDelimited bool
	// HasBody is false where the protocol forbids one (HEAD, 204, 304, 1xx).
	HasBody bool
	Body    io.Reader
}

// readLine returns one line without its CRLF. A bare LF or a stray CR is
// refused: parsers disagree about what they mean.
func readLine(br *bufio.Reader, limit int) (string, error) {
	var line []byte
	for {
		part, err := br.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > limit+2 {
			return "", &Error{431, "line too long"}
		}
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			if err == io.EOF && len(line) > 0 {
				err = io.ErrUnexpectedEOF
			}
			return "", err
		}
	}
	if len(line) < 2 || line[len(line)-2] != '\r' {
		return "", bad("line does not end in CRLF")
	}
	line = line[:len(line)-2]
	for _, c := range line {
		if c == '\r' || c == 0 {
			return "", bad("CR or NUL inside a line")
		}
	}
	return string(line), nil
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func isToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

func readHeader(br *bufio.Reader, lim Limits) (Header, error) {
	var h Header
	total := 0
	for {
		line, err := readLine(br, lim.Line)
		if err != nil {
			return nil, noEOF(err)
		}
		if line == "" {
			return h, nil
		}
		total += len(line)
		if total > lim.Headers || len(h) >= lim.Fields {
			return nil, &Error{431, "headers too large"}
		}
		// A leading space would be an obsolete folded line, and a space
		// before the colon makes the name ambiguous. Both are not tokens.
		name, value, ok := strings.Cut(line, ":")
		if !ok || !isToken(name) {
			return nil, bad("malformed header line")
		}
		value = strings.Trim(value, " \t")
		for i := 0; i < len(value); i++ {
			if c := value[i]; c < 0x20 && c != '\t' || c == 0x7f {
				return nil, bad("control character in header value")
			}
		}
		h = append(h, Field{name, value})
	}
}

// noEOF turns a clean EOF in the middle of a message into an error.
func noEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

func parseVersion(s string) (int, bool) {
	switch s {
	case "HTTP/1.1":
		return 1, true
	case "HTTP/1.0":
		return 0, true
	}
	return 0, false
}

// contentLength returns -1 if there is none.
func contentLength(h Header) (int64, error) {
	values := h.Values("Content-Length")
	if len(values) == 0 {
		return -1, nil
	}
	if len(values) > 1 {
		return 0, bad("more than one Content-Length")
	}
	v := values[0]
	if v == "" || strings.TrimLeft(v, "0123456789") != "" {
		return 0, bad("Content-Length is not a number")
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, bad("Content-Length is out of range")
	}
	return n, nil
}

// chunked reports whether the message uses chunked coding. No other transfer
// coding is supported.
func chunked(h Header, minor int) (bool, error) {
	values := h.Values("Transfer-Encoding")
	if len(values) == 0 {
		return false, nil
	}
	if minor == 0 {
		return false, bad("Transfer-Encoding in an HTTP/1.0 message")
	}
	if len(values) > 1 || !strings.EqualFold(values[0], "chunked") {
		return false, &Error{501, "unsupported Transfer-Encoding"}
	}
	if len(h.Values("Content-Length")) > 0 {
		return false, bad("both Transfer-Encoding and Content-Length")
	}
	return true, nil
}

// ReadRequest reads a request line and headers. It returns io.EOF, and only
// that, if the stream ended cleanly before a request.
func ReadRequest(br *bufio.Reader, lim Limits) (*Request, error) {
	line, err := readLine(br, lim.Line)
	if err == nil && line == "" { // one blank line before a request is allowed
		line, err = readLine(br, lim.Line)
	}
	if err != nil {
		return nil, err
	}
	method, rest, ok1 := strings.Cut(line, " ")
	target, version, ok2 := strings.Cut(rest, " ")
	if !ok1 || !ok2 || !isToken(method) || target == "" || strings.Contains(version, " ") {
		return nil, bad("malformed request line")
	}
	for i := 0; i < len(target); i++ {
		if target[i] <= 0x20 || target[i] >= 0x7f {
			return nil, bad("illegal character in request target")
		}
	}
	path, _, _ := strings.Cut(target, "?")
	for i := 0; i < len(path); i++ {
		if path[i] == '%' && (i+2 >= len(path) || !isHex(path[i+1]) || !isHex(path[i+2])) {
			return nil, bad("broken percent escape in request target")
		}
	}
	// Only the forms a reverse proxy needs: a path, or * for OPTIONS.
	if target[0] != '/' && !(target == "*" && method == "OPTIONS") {
		return nil, bad("request target must be a path")
	}
	minor, ok := parseVersion(version)
	if !ok {
		return nil, &Error{505, "unsupported HTTP version"}
	}
	r := &Request{Method: method, Target: target, Minor: minor}
	if r.Header, err = readHeader(br, lim); err != nil {
		return nil, err
	}
	if hosts := len(r.Header.Values("Host")); hosts > 1 || minor == 1 && hosts != 1 {
		return nil, bad("need exactly one Host")
	}
	isChunked, err := chunked(r.Header, minor)
	if err != nil {
		return nil, err
	}
	if isChunked {
		r.ContentLength, r.Body = -1, &chunkReader{br: br, lim: lim}
		return r, nil
	}
	n, err := contentLength(r.Header)
	if err != nil {
		return nil, err
	}
	r.ContentLength = max(n, 0) // a request without framing has no body
	r.Body = &lengthReader{br: br, left: r.ContentLength}
	return r, nil
}

// ReadResponse reads a status line and headers. method is that of the request
// being answered, which decides whether there is a body.
func ReadResponse(br *bufio.Reader, method string, lim Limits) (*Response, error) {
	line, err := readLine(br, lim.Line)
	if err != nil {
		return nil, err
	}
	version, rest, _ := strings.Cut(line, " ")
	code, reason, _ := strings.Cut(rest, " ")
	minor, ok := parseVersion(version)
	status, err := strconv.Atoi(code)
	if !ok || err != nil || len(code) != 3 || status < 100 {
		return nil, bad("malformed status line")
	}
	r := &Response{Minor: minor, Status: status, Reason: reason, ContentLength: -1}
	if r.Header, err = readHeader(br, lim); err != nil {
		return nil, err
	}
	isChunked, err := chunked(r.Header, minor)
	if err != nil {
		return nil, err
	}
	n, err := contentLength(r.Header)
	if err != nil {
		return nil, err
	}
	r.HasBody = !(method == "HEAD" || status < 200 || status == 204 || status == 304)
	switch {
	case !r.HasBody:
		r.ContentLength, r.Body = n, &lengthReader{br: br}
	case isChunked:
		r.Body = &chunkReader{br: br, lim: lim}
	case n >= 0:
		r.ContentLength, r.Body = n, &lengthReader{br: br, left: n}
	default:
		r.CloseDelimited, r.Body = true, br
	}
	return r, nil
}

// lengthReader reads exactly left bytes.
type lengthReader struct {
	br   *bufio.Reader
	left int64
}

func (r *lengthReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.br.Read(p)
	r.left -= int64(n)
	if err != nil && r.left > 0 {
		return n, noEOF(err)
	}
	return n, nil
}

// chunkReader decodes chunked coding (RFC 9112 section 7.1). Trailer fields
// are checked and dropped.
type chunkReader struct {
	br   *bufio.Reader
	lim  Limits
	left int64 // bytes left in the current chunk
	err  error // sticky, io.EOF once the last chunk is consumed
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if r.err == nil && r.left == 0 {
		r.err = r.next()
	}
	if r.err != nil {
		return 0, r.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.br.Read(p)
	r.left -= int64(n)
	if err != nil {
		r.err = noEOF(err)
		return n, r.err
	}
	if r.left == 0 {
		var crlf [2]byte
		if _, err := io.ReadFull(r.br, crlf[:]); err != nil {
			r.err = noEOF(err)
		} else if crlf != [2]byte{'\r', '\n'} {
			r.err = bad("chunk is not followed by CRLF")
		}
		if r.err != nil {
			return n, r.err
		}
	}
	return n, nil
}

// next reads a chunk size line, and the trailer after the last chunk.
func (r *chunkReader) next() error {
	line, err := readLine(r.br, r.lim.Line)
	if err != nil {
		return noEOF(err)
	}
	size, ext, hasExt := strings.Cut(line, ";")
	if size == "" || strings.TrimLeft(size, "0123456789abcdefABCDEF") != "" {
		return bad("malformed chunk size")
	}
	if hasExt {
		for i := 0; i < len(ext); i++ {
			if c := ext[i]; c < 0x20 && c != '\t' || c == 0x7f {
				return bad("control character in chunk extension")
			}
		}
	}
	n, err := strconv.ParseUint(size, 16, 64)
	if err != nil || n > math.MaxInt64 {
		return bad("chunk size out of range")
	}
	if n > 0 {
		r.left = int64(n)
		return nil
	}
	if _, err := readHeader(r.br, r.lim); err != nil {
		return err
	}
	return io.EOF
}

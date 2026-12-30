package http1

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
)

func writeHeader(w *bufio.Writer, h Header) {
	for _, f := range h {
		w.WriteString(f.Name)
		w.WriteString(": ")
		w.WriteString(f.Value)
		w.WriteString("\r\n")
	}
	w.WriteString("\r\n")
}

// WriteRequestHead writes the request line and headers. The caller has
// already validated them; a Header read by this package is safe to write.
func WriteRequestHead(w *bufio.Writer, method, target string, h Header) {
	fmt.Fprintf(w, "%s %s HTTP/1.1\r\n", method, target)
	writeHeader(w, h)
}

func WriteResponseHead(w *bufio.Writer, status int, reason string, h Header) {
	if reason == "" {
		reason = StatusText(status)
	}
	fmt.Fprintf(w, "HTTP/1.1 %03d %s\r\n", status, reason)
	writeHeader(w, h)
}

// StatusText covers the statuses this proxy produces itself.
func StatusText(status int) string {
	text := map[int]string{
		100: "Continue", 200: "OK", 400: "Bad Request", 408: "Request Timeout",
		413: "Content Too Large", 417: "Expectation Failed", 431: "Request Header Fields Too Large",
		501: "Not Implemented", 502: "Bad Gateway", 503: "Service Unavailable",
		504: "Gateway Timeout", 505: "HTTP Version Not Supported",
	}[status]
	if text == "" {
		text = "Status " + strconv.Itoa(status)
	}
	return text
}

// ChunkWriter sends each Write as one chunk and flushes it, so that a
// streamed response reaches the client as it is produced.
type ChunkWriter struct{ W *bufio.Writer }

func (c ChunkWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil // a zero length chunk would end the body
	}
	fmt.Fprintf(c.W, "%x\r\n", len(p))
	c.W.Write(p)
	c.W.WriteString("\r\n")
	return len(p), c.W.Flush()
}

// Close writes the last chunk.
func (c ChunkWriter) Close() error {
	c.W.WriteString("0\r\n\r\n")
	return c.W.Flush()
}

var _ io.WriteCloser = ChunkWriter{}

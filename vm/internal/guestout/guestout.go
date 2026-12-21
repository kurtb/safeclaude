// Package guestout makes guest-controlled output safe to show on a host
// terminal, for non-interactive guest commands. Interactive shells and file
// transfers keep the raw stream.
package guestout

import (
	"fmt"
	"io"
	"slices"
	"sync"
	"unicode/utf8"
)

// Limit caps what one guest stream may write to a host stream.
const Limit = 1 << 20

// Truncated marks a guest stream that reached Limit.
const Truncated = "\n[guest output truncated]\n"

// mu serializes writes from every filter, so guest stdout and stderr can share
// one host writer.
var mu sync.Mutex

// writer forwards guest-controlled output to a host stream. It replaces
// control characters other than newline and tab, so the guest cannot move the
// cursor or erase what the host printed, and stops after limit bytes when
// limit is positive. A carriage return becomes a newline, so progress updates
// print as lines. An incomplete UTF-8 sequence at the end of the stream is
// dropped. Forwarding is best effort: once the host writer fails, later output
// is dropped, so the guest command's own result decides success.
type writer struct {
	w       io.Writer
	limit   int
	written int
	stopped bool
	cr      bool
	pending []byte
}

// New returns a filter that forwards at most Limit bytes to w, or nil if w is
// nil.
func New(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	return &writer{w: w, limit: Limit}
}

// Stream returns an unbounded filter for long-running guest commands such as
// provisioning, or nil if w is nil.
func Stream(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	return &writer{w: w}
}

func (g *writer) Write(p []byte) (int, error) {
	mu.Lock()
	defer mu.Unlock()
	if g.stopped {
		return len(p), nil
	}
	data := slices.Concat(g.pending, p)
	var out []byte
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		afterCR := g.cr
		g.cr = r == '\r'
		switch {
		case r == '\r':
			out = append(out, '\n')
		case r == '\n' && afterCR:
		case r == utf8.RuneError && size == 1:
			if !utf8.FullRune(data) {
				g.pending = slices.Clone(data)
				return g.forward(out, len(p))
			}
			out = fmt.Appendf(out, `\x%02x`, data[0])
		case r != '\n' && r != '\t' && (r < 0x20 || r >= 0x7f && r < 0xa0):
			out = fmt.Appendf(out, `\x%02x`, r)
		case reorders(r):
			out = fmt.Appendf(out, `\u%04x`, r)
		default:
			out = append(out, data[:size]...)
		}
		data = data[size:]
	}
	g.pending = nil
	return g.forward(out, len(p))
}

// reorders reports bidirectional controls and line or paragraph separators,
// which can visually rearrange a forged line.
func reorders(r rune) bool {
	return r == 0x061c || r == 0x200e || r == 0x200f || r >= 0x2028 && r <= 0x202e || r >= 0x2066 && r <= 0x2069
}

func (g *writer) forward(out []byte, n int) (int, error) {
	if room := g.limit - g.written; g.limit > 0 && len(out) > room {
		for room > 0 && !utf8.RuneStart(out[room]) {
			room--
		}
		out = append(out[:room:room], Truncated...)
		g.stopped = true
	}
	g.written += len(out)
	if _, err := g.w.Write(out); err != nil {
		g.stopped = true
	}
	return n, nil
}

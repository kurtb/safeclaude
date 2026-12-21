// Package guestout makes guest-controlled output safe to show on a host
// terminal. It is for short, non-interactive guest commands whose output sits
// next to host results. Provisioning steps that stream installer progress
// (cloud-init, clone, devvm-guest setup and tools) and interactive shells keep
// the raw terminal stream.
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
// cursor or erase what the host printed, and stops after limit bytes.
// An incomplete UTF-8 sequence at the end of the stream is dropped.
type writer struct {
	w       io.Writer
	limit   int
	written int
	capped  bool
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

func (g *writer) Write(p []byte) (int, error) {
	mu.Lock()
	defer mu.Unlock()
	if g.capped {
		return len(p), nil
	}
	data := slices.Concat(g.pending, p)
	var out []byte
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		switch {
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
	return r == 0x200e || r == 0x200f || r >= 0x2028 && r <= 0x202e || r >= 0x2066 && r <= 0x2069
}

func (g *writer) forward(out []byte, n int) (int, error) {
	if room := g.limit - g.written; len(out) > room {
		for room > 0 && !utf8.RuneStart(out[room]) {
			room--
		}
		out = append(out[:room:room], Truncated...)
		g.capped = true
	}
	g.written += len(out)
	if _, err := g.w.Write(out); err != nil {
		return 0, err
	}
	return n, nil
}

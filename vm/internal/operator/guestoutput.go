package operator

import (
	"fmt"
	"io"
	"slices"
	"unicode/utf8"
)

// guestOutputLimit caps what one guest stream may write to a host stream.
const guestOutputLimit = 1 << 20

const guestOutputTruncated = "\n[guest output truncated]\n"

// guestOutput forwards guest-controlled output to a host stream. It replaces
// control characters other than newline and tab, so the guest cannot move the
// cursor or erase what the host printed, and stops after guestOutputLimit bytes.
// An incomplete UTF-8 sequence at the end of the stream is dropped.
type guestOutput struct {
	w       io.Writer
	limit   int
	written int
	capped  bool
	pending []byte
}

func newGuestOutput(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	return &guestOutput{w: w, limit: guestOutputLimit}
}

func (g *guestOutput) Write(p []byte) (int, error) {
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
		default:
			out = append(out, data[:size]...)
		}
		data = data[size:]
	}
	g.pending = nil
	return g.forward(out, len(p))
}

func (g *guestOutput) forward(out []byte, n int) (int, error) {
	if room := g.limit - g.written; len(out) > room {
		for room > 0 && !utf8.RuneStart(out[room]) {
			room--
		}
		out = append(out[:room:room], guestOutputTruncated...)
		g.capped = true
	}
	g.written += len(out)
	if _, err := g.w.Write(out); err != nil {
		return 0, err
	}
	return n, nil
}

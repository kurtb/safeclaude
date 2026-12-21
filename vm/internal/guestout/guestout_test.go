package guestout

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestGuestOutput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limit  int
		writes []string
		want   string
	}{
		{"plain text", 100, []string{"OK    line\n\tindented é\n"}, "OK    line\n\tindented é\n"},
		{"cursor up and clear line", 100, []string{"\x1b[1A\x1b[2KOK\n"}, `\x1b[1A\x1b[2KOK` + "\n"},
		{"bell and delete", 100, []string{"a\ab\x7f\n"}, `a\x07b\x7f` + "\n"},
		{"carriage returns become newlines", 100, []string{"10%\r20%\r\n", "a\r", "\nb\r\r"}, "10%\n20%\na\nb\n\n"},
		{"unbounded stream", 0, []string{"abc", "def"}, "abcdef"},
		{"C1 control sequence introducer", 100, []string{"\u009b2K\u0085"}, `\x9b2K\x85`},
		{"bidi and separators", 100, []string{"\u202eKO\u2066\u2069\u200f\u2028\u061cé"}, `\u202eKO\u2066\u2069\u200f\u2028\u061cé`},
		{"invalid byte", 100, []string{"\x9b2K\xff"}, `\x9b2K\xff`},
		{"rune split across writes", 100, []string{"a\xc3", "\xa9b", "\xc2", "\x9b"}, `aéb\x9b`},
		{"incomplete rune at end", 100, []string{"a\xe2\x82"}, "a"},
		{"limit", 5, []string{"abc", "defgh", "ijk"}, "abcde" + Truncated},
		{"limit inside a rune", 4, []string{"abcé"}, "abc" + Truncated},
		{"limit inside an escaped control", 4, []string{"a\x1b"}, `a\x1` + Truncated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			g := &writer{w: &out, limit: tc.limit}
			for _, w := range tc.writes {
				if n, err := g.Write([]byte(w)); n != len(w) || err != nil {
					t.Fatalf("Write(%q) = %d, %v; want %d, nil", w, n, err, len(w))
				}
			}
			if out.String() != tc.want {
				t.Errorf("output = %q, want %q", &out, tc.want)
			}
		})
	}
}

type failingWriter struct{ calls *int }

func (f failingWriter) Write([]byte) (int, error) {
	*f.calls++
	return 0, errors.New("closed")
}

func TestGuestOutputWriteError(t *testing.T) {
	for name, filter := range map[string]func(io.Writer) io.Writer{"New": New, "Stream": Stream} {
		var calls int
		w := filter(failingWriter{&calls})
		for _, p := range []string{"x", "yz"} {
			if n, err := w.Write([]byte(p)); n != len(p) || err != nil {
				t.Errorf("%s Write(%q) = %d, %v; want %d, nil", name, p, n, err, len(p))
			}
		}
		if calls != 1 {
			t.Errorf("%s wrote %d times after a failed write, want 1", name, calls)
		}
		if w := filter(nil); w != nil {
			t.Errorf("%s(nil) = %v, want nil", name, w)
		}
	}
}

// Guest stdout and stderr may share one host writer from two goroutines.
func TestConcurrentWriters(t *testing.T) {
	var out bytes.Buffer
	var wg sync.WaitGroup
	for _, w := range []io.Writer{New(&out), New(&out)} {
		wg.Go(func() {
			for range 100 {
				if _, err := w.Write([]byte("ab\x1b\n")); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if got, want := strings.Count(out.String(), `ab\x1b`+"\n"), 200; got != want {
		t.Errorf("complete lines = %d, want %d", got, want)
	}
}

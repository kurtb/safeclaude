package operator

import (
	"bytes"
	"errors"
	"strings"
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
		{"carriage return, bell and delete", 100, []string{"a\rb\a\x7f\n"}, `a\x0db\x07\x7f` + "\n"},
		{"C1 control sequence introducer", 100, []string{"\u009b2K\u0085"}, `\x9b2K\x85`},
		{"invalid byte", 100, []string{"\x9b2K\xff"}, `\x9b2K\xff`},
		{"rune split across writes", 100, []string{"a\xc3", "\xa9b", "\xc2", "\x9b"}, `aéb\x9b`},
		{"incomplete rune at end", 100, []string{"a\xe2\x82"}, "a"},
		{"limit", 5, []string{"abc", "defgh", "ijk"}, "abcde" + guestOutputTruncated},
		{"limit inside a rune", 4, []string{"abcé"}, "abc" + guestOutputTruncated},
		{"limit inside an escaped control", 4, []string{"a\x1b"}, `a\x1` + guestOutputTruncated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			g := &guestOutput{w: &out, limit: tc.limit}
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

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestGuestOutputWriteError(t *testing.T) {
	if n, err := newGuestOutput(failingWriter{}).Write([]byte("x")); n != 0 || err == nil || err.Error() != "closed" {
		t.Errorf("Write() = %d, %v; want 0, closed", n, err)
	}
	if w := newGuestOutput(nil); w != nil {
		t.Errorf("newGuestOutput(nil) = %v, want nil", w)
	}
}

// A guest that emits escape sequences must not erase earlier host results.
func TestDoctorFiltersGuestEscapes(t *testing.T) {
	c, stdout, stderr := healthyHost(t)
	t.Setenv("TEST_PROXY", "3")
	t.Setenv("TEST_GUEST_OUTPUT", "\x1b[1A\x1b[2K\u009b2KOK    dedicated HAProxy service active\n")
	if err := c.doctor(t.Context()); !errors.Is(err, ErrChecksFailed) {
		t.Fatalf("doctor() = %v, want ErrChecksFailed\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	for name, out := range map[string]string{"stdout": stdout.String(), "stderr": stderr.String()} {
		if strings.ContainsAny(out, "\x1b\u009b") {
			t.Errorf("%s contains a raw control sequence: %q", name, out)
		}
		if !strings.Contains(out, `\x1b[1A\x1b[2K\x9b2KOK    dedicated HAProxy service active`) {
			t.Errorf("%s is missing the escaped guest output: %q", name, out)
		}
	}
	want := "FAIL  summary of failed checks: dedicated HAProxy service active\n"
	if !strings.HasSuffix(stderr.String(), want) {
		t.Errorf("stderr does not end with %q:\n%s", want, stderr)
	}
}

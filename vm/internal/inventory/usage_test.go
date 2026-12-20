package inventory

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	qemu     = "/usr/bin/qemu-system-x86_64\x00-uuid\x00abcd\x00"
	procStat = "4312 (embedded ) space) R 0 0 0 0 0 0 0 0 0 0 120 30 0 0 0 0 0 0 123 0 1234\n"
)

func procTree(t *testing.T, cmdline, stat string) string {
	t.Helper()
	proc := t.TempDir()
	dir := filepath.Join(proc, "4312")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"cmdline": cmdline, "stat": stat} {
		if data != "" {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return proc
}

func TestSample(t *testing.T) {
	p := process{"first", 4312, "abcd"}
	proc := procTree(t, qemu, procStat)
	got := p.sample(proc)
	if got == nil || got.started != 123 || got.ticks != 150 || got.rss != int64(1234*os.Getpagesize()) || got.at.IsZero() {
		t.Fatalf("sample = %+v", got)
	}
	for _, tt := range []struct {
		name string
		pid  int
		uuid string
	}{
		{"no PID", 0, "abcd"},
		{"missing process", 4399, "abcd"},
		{"missing UUID", 4312, ""},
		{"wrong UUID", 4312, "other"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := (process{"vm", tt.pid, tt.uuid}).sample(proc); got != nil {
				t.Errorf("sample = %+v", got)
			}
		})
	}
	for _, tt := range []struct{ name, cmdline, stat string }{
		{"missing cmdline", "", procStat},
		{"missing UUID flag", "/usr/bin/qemu-system-x86_64\x00", procStat},
		{"missing UUID value", "qemu-system-aarch64\x00-uuid", procStat},
		{"not QEMU", "/usr/bin/other\x00-uuid\x00abcd\x00", procStat},
		{"missing stat", qemu, ""},
		{"invalid command name", qemu, "broken"},
		{"short stat", qemu, "4312 (name) R 0"},
		{"zombie", qemu, strings.Replace(procStat, ") R", ") Z", 1)},
		{"dead", qemu, strings.Replace(procStat, ") R", ") X", 1)},
		{"negative ticks", qemu, strings.Replace(procStat, "120", "-120", 1)},
		{"negative RSS", qemu, strings.Replace(procStat, "1234", "-1", 1)},
		{"RSS overflow", qemu, strings.Replace(procStat, "1234", "9223372036854775807", 1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := p.sample(procTree(t, tt.cmdline, tt.stat)); got != nil {
				t.Errorf("sample = %+v", got)
			}
		})
	}
}

func TestDelta(t *testing.T) {
	start := time.Now()
	end := start.Add(2 * time.Second)
	first := sample{1, 300, 100, start}
	for _, tt := range []struct {
		name   string
		second *sample
		want   usage
		ok     bool
	}{
		{"CPU delta and final RSS", &sample{1, 400, 200, end}, usage{0.5, 200}, true},
		{"restarted", &sample{2, 400, 200, end}, usage{}, false},
		{"missing", nil, usage{}, false},
		{"ticks went backwards", &sample{1, 1, 200, end}, usage{}, false},
		{"no elapsed time", &sample{1, 400, 200, start}, usage{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, ok := first.delta(tt.second); got != tt.want || ok != tt.ok {
				t.Errorf("delta = %+v, %v, want %+v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestHostUsage(t *testing.T) {
	cli := stub(t, `
case "$2" in
  */running/state*|*/wrong/state*) echo '{"pid":4312}' ;;
  */missing/state*) echo '{}' ;;
  */string/state*) echo '{"pid":"4312"}' ;;
  */boolean/state*) echo '{"pid":true}' ;;
  */float/state*) echo '{"pid":4312.0}' ;;
  */broken/state*) echo '[]' ;;
  */timeout/state*) exec sleep 5 ;;
  *) echo 'quiet failure' >&2; exit 4 ;;
esac`)
	var active []instance
	for _, name := range []string{"running", "wrong", "missing", "string", "boolean", "float", "broken", "timeout", "failure"} {
		active = append(active, instance{Name: name, Config: map[string]string{"volatile.uuid": "abcd"}})
	}
	active[1].Config["volatile.uuid"] = "other"
	var diag bytes.Buffer
	s := server{cli: cli, stderr: &diag, timeout: 500 * time.Millisecond}
	got, err := s.hostUsage(t.Context(), procTree(t, qemu, procStat), "work", active)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["running"] != (usage{0, int64(1234 * os.Getpagesize())}) {
		t.Errorf("hostUsage = %+v", got)
	}
	const want = `devvm stats: could not read Incus state for broken
devvm stats: could not read Incus state for timeout
devvm stats: could not read Incus state for failure
`
	if diag.String() != want {
		t.Errorf("diagnostics = %q, want %q", diag.String(), want)
	}
}

func TestCanceledStats(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cause := errors.New("interrupted")
	cancel(cause)
	s := server{cli: stub(t, "exit 2"), stderr: io.Discard}
	if _, err := s.hostUsage(ctx, t.TempDir(), "work", []instance{{Name: "vm"}}); !errors.Is(err, cause) {
		t.Errorf("state lookup error = %v", err)
	}
	if _, err := measure(ctx, procTree(t, qemu, procStat), []process{{"vm", 4312, "abcd"}}); !errors.Is(err, cause) {
		t.Errorf("sampling error = %v", err)
	}
}

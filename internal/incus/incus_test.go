package incus

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testVM  = "devvm-demo-12345678"
	testNet = "dvmp-12345678"
	allowed = `[{"name":"devvm-demo-12345678","status":"Running","config":{"image.devvm.base":"base"},
		"expanded_devices":{
			"eth0":{"type":"nic","network":"dvmp-12345678"},
			"root":{"type":"disk","path":"/","pool":"default"},
			"unused":{"type":"none"}},"expanded_config":{}}]`
)

func stub(t *testing.T, script string) Client {
	t.Helper()
	path := filepath.Join(t.TempDir(), "incus")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return New(path)
}

func TestIsolated(t *testing.T) {
	for _, tt := range []struct{ name, data, want string }{
		{"managed root and NIC", allowed, ""},
		{"unexpected network", strings.Replace(allowed, testNet, "other", 1), "expected one managed root disk"},
		{"extra profile device", strings.Replace(allowed, `"type":"none"`, `"type":"proxy"`, 1), "expected one managed root disk"},
		{"host disk as root", strings.Replace(allowed, `"pool":"default"`, `"pool":"default","source":"/"`, 1), "expected one managed root disk"},
		{"null config", strings.Replace(allowed, `"expanded_config":{}`, `"expanded_config":null`, 1), "could not read the effective config"},
		{"missing config", strings.Replace(allowed, `,"expanded_config":{}`, ``, 1), "could not read the effective config"},
		{"malformed config", strings.Replace(allowed, `"expanded_config":{}`, `"expanded_config":"missing"`, 1), "could not read the effective config"},
		{"raw overrides", strings.Replace(allowed, `"expanded_config":{}`, `"expanded_config":{"raw.qemu":"","raw.apparmor":""}`, 1), "raw.apparmor, raw.qemu"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inst, err := findInstance([]byte(tt.data), testVM)
			if err != nil {
				t.Fatal(err)
			}
			err = inst.Isolated(testNet)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Isolated() = %v, want nil", err)
				}
				return
			}
			var isolation *IsolationError
			if !errors.As(err, &isolation) || !strings.Contains(err.Error(), tt.want) ||
				!strings.HasSuffix(err.Error(), "; inspect: incus config show "+testVM+" --expanded") {
				t.Errorf("Isolated() = %v, want isolation error containing %q", err, tt.want)
			}
		})
	}
}

func TestInstance(t *testing.T) {
	// Incus treats the name as a filter, so a longer name can come back first.
	longer := strings.Replace(allowed, testVM, testVM+"-2", 1)
	both := longer[:len(longer)-1] + "," + strings.Replace(allowed[1:], "Running", "Stopped", 1)
	for _, tt := range []struct {
		name, script string
		running      bool
		err          error
		message      string
	}{
		{name: "running", script: "cat <<'JSON'\n" + allowed + "\nJSON", running: true},
		{name: "exact name among matches", script: "cat <<'JSON'\n" + both + "\nJSON"},
		{name: "only a longer name", script: "cat <<'JSON'\n" + longer + "\nJSON", err: ErrNoInstance},
		{name: "none", script: "echo '[]'", err: ErrNoInstance},
		{name: "not JSON", script: "echo 'Status: RUNNING'", message: "read Incus instances"},
		{name: "command failure", script: "exit 7", message: "incus list: exit status 7"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inst, err := stub(t, tt.script).Instance(t.Context(), io.Discard, testVM)
			switch {
			case tt.err != nil:
				if !errors.Is(err, tt.err) {
					t.Fatalf("Instance() error = %v, want %v", err, tt.err)
				}
			case tt.message != "":
				if err == nil || !strings.Contains(err.Error(), tt.message) {
					t.Fatalf("Instance() error = %v, want %q", err, tt.message)
				}
			case err != nil:
				t.Fatal(err)
			case inst.Name != testVM || inst.Running() != tt.running || inst.Config["image.devvm.base"] != "base":
				t.Errorf("Instance() = %+v, want %s with running = %t", inst, testVM, tt.running)
			}
		})
	}
}

func TestRun(t *testing.T) {
	t.Run("streams and arguments", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		c := stub(t, `printf '%s|' "$@"; cat; echo diagnostic >&2`)
		if err := c.Run(t.Context(), strings.NewReader("input"), &stdout, &stderr, "exec", "vm", "--", "a b"); err != nil {
			t.Fatal(err)
		}
		if got, want := stdout.String(), "exec|vm|--|a b|input"; got != want {
			t.Errorf("stdout = %q, want %q", got, want)
		}
		if got := stderr.String(); got != "diagnostic\n" {
			t.Errorf("stderr = %q", got)
		}
	})
	t.Run("exit status without arguments", func(t *testing.T) {
		err := stub(t, "exit 17").Run(t.Context(), nil, io.Discard, io.Discard, "network", "set", "net", "raw.dnsmasq=secret")
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 17 || err.Error() != "incus network: exit status 17" {
			t.Errorf("Run() = %v, want exit 17 naming only the subcommand", err)
		}
	})
	t.Run("cancellation cause", func(t *testing.T) {
		cause := errors.New("operator interrupt")
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(cause)
		if err := stub(t, "sleep 5").Run(ctx, nil, io.Discard, io.Discard, "start", "vm"); err != cause {
			t.Errorf("Run() = %v, want the cancellation cause", err)
		}
	})
	t.Run("output and probe", func(t *testing.T) {
		c := stub(t, `[ "$1" = ok ] && printf 'value\n\n'`)
		if out, err := c.Output(t.Context(), io.Discard, "ok"); err != nil || out != "value" {
			t.Errorf("Output() = %q, %v", out, err)
		}
		if !c.OK(t.Context(), "ok") || c.OK(t.Context(), "missing") {
			t.Error("OK() did not follow the exit status")
		}
	})
}

func TestOutputLimit(t *testing.T) {
	for _, tt := range []struct {
		name, script, want string
		exit               int
		tooLarge           bool
	}{
		{name: "within limit", script: `printf '1234\n'`, want: "1234"},
		{name: "at limit", script: `printf '12345678'`, want: "12345678"},
		{name: "exit status keeps output", script: "echo down; exit 1", want: "down", exit: 1},
		{name: "over limit", script: `printf '123456789'`, tooLarge: true},
		{name: "endless", script: "exec yes", tooLarge: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := stub(t, tt.script).OutputLimit(t.Context(), io.Discard, 8, "exec", "vm")
			var exit *exec.ExitError
			switch {
			case tt.tooLarge:
				if !errors.Is(err, ErrOutputTooLarge) || out != "" || !strings.HasPrefix(err.Error(), "incus exec: ") {
					t.Fatalf("OutputLimit() = %q, %v; want ErrOutputTooLarge naming the subcommand", out, err)
				}
			case tt.exit != 0:
				if !errors.As(err, &exit) || exit.ExitCode() != tt.exit || out != tt.want {
					t.Fatalf("OutputLimit() = %q, %v; want %q with exit %d", out, err, tt.want, tt.exit)
				}
			case err != nil || out != tt.want:
				t.Fatalf("OutputLimit() = %q, %v; want %q", out, err, tt.want)
			}
		})
	}
	t.Run("cancellation cause", func(t *testing.T) {
		cause := errors.New("operator interrupt")
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(cause)
		if _, err := stub(t, "sleep 5").OutputLimit(ctx, io.Discard, 8, "exec", "vm"); err != cause {
			t.Errorf("OutputLimit() = %v, want the cancellation cause", err)
		}
	})
}

type failAfter struct {
	data []byte
	err  error
}

func (f *failAfter) Read(p []byte) (int, error) {
	if len(f.data) == 0 {
		return 0, f.err
	}
	n := copy(p, f.data)
	f.data = f.data[n:]
	return n, nil
}

func TestCopyAtMost(t *testing.T) {
	broken := errors.New("broken pipe")
	for _, tt := range []struct {
		name, data, want string
		readErr, wantErr error
		overflow         bool
	}{
		{name: "complete", data: "1234", readErr: io.EOF, want: "1234"},
		{name: "overflow", data: "123456789", readErr: io.EOF, want: "12345678", overflow: true},
		{name: "copy fails", data: "12", readErr: broken, want: "12", wantErr: broken},
		{name: "probe fails", data: "12345678", readErr: broken, want: "12345678", wantErr: broken},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			overflow, err := copyAtMost(&out, &failAfter{[]byte(tt.data), tt.readErr}, 8)
			if overflow != tt.overflow || !errors.Is(err, tt.wantErr) || (err == nil) != (tt.wantErr == nil) || out.String() != tt.want {
				t.Errorf("copyAtMost() = %v, %v, %q; want %v, %v, %q", overflow, err, &out, tt.overflow, tt.wantErr, tt.want)
			}
		})
	}
}

func TestFind(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := Find(); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("Find() = %v, want ErrNotInstalled", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "incus")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if c, err := Find(); err != nil || c.Path() != path {
		t.Fatalf("Find() = %q, %v; want %q", c.Path(), err, path)
	}
}

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/kurtb/safeclaude/vm/internal/operator"
)

// capture runs f with the process's standard output and error redirected,
// and returns what f wrote to each.
func capture(t *testing.T, f func() int) (status int, stdout, stderr string) {
	t.Helper()
	dir := t.TempDir()
	open := func(name string) *os.File {
		file, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	out, errOut := open("stdout"), open("stderr")
	savedOut, savedErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = out, errOut
	defer func() {
		os.Stdout, os.Stderr = savedOut, savedErr
		for _, file := range []*os.File{out, errOut} {
			if err := file.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	status = f()
	read := func(file *os.File) string {
		data, err := os.ReadFile(file.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	return status, read(out), read(errOut)
}

// shellError returns the error from running script with /bin/sh.
func shellError(t *testing.T, script string) error {
	t.Helper()
	err := exec.Command("/bin/sh", "-c", script).Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("sh -c %q = %v, want an exit error", script, err)
	}
	return err
}

// startErrors returns the errors from a missing command, a missing path and
// a file that cannot be executed.
func startErrors(t *testing.T) (notFound, missingPath, notExecutable error) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	notFound = exec.Command("devvm-test-absent").Run()
	if !errors.Is(notFound, exec.ErrNotFound) {
		t.Fatalf("missing command = %v, want exec.ErrNotFound", notFound)
	}
	missingPath = exec.Command(filepath.Join(dir, "absent")).Run()
	if !errors.Is(missingPath, os.ErrNotExist) {
		t.Fatalf("missing path = %v, want os.ErrNotExist", missingPath)
	}
	data := filepath.Join(dir, "data")
	if err := os.WriteFile(data, []byte("not a program\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	notExecutable = exec.Command(data).Run()
	if notExecutable == nil || errors.Is(notExecutable, os.ErrNotExist) {
		t.Fatalf("non-executable file = %v, want a permission error", notExecutable)
	}
	return notFound, missingPath, notExecutable
}

type codedError int

func (e codedError) Error() string { return fmt.Sprintf("coded failure %d", int(e)) }
func (e codedError) ExitCode() int { return int(e) }

func TestCommandStatus(t *testing.T) {
	notFound, missingPath, notExecutable := startErrors(t)
	for _, tt := range []struct {
		name       string
		err        error
		want       int
		wantStderr string
	}{
		{name: "success"},
		{name: "exit status", err: shellError(t, "exit 3"), want: 3},
		{name: "largest exit status", err: shellError(t, "exit 255"), want: 255},
		{name: "wrapped exit status", err: fmt.Errorf("incus stop: %w", shellError(t, "exit 4")), want: 4},
		{name: "terminated", err: shellError(t, "kill -TERM $$"), want: 143},
		{name: "interrupted", err: shellError(t, "kill -INT $$"), want: 130},
		{name: "killed", err: shellError(t, "kill -KILL $$"), want: 137},
		{name: "command not found", err: notFound, want: 127, wantStderr: "tool: " + notFound.Error() + "\n"},
		{name: "path does not exist", err: missingPath, want: 127, wantStderr: "tool: " + missingPath.Error() + "\n"},
		{name: "not executable", err: notExecutable, want: 126, wantStderr: "tool: " + notExecutable.Error() + "\n"},
		{name: "other failure", err: errors.New("pipe closed"), want: 126, wantStderr: "tool: pipe closed\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, stdout, stderr := capture(t, func() int { return commandStatus(tt.err, "tool") })
			if got != tt.want {
				t.Errorf("commandStatus(%v) = %d, want %d", tt.err, got, tt.want)
			}
			if stdout != "" || stderr != tt.wantStderr {
				t.Errorf("commandStatus(%v) wrote (%q, %q), want (%q, %q)", tt.err, stdout, stderr, "", tt.wantStderr)
			}
		})
	}
}

func TestDriverStatus(t *testing.T) {
	notFound, _, _ := startErrors(t)
	exit3 := shellError(t, "exit 3")
	terminated := shellError(t, "kill -TERM $$")
	for _, tt := range []struct {
		name       string
		err        error
		want       int
		wantStderr string
	}{
		{name: "success"},
		{name: "failed checks were already reported", err: operator.ErrChecksFailed, want: 1},
		{name: "wrapped failed checks", err: fmt.Errorf("doctor: %w", operator.ErrChecksFailed), want: 1},
		{name: "bare child exit printed its own diagnostics", err: exit3, want: 3},
		{
			name: "wrapped child exit adds its context", err: fmt.Errorf("incus stop: %w", exit3),
			want: 3, wantStderr: "devvm stop: incus stop: exit status 3\n",
		},
		{name: "bare child killed by a signal", err: terminated, want: 143},
		{
			name: "wrapped child killed by a signal", err: fmt.Errorf("incus exec: %w", terminated),
			want: 143, wantStderr: "devvm stop: incus exec: signal: terminated\n",
		},
		{name: "error with an exit code", err: codedError(42), want: 42, wantStderr: "devvm stop: coded failure 42\n"},
		{
			name: "wrapped error with an exit code", err: fmt.Errorf("guest: %w", codedError(9)),
			want: 9, wantStderr: "devvm stop: guest: coded failure 9\n",
		},
		{name: "error with a zero exit code still fails", err: codedError(0), want: 1, wantStderr: "devvm stop: coded failure 0\n"},
		{
			name: "relative command in PATH", err: fmt.Errorf("find incus: %w", exec.ErrDot),
			want: 126, wantStderr: "devvm stop: find incus: " + exec.ErrDot.Error() + "\n",
		},
		{name: "command not found", err: notFound, want: 1, wantStderr: "devvm stop: " + notFound.Error() + "\n"},
		{name: "other failure", err: errors.New("instance is not running"), want: 1, wantStderr: "devvm stop: instance is not running\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, stdout, stderr := capture(t, func() int { return driverStatus("stop", tt.err) })
			if got != tt.want {
				t.Errorf("driverStatus(%v) = %d, want %d", tt.err, got, tt.want)
			}
			if stdout != "" || stderr != tt.wantStderr {
				t.Errorf("driverStatus(%v) wrote (%q, %q), want (%q, %q)", tt.err, stdout, stderr, "", tt.wantStderr)
			}
		})
	}
}

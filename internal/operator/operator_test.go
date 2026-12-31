package operator

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunErrors(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"missing arguments", nil, "expected an operator verb, instance name and VM directory"},
		{"bad instance", []string{"doctor", "../devvm-demo", "", "."}, "invalid devvm instance name"},
		{"unknown command", []string{"other", doctorVM, "", "."}, "unknown operator command: other"},
		{"doctor options", []string{"doctor", doctorVM, "", ".", "--bad"}, "usage: devvm doctor [--name NAME]"},
		{"missing Incus", []string{"doctor", doctorVM, "", "."}, "incus not installed"},
		{"ssh options", []string{"ssh-config", doctorVM, "", ".", "--bad"}, "usage: devvm ssh-config [--name NAME]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Run(t.Context(), tc.args, nil, io.Discard, io.Discard)
			if err == nil || err.Error() != tc.want {
				t.Errorf("Run(%q) = %v, want %q", tc.args, err, tc.want)
			}
		})
	}
}

// Guest root controls every non-interactive guest command's output.
func TestGuestCommandsFilterOutput(t *testing.T) {
	bin := mockPath(t)
	put(t, filepath.Join(bin, "incus"), `#!/bin/sh
case "$*" in
    'exec -T '*) printf '\033[2K'; printf '\033[2K' >&2 ;;
esac
case "$*" in
    *'-- test -x /usr/local/bin/devvm-guest') exit 1 ;;
    *'-- mkdir -m 0700 -- '*|'file push '*|*'/devvm-guest doctor'|*'-- rm -rf -- '*) exit 0 ;;
    *) exit 1 ;;
esac
`, 0o700)
	var out bytes.Buffer
	c := commands{host: installedHost, name: doctorVM, stdout: &out, stderr: &out}
	if err := c.guestStage(t.Context(), io.Discard, maxDoctorOutput, "doctor"); err != nil {
		t.Fatalf("guestStage() = %v", err)
	}
	dir := t.TempDir()
	host := filepath.Join(dir, "file")
	put(t, host, "x", 0o600)
	if err := c.push(t.Context(), host, "/tmp/new"); err == nil {
		t.Error("push() succeeded after a failed guest precheck")
	}
	if err := c.pull(t.Context(), filepath.Join(dir, "new"), "/tmp/file", false); err == nil {
		t.Error("pull() succeeded after a failed guest precheck")
	}
	// stderr of probe, mkdir, helper and cleanup; both streams of the cp prechecks
	if got := strings.Count(out.String(), `\x1b[2K`); strings.Contains(out.String(), "\x1b") || got != 8 {
		t.Errorf("output = %q, want 8 escaped sequences and no raw escape", &out)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// A host stream that fails must not hide a created helper directory.
func TestGuestHelperBrokenStderr(t *testing.T) {
	bin := mockPath(t)
	log := filepath.Join(t.TempDir(), "calls")
	t.Setenv("TEST_LOG", log)
	put(t, filepath.Join(bin, "incus"), `#!/bin/sh
echo "$*" >> "$TEST_LOG"
case "$1" in exec) echo guest diagnostic >&2 ;; esac
case "$*" in
    *'-- test -x /usr/local/bin/devvm-guest') exit 1 ;;
    *'-- mkdir -m 0700 -- '*|'file push '*|*'/devvm-guest doctor'|*'-- rm -rf -- '*) exit 0 ;;
    *) exit 99 ;;
esac
`, 0o700)
	c := commands{host: installedHost, name: doctorVM, stdout: brokenWriter{}, stderr: brokenWriter{}}
	if err := c.guestStage(t.Context(), io.Discard, maxDoctorOutput, "doctor"); err != nil {
		t.Fatalf("guestStage() = %v", err)
	}
	calls, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(calls), "-- rm -rf -- /usr/local/lib/devvm-helper-") {
		t.Errorf("helper directory not removed (%v):\n%s", err, calls)
	}
}

func TestGuestHelperFailures(t *testing.T) {
	bin := mockPath(t)
	put(t, filepath.Join(bin, "incus"), `#!/bin/sh
case "$*" in
    *'-- test -x /usr/local/bin/devvm-guest') exit 1 ;;
    *'-- mkdir -m 0700 -- '*) exit "$TEST_MKDIR" ;;
    'file push '*) exit 0 ;;
    *'/devvm-guest doctor') exit 19 ;;
    *'-- rm -rf -- '*) exit 20 ;;
    *) exit 99 ;;
esac
`, 0o700)
	for _, tc := range []struct {
		name, mkdir, want string
		exit              int
	}{
		{"create", "18", "create private guest helper directory: exit status 18", 18},
		{"run and cleanup", "0", "exit status 19\nremove temporary guest helper: exit status 20", 19},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_MKDIR", tc.mkdir)
			c := commands{host: installedHost, name: doctorVM}
			err := c.guestStage(t.Context(), io.Discard, maxDoctorOutput, "doctor")
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != tc.exit || err.Error() != tc.want {
				t.Errorf("guestStage() = %v, want %q with status %d", err, tc.want, tc.exit)
			}
		})
	}
}

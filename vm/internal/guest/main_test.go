package guest

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/kurtb/safeclaude/vm/internal/guestdoctor"
)

// childError runs script with sh and returns the resulting *exec.ExitError.
func childError(t *testing.T, script string) error {
	t.Helper()
	err := exec.CommandContext(t.Context(), "/bin/sh", "-c", script).Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("sh -c %q returned %v; want an exit error", script, err)
	}
	return err
}

func TestExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name        string
		err         error
		interrupted bool
		want        int
		wantErrOut  string
	}{
		{name: "success"},
		{name: "usage", err: usageError("usage: x"), want: 2, wantErrOut: "usage: x\n"},
		{name: "wrapped usage", err: fmt.Errorf("personal: %w", usageError("usage: x")), want: 2, wantErrOut: "personal: usage: x\n"},
		{name: "plain failure", err: errors.New("HOME is unset"), want: 1, wantErrOut: "HOME is unset\n"},
		{name: "child status", err: commandError("apt-get", childError(t, "exit 42")), want: 42, wantErrOut: "apt-get: exit status 42\n"},
		{name: "child killed by signal", err: commandError("curl", childError(t, "kill -TERM $$")), want: 128 + int(syscall.SIGTERM), wantErrOut: "curl: signal: terminated\n"},
		{name: "doctor already reported", err: guestdoctor.ErrChecksFailed, want: 1},
		{name: "wrapped doctor failure", err: fmt.Errorf("doctor: %w", guestdoctor.ErrChecksFailed), want: 1},
		{name: "interrupted", err: errors.New("curl: signal: interrupt"), interrupted: true, want: 130, wantErrOut: "curl: signal: interrupt\n"},
		{name: "interrupted without error", interrupted: true, want: 130},
		{name: "login interrupted", err: errLoginInterrupted, want: 130, wantErrOut: "guest login interrupted\n"},
		{name: "interrupt outranks usage", err: usageError("usage: x"), interrupted: true, want: 130, wantErrOut: "usage: x\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, stderr := sampleGuest(t)
			if got := g.exitStatus(tc.err, tc.interrupted); got != tc.want {
				t.Errorf("exitStatus(%v, %t) = %d; want %d", tc.err, tc.interrupted, got, tc.want)
			}
			if stderr.String() != tc.wantErrOut {
				t.Errorf("stderr = %q; want %q", stderr.String(), tc.wantErrOut)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q; want nothing", stdout.String())
			}
		})
	}
}

func TestCancelSignals(t *testing.T) {
	both := []os.Signal{os.Interrupt, syscall.SIGTERM}
	interrupt := []os.Signal{os.Interrupt}
	for _, tc := range []struct {
		command string
		want    []os.Signal
	}{
		{"install-claude", both},
		{"update-claude", both},
		{"setup", interrupt},
		{"tools", interrupt},
		{"cloud-tools", interrupt},
		{"personal", interrupt},
		// The token prompt handles its own signals so it can restore the terminal.
		{"gh-auth-setup", nil},
		{"editor-setup", nil},
		{"upgrade", nil},
		{"doctor", nil},
		{"--help", nil},
		{"", nil},
	} {
		t.Run(tc.command, func(t *testing.T) {
			if got := cancelSignals(tc.command); !slices.Equal(got, tc.want) {
				t.Errorf("cancelSignals(%q) = %v; want %v", tc.command, got, tc.want)
			}
		})
	}
}

func TestRunUsage(t *testing.T) {
	const usage = "usage: devvm-guest {setup |"
	for _, tc := range []struct {
		name                    string
		argv                    []string
		want                    int
		wantStdout, wantErrText string
	}{
		{name: "no arguments", argv: []string{guestBin}, want: 2, wantErrText: usage},
		{name: "empty argv", want: 2, wantErrText: usage},
		{name: "unknown subcommand", argv: []string{guestBin, "frobnicate"}, want: 2, wantErrText: usage},
		{name: "help", argv: []string{guestBin, "--help"}, wantStdout: usage},
		{name: "short help", argv: []string{guestBin, "-h"}, wantStdout: usage},
		{name: "editor without key", argv: []string{guestBin, "editor-setup"}, want: 2, wantErrText: "usage: devvm-guest editor-setup PUBLIC_KEY"},
		{name: "editor with extra argument", argv: []string{guestBin, "editor-setup", "a", "b"}, want: 2, wantErrText: "usage: devvm-guest editor-setup PUBLIC_KEY"},
		{name: "personal without group", argv: []string{guestBin, "personal"}, want: 2, wantErrText: "Usage: devvm-guest personal GROUP"},
		{name: "personal help", argv: []string{guestBin, "personal", "--help"}, wantStdout: "Usage: devvm-guest personal GROUP"},
		{name: "doctor without domain", argv: []string{guestBin, "doctor"}, want: 1, wantErrText: "at least one allowlisted domain"},
		{name: "doctor with a URL", argv: []string{guestBin, "doctor", "https://example.com"}, want: 1, wantErrText: "exact hostname"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, stderr := sampleGuest(t)
			if got := run(t.Context(), tc.argv, g); got != tc.want {
				t.Errorf("run(%q) = %d; want %d", tc.argv, got, tc.want)
			}
			if !strings.Contains(stdout.String(), tc.wantStdout) || (tc.wantStdout == "") != (stdout.Len() == 0) {
				t.Errorf("stdout = %q; want it to contain %q", stdout.String(), tc.wantStdout)
			}
			if !strings.Contains(stderr.String(), tc.wantErrText) || (tc.wantErrText == "") != (stderr.Len() == 0) {
				t.Errorf("stderr = %q; want it to contain %q", stderr.String(), tc.wantErrText)
			}
		})
	}
}

func TestRunAliases(t *testing.T) {
	// Each alias fails its own precondition for root, which names the subcommand it reached.
	for name, want := range map[string]string{
		"guest-setup.sh":       "run as root (in the VM): sudo devvm-guest setup",
		"guest-tools.sh":       "devvm-guest tools",
		"guest-cloud-tools.sh": "run this inside the VM as dev after guest setup",
		"guest-personal.sh":    "guest-personal: run inside the guest as dev",
		"gh-auth-setup":        "run gh-auth-setup as dev",
	} {
		t.Run(name, func(t *testing.T) {
			g, _, stderr := sampleGuest(t)
			g.euid = 0
			argv := []string{filepath.Join("/usr/local/bin", name)}
			switch name {
			case "guest-setup.sh":
				g.euid = 1000
			case "guest-personal.sh":
				argv = append(argv, "dotzsh")
			}
			if got := run(t.Context(), argv, g); got != 1 {
				t.Errorf("run(%q) = %d; want 1", argv, got)
			}
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr = %q; want it to contain %q", stderr.String(), want)
			}
		})
	}
}

func TestRunPassesAliasArguments(t *testing.T) {
	g, _, stderr := sampleGuest(t)
	stub(t, g, "sudo", "exit 1")
	if got := run(t.Context(), []string{"/opt/devvm/guest-tools.sh", "nosuch"}, g); got != 1 {
		t.Errorf("run = %d; want 1", got)
	}
	if want := "unknown group: nosuch (base | node | mise | agents | git)\n"; stderr.String() != want {
		t.Errorf("stderr = %q; want %q", stderr.String(), want)
	}
}

func TestRunChildStatus(t *testing.T) {
	for _, tc := range []struct {
		name, claude string
		want         int
	}{
		{"success", "exit 0", 0},
		{"exit status", "exit 37", 37},
		{"killed by signal", "kill -KILL $$", 128 + int(syscall.SIGKILL)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, stderr := sampleGuest(t)
			put(t, filepath.Join(g.home, ".local/bin/claude"), "#!/bin/sh\n"+tc.claude+"\n", 0755)
			if got := run(t.Context(), []string{guestBin, "update-claude"}, g); got != tc.want {
				t.Errorf("run = %d; want %d (stderr %q)", got, tc.want, stderr.String())
			}
			if (tc.want == 0) != (stderr.Len() == 0) {
				t.Errorf("stderr = %q", stderr.String())
			}
		})
	}
}

func TestRunReportsDoctorFailureOnce(t *testing.T) {
	g, stdout, stderr := sampleGuest(t)
	// CheckTools reads the process PATH: it runs inside dev's login.
	t.Setenv("PATH", t.TempDir())
	if got := run(t.Context(), []string{guestBin, "check-login-tools"}, g); got != 1 {
		t.Errorf("run = %d; want 1", got)
	}
	var want strings.Builder
	for _, tool := range []string{"git", "gh", "curl", "jq", "docker", "claude"} {
		want.WriteString("FAIL  missing guest tool: " + tool + "\n")
	}
	if stderr.String() != want.String() {
		t.Errorf("stderr = %q; want only %q", stderr.String(), want.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q; want nothing", stdout.String())
	}
}

func TestRunInterrupt(t *testing.T) {
	const blocked = "echo started\nexec sleep 30"
	for _, tc := range []struct {
		name   string
		signal syscall.Signal
		argv   []string
		stub   string
	}{
		{"interrupt during a clone", syscall.SIGINT, []string{"/opt/devvm/guest-personal.sh", "dotclaude"}, "git"},
		{"interrupt during the Claude download", syscall.SIGINT, []string{guestBin, "install-claude"}, "curl"},
		{"su forwards an interrupt as SIGTERM", syscall.SIGTERM, []string{guestBin, "install-claude"}, "curl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, stderr := sampleGuest(t)
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			stub(t, g, tc.stub, `case "$1" in check-ref-format) exit 0 ;; esac`+"\n"+blocked)
			// The child only starts once run has registered its signal handler.
			g.out = outputFunc(func(data []byte) (int, error) {
				if bytes.Contains(data, []byte("started")) {
					if err := syscall.Kill(os.Getpid(), tc.signal); err != nil {
						t.Error(err)
					}
				}
				return len(data), nil
			})
			if got := run(t.Context(), tc.argv, g); got != 130 {
				t.Errorf("run = %d; want 130 (stderr %q)", got, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.stub+": ") {
				t.Errorf("stderr = %q; want the interrupted command", stderr.String())
			}
			if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
				t.Errorf("temporary files remain: %v, %v", files, err)
			}
			if _, err := os.Stat(filepath.Join(g.home, "dev/dotclaude")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("interrupted clone left a checkout: %v", err)
			}
		})
	}
}

func TestEnvironment(t *testing.T) {
	g := &guest{env: []string{"A=1", "B=2", "EMPTY=", "A=shadowed", "malformed"}}
	for _, tc := range []struct{ key, want string }{
		{"A", "1"}, {"B", "2"}, {"EMPTY", ""}, {"MISSING", ""}, {"malformed", ""},
	} {
		if got := g.getenv(tc.key); got != tc.want {
			t.Errorf("getenv(%q) = %q; want %q", tc.key, got, tc.want)
		}
	}
	if got := envDefault(g, "EMPTY", "fallback"); got != "fallback" {
		t.Errorf("envDefault of an empty variable = %q; want the fallback", got)
	}
	if got := envDefault(g, "B", "fallback"); got != "2" {
		t.Errorf("envDefault = %q; want 2", got)
	}

	next := g.withEnv("A=3", "B", "C=4")
	if want := []string{"EMPTY=", "malformed", "A=3", "C=4"}; !slices.Equal(next.env, want) {
		t.Errorf("withEnv env = %q; want %q", next.env, want)
	}
	if want := []string{"A=1", "B=2", "EMPTY=", "A=shadowed", "malformed"}; !slices.Equal(g.env, want) {
		t.Errorf("withEnv changed the receiver: %q", g.env)
	}
}

func TestLookup(t *testing.T) {
	g, _, _ := sampleGuest(t)
	bin := filepath.Join(g.home, "bin")
	other := filepath.Join(g.home, "other")
	stub(t, g, "tool", "exit 0")
	put(t, filepath.Join(bin, "data"), "not a program", 0644)
	put(t, filepath.Join(other, "tool"), "#!/bin/sh\n", 0755)
	put(t, filepath.Join(other, "only-here"), "#!/bin/sh\n", 0755)
	if err := os.Mkdir(filepath.Join(bin, "dir"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(other)
	g = g.withEnv("PATH=.:" + "relative:" + bin + ":" + other)
	for _, tc := range []struct{ name, want string }{
		{"tool", filepath.Join(bin, "tool")},
		{"only-here", filepath.Join(other, "only-here")},
		{"data", ""},
		{"dir", ""},
		{"absent", ""},
		{filepath.Join(other, "tool"), filepath.Join(other, "tool")},
		{"./tool", "./tool"},
		{filepath.Join(bin, "data"), ""},
		{filepath.Join(bin, "absent"), ""},
	} {
		if got := g.lookup(tc.name); got != tc.want {
			t.Errorf("lookup(%q) = %q; want %q", tc.name, got, tc.want)
		}
	}
	// A relative PATH entry must never select a program from the working directory.
	if got := g.withEnv("PATH=.").lookup("only-here"); got != "" {
		t.Errorf("lookup used a relative PATH entry: %q", got)
	}
}

func TestCommandHelpers(t *testing.T) {
	g, stdout, stderr := sampleGuest(t)
	stub(t, g, "tool", `
case "$1" in
  lines) printf 'one\ntwo\n\n\n' ;;
  noisy) echo out; echo err >&2; exit 3 ;;
  env) printf '%s' "$GREETING" ;;
esac`)

	if got, err := g.output(t.Context(), "tool", "lines"); err != nil || got != "one\ntwo" {
		t.Errorf("output = %q, %v; want trailing newlines trimmed", got, err)
	}
	if got, err := g.withEnv("GREETING=hello").output(t.Context(), "tool", "env"); err != nil || got != "hello" {
		t.Errorf("output with environment = %q, %v", got, err)
	}
	if stdout.Len() != 0 {
		t.Errorf("output leaked to stdout: %q", stdout.String())
	}

	var exit *exec.ExitError
	if _, err := g.output(t.Context(), "tool", "noisy"); !errors.As(err, &exit) || exit.ExitCode() != 3 || !strings.HasPrefix(err.Error(), "tool: ") {
		t.Errorf("output error = %v; want tool: exit status 3", err)
	}
	stderr.Reset()

	if g.quiet(t.Context(), "tool", "noisy") {
		t.Error("quiet reported success for a failing command")
	}
	if !g.quiet(t.Context(), "tool", "lines") {
		t.Error("quiet reported failure for a successful command")
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Errorf("quiet printed: stdout %q, stderr %q", stdout.String(), stderr.String())
	}

	if err := g.run(t.Context(), "tool", "noisy"); !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Errorf("run error = %v; want exit status 3", err)
	}
	if stdout.String() != "out\n" || stderr.String() != "err\n" {
		t.Errorf("run streams: stdout %q, stderr %q", stdout.String(), stderr.String())
	}

	for name, call := range map[string]func() error{
		"run":    func() error { return g.run(t.Context(), "absent") },
		"output": func() error { _, err := g.output(t.Context(), "absent"); return err },
		"runIn":  func() error { return g.runIn(t.Context(), g.home, "absent") },
	} {
		if err := call(); !errors.Is(err, exec.ErrNotFound) || !strings.Contains(err.Error(), "absent") {
			t.Errorf("%s of a missing command = %v; want exec.ErrNotFound naming it", name, err)
		}
	}
	if g.quiet(t.Context(), "absent") {
		t.Error("quiet reported success for a missing command")
	}
}

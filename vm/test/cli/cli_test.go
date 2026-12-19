//go:build linux

// Package cli tests devvm through its process boundary, without a live Incus server.
package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

var installed = flag.Bool("installed", false, "test the installed release instead of building from source")

const (
	project  = "Mixed Case! 42"
	instance = "devvm-mixed-case-42-85ae729f"
)

type cli struct {
	host, guest, adapter, bin string
	dir                       string
	failList                  bool
}

func TestCLI(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	c := cli{host: "/usr/local/bin/devvm", guest: "/usr/local/lib/devvm/devvm-guest", adapter: "/usr/local/lib/devvm/devvm.sh", bin: t.TempDir()}
	if !*installed {
		dir := t.TempDir()
		build := exec.Command("go", "build", "-o", dir+"/", "./cmd/devvm", "./cmd/devvm-guest")
		build.Dir = root
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build: %v: %s", err, out)
		}
		if err := os.Symlink(root+"/lib", dir+"/lib"); err != nil {
			t.Fatal(err)
		}
		c.host, c.guest, c.adapter = dir+"/devvm", dir+"/devvm-guest", root+"/devvm.sh"
	}
	fixture := c.bin + "/fixture"
	if out, err := exec.Command("go", "build", "-cover=false", "-o", fixture, "./testdata/fixture.go").CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v: %s", err, out)
	}
	for name, target := range map[string]string{"incus": fixture, "sudo": fixture, "curl": fixture, "git": "/usr/bin/git", "bash": "/bin/bash"} {
		if err := os.Symlink(target, c.bin+"/"+name); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("dispatch", c.dispatch)
	t.Run("list", c.list)
	t.Run("identity", c.identity)
	t.Run("origin", c.origin)
	t.Run("relative Git", c.relativeGit)
	t.Run("interrupt", c.interrupt)
	t.Run("bare shell", c.bareShell)
	t.Run("guest interrupt", c.guestInterrupt)
}

type result struct {
	out, stderr string
	calls       [][]string
}

func (c cli) run(t *testing.T, status int, path string, args ...string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = c.dir
	if cmd.Dir == "" {
		cmd.Dir = t.TempDir()
	}
	cmd.Env = []string{"PATH=" + c.bin, "HOME=" + cmd.Dir, "GODEBUG=execerrdot=1", "GIT_CONFIG_NOSYSTEM=1"}
	if c.failList {
		cmd.Env = append(cmd.Env, "FAIL_LIST=1")
	}
	cmd.Stdin = strings.NewReader("input\n")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != status {
		t.Fatalf("%s %q: want exit %d, got %v: %s%s", path, args, status, err, out.String(), stderr.String())
	}
	r := result{out: out.String(), stderr: stderr.String()}
	data, err := os.ReadFile(cmd.Dir + "/trace")
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for line := range bytes.Lines(data) {
		var call []string
		if err := json.Unmarshal(line, &call); err != nil {
			t.Fatal(err)
		}
		r.calls = append(r.calls, call)
	}
	return r
}

func (r result) onlyCall(t *testing.T, want ...string) {
	t.Helper()
	if len(r.calls) != 1 || !slices.Equal(r.calls[0], want) {
		t.Fatalf("Incus calls %q, want only %q", r.calls, want)
	}
}

func (c cli) dispatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		path        string
		args        []string
		status      int
		out, stderr string
	}{
		{"help", c.host, []string{"--help"}, 0, "stats ", ""},
		{"source", "/bin/bash", []string{"-ec", `source "$1"; declare -F devvm; echo shell-still-running`, "_", c.adapter}, 0, "devvm\nshell-still-running\n", ""},
		{"named stats", c.host, []string{"stats", "--name", "repo"}, 2, "", "usage: devvm stats\n"},
		{"extra stats", c.host, []string{"stats", "unexpected"}, 2, "", "usage: devvm stats\n"},
		{"named clean", c.host, []string{"clean", "--name", "project"}, 2, "", ""},
		{"partial yes", c.host, []string{"clean", "--ye"}, 2, "", ""},
		{"duplicate yes", c.host, []string{"clean", "--yes", "--yes"}, 2, "", ""},
		{"duplicate name", c.host, []string{"--name", "first", "shell", "--name", "second"}, 2, "", ""},
		{"invalid label", c.host, []string{"restore", "-latest"}, 2, "", ""},
		{"copy direction", c.host, []string{"cp", "/host", "/guest"}, 1, "", "usage: devvm cp push"},
		{"guest help", c.guest, []string{"--help"}, 0, "doctor [DOMAIN ...]", ""},
		{"guest doctor", c.guest, []string{"doctor"}, 1, "", "guest doctor requires at least one allowlisted domain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := c.run(t, tc.status, tc.path, tc.args...)
			if len(r.calls) != 0 || !strings.Contains(r.out, tc.out) || !strings.Contains(r.stderr, tc.stderr) {
				t.Fatalf("unexpected result: %+v", r)
			}
		})
	}
}

func (c cli) list(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		out, stderr string
	}{
		{"success", 0, "NAME STATUS\ndevvm-test-abcd1234 RUNNING\n", ""},
		{"failure", 42, "", "could not reach Incus\n"},
		{"missing", 1, "", "incus not installed\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := c
			if tc.status == 1 {
				local.bin = t.TempDir()
				if err := os.Symlink("/bin/bash", local.bin+"/bash"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.status == 42 {
				local.failList = true
			}
			r := local.run(t, tc.status, c.host, "list", "--name", "test")
			if r.out != tc.out || r.stderr != tc.stderr {
				t.Fatalf("stdout %q, stderr %q", r.out, r.stderr)
			}
			if tc.status != 1 {
				r.onlyCall(t, "list", "devvm-", "type=virtual-machine", "-c", "ns", "--format", "compact")
			}
		})
	}
}

func (c cli) identity(t *testing.T) {
	c.dir = t.TempDir() + "/Example Repo"
	if err := os.Mkdir(c.dir, 0700); err != nil {
		t.Fatal(err)
	}
	digest := sha1.Sum([]byte(c.dir))
	c.run(t, 42, c.host, "stop").onlyCall(t, "stop", fmt.Sprintf("devvm-example-repo-%x", digest[:4]))
	c.dir = ""
	args := []string{"stop", "--name", project}
	c.run(t, 42, c.host, args...).onlyCall(t, "stop", instance)
	if *installed {
		c.run(t, 42, c.adapter, args...).onlyCall(t, "stop", instance)
		shell := []string{"-c", `source "$1" || exit; shift; devvm "$@"; rc=$?; echo returned; exit "$rc"`, "_", c.adapter}
		r := c.run(t, 42, "/bin/bash", append(shell, args...)...)
		r.onlyCall(t, "stop", instance)
		if r.out != "returned\n" {
			t.Fatalf("sourced shell did not resume: %q", r.out)
		}
	}
	alias := t.TempDir() + "/alias"
	if err := os.Symlink(c.host, alias); err != nil {
		t.Fatal(err)
	}
	c.run(t, 1, alias, "stats").onlyCall(t, "project", "get-current", "local:")
}

func (c cli) relativeGit(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(c.bin+"/git", dir+"/git"); err != nil {
		t.Fatal(err)
	}
	c.dir = dir
	c.bin = ".:" + c.bin
	r := c.run(t, 126, c.host, "up")
	if !strings.Contains(r.stderr, "use an absolute Git directory in PATH") || len(r.calls) != 0 {
		t.Fatalf("unexpected result: %+v", r)
	}
}

func (c cli) interrupt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.host, "cp", "pull", "/source", "destination")
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + c.bin}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case <-deadline:
			cancel()
			t.Fatalf("staging file never received data: %v", <-done)
		case err := <-done:
			t.Fatalf("copy exited before interrupt: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
		files, err := filepath.Glob(cmd.Dir + "/.devvm-pull.*/file")
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 1 {
			if info, err := os.Stat(files[0]); err == nil && info.Size() > 0 {
				break
			}
		}
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := <-done; cmd.ProcessState.ExitCode() != 130 {
		t.Fatalf("want exit 130, got %v", err)
	}
	entries, err := os.ReadDir(cmd.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "trace" {
		t.Fatalf("copy left files: %v", entries)
	}
}

func (c cli) origin(t *testing.T) {
	// Without an installation, stop before network preparation. Installed runs
	// additionally check the sanitized URL at the guest clone boundary.
	if !*installed {
		dir := t.TempDir()
		if err := os.Symlink(c.bin+"/git", dir+"/git"); err != nil {
			t.Fatal(err)
		}
		c.bin = dir
	}
	for _, tc := range []struct {
		origin, want  string
		warn, invalid bool
	}{
		{"https://alice:dummy-secret@example.invalid/acme/app.git", "https://example.invalid/acme/app.git", true, false},
		{"https://dummy-secret@example.invalid/acme/app.git", "https://example.invalid/acme/app.git", true, false},
		{"HTTP://alice:dummy-secret@example.invalid/app.git", "HTTP://example.invalid/app.git", true, false},
		{"https://alice:dummy@secret@example.invalid:8443/app.git", "https://example.invalid:8443/app.git", true, false},
		{"https://alice:dummy-secret@example.invalid", "https://example.invalid", true, false},
		{"https://alice:dummy-secret@example.invalid?x=1", "https://example.invalid?x=1", true, true},
		{"ssh://alice:dummy-secret@example.invalid/app.git", "ssh://example.invalid/app.git", true, false},
		{"ssh://git@example.invalid/acme/app.git", "ssh://git@example.invalid/acme/app.git", false, false},
		{"https://alice:dummy-secret@example.invalid?q=@other.invalid/app.git", "https://example.invalid?q=@other.invalid/app.git", true, false},
		{"https://example.invalid/acme/app.git", "https://example.invalid/acme/app.git", false, false},
		{"https://example.invalid/acme/app@v1.git", "https://example.invalid/acme/app@v1.git", false, true},
		{"git@example.invalid:acme/app.git", "git@example.invalid:acme/app.git", false, false},
		{"", "", false, false},
	} {
		t.Run("origin="+tc.origin, func(t *testing.T) {
			local := c
			local.dir = t.TempDir()
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("/usr/bin/git", args...)
				cmd.Dir = local.dir
				cmd.Env = []string{"HOME=" + local.dir, "GIT_CONFIG_NOSYSTEM=1"}
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %q: %v: %s", args, err, out)
				}
			}
			git("init", "-q")
			if tc.origin != "" {
				git("remote", "add", "origin", tc.origin)
			}
			status := 0
			if !*installed || tc.invalid {
				status = 1
			}
			r := local.run(t, status, c.host, "up", "--name", project)
			all := r.out + r.stderr + fmt.Sprint(r.calls)
			if strings.Contains(all, "dummy") || strings.Contains(all, "secret") || strings.Contains(r.stderr, "removed credentials from the origin URL") != tc.warn {
				t.Fatalf("unexpected credential handling: stdout %q, stderr %q", r.out, r.stderr)
			}
			if !*installed {
				if !strings.Contains(r.stderr, "incus not installed") {
					t.Fatal(r.stderr)
				}
				return
			}
			var clones []string
			for _, call := range r.calls {
				if i := slices.Index(call, "clone"); i >= 0 {
					if i == 0 || len(call) != i+4 || call[i-1] != "git" || call[i+1] != "--" {
						t.Fatalf("unexpected clone arguments: %q", call)
					}
					clones = append(clones, call[i+2])
				}
			}
			switch {
			case tc.want == "":
				if !strings.Contains(r.out, "starting empty workspace") || r.stderr != "" {
					t.Fatalf("missing origin: %s%s", r.out, r.stderr)
				}
			case tc.invalid:
				if !strings.Contains(r.stderr, "refusing odd repo dir name derived from origin: '"+filepath.Base(strings.TrimSuffix(tc.want, ".git"))+"'") {
					t.Fatal(r.stderr)
				}
			case !strings.HasPrefix(tc.want, "https://"):
				if !strings.Contains(r.stderr, "origin '"+tc.want+"' is not https://") {
					t.Fatal(r.stderr)
				}
			default:
				if !slices.Equal(clones, []string{tc.want}) {
					t.Fatalf("clones %q, want %q", clones, tc.want)
				}
				return
			}
			if len(clones) != 0 {
				t.Fatalf("unexpected clones: %q", clones)
			}
		})
	}
}

func (c cli) bareShell(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.host, "shell", "--name", "bare")
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + c.bin, "HOME=" + cmd.Dir}
	cmd.Stdin = strings.NewReader("terminal input")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 17 || string(out) != fmt.Sprintf("%d\nterminal input", cmd.Process.Pid) {
		t.Fatalf("expected shell exec with original PID, stdin and exit 17; got %q, %v", out, err)
	}
}

func (c cli) guestInterrupt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("guest install and update require an unprivileged caller")
	}
	// Before the login helper port the guest rejects both internal commands.
	_, err := os.Stat("../../internal/devlogin")
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, action := range []string{"install-claude", "update-claude"} {
		if os.IsNotExist(err) {
			r := c.run(t, 2, c.guest, action)
			if !strings.HasPrefix(r.stderr, "usage: devvm-guest") {
				t.Fatal(r.stderr)
			}
			continue
		}
		for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
			t.Run(action+"/"+sig.String(), func(t *testing.T) {
				c.interruptHelper(t, action, sig)
			})
		}
	}
}

func (c cli) interruptHelper(t *testing.T, action string, sig syscall.Signal) {
	home := t.TempDir()
	if action == "update-claude" {
		dir := home + "/.local/bin"
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(c.bin+"/fixture", dir+"/claude"); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.guest, action)
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + c.bin, "HOME=" + home, "TMPDIR=" + home}
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "ready\n" {
		cancel()
		t.Fatalf("waiting for helper: %q, %v; exit: %v", line, err, cmd.Wait())
	}
	if err := cmd.Process.Signal(sig); err != nil {
		cancel()
		t.Fatalf("signal: %v; exit: %v", err, cmd.Wait())
	}
	if err := cmd.Wait(); cmd.ProcessState.ExitCode() != 130 {
		t.Fatalf("want exit 130, got %v", err)
	}
	if files, err := filepath.Glob(home + "/devvm-claude-*"); err != nil || len(files) != 0 {
		t.Fatalf("installer residue: %q, %v", files, err)
	}
}

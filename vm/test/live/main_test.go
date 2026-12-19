package main

import (
	"context"
	"crypto/sha1"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const target = "devvm-test-12345678"

func stub(t *testing.T, bin, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, bin), []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestInvalidTargets(t *testing.T) {
	log := filepath.Join(t.TempDir(), "called")
	t.Setenv("LOG", log)
	for _, bin := range []string{"incus", "devvm"} {
		stub(t, bin, `touch "$LOG"; exit 1`)
	}
	for name, args := range map[string][]string{
		"empty": nil, "missing": {"tools"}, "unknown": {"other", target}, "extra": {"editor", target, target},
		"remote": {"tools", "remote:" + target}, "option": {"tools", "--all"}, "unrelated": {"tools", "ubuntu"},
		"wrong directory": {"editor", target}, "same guest": {"isolation", target, target}, "invalid peer": {"isolation", target, "-"},
	} {
		t.Run(name, func(t *testing.T) {
			if run(t.Context(), args) == nil {
				t.Fatal("accepted invalid command")
			}
			if _, err := os.Stat(log); !os.IsNotExist(err) {
				t.Fatal("invoked external command")
			}
		})
	}
}

func TestTools(t *testing.T) {
	for _, major := range []string{"22", "24"} {
		t.Run(major, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("DIR", dir)
			t.Setenv("ORIGINAL", "v"+major+".1.2")
			stub(t, "incus", `
test "$1 $2 $3 $4 $5 $6 $7 $8 $9" = 'exec devvm-test-12345678 -T -- su - dev -s /bin/bash'
case "${11}" in
  *'test "$(id -un)" = dev'*'test "$HOME" = /home/dev'*'test "$(command -v claude)" = "$HOME/.local/bin/claude"'*'test -O "$HOME/.local/bin/claude"'*) echo login >> "$DIR/log";;
  *" check-login-tools") echo tools >> "$DIR/log";;
  *" install-claude") echo repeat >> "$DIR/log"; echo 'already installed';;
  mkdir*) echo "$ORIGINAL" > "$DIR/version";;
  DEVVM_KEEP_BYPASS_PROMPT=1*) echo install >> "$DIR/log";;
  *yolo-cursor*) echo check >> "$DIR/log";;
  "node --version") cat "$DIR/version";;
  NODE_VERSION=*) echo "v${11#NODE_VERSION=}" | cut -d' ' -f1 > "$DIR/major"; echo "$(cat "$DIR/major").0.1" > "$DIR/version";;
  "fnm exec --using $ORIGINAL node --version") echo "$ORIGINAL";;
  *) exit 10;;
esac`)
			if err := run(t.Context(), []string{"tools", target}); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(dir, "log"))
			if err != nil || string(got) != "login\ntools\nrepeat\ninstall\ncheck\ninstall\ncheck\n" {
				t.Fatalf("passes: %q, %v", got, err)
			}
		})
	}
}

func TestLoginTools(t *testing.T) {
	t.Setenv("DEVVM_TEST_GUEST_TOOLS", "0")
	const unsupported = `echo 'usage: devvm-guest {setup | tools}' >&2; exit 2`
	for _, tc := range []struct {
		name, check, install string
		ok                   bool
	}{
		{"legacy", unsupported, unsupported, true},
		{"missing check", unsupported, "echo 'already installed'", false},
		{"missing install", "true", unsupported, false},
		{"check failed", "exit 1", "echo 'already installed'", false},
		{"unexpected command failure", "exit 2", unsupported, false},
		{"install failed", "true", "echo 'already installed'; exit 1", false},
		{"reinstalled", "true", "echo installed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev := func(script string) *exec.Cmd {
				switch script {
				case "/usr/local/bin/devvm-guest check-login-tools":
					script = tc.check
				case "/usr/local/bin/devvm-guest install-claude":
					script = tc.install
				default:
					script = "true"
				}
				return command(t.Context(), "sh", "-c", script)
			}
			if err := loginTools(dev); (err == nil) != tc.ok {
				t.Fatalf("loginTools: %v", err)
			}
			t.Setenv("DEVVM_TEST_GUEST_TOOLS", "1")
			if err := loginTools(dev); err == nil {
				t.Fatal("integration accepted missing or broken login helpers")
			}
		})
	}
}

func TestEditorInterrupt(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("TMPDIR", dir)
	digest := sha1.Sum([]byte(dir))
	vm := fmt.Sprintf("devvm-test-%x", digest[:4])
	t.Setenv("VM", vm)
	stub(t, "incus", `
case "$5" in
 mv) if [ "$8" = /usr/local/bin/devvm-guest ]; then touch moved; else mv moved restored; fi;;
 *) exit 1;;
esac`)
	stub(t, "devvm", `
if test -f moved; then
 touch busy
 exec sleep 30
fi
echo "Host $VM"
echo "    User dev"`)
	interrupt(t, "editor", vm)
	if _, err := os.Stat("restored"); err != nil {
		t.Fatal(err)
	}
	if dirs, err := filepath.Glob("devvm-editor-*"); err != nil || len(dirs) > 0 {
		t.Fatalf("scratch directories: %v, %v", dirs, err)
	}
}

func TestGuestInterrupt(t *testing.T) {
	for _, mode := range []string{"tools", "isolation"} {
		t.Run(mode, func(t *testing.T) {
			t.Chdir(t.TempDir())
			stub(t, "incus", `
if [ "$1" = config ]; then echo "dvmp-${4##*-}"; exit; fi
case "$5" in
 curl) exit 0;;
 ip) echo '[{"prefsrc":"10.0.0.1"}]';;
 python3|su) echo $$ > pid; touch busy; exec sleep 30;;
 *) exit 1;;
esac`)
			if mode == "tools" {
				interrupt(t, mode, target)
			} else {
				interrupt(t, mode, target, "devvm-peer-87654321")
			}
			data, err := os.ReadFile("pid")
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			if err = syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("guest command not reaped: %v", err)
			}
		})
	}
}

func interrupt(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestLiveProcess$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "LIVE_TEST_PROCESS=1")
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat("busy"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never reached busy command")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 130 {
		t.Fatalf("interrupt: %v", err)
	}
}

func TestLiveProcess(t *testing.T) {
	if os.Getenv("LIVE_TEST_PROCESS") == "1" {
		os.Args = append([]string{"live"}, flag.Args()...)
		main()
	}
}

func TestCopyFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOG", filepath.Join(dir, "log"))
	stub(t, "incus", `case "$5" in
 su) echo /tmp/devvm-editor.1234abcd;;
 rm) echo "$*" > "$LOG";;
 *) exit 1;;
esac`)
	stub(t, "devvm", "exit 17")
	err := guest(target).copyFiles(context.Background(), dir)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 17 {
		t.Fatalf("copy: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "log"))
	if err != nil || !strings.HasSuffix(string(got), "rm -rf -- /tmp/devvm-editor.1234abcd\n") {
		t.Fatalf("cleanup: %q, %v", got, err)
	}
}

func TestIsolationRefusesFailure(t *testing.T) {
	for _, failure := range []string{"duplicate bridge", "missing address", "invalid port", "guest connected"} {
		t.Run(failure, func(t *testing.T) {
			t.Setenv("FAILURE", failure)
			stub(t, "incus", `
case "$1" in
 config)
   if [ "$FAILURE" = "duplicate bridge" ]; then echo dvmp-12345678; else echo "dvmp-${4##*-}"; fi;;
 exec)
   case "$5" in
     curl) exit 0;;
     ip) if [ "$FAILURE" = "missing address" ]; then echo '[]'; else echo '[{"prefsrc":"10.0.0.1"}]'; fi;;
     python3)
       if [ "$6" = "-uc" ]; then
         if [ "$FAILURE" = "invalid port" ]; then echo 0; else echo 12345; fi
         exec sleep 20
       fi
       exit 19;;
   esac;;
esac`)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := run(ctx, []string{"isolation", target, "devvm-peer-87654321"})
			if err == nil || ctx.Err() != nil {
				t.Fatalf("expected prompt failure, got %v", err)
			}
			if failure == "guest connected" && !strings.Contains(err.Error(), "exit status 19") {
				t.Fatalf("probe failure lost: %v", err)
			}
		})
	}
}

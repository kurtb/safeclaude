package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kurtb/safeclaude/vm/internal/incus"
)

const testVM = "devvm-lifecycle-0123abcd"

func TestImageSignalExitCode(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			parent, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			ctx, stop := operationContext(parent, "image build")
			defer stop()
			if err := syscall.Kill(os.Getpid(), sig); err != nil {
				t.Fatal(err)
			}
			<-ctx.Done()
			var err interface{ ExitCode() int }
			if got := context.Cause(ctx); !errors.As(got, &err) || err.ExitCode() != 128+int(sig) {
				t.Fatalf("cancel cause = %v, want exit %d", got, 128+int(sig))
			}
		})
	}
}

func stubIncus(t *testing.T, script string) (string, func() string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "incus")
	log := filepath.Join(dir, "calls")
	writeFile(t, path, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$INCUS_TEST_LOG\"\n"+script, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("INCUS_TEST_LOG", log)
	return path, func() string {
		t.Helper()
		out, err := os.ReadFile(log)
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
}

func writeFile(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

func TestRunLifecycle(t *testing.T) {
	for _, tt := range []struct {
		name, verb, script   string
		args                 []string
		calls, stdout, error string
		exit                 int
	}{
		{
			name: "stop exit status", verb: "stop",
			script: "echo stopped; exit 17",
			calls:  "stop " + testVM + "\n", stdout: "stopped\n", exit: 17,
		},
		{
			name: "snapshot with label", verb: "snapshot", args: []string{"day-1.v2"},
			script: `test -z "$(cat)"`,
			calls:  "snapshot create " + testVM + " day-1.v2\n",
		},
		{
			name: "snapshot without label", verb: "snapshot",
			error: "missing or invalid snapshot label",
		},
		{
			name: "shell keeps input after probing for dev", verb: "shell",
			script: `if [ "$4" = id ]; then test -z "$(cat)"; else cat; fi`,
			calls:  "exec " + testVM + " -- id -u dev\nexec " + testVM + " -- su - dev\n",
			stdout: "caller stdin",
		},
		{
			name: "remove VM and owned bridge", verb: "rm",
			script: "if [ \"$2\" = get ]; then echo " + testVM + "; fi",
			calls: "info " + testVM + "\ndelete -f " + testVM + "\n" +
				"network show dvmp-0123abcd\nnetwork get dvmp-0123abcd user.devvm.owner\nnetwork delete dvmp-0123abcd\n",
		},
		{
			name: "remove leaves unrelated bridge", verb: "rm",
			script: "if [ \"$2\" = get ]; then echo other-project; fi",
			calls: "info " + testVM + "\ndelete -f " + testVM + "\n" +
				"network show dvmp-0123abcd\nnetwork get dvmp-0123abcd user.devvm.owner\n",
			error: "leaving bridge dvmp-0123abcd owned by another project",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, log := stubIncus(t, tt.script)
			var stdout, stderr bytes.Buffer
			args := append([]string{tt.verb, testVM, "", t.TempDir()}, tt.args...)
			err := Run(t.Context(), args, strings.NewReader("caller stdin"), &stdout, &stderr)
			switch {
			case tt.exit != 0:
				var sub *exec.ExitError
				if !errors.As(err, &sub) || sub.ExitCode() != tt.exit {
					t.Fatalf("error = %v, want exit %d", err, tt.exit)
				}
			case tt.error != "":
				if err == nil || !strings.Contains(err.Error(), tt.error) {
					t.Fatalf("error = %v, want %q", err, tt.error)
				}
			case err != nil:
				t.Fatalf("Run: %v (%s)", err, &stderr)
			}
			if got := log(); got != tt.calls {
				t.Errorf("Incus calls:\n%s\nwant:\n%s", got, tt.calls)
			}
			if got := stdout.String(); got != tt.stdout {
				t.Errorf("stdout = %q, want %q", got, tt.stdout)
			}
		})
	}
}

func TestClonePassesOnlySanitizedOrigin(t *testing.T) {
	path, log := stubIncus(t, `
case "$*" in
  *'-- id -u dev') echo 501 ;;
  *'-- id -g dev') echo 502 ;;
  *'-- test -d '*) exit 1 ;;
  'exec '*" --user 501 --group 502 "*) exit 0 ;;
  *) exit 2 ;;
esac`)
	d := driver{ctx: t.Context(), cli: incus.New(path), name: testVM,
		repo: "https://user:example-password@host.test/org/project.git", stdout: io.Discard, stderr: io.Discard}
	if err := d.clone(); err != nil {
		t.Fatal(err)
	}
	prefix := "exec " + testVM + " --user 501 --group 502 --env HOME=/home/dev --cwd /home/dev"
	want := prefix + " -- mkdir -p /home/dev/workspace\n" +
		prefix + " --env GIT_TERMINAL_PROMPT=0 -- git clone -- https://host.test/org/project.git /home/dev/workspace/project\n"
	if calls := log(); !strings.Contains(calls, want) || strings.Contains(calls, "example-password") {
		t.Errorf("Incus calls = %q, want %q without userinfo", calls, want)
	}
}

func TestCloneSkipsGitWhenWorkspaceCreationFails(t *testing.T) {
	path, log := stubIncus(t, `
case "$*" in
  *'-- id -u dev') echo 501 ;;
  *'-- id -g dev') echo 502 ;;
  *) exit 1 ;;
esac`)
	var stderr bytes.Buffer
	d := driver{ctx: t.Context(), cli: incus.New(path), name: testVM,
		repo: "https://host.test/org/project", stdout: io.Discard, stderr: &stderr}
	if err := d.clone(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log(), "git clone") || !strings.Contains(stderr.String(), "clone skipped") {
		t.Fatalf("calls: %q; stderr: %q", log(), stderr.String())
	}
}

func TestWaitRestoredBoot(t *testing.T) {
	for _, tt := range []struct {
		name, script, failure string
	}{
		{"running", "echo running", ""},
		{"degraded", "echo degraded; exit 1", ""},
		{"not booted", "echo starting; exit 124", "state: starting"},
		{"no state", "exit 124", "state: unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path, log := stubIncus(t, tt.script)
			d := driver{ctx: t.Context(), cli: incus.New(path), name: testVM, stdout: io.Discard, stderr: io.Discard}
			err := d.waitRestoredBoot()
			if (tt.failure == "" && err != nil) ||
				(tt.failure != "" && (err == nil || !strings.Contains(err.Error(), tt.failure))) {
				t.Fatalf("waitRestoredBoot() = %v; want %q", err, tt.failure)
			}
			want := "exec " + testVM + " -T -- timeout 120 systemctl is-system-running --wait\n"
			if got := log(); got != want {
				t.Fatalf("Incus calls = %q; want %q", got, want)
			}
		})
	}
}

func TestGuestLifecycleUsesInstalledBinary(t *testing.T) {
	path, log := stubIncus(t, "exit 17")
	d := driver{ctx: t.Context(), cli: incus.New(path), name: testVM, stdout: io.Discard, stderr: io.Discard}
	for _, verb := range []string{"upgrade", "sanitize-image"} {
		var exit *exec.ExitError
		if err := d.runGuestLifecycle(verb); !errors.As(err, &exit) || exit.ExitCode() != 17 {
			t.Fatalf("%s error = %v; want exit 17", verb, err)
		}
	}
	want := "exec " + testVM + " -T -- /usr/local/bin/devvm-guest upgrade\n" +
		"exec " + testVM + " -T -- /usr/local/bin/devvm-guest sanitize-image\n"
	if got := log(); got != want {
		t.Fatalf("Incus calls = %q; want %q", got, want)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestBuilderCleansUpDuringCreation(t *testing.T) {
	const net = "dvmp-0123abcd"
	for _, step := range []string{"network", "init"} {
		t.Run(step, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("BUILDER_TEST_DIR", state)
			t.Setenv("BUILDER_TEST_CANCEL", step)
			path, log := stubIncus(t, `
wait_for_cancel() {
  if [ "$BUILDER_TEST_CANCEL" = "$1" ]; then
    echo creating
    for i in $(seq 1 200); do
      [ ! -f "$BUILDER_TEST_DIR/ack" ] || return 0
      sleep 0.01
    done
    return 3
  fi
}
set -e
case "$1 $2" in
  'network create') wait_for_cancel network; touch "$BUILDER_TEST_DIR/network" ;;
  'init '*) wait_for_cancel init; touch "$BUILDER_TEST_DIR/vm" ;;
  'delete -f') rm "$BUILDER_TEST_DIR/vm" ;;
  'network delete') rm "$BUILDER_TEST_DIR/network" ;;
  *) exit 2 ;;
esac`)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stdout := writerFunc(func(p []byte) (int, error) {
				cancel()
				return len(p), os.WriteFile(filepath.Join(state, "ack"), nil, 0o600)
			})
			d := driver{ctx: ctx, cli: incus.New(path), name: testVM, stdout: stdout, stderr: io.Discard}
			err := d.withBuilder(net, "no-resolv", "pool", func() error {
				t.Error("builder ran after cancellation")
				return nil
			})
			if !errors.Is(err, context.Canceled) || err.Error() != context.Canceled.Error() {
				t.Fatalf("build error = %v, want cancellation with no cleanup failures", err)
			}
			for _, resource := range []string{"vm", "network"} {
				if _, err := os.Stat(filepath.Join(state, resource)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s wasn't cleaned up: %v", resource, err)
				}
			}
			calls := log()
			switch step {
			case "network":
				if strings.Contains(calls, "init ") || !strings.Contains(calls, "network delete "+net) {
					t.Errorf("unexpected Incus calls: %s", calls)
				}
			case "init":
				if !strings.HasSuffix(calls, "delete -f "+testVM+"\nnetwork delete "+net+"\n") {
					t.Errorf("expected VM cleanup before network cleanup:\n%s", calls)
				}
			}
		})
	}
}

func TestCreateUsesCompatibleLocalPrivateBase(t *testing.T) {
	fingerprint := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, disk, remote, public string
		useBase                    bool
	}{
		{"default", "", "local", "false", true},
		{"minimum", "10240MiB", "local", "false", true},
		{"too small", "9GiB", "local", "false", false},
		{"SI units", "10GB", "local", "false", false},
		{"public image", "", "local", "true", false},
		{"different remote", "", "other", "false", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DEVVM_DISK", tt.disk)
			data := fmt.Sprintf(`[{"type":"virtual-machine","fingerprint":"%s","public":%s,"aliases":[{"name":"%s"}],"properties":{"devvm.base":"%s"}}]`,
				fingerprint, tt.public, baseAlias, baseAlias)
			path, log := stubIncus(t, fmt.Sprintf(`
case "$1" in
  info) exit 1 ;;
  remote) echo %s ;;
  image) echo '%s' ;;
  init) exit 0 ;;
  *) exit 2 ;;
esac
`, tt.remote, data))
			d := driver{ctx: t.Context(), cli: incus.New(path), name: testVM, stdout: io.Discard, stderr: io.Discard}
			if err := d.createIfAbsent("dvmp-0123abcd"); err != nil {
				t.Fatal(err)
			}
			wantImage := ubuntuImage
			if tt.useBase {
				wantImage = "local:" + fingerprint
			}
			want := "init " + wantImage + " " + testVM + " --vm "
			if got := log(); !strings.Contains(got, want) || !strings.Contains(got, "boot.autostart=false --network dvmp-0123abcd") {
				t.Errorf("Incus calls = %q, want %q with stopped project-network init", got, want)
			}
		})
	}
}

func TestPublishReplacesAliasInPlace(t *testing.T) {
	fingerprint := strings.Repeat("b", 64)
	path, log := stubIncus(t, fmt.Sprintf(`
case "$1" in
  publish) echo 'Instance published with fingerprint: %s' ;;
  project) echo 'a+b' ;;
  query) exit 0 ;;
  *) exit 2 ;;
esac
`, fingerprint))
	var stdout bytes.Buffer
	d := driver{ctx: t.Context(), cli: incus.New(path), name: testVM, stdout: &stdout, stderr: io.Discard}
	old := strings.Repeat("a", 64)
	if err := d.publishBaseImage(old); err != nil {
		t.Fatal(err)
	}
	want := "query -X PATCH -d {\"target\":\"" + fingerprint + "\"} local:/1.0/images/aliases/" + baseAlias + "?project=a%2Bb"
	if calls := log(); !strings.Contains(calls, want) || strings.Contains(calls, "alias delete") {
		t.Errorf("Incus calls = %q, want %q", calls, want)
	}
	if !strings.Contains(stdout.String(), "Previous image retained at "+old) {
		t.Errorf("unexpected stdout: %s", &stdout)
	}
}

func TestGuestInstall(t *testing.T) {
	for _, tt := range []struct {
		name, fail     string
		exit           int
		setup, cleanup bool
	}{
		{"success", "", 0, true, true},
		{"directory not owned", "mkdir", 12, false, false},
		{"partial copy", "push", 13, false, true},
		{"interrupted copy", "interrupt", 143, false, true},
		{"setup failed", "setup", 14, true, true},
		{"cleanup failed", "cleanup", 15, true, true},
		{"preserve primary failure", "both", 14, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			asset := filepath.Join(dir, "devvm-guest")
			writeFile(t, asset, "guest distribution asset", 0o755)
			payload, err := openGuestBinary(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer payload.Close()
			if err := os.Remove(asset); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAIL", tt.fail)
			t.Setenv("COPY", filepath.Join(dir, "copy"))
			path, log := stubIncus(t, `
set -eu
if [ "$1" = file ]; then
  case "$FAIL" in
    push) head -c 1 > "$COPY"; exit 13 ;;
    interrupt) head -c 1 > "$COPY"; kill -TERM "$PPID"; exec sleep 5 ;;
  esac
  cat > "$COPY"
  exit 0
fi
test -z "$(cat)"
case "$5" in
  mkdir) echo /untrusted/path; if [ "$FAIL" = mkdir ]; then exit 12; fi ;;
  rm)
    # Cleanup must lead its own process group, outside the terminal's signals.
    test "$(ps -o pgid= -p "$$" | tr -d ' ')" = "$$"
    case "$FAIL" in cleanup|both) exit 15 ;; esac ;;
  */devvm-guest) echo setup-output; case "$FAIL" in setup|both) exit 14 ;; esac ;;
  *) exit 99 ;;
esac
`)
			ctx, stop := operationContext(t.Context(), "guest upgrade")
			defer stop()
			var stdout bytes.Buffer
			d := driver{ctx: ctx, cli: incus.New(path), name: testVM, stdout: &stdout, stderr: io.Discard, stdin: strings.NewReader("caller stdin")}
			err = d.installGuestBase(payload)
			var status interface{ ExitCode() int }
			if tt.exit == 0 && err != nil || tt.exit != 0 && (!errors.As(err, &status) || status.ExitCode() != tt.exit) {
				t.Fatalf("install error = %v, want exit %d", err, tt.exit)
			}
			if tt.fail == "both" && !strings.Contains(err.Error(), "remove guest setup directory") {
				t.Errorf("missing cleanup error: %v", err)
			}
			calls := log()
			stage := regexp.MustCompile(`/usr/local/lib/devvm-setup-[A-Za-z0-9]+`).FindString(calls)
			if stage == "" {
				t.Fatalf("missing private directory: %s", calls)
			}
			const prefix = "exec " + testVM + " -T -- "
			want := prefix + "mkdir -m 0700 -- " + stage + "\n"
			binary := stage + "/devvm-guest"
			if tt.cleanup {
				want += "file push --mode 0700 --uid 0 --gid 0 -- - " + testVM + binary + "\n"
				if tt.setup {
					want += prefix + binary + " setup\n"
					got, err := os.ReadFile(os.Getenv("COPY"))
					if err != nil || string(got) != "guest distribution asset" || stdout.String() != "setup-output\n" {
						t.Errorf("payload = %q (%v), stdout = %q", got, err, &stdout)
					}
				}
				want += prefix + "rm -rf -- " + stage + "\n"
			}
			if calls != want {
				t.Errorf("calls = %q, want %q", calls, want)
			}
		})
	}
}

func TestBareShell(t *testing.T) {
	const unusual = "-repo * ' $(false)\n"
	for _, tc := range []struct {
		name  string
		dirs  []string
		cwd   string
		probe string
	}{
		{name: "missing", probe: "exit 1"},
		{name: "empty"},
		{name: "one", dirs: []string{unusual}, cwd: unusual},
		{name: "many", dirs: []string{"a", "b"}},
		{name: "failed probe", probe: `printf 'partial\0'; exit 2`},
		{name: "invalid guest response", probe: `printf '../other\0'`},
		{name: "oversized", probe: "exec cat /dev/zero"},
		{name: "hung probe", probe: "exec sleep 60"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("ROOT", root)
			for _, dir := range append(tc.dirs, ".hidden") {
				if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, filepath.Join(root, "file"), "ignored", 0600)
			if tc.probe == "" {
				tc.probe = `shift 7; exec find -H "$ROOT" "$@"`
			}
			t.Setenv("CWD", tc.cwd)
			stubIncus(t, `
set -eu
if [ "$4" = id ]; then exit 1; fi
if [ "$3" = -T ]; then
 test "$4 $5 $6 $7" = '-- find -H /root/workspace'
 `+tc.probe+`
fi
shift 2
if [ -n "$CWD" ]; then
 test "$1" = --cwd
 test "$2" = "/root/workspace/$CWD"
 shift 2
fi
test "$#" = 3
test "$*" = "-- bash -l"
cat
exit 17`)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var out bytes.Buffer
			err := Run(ctx, []string{"shell", testVM, "", "."}, strings.NewReader("terminal"), &out, io.Discard)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 17 || out.String() != "terminal" {
				t.Fatalf("shell: %v, stdout %q", err, out.String())
			}
		})
	}
}

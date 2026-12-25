package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/kurtb/safeclaude/internal/guestout"
)

func TestParseArguments(t *testing.T) {
	const labelUsage = " LABEL [--name PROJECT] (letters, digits, dots, underscores, hyphens)"
	for _, tt := range []struct {
		name    string
		args    []string
		verb    string
		project string
		extra   []string
		wantErr string
	}{
		{name: "empty command means up", args: []string{""}, verb: "up"},
		{name: "name alone means up", args: []string{"--name", "a"}, verb: "up", project: "a"},
		{name: "allow alone", args: []string{"allow"}, verb: "allow", extra: []string{}},
		{name: "allow keeps a name option for its own parser", args: []string{"allow", "--name", "a"}, verb: "allow", extra: []string{"--name", "a"}},
		{name: "stats", args: []string{"stats"}, verb: "stats", extra: []string{}},
		{name: "rebuild image", args: []string{"rebuild-image"}, verb: "rebuild-image", extra: []string{}},
		{name: "clean preview", args: []string{"clean"}, verb: "clean", extra: []string{}},
		{name: "restore", args: []string{"--name", "a", "restore", "before_upgrade-1.0"}, verb: "restore", project: "a", extra: []string{"before_upgrade-1.0"}},
		{name: "copy with a name", args: []string{"cp", "pull", "--name", "a", "/guest", "host"}, verb: "cp", project: "a", extra: []string{"pull", "/guest", "host"}},
		{name: "copy without arguments is left to the driver", args: []string{"cp"}, verb: "cp", extra: []string{}},
		{name: "long help option", args: []string{"--help"}, verb: "--help", extra: []string{}},
		{name: "empty name", args: []string{"--name", "", "shell"}, wantErr: "devvm: expected one --name PROJECT"},
		{name: "name at the end", args: []string{"shell", "--name"}, wantErr: "devvm: expected one --name PROJECT"},
		{name: "stats takes no name", args: []string{"stats", "--name", "a"}, wantErr: "usage: devvm stats"},
		{name: "stats takes no argument", args: []string{"stats", "all"}, wantErr: "usage: devvm stats"},
		{name: "rebuild image takes no name", args: []string{"--name", "a", "rebuild-image"}, wantErr: "usage: devvm rebuild-image"},
		{name: "clean takes one option", args: []string{"clean", "--yes", "--yes"}, wantErr: "usage: devvm clean [--yes]"},
		{name: "clean takes only its own option", args: []string{"clean", "--force"}, wantErr: "usage: devvm clean [--yes]"},
		{name: "snapshot without a label", args: []string{"snapshot"}, wantErr: "usage: devvm snapshot" + labelUsage},
		{name: "snapshot with two labels", args: []string{"snapshot", "a", "b"}, wantErr: "usage: devvm snapshot" + labelUsage},
		{name: "label with a slash", args: []string{"snapshot", "a/b"}, wantErr: "usage: devvm snapshot" + labelUsage},
		{name: "label with a newline", args: []string{"restore", "a\n"}, wantErr: "usage: devvm restore" + labelUsage},
		{name: "empty label", args: []string{"restore", ""}, wantErr: "usage: devvm restore" + labelUsage},
		{name: "help takes no argument", args: []string{"help", "allow"}, wantErr: "devvm help: unexpected argument: allow"},
		{name: "up takes no argument", args: []string{"up", "now"}, wantErr: "devvm up: unexpected argument: now"},
		{name: "default command takes no argument", args: []string{"", "now"}, wantErr: "devvm up: unexpected argument: now"},
		{name: "unknown option", args: []string{"--version"}, wantErr: "devvm: unknown command: --version (see devvm help)"},
		{name: "internal verb is not a command", args: []string{"ensure"}, wantErr: "devvm: unknown command: ensure (see devvm help)"},
		{name: "refresh is not a command", args: []string{"refresh"}, wantErr: "devvm: unknown command: refresh (see devvm help)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parse(tt.args)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("parse(%q) error = %v, want %q", tt.args, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.verb != tt.verb || got.project != tt.project || !slices.Equal(got.args, tt.extra) {
				t.Errorf("parse(%q) = %+v, want verb %q, project %q, args %q", tt.args, got, tt.verb, tt.project, tt.extra)
			}
		})
	}
}

func TestProjectNameSlug(t *testing.T) {
	// The digests are SHA-1 prefixes of the identity; they name existing VMs.
	for _, tt := range []struct {
		name     string
		dir      string
		override string
		want     string
	}{
		{"spaces and capitals", "/srv/My Project", "", "devvm-my-project-1c74670e"},
		{"trailing newline", "/srv/repo\n", "", "devvm-repo-2e1fab05"},
		{"filesystem root", "/", "", "devvm-vm-42099b4a"},
		{"non-ASCII letters", "/srv/Ünïcode", "", "devvm-n-code-97a46933"},
		{"surrounding punctuation", "/srv/--x--", "", "devvm-x-d3663210"},
		{"override ignores the directory", "/elsewhere", "Web", "devvm-web-88673c0f"},
		{"truncation drops a trailing hyphen", "/a", strings.Repeat("a", 47) + "-b", "devvm-" + strings.Repeat("a", 47) + "-741fb0a4"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := projectName(tt.dir, tt.override); got != tt.want {
				t.Errorf("projectName(%q, %q) = %q, want %q", tt.dir, tt.override, got, tt.want)
			}
		})
	}
}

func TestScrubOriginForms(t *testing.T) {
	for _, tt := range []struct {
		name, input, want string
		scrubbed          bool
	}{
		{"token as user name", "https://dummy@example.invalid/owner/repo", "https://example.invalid/owner/repo", true},
		{"no path", "https://user:dummy@example.invalid", "https://example.invalid", true},
		{"upper-case scheme", "HTTPS://user:dummy@example.invalid/x", "HTTPS://example.invalid/x", true},
		{"empty user info", "https://@example.invalid/x", "https://example.invalid/x", true},
		{"compound scheme with a password", "git+ssh://user:dummy@example.invalid/x", "git+ssh://example.invalid/x", true},
		{"compound scheme with a user only", "git+ssh://git@example.invalid/x", "git+ssh://git@example.invalid/x", false},
		{"no user info", "https://example.invalid/owner/repo", "https://example.invalid/owner/repo", false},
		{"at sign in a fragment", "https://example.invalid#user:dummy@x", "https://example.invalid#user:dummy@x", false},
		{"at sign in a query", "https://example.invalid?u=a:b@c", "https://example.invalid?u=a:b@c", false},
		{"local path", "/srv/git/user:dummy@repo", "/srv/git/user:dummy@repo", false},
		{"scheme must start the origin", " https://user:dummy@example.invalid", " https://user:dummy@example.invalid", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, scrubbed := scrubOrigin(tt.input); got != tt.want || scrubbed != tt.scrubbed {
				t.Errorf("scrubOrigin(%q) = (%q, %t), want (%q, %t)", tt.input, got, scrubbed, tt.want, tt.scrubbed)
			}
		})
	}
}

func TestDriverNameUnsupportedOS(t *testing.T) {
	for _, goos := range []string{"windows", "freebsd", ""} {
		got, err := driverName(goos, filepath.Join(t.TempDir(), "version"))
		if want := "unsupported OS: " + goos; err == nil || err.Error() != want || got != "" {
			t.Errorf("driverName(%q) = (%q, %v), want (%q, %q)", goos, got, err, "", want)
		}
	}
}

// hostWithout returns a runtime directory and puts only the named stub
// commands on PATH, so the installed Incus, Git and sudo are out of reach.
func hostWithout(t *testing.T, stubs map[string]string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, script := range stubs {
		writeFile(t, filepath.Join(bin, name), script, 0o755)
	}
	t.Setenv("PATH", bin)
	t.Chdir(dir)
	return dir
}

func TestRunWithoutIncus(t *testing.T) {
	const credentialNote = "devvm: removed credentials from the origin URL before using it. Keep Git tokens in a credential helper, not in the remote URL.\n"
	for _, tt := range []struct {
		name       string
		args       []string
		git        string // origin URL a stub Git reports, if any
		want       int
		wantStderr string // exact, or a prefix when it ends with a colon and space
	}{
		{name: "invalid arguments", args: []string{"list", "all"}, want: 2, wantStderr: "devvm list: unexpected argument: all\n"},
		{name: "host installer usage", args: []string{"__install-host"}, want: 2, wantStderr: "usage: install-host.sh [--check | --skip-packages]\n"},
		{name: "install usage", args: []string{"install", "--name"}, want: 2, wantStderr: "usage: devvm install\n"},
		{name: "development build", args: []string{"install"}, want: 1, wantStderr: "devvm install requires a release build\n"},
		{name: "list", args: []string{"list"}, want: 1, wantStderr: "incus not installed\n"},
		{name: "clean", args: []string{"clean"}, want: 1, wantStderr: "incus not installed\n"},
		{name: "stats", args: []string{"stats"}, want: 1, wantStderr: "incus not installed\n"},
		{name: "stop", args: []string{"stop"}, want: 1, wantStderr: "devvm stop: "},
		{name: "named snapshot", args: []string{"snapshot", "v1", "--name", "a"}, want: 1, wantStderr: "devvm snapshot: "},
		{name: "doctor", args: []string{"doctor"}, want: 1, wantStderr: "devvm doctor: "},
		{name: "copy usage", args: []string{"cp", "sideways", "a", "/b"}, want: 1, wantStderr: "devvm cp: "},
		{name: "refresh", args: []string{"allow", "--refresh"}, want: 1, wantStderr: "devvm refresh: "},
		{name: "up without Git", want: 1, wantStderr: "devvm ensure: "},
		{name: "up with a plain origin", args: []string{"up"}, git: "https://example.invalid/owner/repo", want: 1, wantStderr: "devvm ensure: "},
		{
			name: "up with credentials in the origin", args: []string{"up"}, git: "https://user:dummy@example.invalid/owner/repo",
			want: 1, wantStderr: credentialNote + "devvm ensure: ",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stubs := map[string]string{}
			if tt.git != "" {
				stubs["git"] = "#!/bin/sh\necho '" + tt.git + "'\n"
			}
			dir := hostWithout(t, stubs)
			status, stdout, stderr := capture(t, func() int {
				return run(dir, tt.args, "linux", filepath.Join(dir, "version"))
			})
			if status != tt.want || stdout != "" {
				t.Errorf("run(%q) = (%d, %q), want (%d, %q); stderr: %s", tt.args, status, stdout, tt.want, "", stderr)
			}
			if prefix := strings.HasSuffix(tt.wantStderr, ": "); prefix && !strings.HasPrefix(stderr, tt.wantStderr) || !prefix && stderr != tt.wantStderr {
				t.Errorf("run(%q) stderr = %q, want %q", tt.args, stderr, tt.wantStderr)
			}
		})
	}
}

func TestRunRejectsRelativeCommands(t *testing.T) {
	// A command found through a relative PATH entry must not run.
	for _, tt := range []struct {
		name, command string
		args          []string
		wantStderr    string
	}{
		{"git", "git", []string{"up"}, "devvm up: "},
		{"incus for clean", "incus", []string{"clean"}, "devvm clean: "},
		{"incus for stats", "incus", []string{"stats"}, "devvm stats: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := hostWithout(t, nil)
			marker := filepath.Join(dir, "called")
			writeFile(t, filepath.Join(dir, tt.command), "#!/bin/sh\n: >'"+marker+"'\n", 0o755)
			t.Setenv("PATH", ".")
			t.Setenv("GODEBUG", "execerrdot=1")
			status, _, stderr := capture(t, func() int {
				return run(dir, tt.args, "linux", filepath.Join(dir, "version"))
			})
			if status != 126 || !strings.HasPrefix(stderr, tt.wantStderr) {
				t.Errorf("run(%q) = (%d, %q), want status 126 and a %q diagnostic", tt.args, status, stderr, tt.wantStderr)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("the relative %s ran (marker stat: %v)", tt.command, err)
			}
		})
	}
}

func TestRunAllowListsBaseAndExtras(t *testing.T) {
	r := newAllowRig(t, ptr("extra.example\n"))
	dir := t.TempDir()
	for _, goos := range []string{"linux", "darwin"} {
		// Listing reads two files and needs no driver.
		status, stdout, stderr := capture(t, func() int {
			return run(dir, []string{"allow"}, goos, filepath.Join(dir, "version"))
		})
		want := "Base domains (" + r.base + "):\n  base.example\n\nLocal additions (" + r.local + "):\n  extra.example\n"
		if status != 0 || stdout != want || stderr != "" {
			t.Errorf("run(allow) on %s = (%d, %q, %q), want (0, %q, %q)", goos, status, stdout, stderr, want, "")
		}
	}
}

func TestRunAllowOnUnsupportedHostSavesButCannotApply(t *testing.T) {
	r := newAllowRig(t, ptr(""))
	dir := t.TempDir()
	status, stdout, stderr := capture(t, func() int {
		return run(dir, []string{"allow", "new.example"}, "darwin", filepath.Join(dir, "version"))
	})
	wantStderr := "devvm: no darwin-lima driver; devvm needs a Linux host with Incus (see vm/README.md).\n" + notApplied
	if status != 1 || stdout != "added: new.example\n" || stderr != wantStderr {
		t.Errorf("run(allow new.example) = (%d, %q, %q), want (1, %q, %q)", status, stdout, stderr, "added: new.example\n", wantStderr)
	}
	if got := r.extras(t); got == nil || *got != "new.example\n" {
		t.Errorf("extras: %s, want the host saved", show(got))
	}
}

func TestListExecFailure(t *testing.T) {
	dir := hostWithout(t, map[string]string{"incus": "#!/bin/sh\nexit 99\n"})
	original := replaceProcess
	t.Cleanup(func() { replaceProcess = original })
	replaceProcess = func(path string, argv, env []string) error {
		want := []string{"incus", "list", "devvm-", "type=virtual-machine", "-c", "ns", "--format", "compact"}
		if path != filepath.Join(dir, "bin", "incus") || !slices.Equal(argv, want) || !slices.Equal(env, os.Environ()) {
			t.Error("unexpected list exec path, arguments or environment")
		}
		return os.ErrPermission
	}
	status, stdout, stderr := capture(t, func() int {
		return run(dir, []string{"list"}, "linux", filepath.Join(dir, "version"))
	})
	if status != 126 || stdout != "" || stderr != "devvm list: "+os.ErrPermission.Error()+"\n" {
		t.Errorf("exec failure returned %d, stdout %q, stderr %q", status, stdout, stderr)
	}
}

func TestListReplacesProcess(t *testing.T) {
	if dir := os.Getenv("DEVVM_TEST_EXEC_DIR"); dir != "" {
		os.Exit(run(dir, []string{"list"}, "linux", filepath.Join(dir, "version")))
	}
	dir := hostWithout(t, map[string]string{"incus": "#!/bin/sh\necho \"incus $*\"\nexit 5\n"})
	cmd := exec.Command(os.Args[0], "-test.run=^TestListReplacesProcess$")
	cmd.Env = append(os.Environ(), "DEVVM_TEST_EXEC_DIR="+dir)
	output, err := cmd.CombinedOutput()
	if cmd.ProcessState.ExitCode() != 5 || string(output) != "incus list devvm- type=virtual-machine -c ns --format compact\n" {
		t.Fatalf("list returned %v with output %q", err, output)
	}
}

func TestEntry(t *testing.T) {
	originalArgs, originalExit := os.Args, exitProcess
	t.Cleanup(func() { os.Args, exitProcess = originalArgs, originalExit })
	os.Args = []string{"devvm", "--help"}
	status, stdout, stderr := capture(t, func() int {
		code := -1
		exitProcess = func(status int) { code = status }
		main()
		return code
	})
	if status != 0 || stdout != help || stderr != "" {
		t.Fatalf("main returned %d, stdout %q, stderr %q", status, stdout, stderr)
	}
	status, _, stderr = capture(t, func() int { return entry("", os.ErrNotExist) })
	if status != 1 || !strings.HasPrefix(stderr, "devvm: locate runtime directory: ") {
		t.Fatalf("missing executable returned %d, stderr %q", status, stderr)
	}
}

func TestMissingWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	status, _, stderr := capture(t, func() int { return run(dir, []string{"stop"}, "linux", "") })
	if status != 1 || !strings.HasPrefix(stderr, "devvm: determine working directory: ") {
		t.Fatalf("missing working directory returned %d, stderr %q", status, stderr)
	}
}

func TestSizingDispatch(t *testing.T) {
	dir := hostWithout(t, nil)
	original := runLifecycle
	t.Cleanup(func() { runLifecycle = original })
	var stages [][]string
	runLifecycle = func(_ context.Context, args []string, _ io.Reader, _, _ io.Writer) error {
		stages = append(stages, args)
		return nil
	}
	name := projectName(dir, "example")
	for _, tt := range []struct {
		args []string
		want [][]string
	}{
		{[]string{"resize", "--cpus", "22", "--name", "example", "--memory", "104GiB"},
			[][]string{{"resize", name, "", dir, "--cpus", "22", "--memory", "104GiB"}}},
		{[]string{"resize", "--memory=4GiB"},
			[][]string{{"resize", projectName(dir, ""), "", dir, "--memory=4GiB"}}},
		{[]string{"--name", "example", "up", "--disk", "80GiB"},
			[][]string{{"ensure", name, "", dir, "--disk", "80GiB"}, {"shell", name, "", dir}}},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			stages = nil
			status, _, stderr := capture(t, func() int { return run(dir, tt.args, "linux", "") })
			if status != 0 || !slices.EqualFunc(stages, tt.want, slices.Equal[[]string]) {
				t.Fatalf("status %d, stderr %q, stages %q", status, stderr, stages)
			}
		})
	}
}

func TestUpHandsSanitizedOriginToEnsureThenShell(t *testing.T) {
	dir := hostWithout(t, map[string]string{"git": `#!/bin/sh
test -n "$TEST_ORIGIN" || exit 2
echo "$TEST_ORIGIN"
`})
	original := runLifecycle
	t.Cleanup(func() { runLifecycle = original })
	var stages [][]string
	runLifecycle = func(_ context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		if stdin != os.Stdin || stdout != os.Stdout || stderr != os.Stderr {
			t.Error("lost standard streams")
		}
		stages = append(stages, args)
		return nil
	}
	name := projectName(dir, "example")
	for _, tt := range []struct {
		label, origin, want string
		warn                bool
	}{
		{"user and password", "https://user:sample@example.invalid/app.git", "https://example.invalid/app.git", true},
		{"token only", "https://sample@example.invalid/app.git", "https://example.invalid/app.git", true},
		{"embedded at and port", "https://user:sa@mple@example.invalid:8443/app.git", "https://example.invalid:8443/app.git", true},
		{"no path", "https://user:sample@example.invalid", "https://example.invalid", true},
		{"query", "https://user:sample@example.invalid?x=1", "https://example.invalid?x=1", true},
		{"at in query", "https://user:sample@example.invalid?q=@other.invalid/app.git", "https://example.invalid?q=@other.invalid/app.git", true},
		{"ssh password", "ssh://user:sample@example.invalid/app.git", "ssh://example.invalid/app.git", true},
		{"uppercase HTTP", "HTTP://user:sample@example.invalid/app.git", "HTTP://example.invalid/app.git", true},
		{"ssh user", "ssh://git@example.invalid/app.git", "ssh://git@example.invalid/app.git", false},
		{"scp", "git@example.invalid:app.git", "git@example.invalid:app.git", false},
		{"at in path", "https://example.invalid/app@v1.git", "https://example.invalid/app@v1.git", false},
		{"clean", "https://example.invalid/app.git", "https://example.invalid/app.git", false},
		{"missing", "", "", false},
	} {
		t.Run(tt.label, func(t *testing.T) {
			t.Setenv("TEST_ORIGIN", tt.origin)
			stages = nil
			status, stdout, stderr := capture(t, func() int { return run(dir, []string{"--name", "example"}, "linux", "") })
			if status != 0 || stdout != "" || strings.Contains(stderr, "removed credentials") != tt.warn ||
				strings.Contains(stderr, "@") || strings.Contains(stderr, "sample") ||
				len(stages) != 2 || !slices.Equal(stages[0], []string{"ensure", name, tt.want, dir}) ||
				!slices.Equal(stages[1], []string{"shell", name, "", dir}) {
				t.Fatalf("up returned %d, stdout %q, stderr %q, stages %q", status, stdout, stderr, stages)
			}
		})
	}
}

func TestInterruptDuringPull(t *testing.T) {
	dir := hostWithout(t, map[string]string{"incus": `#!/bin/sh
case "$*" in
    *" test -f /source "*) exit 0 ;;
    *" cat -- /source") printf partial; kill -INT "$PPID"; exec /bin/sleep 5 ;;
esac
exit 99
`})
	t.Setenv("DEVVM_CP_MAX", "100")
	status, _, stderr := capture(t, func() int {
		return run(dir, []string{"cp", "pull", "/source", "destination"}, "linux", "")
	})
	files, err := os.ReadDir(dir)
	if status != 130 || err != nil || len(files) != 1 || files[0].Name() != "bin" {
		t.Fatalf("interrupted pull returned %d, stderr %q, files %v, err %v", status, stderr, files, err)
	}
}

func TestInventoryDispatch(t *testing.T) {
	const stub = `#!/bin/sh
bridge='{"name":"dvmp-deadbeef","type":"bridge","project":"work","managed":true,"config":{"user.devvm.owner":"devvm-demo-deadbeef"},"used_by":[]}'
case "$*" in
  "project get-current local:") echo work ;;
  "query local:/1.0") echo '{"environment":{"server_clustered":false}}' ;;
  "query local:/1.0/networks?"*) echo "[$bridge]" ;;
  "query local:/1.0/instances?"*) echo '[]' ;;
  "query local:/1.0/networks/dvmp-deadbeef?project=work") echo "$bridge" ;;
  "network delete local:dvmp-deadbeef --project work") echo removed >deleted ;;
  *) exit 99 ;;
esac
`
	for _, tt := range []struct {
		args   []string
		want   string
		delete bool
	}{
		{[]string{"clean"}, "Preview only.", false},
		{[]string{"clean", "--yes"}, "bridge dvmp-deadbeef", true},
		{[]string{"stats"}, "SafeClaude VM usage: local:work", false},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			dir := hostWithout(t, map[string]string{"incus": stub})
			status, stdout, stderr := capture(t, func() int { return run(dir, tt.args, "linux", "") })
			if status != 0 || !strings.Contains(stdout, tt.want) || stderr != "" {
				t.Fatalf("inventory returned %d, stdout %q, stderr %q", status, stdout, stderr)
			}
			_, err := os.Stat("deleted")
			if tt.delete && err != nil || !tt.delete && !os.IsNotExist(err) {
				t.Fatalf("delete expected %t, marker error %v", tt.delete, err)
			}
		})
	}
	dir := hostWithout(t, map[string]string{"incus": "#!/bin/sh\nexit 88\n"})
	status, _, stderr := capture(t, func() int { return run(dir, []string{"stats"}, "linux", "") })
	if status != 1 || !strings.HasPrefix(stderr, "devvm stats: ") {
		t.Fatalf("incus failure returned %d, stderr %q", status, stderr)
	}
}

func TestUnknownExecutableUsesHostCLI(t *testing.T) {
	status, out, stderr := capture(t, func() int {
		return dispatch("/tmp/devvm-release-custom", []string{"--help"})
	})
	if status != 0 || !strings.Contains(out, "rebuild-image") || stderr != "" {
		t.Fatalf("unknown executable returned %d, stdout %q, stderr %q", status, out, stderr)
	}
}

func TestNetworkAliasesRejectUnknownOperations(t *testing.T) {
	for _, name := range []string{"devvm-host-network", "host-egress.sh", "host-firewall.sh"} {
		if got := dispatch("/usr/local/lib/devvm/"+name, []string{"help"}); got != 2 {
			t.Errorf("%s help status %d, want usage error", name, got)
		}
	}
}

func TestGuestAndReleaseDispatch(t *testing.T) {
	if got := dispatch("/usr/local/bin/devvm-guest", []string{"--help"}); got != 0 {
		t.Errorf("guest help exit %d", got)
	}
	for _, name := range []string{"devvm-release", "devvm-release-linux-amd64", "devvm-release-linux-arm64", "verifier"} {
		if got := dispatch(name, nil); got != 1 {
			t.Errorf("%s exit %d, want invalid release arguments", name, got)
		}
	}
}

// A closed stdout must not kill devvm while it copies filtered guest output,
// or deferred cleanup would not run.
func TestBrokenPipeKeepsRunning(t *testing.T) {
	if os.Getenv("DEVVM_TEST_BROKEN_PIPE") != "" {
		if os.Getenv("DEVVM_TEST_BROKEN_PIPE") == "ignore" {
			ignoreBrokenPipe()
		}
		cmd := exec.Command("sh", "-c", "yes | head -c 100000")
		cmd.Stdout = guestout.Stream(os.Stdout)
		err := cmd.Run()
		fmt.Fprintf(os.Stderr, "cleanup after %v\n", err)
		os.Exit(3)
	}
	for _, tt := range []struct {
		mode   string
		status int
		stderr string
	}{
		{"ignore", 3, "cleanup after "},
		{"default", -1, ""},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			r.Close()
			defer w.Close()
			var stderr strings.Builder
			cmd := exec.Command(os.Args[0], "-test.run=^TestBrokenPipeKeepsRunning$")
			cmd.Env = append(os.Environ(), "DEVVM_TEST_BROKEN_PIPE="+tt.mode)
			cmd.Stdout, cmd.Stderr = w, &stderr
			err = cmd.Run()
			if got := cmd.ProcessState.ExitCode(); got != tt.status || !strings.HasPrefix(stderr.String(), tt.stderr) {
				t.Fatalf("exit %d (%v), stderr %q; want exit %d, stderr prefix %q", got, err, &stderr, tt.status, tt.stderr)
			}
			if tt.status < 0 && cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGPIPE {
				t.Fatalf("child ended with %v, want SIGPIPE", err)
			}
		})
	}
}

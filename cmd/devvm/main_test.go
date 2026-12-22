package main

import (
	"bytes"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

func TestDriverName(t *testing.T) {
	for _, tt := range []struct{ name, goos, version, want string }{
		{"Linux", "linux", "Linux version 6.8", "linux-incus"},
		{"missing procfs", "linux", "", "linux-incus"},
		{"Microsoft kernel", "linux", "Linux version 5.15-MiCroSoft", "windows-wsl2"},
		{"WSL kernel", "linux", "Linux version 6.6-WSL2", "windows-wsl2"},
		{"macOS", "darwin", "", "darwin-lima"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "version")
			if tt.version != "" {
				if err := os.WriteFile(path, []byte(tt.version), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := driverName(tt.goos, path); err != nil || got != tt.want {
				t.Fatalf("driver = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestUnsupportedHost(t *testing.T) {
	if os.Getenv("DEVVM_TEST_CHILD") == "1" {
		os.Exit(run(".", os.Args[4:], os.Args[3], "version"))
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "version"), []byte("Microsoft WSL2"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "incus"), []byte("#!/bin/sh\n: > called\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const darwin = "devvm: no darwin-lima driver; devvm needs a Linux host with Incus (see vm/README.md).\n"
	const wsl = "devvm: no windows-wsl2 driver; devvm needs a Linux host with Incus (see vm/README.md).\n"
	for _, tt := range []struct {
		name, goos     string
		args           []string
		status         int
		stdout, stderr string
	}{
		{"macOS help", "darwin", []string{"help"}, 0, help, ""},
		{"WSL help", "linux", []string{"-h"}, 0, help, ""},
		{"other help", "freebsd", []string{"--help"}, 0, help, ""},
		{"allow help", "darwin", []string{"allow", "--help"}, 0, "usage: devvm allow [host ...] | --rm host ... | --refresh\n", ""},
		{"macOS refresh", "darwin", []string{"allow", "--refresh"}, 2, "", darwin},
		{"WSL refresh", "linux", []string{"allow", "--refresh"}, 2, "", wsl},
		{"macOS default", "darwin", nil, 2, "", darwin},
		{"WSL list", "linux", []string{"list"}, 2, "", wsl},
		{"macOS shell", "darwin", []string{"shell"}, 2, "", darwin},
		{"other OS", "freebsd", []string{"up"}, 1, "", "unsupported OS: freebsd\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestUnsupportedHost$", "--", tt.goos}, tt.args...)...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "DEVVM_TEST_CHILD=1", "PATH="+dir)
			var out, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &stderr
			if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
				t.Fatal(err)
			}
			if code := cmd.ProcessState.ExitCode(); code != tt.status || out.String() != tt.stdout || stderr.String() != tt.stderr {
				t.Fatalf("got (%d, %q, %q), want (%d, %q, %q)", code, out.String(), stderr.String(), tt.status, tt.stdout, tt.stderr)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(dir, "called")); !os.IsNotExist(err) {
		t.Fatalf("expected no Incus calls, marker stat: %v", err)
	}
}

func TestListLaunchErrors(t *testing.T) {
	for _, tt := range []struct {
		name               string
		lookupErr, execErr error
		status             int
		stderr             string
	}{
		{"lookup denied", os.ErrPermission, nil, 126, "devvm list: permission denied\n"},
		{"removed after lookup", nil, syscall.ENOENT, 127, "devvm list: no such file or directory\n"},
		{"execution denied", nil, syscall.EACCES, 126, "devvm list: permission denied\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const incus = "/stub/bin/incus"
			lookup := func(name string) (string, error) {
				if name != "incus" {
					t.Fatalf("unexpected executable %q", name)
				}
				if tt.lookupErr != nil {
					return "", tt.lookupErr
				}
				return incus, nil
			}
			replace := func(path string, argv []string) error {
				want := []string{"incus", "list", "devvm-", "type=virtual-machine", "-c", "ns", "--format", "compact"}
				if tt.lookupErr != nil || path != incus || !slices.Equal(argv, want) {
					t.Fatalf("unexpected exec(%q, %q)", path, argv)
				}
				return tt.execErr
			}
			var stderr bytes.Buffer
			if got := listInstances(lookup, replace, &stderr); got != tt.status || stderr.String() != tt.stderr {
				t.Fatalf("got (%d, %q), want (%d, %q)", got, stderr.String(), tt.status, tt.stderr)
			}
		})
	}
}

func TestListRejectsMissingOrRelativeIncus(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("incus", []byte("#!/bin/sh\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, path string
		status     int
		stderr     string
	}{
		{"missing", filepath.Join(dir, "absent"), 1, "incus not installed\n"},
		{"current directory", ".", 126, "devvm list: exec: \"incus\": cannot run executable found relative to current directory; use an absolute Incus directory in PATH\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PATH", tt.path)
			t.Setenv("GODEBUG", "execerrdot=1")
			replace := func(path string, argv []string) error {
				t.Fatalf("unexpected exec(%q, %q)", path, argv)
				return nil
			}
			var stderr bytes.Buffer
			if got := listInstances(exec.LookPath, replace, &stderr); got != tt.status || stderr.String() != tt.stderr {
				t.Fatalf("got (%d, %q), want (%d, %q)", got, stderr.String(), tt.status, tt.stderr)
			}
		})
	}
}

func TestListInstances(t *testing.T) {
	childArgs := []string{"-test.run=^TestListInstances$", "--", "list-child"}
	if slices.Equal(os.Args[1:], childArgs) {
		// Exec resets caught signals to default but preserves inherited ignores.
		signal.Notify(make(chan os.Signal, 1), os.Interrupt)
		// Successful exec replaces this child. Exit on failure instead of running the parent test.
		os.Exit(run(".", []string{"list"}, "linux", "version"))
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, script   string
		stdout, stderr string
		status         int
	}{
		{"running VM", `printf 'NAME STATUS\ndevvm-app RUNNING\n'`, "NAME STATUS\ndevvm-app RUNNING\n", "", 0},
		{"empty", "exit 0", "", "", 0},
		{"malformed output passes through", `printf 'not a table\377'; echo warning >&2`, "not a table\xff", "warning\n", 0},
		{"daemon unavailable", "echo 'could not reach Incus' >&2; exit 42", "", "could not reach Incus\n", 42},
		{"interrupted", "printf partial; kill -INT $$", "partial", "", -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "incus"), []byte("#!/bin/sh\n"+tt.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), exe, childArgs...)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + dir}
			var out, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &stderr
			if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
				t.Fatal(err)
			}
			if code := cmd.ProcessState.ExitCode(); code != tt.status || out.String() != tt.stdout || stderr.String() != tt.stderr {
				t.Fatalf("got (%d, %q, %q), want (%d, %q, %q)", code, out.String(), stderr.String(), tt.status, tt.stdout, tt.stderr)
			}
			if tt.status == -1 && cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGINT {
				t.Fatalf("expected SIGINT, got %v", cmd.ProcessState)
			}
		})
	}
}

func TestParse(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    []string
		verb    string
		project string
		extra   []string
		wantErr string
	}{
		{name: "default", verb: "up"},
		{name: "name before command", args: []string{"--name", "With Spaces", "shell"}, verb: "shell", project: "With Spaces"},
		{name: "name after command", args: []string{"snapshot", "v.1", "--name", "a"}, verb: "snapshot", project: "a", extra: []string{"v.1"}},
		{name: "allow has separate parser", args: []string{"allow", "--refresh", "--name"}, verb: "allow", extra: []string{"--refresh", "--name"}},
		{name: "copy preserves argument boundaries", args: []string{"cp", "push", "- file", "/in guest"}, verb: "cp", extra: []string{"push", "- file", "/in guest"}},
		{name: "clean confirmation", args: []string{"clean", "--yes"}, verb: "clean", extra: []string{"--yes"}},
		{name: "duplicate name", args: []string{"--name", "a", "--name", "b"}, wantErr: "devvm: expected one --name PROJECT"},
		{name: "missing name", args: []string{"--name"}, wantErr: "devvm: expected one --name PROJECT"},
		{name: "unexpected argument", args: []string{"list", "extra"}, wantErr: "devvm list: unexpected argument: extra"},
		{name: "unknown", args: []string{"unknown"}, wantErr: "devvm: unknown command: unknown (see devvm help)"},
		{name: "label must start with alphanumeric", args: []string{"restore", "-latest"}, wantErr: "usage: devvm restore LABEL [--name PROJECT] (letters, digits, dots, underscores, hyphens)"},
		{name: "global clean rejects name", args: []string{"clean", "--name", "a"}, wantErr: "usage: devvm clean [--yes]"},
		{name: "rebuild image accepts no option", args: []string{"rebuild-image", "--help"}, wantErr: "usage: devvm rebuild-image"},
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

func TestProjectName(t *testing.T) {
	for _, tt := range []struct {
		name     string
		dir      string
		override string
		want     string
	}{
		{"directory", "/a/web", "", "devvm-web-4414e102"},
		{"matching basename", "/b/web", "", "devvm-web-81902932"},
		{"named", "/a/web", "My App", "devvm-my-app-237e5613"},
		{"numeric name", "/a/web", "123", "devvm-vm-123-910eb400"},
		{"empty slug", "/a/web", "...", "devvm-vm-51f145a0"},
		{"long name", "/a/web", "abcdef-abcdefghijklmnopqrstuvwxyz-abcdefghijklmn-longer", "devvm-abcdef-abcdefghijklmnopqrstuvwxyz-abcdefghijklmn-721fb1f3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := projectName(tt.dir, tt.override); got != tt.want {
				t.Errorf("projectName(%q, %q) = %q, want %q", tt.dir, tt.override, got, tt.want)
			}
		})
	}
}

func TestScrubOrigin(t *testing.T) {
	for _, tt := range []struct {
		input, want string
		scrubbed    bool
	}{
		{"https://user:dummy@example.invalid/owner/repo", "https://example.invalid/owner/repo", true},
		{"HTTP://dummy@example.invalid?x=@other.invalid", "HTTP://example.invalid?x=@other.invalid", true},
		{"https://a:b@c@example.invalid:8443/path", "https://example.invalid:8443/path", true},
		{"ssh://user:dummy@example.invalid/path", "ssh://example.invalid/path", true},
		{"ssh://git@example.invalid/path", "ssh://git@example.invalid/path", false},
		{"git@example.invalid:owner/repo", "git@example.invalid:owner/repo", false},
		{"https://example.invalid/owner/app@v1", "https://example.invalid/owner/app@v1", false},
		{"", "", false},
	} {
		t.Run(tt.input, func(t *testing.T) {
			if got, scrubbed := scrubOrigin(tt.input); got != tt.want || scrubbed != tt.scrubbed {
				t.Errorf("scrubOrigin(%q) = (%q, %t), want (%q, %t)", tt.input, got, scrubbed, tt.want, tt.scrubbed)
			}
		})
	}
}

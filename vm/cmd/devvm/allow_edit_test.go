package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// sudoStub runs its arguments unprivileged. Creating the root-owned directory
// and chown need real privilege, so it only records those.
const sudoStub = `#!/bin/sh
echo "sudo $*" >>"$STUB_LOG"
PATH=/usr/bin:/bin
[ "$1" != "$STUB_SUDO_FAIL" ] || exit 5
case $1 in
install)
	for dir; do :; done
	exec mkdir -p "$dir"
	;;
chown) exit 0 ;;
*) exec "$@" ;;
esac
`

// allowRig is an installed base list, an extras file and a stub sudo.
type allowRig struct {
	base, local, log string
	refreshes        int
	refreshStatus    int
}

// newAllowRig points allow at temporary lists. A nil local leaves the extras
// file, and its directory, absent.
func newAllowRig(t *testing.T, local *string) *allowRig {
	t.Helper()
	root := t.TempDir()
	r := &allowRig{
		base:  filepath.Join(root, "lib", "allowlist.conf"),
		local: filepath.Join(root, "etc", "allowlist.local"),
		log:   filepath.Join(root, "calls"),
	}
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{bin, filepath.Dir(r.base)} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(bin, "sudo"), sudoStub, 0o755)
	writeFile(t, r.base, "# shipped with the release\nbase.example\n", 0o644)
	writeFile(t, r.log, "", 0o644)
	if local != nil {
		if err := os.Mkdir(filepath.Dir(r.local), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, r.local, *local, 0o644)
	}
	t.Setenv("PATH", bin)
	t.Setenv("STUB_LOG", r.log)
	t.Setenv("STUB_SUDO_FAIL", "")
	t.Setenv("DEVVM_INSTALL_DIR", filepath.Dir(r.base))
	saved := localAllowlist
	localAllowlist = r.local
	t.Cleanup(func() { localAllowlist = saved })
	return r
}

// allow runs the command and returns its status and output.
func (r *allowRig) allow(t *testing.T, args ...string) (status int, stdout, stderr string) {
	t.Helper()
	return capture(t, func() int {
		return allow(args, func() int {
			r.refreshes++
			return r.refreshStatus
		})
	})
}

// extras returns the extras file, or nil when there is none.
func (r *allowRig) extras(t *testing.T) *string {
	t.Helper()
	data, err := os.ReadFile(r.local)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return ptr(string(data))
}

// privileged returns the commands that were run through sudo.
func (r *allowRig) privileged(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(r.log)
	if err != nil {
		t.Fatal(err)
	}
	return strings.FieldsFunc(string(data), func(c rune) bool { return c == '\n' })
}

func ptr(s string) *string { return &s }

// show formats an optional file for a failure message.
func show(s *string) string {
	if s == nil {
		return "no file"
	}
	return "file " + strings.ReplaceAll(*s, "\n", `\n`)
}

func writeFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

const (
	allowUsage   = "usage: devvm allow [host ...] | --rm host ... | --refresh\n"
	notApplied   = "devvm allow: the list was saved but was NOT fully applied — DNS and the proxy may now\n  disagree (it still fails closed). Fix the error above, then run: devvm allow --refresh\n"
	legacyNote   = "note: 'cidr:' is no longer needed (addresses are resolved per connection); adding new.example as a plain host\n"
	baseListNote = "base.example is on the base list (vm/allowlist.conf), not an extra — edit that file and re-run install-host.sh\n"
)

func TestAllowOptions(t *testing.T) {
	for _, tt := range []struct {
		name          string
		args          []string
		refreshStatus int
		want          int
		wantStdout    string
		wantStderr    string
		wantRefreshes int
	}{
		{name: "help", args: []string{"--help"}, wantStdout: allowUsage},
		{name: "short help", args: []string{"-h"}, wantStdout: allowUsage},
		{name: "help ignores later arguments", args: []string{"--help", "new.example"}, wantStdout: allowUsage},
		{name: "refresh", args: []string{"--refresh"}, wantRefreshes: 1},
		{name: "refresh passes on its status", args: []string{"--refresh"}, refreshStatus: 7, want: 7, wantRefreshes: 1},
		{
			name: "refresh with a host", args: []string{"--refresh", "new.example"}, want: 1,
			wantStderr: "devvm allow --refresh takes no hosts (it changes nothing, only re-applies)\n",
		},
		{name: "unknown option", args: []string{"--remove", "old.example"}, want: 1, wantStderr: "devvm allow: unknown option: --remove\n"},
		{name: "lone hyphen", args: []string{"-"}, want: 1, wantStderr: "devvm allow: unknown option: -\n"},
		{name: "remove without a host", args: []string{"--rm"}, want: 1, wantStderr: "devvm allow --rm: name at least one host\n"},
		{
			name: "option after a host is not an option", args: []string{"new.example", "--rm"}, want: 1,
			wantStderr: "devvm allow: not a host name: '--rm' (exact names only — no wildcards, IPs or ports)\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newAllowRig(t, ptr("old.example\n"))
			r.refreshStatus = tt.refreshStatus
			status, stdout, stderr := r.allow(t, tt.args...)
			if status != tt.want || stdout != tt.wantStdout || stderr != tt.wantStderr {
				t.Errorf("allow(%q) = (%d, %q, %q), want (%d, %q, %q)",
					tt.args, status, stdout, stderr, tt.want, tt.wantStdout, tt.wantStderr)
			}
			if r.refreshes != tt.wantRefreshes {
				t.Errorf("allow(%q) refreshed %d times, want %d", tt.args, r.refreshes, tt.wantRefreshes)
			}
			if got := r.extras(t); got == nil || *got != "old.example\n" {
				t.Errorf("allow(%q) left %s, want the extras unchanged", tt.args, show(got))
			}
			if got := r.privileged(t); len(got) != 0 {
				t.Errorf("allow(%q) ran privileged commands: %q", tt.args, got)
			}
		})
	}
}

func TestAllowList(t *testing.T) {
	for _, tt := range []struct {
		name  string
		local *string
		want  string // lines between the heading and the base list
	}{
		{name: "no file", want: "  (none)\n"},
		{name: "empty file", local: ptr(""), want: "  (none)\n"},
		{name: "entries", local: ptr("one.example\n# a note\ncidr:two.example\n"), want: "  one.example\n  # a note\n  cidr:two.example\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newAllowRig(t, tt.local)
			status, stdout, stderr := r.allow(t)
			want := "extra egress allowlist (" + r.local + "):\n" + tt.want + "base list: " + r.base + "\n"
			if status != 0 || stdout != want || stderr != "" {
				t.Errorf("allow() = (%d, %q, %q), want (0, %q, %q)", status, stdout, stderr, want, "")
			}
			if r.refreshes != 0 {
				t.Errorf("listing refreshed the host %d times", r.refreshes)
			}
			if got := r.privileged(t); len(got) != 0 {
				t.Errorf("listing ran privileged commands: %q", got)
			}
		})
	}
	t.Run("default install directory", func(t *testing.T) {
		r := newAllowRig(t, nil)
		t.Setenv("DEVVM_INSTALL_DIR", "")
		_, stdout, _ := r.allow(t)
		if want := "base list: /usr/local/lib/devvm/allowlist.conf\n"; !strings.HasSuffix(stdout, want) {
			t.Errorf("allow() printed %q, want it to end with %q", stdout, want)
		}
	})
	t.Run("last entry without a newline", func(t *testing.T) {
		r := newAllowRig(t, ptr("one.example\ntwo.example"))
		_, stdout, _ := r.allow(t)
		want := "extra egress allowlist (" + r.local + "):\n  one.example\n  two.example\nbase list: " + r.base + "\n"
		if stdout != want {
			t.Errorf("allow listing = %q, want %q", stdout, want)
		}
	})
}

func TestAllowChanges(t *testing.T) {
	long := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 63) + ".example"
	for _, tt := range []struct {
		name          string
		local         *string
		args          []string
		refreshStatus int
		want          int
		wantStdout    string
		wantStderr    string
		wantLocal     *string
		wantRefreshes int
	}{
		{
			name: "add creates the extras file", args: []string{"new.example"},
			wantStdout: "added: new.example\n", wantLocal: ptr("new.example\n"), wantRefreshes: 1,
		},
		{
			name: "add appends", local: ptr("old.example\n"), args: []string{"new.example"},
			wantStdout: "added: new.example\n", wantLocal: ptr("old.example\nnew.example\n"), wantRefreshes: 1,
		},
		{
			name: "add normalizes a URL", local: ptr(""), args: []string{"HTTPS://New.Example./some/path"},
			wantStdout: "added: new.example\n", wantLocal: ptr("new.example\n"), wantRefreshes: 1,
		},
		{
			name: "add drops a legacy prefix", local: ptr(""), args: []string{"cidr:new.example"},
			wantStdout: "added: new.example\n", wantStderr: legacyNote, wantLocal: ptr("new.example\n"), wantRefreshes: 1,
		},
		{
			name: "add several", local: ptr(""), args: []string{"one.example", "two.example", "one.example"},
			wantStdout: "added: one.example\nadded: two.example\nalready allowed: one.example\n",
			wantLocal:  ptr("one.example\ntwo.example\n"), wantRefreshes: 1,
		},
		{
			name: "already an extra", local: ptr("old.example\n"), args: []string{"old.example"},
			wantStdout: "already allowed: old.example\n", wantLocal: ptr("old.example\n"), wantRefreshes: 1,
		},
		{
			name: "already an extra in another spelling", local: ptr("  cidr:OLD.example\t\n"), args: []string{"old.example"},
			wantStdout: "already allowed: old.example\n", wantLocal: ptr("  cidr:OLD.example\t\n"), wantRefreshes: 1,
		},
		{
			name: "already on the base list", local: ptr(""), args: []string{"Base.Example"},
			wantStdout: "already allowed: base.example\n", wantLocal: ptr(""), wantRefreshes: 1,
		},
		{
			name: "commented entry is not allowed yet", local: ptr("# new.example\n"), args: []string{"new.example"},
			wantStdout: "added: new.example\n", wantLocal: ptr("# new.example\nnew.example\n"), wantRefreshes: 1,
		},
		{
			name: "remove", local: ptr("old.example\nkeep.example\n"), args: []string{"--rm", "old.example"},
			wantStdout: "removed: old.example\n", wantLocal: ptr("keep.example\n"), wantRefreshes: 1,
		},
		{
			name: "remove several", local: ptr("one.example\nkeep.example\ntwo.example\n"), args: []string{"--rm", "two.example", "one.example"},
			wantStdout: "removed: two.example\nremoved: one.example\n", wantLocal: ptr("keep.example\n"), wantRefreshes: 1,
		},
		{
			name: "remove a base-list host", local: ptr("old.example\n"), args: []string{"--rm", "base.example"},
			wantStderr: baseListNote, wantLocal: ptr("old.example\n"), wantRefreshes: 1,
		},
		{
			name: "remove an extra that is also on the base list", local: ptr("base.example\n"), args: []string{"--rm", "base.example"},
			wantStdout: "removed: base.example\n", wantLocal: ptr(""), wantRefreshes: 1,
		},
		{
			name: "remove an absent host", local: ptr("old.example\n"), args: []string{"--rm", "absent.example"},
			wantStdout: "not in the extras: absent.example\n", wantLocal: ptr("old.example\n"), wantRefreshes: 1,
		},
		{
			name: "remove with no extras file", args: []string{"--rm", "absent.example"},
			wantStdout: "not in the extras: absent.example\n", wantRefreshes: 1,
		},
		{
			name: "remove an overlong entry from an earlier release", local: ptr(long + "\nkeep.example\n"), args: []string{"--rm", long},
			wantStdout: "removed: " + long + "\n", wantLocal: ptr("keep.example\n"), wantRefreshes: 1,
		},
		{
			name: "add an overlong host", local: ptr(""), args: []string{long},
			want: 1, wantStderr: "devvm allow: not a host name: '" + long + "' (exact names only — no wildcards, IPs or ports)\n", wantLocal: ptr(""),
		},
		{
			name: "invalid host stops before any change", local: ptr("old.example\n"), args: []string{"new.example", "*.example.com"},
			want: 1, wantStderr: "devvm allow: not a host name: '*.example.com' (exact names only — no wildcards, IPs or ports)\n",
			wantLocal: ptr("old.example\n"),
		},
		{
			name: "invalid host stops a removal", local: ptr("old.example\n"), args: []string{"--rm", "old.example", "192.0.2.1"},
			want: 1, wantStderr: "devvm allow: not a host name: '192.0.2.1' (exact names only — no wildcards, IPs or ports)\n",
			wantLocal: ptr("old.example\n"),
		},
		{
			name: "host with a sed delimiter", local: ptr("old.example\n"), args: []string{"--rm", "old.example/d;w /tmp/x"},
			wantStdout: "removed: old.example\n", wantLocal: ptr(""), wantRefreshes: 1,
		},
		{
			name: "host with a newline", local: ptr("old.example\n"), args: []string{"new.example\nevil.example"},
			want: 1, wantStderr: "devvm allow: not a host name: 'new.example\nevil.example' (exact names only — no wildcards, IPs or ports)\n",
			wantLocal: ptr("old.example\n"),
		},
		{
			name: "failed refresh after an add", local: ptr(""), args: []string{"new.example"}, refreshStatus: 3,
			want: 1, wantStdout: "added: new.example\n", wantStderr: notApplied, wantLocal: ptr("new.example\n"), wantRefreshes: 1,
		},
		{
			name: "failed refresh after a removal", local: ptr("old.example\n"), args: []string{"--rm", "old.example"}, refreshStatus: 3,
			want: 1, wantStdout: "removed: old.example\n", wantStderr: notApplied, wantLocal: ptr(""), wantRefreshes: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newAllowRig(t, tt.local)
			r.refreshStatus = tt.refreshStatus
			status, stdout, stderr := r.allow(t, tt.args...)
			if status != tt.want || stdout != tt.wantStdout || stderr != tt.wantStderr {
				t.Errorf("allow(%q) = (%d, %q, %q), want (%d, %q, %q)",
					tt.args, status, stdout, stderr, tt.want, tt.wantStdout, tt.wantStderr)
			}
			if got := r.extras(t); (got == nil) != (tt.wantLocal == nil) || got != nil && *got != *tt.wantLocal {
				t.Errorf("allow(%q) left %s, want %s", tt.args, show(got), show(tt.wantLocal))
			}
			if r.refreshes != tt.wantRefreshes {
				t.Errorf("allow(%q) refreshed %d times, want %d", tt.args, r.refreshes, tt.wantRefreshes)
			}
		})
	}
}

func TestAllowAddKeepsExtrasRootOwned(t *testing.T) {
	// The host refuses an extras file that is not root-owned and mode 0644.
	r := newAllowRig(t, nil)
	if status, _, stderr := r.allow(t, "new.example"); status != 0 {
		t.Fatalf("allow = %d: %s", status, stderr)
	}
	calls := r.privileged(t)
	for _, want := range []string{
		"sudo install -d -o root -g root -m 0755 " + filepath.Dir(r.local),
		"sudo chown root:root " + r.local,
		"sudo chmod 0644 " + r.local,
	} {
		if !slices.Contains(calls, want) {
			t.Errorf("privileged commands %q lack %q", calls, want)
		}
	}
	info, err := os.Stat(r.local)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("extras mode = %o, want 644", got)
	}
}

func TestAllowAddAfterEntryWithoutNewline(t *testing.T) {
	r := newAllowRig(t, ptr("old.example"))
	if status, _, stderr := r.allow(t, "new.example"); status != 0 {
		t.Fatalf("allow = %d: %s", status, stderr)
	}
	if !allowedIn(r.local, "old.example") || !allowedIn(r.local, "new.example") || allowedIn(r.local, "old.examplenew.example") {
		t.Errorf("want old.example and new.example allowed and nothing else; file is %s", show(r.extras(t)))
	}
}

func TestAllowMissingBaseList(t *testing.T) {
	for _, args := range [][]string{{"new.example"}, {"--rm", "old.example"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			r := newAllowRig(t, ptr("old.example\n"))
			if err := os.Remove(r.base); err != nil {
				t.Fatal(err)
			}
			status, stdout, stderr := r.allow(t, args...)
			want := "devvm allow: no installed allowlist at " + r.base + " — from a trusted safeclaude checkout run sudo ./vm/install-host.sh\n"
			if status != 1 || stdout != "" || stderr != want {
				t.Errorf("allow(%q) = (%d, %q, %q), want (1, %q, %q)", args, status, stdout, stderr, "", want)
			}
			if got := r.extras(t); got == nil || *got != "old.example\n" {
				t.Errorf("allow(%q) left %s, want the extras unchanged", args, show(got))
			}
			if r.refreshes != 0 {
				t.Errorf("allow(%q) refreshed the host %d times", args, r.refreshes)
			}
		})
	}
}

func TestAllowStopsWhenPrivilegedCommandFails(t *testing.T) {
	for _, tt := range []struct {
		name string
		fail string // the privileged command that fails
		args []string
	}{
		{"create directory", "install", []string{"new.example", "later.example"}},
		{"append", "tee", []string{"new.example", "later.example"}},
		{"set owner", "chown", []string{"new.example", "later.example"}},
		{"set mode", "chmod", []string{"new.example", "later.example"}},
		{"remove", "sed", []string{"--rm", "old.example", "other.example"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newAllowRig(t, ptr("old.example\nother.example\n"))
			t.Setenv("STUB_SUDO_FAIL", tt.fail)
			status, stdout, _ := r.allow(t, tt.args...)
			if status != 5 {
				t.Errorf("allow(%q) = %d, want sudo's status 5", tt.args, status)
			}
			if stdout != "" {
				t.Errorf("allow(%q) reported %q after a failed change", tt.args, stdout)
			}
			if r.refreshes != 0 {
				t.Errorf("allow(%q) refreshed the host after a failed change", tt.args)
			}
			if allowedIn(r.local, "later.example") {
				t.Errorf("allow(%q) went on to add later.example after a failure", tt.args)
			}
			if !allowedIn(r.local, "other.example") {
				t.Errorf("allow(%q) went on to remove other.example after a failure", tt.args)
			}
		})
	}
	t.Run("sudo not installed", func(t *testing.T) {
		r := newAllowRig(t, ptr(""))
		t.Setenv("PATH", t.TempDir())
		status, stdout, stderr := r.allow(t, "new.example")
		if status != 127 || stdout != "" || !strings.HasPrefix(stderr, "sudo: ") {
			t.Errorf("allow = (%d, %q, %q), want status 127 and a sudo diagnostic", status, stdout, stderr)
		}
		if r.refreshes != 0 {
			t.Error("allow refreshed the host without changing the list")
		}
	})
}

func TestAllowRemoveDeletesEverySpelling(t *testing.T) {
	const before = "# a.b.example was added for the build\n" +
		"a.b.example\n" +
		"  a.b.example \t\n" +
		"cidr:a.b.example\n" +
		"A.B.Example\n" +
		"\tcidr:A.B.EXAMPLE\r\n" +
		"sub.a.b.example\n" +
		"xa.b.example\n" +
		"a.b.example.org\n" +
		"axb.example\n" +
		"CIDR:a.b.example\n" + // not an entry: the parser knows only the lower-case prefix
		"\u2003a.b.example\n" + // not an entry: the parser trims ASCII space only
		"\n" +
		"a.b.example"
	const after = "# a.b.example was added for the build\n" +
		"sub.a.b.example\n" +
		"xa.b.example\n" +
		"a.b.example.org\n" +
		"axb.example\n" +
		"CIDR:a.b.example\n" + // not an entry: the parser knows only the lower-case prefix
		"\u2003a.b.example\n" + // not an entry: the parser trims ASCII space only
		"\n"
	r := newAllowRig(t, ptr(before))
	status, stdout, stderr := r.allow(t, "--rm", "a.b.example")
	if status != 0 || stdout != "removed: a.b.example\n" || stderr != "" {
		t.Fatalf("allow --rm = (%d, %q, %q), want (0, %q, %q)", status, stdout, stderr, "removed: a.b.example\n", "")
	}
	if got := r.extras(t); got == nil || *got != after {
		t.Errorf("extras after removal: %s\nwant: %s", show(got), show(ptr(after)))
	}
	// "removed" must mean the host no longer resolves through the proxy.
	if allowedIn(r.local, "a.b.example") {
		t.Error("the removed host is still allowed")
	}
	for _, host := range []string{"sub.a.b.example", "xa.b.example", "a.b.example.org", "axb.example"} {
		if !allowedIn(r.local, host) {
			t.Errorf("removal also dropped %s", host)
		}
	}
}

// parserNames returns the names allowlist.py reads from a file holding data,
// or nil when it rejects the file. The ownership check is replaced, since the
// test's file is not root-owned.
func parserNames(t *testing.T, python, data string) []string {
	t.Helper()
	const script = `
import os, sys, types
sys.path.insert(0, sys.argv[1])
import allowlist
real = os.fstat
allowlist.os = types.SimpleNamespace(fstat=lambda fd: types.SimpleNamespace(st_uid=0, st_mode=real(fd).st_mode & ~0o022))
for name in allowlist.read_domains(sys.argv[2], False):
    print(name)
`
	file := filepath.Join(t.TempDir(), "allowlist")
	writeFile(t, file, data, 0o644)
	parser, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(python, "-IB", "-c", script, parser, file).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && strings.Contains(string(exit.Stderr), "FATAL: ") {
		return nil
	}
	if err != nil {
		t.Fatalf("run allowlist.py: %v", err)
	}
	return strings.Fields(string(out))
}

func TestAllowedInAgreesWithParser(t *testing.T) {
	const python = "/usr/bin/python3" // the interpreter the host uses for allowlist.py
	if _, err := os.Stat(python); err != nil {
		t.Skipf("no %s to run allowlist.py: %v", python, err)
	}
	for _, tt := range []struct {
		name string
		line string
		want bool // the line allows example.com
	}{
		{name: "plain", line: "example.com", want: true},
		{name: "padded", line: " \texample.com \t", want: true},
		{name: "carriage return", line: "example.com\r", want: true},
		{name: "vertical tab and form feed", line: "\vexample.com\f", want: true},
		{name: "legacy prefix", line: "cidr:example.com", want: true},
		{name: "padded legacy prefix", line: "  cidr:example.com  ", want: true},
		{name: "upper case", line: "EXAMPLE.Com", want: true},
		{name: "upper case after the prefix", line: "cidr:EXAMPLE.COM", want: true},
		{name: "upper-case prefix", line: "CIDR:example.com"},
		{name: "space after the prefix", line: "cidr: example.com"},
		{name: "doubled prefix", line: "cidr:cidr:example.com"},
		{name: "comment", line: "# example.com"},
		{name: "trailing comment", line: "example.com # build"},
		{name: "trailing dot", line: "example.com."},
		{name: "subdomain", line: "www.example.com"},
		{name: "longer name", line: "notexample.com"},
		{name: "wildcard", line: "*.example.com"},
		{name: "blank"},
		{
			name: "no-break space padding", line: "\u00a0example.com",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "allowlist")
			writeFile(t, file, tt.line+"\n", 0o644)
			got := allowedIn(file, "example.com")
			parser := slices.Contains(parserNames(t, python, tt.line+"\n"), "example.com")
			if parser != tt.want {
				t.Fatalf("allowlist.py allows example.com for %q = %t, want %t", tt.line, parser, tt.want)
			}
			if got != parser {
				t.Errorf("allowedIn(%q) = %t, allowlist.py = %t", tt.line, got, parser)
			}
		})
	}
}

func TestAllowlistEntry(t *testing.T) {
	for _, tt := range []struct{ name, line, want string }{
		{"plain", "example.com", "example.com"},
		{"padded", " \texample.com\r", "example.com"},
		{"legacy prefix", "cidr:example.com", "example.com"},
		{"upper case", "cidr:EXAMPLE.Com", "example.com"},
		{"prefix is case-sensitive", "CIDR:example.com", "cidr:example.com"},
		{"prefix is removed once", "cidr:cidr:example.com", "cidr:example.com"},
		{"no trim after the prefix", "cidr: example.com", " example.com"},
		{"non-ASCII letters keep their case", "ÉXAMPLE.com", "Éxample.com"},
		{"comment", "# example.com", "# example.com"},
		{"blank", "  ", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := allowlistEntry(tt.line); got != tt.want {
				t.Errorf("allowlistEntry(%q) = %q, want %q", tt.line, got, tt.want)
			}
		})
	}
}

func TestAllowedInUnreadableList(t *testing.T) {
	if allowedIn(filepath.Join(t.TempDir(), "absent"), "example.com") {
		t.Error("allowedIn(missing file) = true, want false")
	}
	if allowedIn(t.TempDir(), "example.com") {
		t.Error("allowedIn(directory) = true, want false")
	}
}

func TestUpdateAllowlistRefusesInvalidHost(t *testing.T) {
	for _, host := range []string{"", "Example.com", "example.com/d;e", "a b.example", "*.example.com", "example.com\nevil.example"} {
		for _, remove := range []bool{false, true} {
			r := newAllowRig(t, ptr("old.example\n"))
			status, stdout, stderr := capture(t, func() int { return updateAllowlist(r.local, host, remove) })
			if want := "devvm allow: refusing to write an invalid hostname\n"; status != 1 || stdout != "" || stderr != want {
				t.Errorf("updateAllowlist(%q, remove=%t) = (%d, %q, %q), want (1, %q, %q)", host, remove, status, stdout, stderr, "", want)
			}
			if got := r.privileged(t); len(got) != 0 {
				t.Errorf("updateAllowlist(%q, remove=%t) ran privileged commands: %q", host, remove, got)
			}
		}
	}
}

func TestUnterminated(t *testing.T) {
	dir := t.TempDir()
	for _, tt := range []struct {
		name, contents string
		want           bool
	}{
		{"empty", "", false},
		{"ends in a newline", "old.example\n", false},
		{"last entry has no newline", "one.example\ntwo.example", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "allowlist.local")
			writeFile(t, file, tt.contents, 0o644)
			if got := unterminated(file); got != tt.want {
				t.Errorf("unterminated(%q) = %t, want %t", tt.contents, got, tt.want)
			}
		})
	}
	if unterminated(filepath.Join(dir, "missing")) {
		t.Error("a list that does not exist yet needs no separator")
	}
	// A directory fails to read for every user, like a root-only list does for the operator.
	if !unterminated(dir) {
		t.Error("a list that cannot be read must get a separator: its last entry may lack a newline")
	}
}

// The removal pattern must agree with allowlistEntry whatever locale sed runs in,
// so it may rely on neither case-insensitive matching nor a character class.
func TestEntryPattern(t *testing.T) {
	const host = "git.i-hub.example"
	pattern := entryPattern(host)
	if strings.Contains(pattern, "[[:") {
		t.Errorf("entryPattern(%q) = %q uses a locale-dependent class", host, pattern)
	}
	re, err := regexp.Compile(pattern) // case-sensitive, like sed without the I flag
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		host, "GIT.I-HUB.EXAMPLE", "Git.I-Hub.Example", "cidr:GIT.I-HUB.example", " \t" + host + "\v\f\r",
		"CIDR:" + host, "\u00a0" + host, "git.\u0131-hub.example", "gitxi-hub.example", "x" + host, host + ".org", "# " + host,
	} {
		if got, want := re.MatchString(line), allowlistEntry(line) == host; got != want {
			t.Errorf("pattern matches %q = %t, but allowlistEntry reads it as the host = %t", line, got, want)
		}
	}
}

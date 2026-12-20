package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Stub host commands. Each records its arguments in $STUB_LOG and fails when
// the matching $STUB_* switch is set, so a test never reaches the real tool.
const (
	nftStub = `#!/bin/sh
echo "nft $*" >>"$STUB_LOG"
case $1 in
-f)
	if [ -n "$STUB_NFT_REJECT" ]; then
		echo "nft: syntax error" >&2
		exit 3
	fi
	PATH=/usr/bin:/bin cp "$2" "$STUB_STATE/loaded"
	;;
-s)
	[ -z "$STUB_NFT_LIST_FAIL" ] || exit 4
	echo "table $4 devvm"
	;;
*) exit 64 ;;
esac
`
	ipStub = `#!/bin/sh
echo "ip $*" >>"$STUB_LOG"
[ -z "$STUB_IP_FAIL" ] || exit 1
PATH=/usr/bin:/bin cat "$STUB_STATE/addresses.json"
`
	// haproxy keeps the config it was asked to check and the lists beside it.
	haproxyStub = `#!/bin/sh
echo "haproxy $*" >>"$STUB_LOG"
[ "$1 $2 $3" = "-c -q -f" ] || exit 64
PATH=/usr/bin:/bin
cp "$4" "$STUB_STATE/checked.cfg" || exit 65
dir=${4%/*}
cat "$dir/allowed-domains" "$dir/bogons" >"$STUB_STATE/checked.lists" || exit 65
[ -z "$STUB_HAPROXY_REJECT" ]
`
	systemctlStub = `#!/bin/sh
echo "systemctl $*" >>"$STUB_LOG"
case $1 in
daemon-reload) [ -z "$STUB_DAEMON_RELOAD_FAIL" ] ;;
is-active) [ -z "$STUB_PROXY_INACTIVE" ] ;;
restart | reload) [ -z "$STUB_PROXY_FAIL" ] ;;
esac
`
	// The parser stub prints the sorted names of the lists it is given.
	pythonStub = `#!/bin/sh
[ "$1" = -IB ] || exit 64
shift 2
if [ -n "$STUB_ALLOWLIST_FAIL" ]; then
	echo "FATAL: not a plain host name in the allowlist" >&2
	exit 1
fi
PATH=/usr/bin:/bin sort -u "$@"
`
	proxyTemplate = "resolvers system\n  parse-resolv-conf\nfrontend http\n  bind @PROXY_IP@:3129\n  acl allowed -f @DOMAINS@\n  acl bogon -f @BOGONS@\n"
	addressesJSON = `[
{"ifname":"lo","addr_info":[{"family":"inet","local":"127.0.0.1","prefixlen":8,"scope":"host"}]},
{"ifname":"eth0","addr_info":[{"family":"inet","local":"192.0.2.90","prefixlen":24,"scope":"global"}]},
{"ifname":"dvmp-1234abcd","addr_info":[{"family":"inet","local":"10.99.0.1","prefixlen":27,"scope":"global"}]}
]`
)

// rig is a host whose directories, commands and trusted uid belong to the test.
type rig struct {
	host
	state          string // directory the stubs read from and record into
	log            string
	stdout, stderr *bytes.Buffer
}

func newRig(t *testing.T) *rig {
	t.Helper()
	root := t.TempDir()
	r := &rig{
		state:  filepath.Join(root, "stub"),
		log:    filepath.Join(root, "stub", "calls"),
		stdout: new(bytes.Buffer),
		stderr: new(bytes.Buffer),
	}
	r.host = host{
		installDir: filepath.Join(root, "lib"),
		etcDir:     filepath.Join(root, "etc"),
		runDir:     filepath.Join(root, "run"),
		proxyUnit:  filepath.Join(root, "devvm-proxy.service"),
		stdout:     r.stdout,
		stderr:     r.stderr,
		rootUID:    os.Geteuid(),
		python:     filepath.Join(root, "python3"),
	}
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{r.state, bin, r.installDir, r.etcDir, r.runDir} {
		mkdir(t, dir, 0o755)
	}
	for name, script := range map[string]string{
		"nft": nftStub, "ip": ipStub, "haproxy": haproxyStub, "systemctl": systemctlStub,
	} {
		write(t, filepath.Join(bin, name), script, 0o755)
	}
	write(t, r.python, pythonStub, 0o755)
	write(t, filepath.Join(r.installDir, "allowlist.py"), "", 0o644)
	write(t, filepath.Join(r.installDir, "allowlist.conf"), "b.example\na.example\n", 0o644)
	write(t, filepath.Join(r.installDir, "haproxy.cfg"), proxyTemplate, 0o644)
	write(t, filepath.Join(r.installDir, "bogons.lst"), "127.0.0.0/8\n", 0o644)
	write(t, r.proxyUnit, "[Service]\n", 0o644)
	write(t, filepath.Join(r.state, "addresses.json"), addressesJSON, 0o644)
	write(t, r.log, "", 0o644)

	t.Setenv("PATH", bin)
	t.Setenv("STUB_LOG", r.log)
	t.Setenv("STUB_STATE", r.state)
	for _, key := range []string{
		"STUB_NFT_REJECT", "STUB_NFT_LIST_FAIL", "STUB_IP_FAIL", "STUB_HAPROXY_REJECT", "STUB_DAEMON_RELOAD_FAIL",
		"STUB_PROXY_INACTIVE", "STUB_PROXY_FAIL", "STUB_ALLOWLIST_FAIL",
		"DEVVM_NET", "DEVVM_SUBNET", "DEVVM_PROXY_IP", "DEVVM_PROXY_DNS",
	} {
		t.Setenv(key, "")
	}
	return r
}

// calls returns the recorded commands that start with prefix.
func (r *rig) calls(t *testing.T, prefix string) []string {
	t.Helper()
	var calls []string
	for line := range strings.Lines(read(t, r.log)) {
		if strings.HasPrefix(line, prefix) {
			calls = append(calls, strings.TrimSuffix(line, "\n"))
		}
	}
	return calls
}

// clearCalls forgets the commands recorded so far.
func (r *rig) clearCalls(t *testing.T) {
	t.Helper()
	write(t, r.log, "", 0o644)
}

func mkdir(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	chmod(t, dir, mode)
}

// write creates path with exactly mode, whatever the umask.
func write(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	chmod(t, path, mode)
}

func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// entries returns the names in dir, including hidden temporary files.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(list))
	for _, entry := range list {
		names = append(names, entry.Name())
	}
	return names
}

func TestTrusted(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	write(t, file, "data", 0o644)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	groupWritable := filepath.Join(dir, "group")
	write(t, groupWritable, "data", 0o664)
	worldWritable := filepath.Join(dir, "world")
	write(t, worldWritable, "data", 0o646)
	openDir := filepath.Join(dir, "open")
	mkdir(t, openDir, 0o777)
	closedDir := filepath.Join(dir, "closed")
	mkdir(t, closedDir, 0o755)

	owner := host{rootUID: os.Geteuid()}
	other := host{rootUID: os.Geteuid() + 1}
	for _, tt := range []struct {
		name    string
		host    host
		path    string
		ok      bool
		missing bool
	}{
		{name: "regular file", host: owner, path: file, ok: true},
		{name: "directory", host: owner, path: closedDir, ok: true},
		{name: "missing", host: owner, path: filepath.Join(dir, "absent"), missing: true},
		{name: "symlink to a trusted file", host: owner, path: link},
		{name: "group-writable", host: owner, path: groupWritable},
		{name: "world-writable", host: owner, path: worldWritable},
		{name: "world-writable directory", host: owner, path: openDir},
		{name: "wrong owner", host: other, path: file},
		{name: "wrong owner of directory", host: other, path: closedDir},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.host.trusted(tt.path)
			if tt.ok {
				if err != nil {
					t.Fatalf("trusted(%s) = %v, want nil", tt.path, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("trusted(%s) = nil, want an error", tt.path)
			}
			// Callers tell an absent optional file from an untrusted one.
			if got := errors.Is(err, os.ErrNotExist); got != tt.missing {
				t.Errorf("trusted(%s) = %v; is not-exist = %t, want %t", tt.path, err, got, tt.missing)
			}
		})
	}
}

func TestTrustedRejectsSpecialFiles(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("cannot create a FIFO here: %v", err)
	}
	if err := (host{rootUID: os.Geteuid()}).trusted(fifo); err == nil {
		t.Error("trusted(FIFO) = nil, want an error")
	}
}

func TestTrustedDir(t *testing.T) {
	h := host{rootUID: os.Geteuid()}
	t.Run("creates missing parents", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "a", "b")
		if err := h.trustedDir(dir); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Errorf("stat %s = %v, %v; want a directory", dir, info, err)
		}
	})
	t.Run("existing writable directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "open")
		mkdir(t, dir, 0o775)
		if err := h.trustedDir(dir); err == nil {
			t.Error("trustedDir(group-writable) = nil, want an error")
		}
	})
	t.Run("symlink to a directory", func(t *testing.T) {
		root := t.TempDir()
		link := filepath.Join(root, "link")
		if err := os.Symlink(t.TempDir(), link); err != nil {
			t.Fatal(err)
		}
		if err := h.trustedDir(link); err == nil {
			t.Error("trustedDir(symlink) = nil, want an error")
		}
	})
	t.Run("path through a file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		write(t, file, "", 0o644)
		if err := h.trustedDir(filepath.Join(file, "dir")); err == nil {
			t.Error("trustedDir(under a file) = nil, want an error")
		}
	})
	t.Run("wrong owner", func(t *testing.T) {
		if err := (host{rootUID: os.Geteuid() + 1}).trustedDir(t.TempDir()); err == nil {
			t.Error("trustedDir(wrong owner) = nil, want an error")
		}
	})
}

func TestLockExcludesSecondHolderUntilReleased(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devvm.lock")
	first, err := lock(path)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("second lock while held = %v, want EWOULDBLOCK", err)
	}

	// The release is delayed so that lock finds the file held and must retry.
	// Whatever the timing, lock can only return after released is set.
	var released atomic.Bool
	timer := time.AfterFunc(250*time.Millisecond, func() {
		released.Store(true)
		first.Close()
	})
	defer timer.Stop()
	second, err := lock(path)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	defer second.Close()
	if !released.Load() {
		t.Error("lock returned while the first holder still had it")
	}
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Errorf("probe lock while the second holder has it = %v, want EWOULDBLOCK", err)
	}
}

func TestLockRefusesUnusablePath(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	write(t, target, "", 0o644)
	link := filepath.Join(dir, "link.lock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, path string }{
		{"symlink", link},
		{"missing directory", filepath.Join(dir, "absent", "devvm.lock")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, err := lock(tt.path)
			if err == nil {
				f.Close()
				t.Fatalf("lock(%s) = nil, want an error", tt.path)
			}
			if !strings.Contains(err.Error(), "open lock "+tt.path) {
				t.Errorf("lock(%s) = %v, want the path in the error", tt.path, err)
			}
		})
	}
}

func TestWriteAtomic(t *testing.T) {
	t.Run("new file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "state")
		if err := writeAtomic(path, []byte("new\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		if got := read(t, path); got != "new\n" {
			t.Errorf("content = %q, want %q", got, "new\n")
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o640 {
			t.Errorf("mode = %o, want 640", got)
		}
		if got := entries(t, dir); len(got) != 1 {
			t.Errorf("directory holds %q, want only the written file", got)
		}
	})
	t.Run("replaces content and mode", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "state")
		write(t, path, "a much longer previous value\n", 0o600)
		if err := writeAtomic(path, []byte("new\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := read(t, path); got != "new\n" {
			t.Errorf("content = %q, want %q", got, "new\n")
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o644 {
			t.Errorf("mode = %o, want 644", got)
		}
		if got := entries(t, dir); len(got) != 1 {
			t.Errorf("directory holds %q, want only the written file", got)
		}
	})
	t.Run("missing directory", func(t *testing.T) {
		if err := writeAtomic(filepath.Join(t.TempDir(), "absent", "state"), []byte("new"), 0o644); err == nil {
			t.Error("writeAtomic into a missing directory = nil, want an error")
		}
	})
	t.Run("failed replacement keeps the destination", func(t *testing.T) {
		// A non-empty directory cannot be replaced by a file, even by root.
		dir := t.TempDir()
		path := filepath.Join(dir, "state")
		mkdir(t, path, 0o755)
		write(t, filepath.Join(path, "kept"), "old\n", 0o644)
		if err := writeAtomic(path, []byte("new\n"), 0o644); err == nil {
			t.Fatal("writeAtomic over a directory = nil, want an error")
		}
		if got := read(t, filepath.Join(path, "kept")); got != "old\n" {
			t.Errorf("destination content = %q, want %q", got, "old\n")
		}
		if got := entries(t, dir); len(got) != 1 {
			t.Errorf("directory holds %q, want no temporary file", got)
		}
	})
	t.Run("read-only directory keeps the old file", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can write into a read-only directory")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "state")
		write(t, path, "old\n", 0o644)
		chmod(t, dir, 0o555)
		t.Cleanup(func() { os.Chmod(dir, 0o755) })
		if err := writeAtomic(path, []byte("new\n"), 0o644); err == nil {
			t.Fatal("writeAtomic into a read-only directory = nil, want an error")
		}
		if got := read(t, path); got != "old\n" {
			t.Errorf("content = %q, want %q", got, "old\n")
		}
		if got := entries(t, dir); len(got) != 1 {
			t.Errorf("directory holds %q, want no temporary file", got)
		}
	})
}

func TestRunUsage(t *testing.T) {
	const usage = "usage: devvm-host-network apply | firewall [--restore]\n"
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"no command", nil},
		{"unknown command", []string{"status"}},
		{"empty command", []string{""}},
		{"apply with an argument", []string{"apply", "--restore"}},
		{"unknown firewall option", []string{"firewall", "--reset"}},
		{"extra firewall argument", []string{"firewall", "--restore", "now"}},
		{"option without command", []string{"--restore"}},
		{"option before command", []string{"--restore", "firewall"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			if got := r.run(tt.args); got != 2 {
				t.Errorf("run(%q) = %d, want 2", tt.args, got)
			}
			if got := r.stderr.String(); got != usage {
				t.Errorf("stderr = %q, want %q", got, usage)
			}
			if got := r.calls(t, ""); len(got) != 0 {
				t.Errorf("commands ran before the usage error: %q", got)
			}
		})
	}
	t.Run("installed defaults", func(t *testing.T) {
		// Usage is checked before privilege, so this never reaches the host.
		if got := run([]string{"status"}); got != 2 {
			t.Errorf("run([status]) = %d, want 2", got)
		}
	})
}

func TestRunRefusesOtherUsers(t *testing.T) {
	for _, args := range [][]string{{"apply"}, {"firewall"}, {"firewall", "--restore"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			r := newRig(t)
			r.rootUID = os.Geteuid() + 1
			if got := r.run(args); got != 1 {
				t.Errorf("run(%q) = %d, want 1", args, got)
			}
			if got, want := r.stderr.String(), "devvm-host-network must run as root\n"; got != want {
				t.Errorf("stderr = %q, want %q", got, want)
			}
			if got := r.calls(t, ""); len(got) != 0 {
				t.Errorf("commands ran without privilege: %q", got)
			}
			if got := entries(t, r.etcDir); len(got) != 0 {
				t.Errorf("configuration written without privilege: %q", got)
			}
		})
	}
}

func TestRunStatus(t *testing.T) {
	for _, tt := range []struct {
		name       string
		args       []string
		env        map[string]string
		want       int
		wantStderr string
	}{
		{name: "apply", args: []string{"apply"}},
		{name: "firewall", args: []string{"firewall"}},
		{name: "restore", args: []string{"firewall", "--restore"}},
		{
			name: "child exit status is passed on", args: []string{"firewall"},
			env:  map[string]string{"STUB_NFT_REJECT": "1"},
			want: 3, wantStderr: "nft: syntax error\nload firewall policy: exit status 3\n",
		},
		{
			name: "apply passes on the firewall status", args: []string{"apply"},
			env:  map[string]string{"STUB_NFT_REJECT": "1"},
			want: 3, wantStderr: "nft: syntax error\nload firewall policy: exit status 3\n",
		},
		{
			name: "other failure", args: []string{"firewall"},
			env:  map[string]string{"DEVVM_NET": "not a bridge"},
			want: 1, wantStderr: "DEVVM_NET must be a bridge name\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			if got := r.run(tt.args); got != tt.want {
				t.Errorf("run(%q) = %d, want %d; stderr: %s", tt.args, got, tt.want, r.stderr)
			}
			if got := r.stderr.String(); got != tt.wantStderr {
				t.Errorf("stderr = %q, want %q", got, tt.wantStderr)
			}
		})
	}
}

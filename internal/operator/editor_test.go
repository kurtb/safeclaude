package operator

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func put(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func mockPath(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return bin
}

func run(t *testing.T, verb string, extra ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runAt(t, "../../vm", verb, extra...)
}

func runAt(t *testing.T, vmDir, verb string, extra ...string) (stdout, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	err = Run(ctx, append([]string{verb, "devvm-demo-12345678", "", vmDir}, extra...), nil, &out, &errOut)
	if ctx.Err() != nil {
		t.Fatalf("operator command timed out: %v; stderr: %s", ctx.Err(), &errOut)
	}
	return out.String(), errOut.String(), err
}

func TestSSHConfig(t *testing.T) {
	bin := mockPath(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := filepath.Join(home, ".ssh", "devvm", "devvm-demo-12345678")
	pub := "ssh-ed25519 " + strings.Repeat("A", 68)
	hostKey := "ssh-ed25519 " + strings.Repeat("B", 68)
	t.Setenv("TEST_PUB", pub)
	t.Setenv("TEST_HOST_KEY", hostKey)
	staging := filepath.Join(t.TempDir(), "staging")
	t.Setenv("TEST_STAGING", staging)
	put(t, filepath.Join(bin, "ssh-keygen"), `#!/bin/sh
set -eu
if [ "$1" = -lf ]; then
    [ "$2" = - ]
    IFS= read -r key
    [ "$key" = "$TEST_HOST_KEY" ]
    printf 'fingerprint output must not appear in the config\n'
else
    [ "$#" = 9 ] && [ "$1 $2 $3 $4 $6 $8" = '-q -t ed25519 -N -C -f' ]
    [ -z "$5" ] && [ -z "$7" ]
    [ ! -e "$9" ]
    (umask 077; printf 'test identity\n' > "$9")
    printf '%s test-label\n' "$TEST_PUB" > "$9.pub"
fi
`, 0o700)
	put(t, filepath.Join(bin, "incus"), `#!/bin/sh
set -eu
if [ "$1 $2" = 'file push' ]; then
    [ "$#" = 11 ] && [ "$3 $4 $5 $6 $7 $8 $9" = '--mode 0700 --uid 0 --gid 0 --' ]
    [ "${10}" = /usr/local/lib/devvm/devvm-guest ]
    [ "${11}" = "devvm-demo-12345678$(cat "$TEST_STAGING/dir")/devvm-guest" ]
    [ -z "$(cat)" ]
    [ "${TEST_PUSH_FAIL:-}" != yes ] || exit 19
    touch "$TEST_STAGING/binary"
    exit 0
fi
[ "$1 $2 $3 $4" = 'exec -T devvm-demo-12345678 --' ] || exit 23
shift 4
case "$1" in
    test)
        [ "$2 $3" = '-x /usr/local/bin/devvm-guest' ] || exit 23
        [ "${TEST_GUEST_CLI:-}" = yes ] ;;
    mkdir)
        [ "$2 $3 $4" = '-m 0700 --' ] && [ -z "$(cat)" ]
        case "$5" in /usr/local/lib/devvm-helper-*) ;; *) exit 23 ;; esac
        mkdir "$TEST_STAGING"
        printf '%s\n' "$5" > "$TEST_STAGING/dir" ;;
    rm)
        [ "$2 $3" = '-rf --' ] && [ "$4" = "$(cat "$TEST_STAGING/dir")" ]
        rm -r -- "$TEST_STAGING" ;;
    /usr/local/lib/devvm-helper-*/devvm-guest)
        [ "$1" = "$(cat "$TEST_STAGING/dir")/devvm-guest" ] && [ -f "$TEST_STAGING/binary" ]
        [ -z "$(cat)" ]
        case "$2" in
            editor-setup) [ "$#" = 3 ] && [ "$3" = "$TEST_PUB" ]
                printf '%s\n' "$TEST_HOST_KEY" ;;
            doctor) [ "$#" = 4 ] && [ "$3 $4" = 'first.test second.test' ]
                printf 'doctor output\n' ;;
            *) exit 23 ;;
        esac ;;
    /usr/local/bin/devvm-guest)
        [ "${TEST_GUEST_CLI:-}" = yes ] && [ "$2" = editor-setup ] && [ "$3" = "$TEST_PUB" ]
        printf '%s\n' "$TEST_HOST_KEY" ;;
    *) exit 23 ;;
esac
`, 0o700)

	const wantConfig = `Host devvm-demo-12345678
    User dev
    ProxyCommand incus exec -T devvm-demo-12345678 -- /usr/sbin/sshd -i -f /etc/ssh/devvm_sshd_config
    IdentityFile ~/.ssh/devvm/devvm-demo-12345678/identity
    IdentitiesOnly yes
    IdentityAgent none
    ForwardAgent no
    ForwardX11 no
    PreferredAuthentications publickey
    HostKeyAlias devvm-demo-12345678
    UserKnownHostsFile ~/.ssh/devvm/devvm-demo-12345678/known_hosts
    GlobalKnownHostsFile none
    StrictHostKeyChecking yes
    UpdateHostKeys no
`
	put(t, filepath.Join(bin, "ssh"), `#!/bin/sh
set -eu
[ "$1 $2" = "-F none" ]
shift 2
while [ "$1" = -o ]; do
    printf '    %s\n' "$2"
    shift 2
done
[ "$#" = 1 ] && [ "$1" = devvm-demo-12345678 ] || exit 1
exit 42
`, 0o700)
	for _, version := range []string{"legacy", "upgraded"} {
		t.Run(version, func(t *testing.T) {
			t.Setenv("TEST_GUEST_CLI", map[string]string{"upgraded": "yes"}[version])
			got, stderr, err := run(t, "ssh-config")
			if err != nil || stderr != "" || got != wantConfig {
				t.Fatalf("ssh-config stdout = %q, stderr = %q, err = %v; want stdout = %q", got, stderr, err, wantConfig)
			}
			got, stderr, err = run(t, "ssh")
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 42 || stderr != "" || got != strings.TrimPrefix(wantConfig, "Host devvm-demo-12345678\n") {
				t.Fatalf("ssh options = %q, stderr = %q, err = %v", got, stderr, err)
			}
			if _, err := os.Lstat(staging); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("staged helper not cleaned: %v", err)
			}
			pinPath := filepath.Join(state, "known_hosts")
			pin, err := os.ReadFile(pinPath)
			if want := "devvm-demo-12345678 " + hostKey + "\n"; err != nil || string(pin) != want {
				t.Fatalf("pin = %q, err = %v; want %q", pin, err, want)
			}
			for _, file := range []string{"identity", "identity.pub", "known_hosts", ".lock"} {
				info, err := os.Stat(filepath.Join(state, file))
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm()&0o077 != 0 {
					t.Errorf("%s is not private: %v", file, info.Mode())
				}
			}
		})
	}
	t.Run("staging failure", func(t *testing.T) {
		t.Setenv("TEST_PUSH_FAIL", "yes")
		out, _, err := run(t, "ssh-config")
		var exit *exec.ExitError
		if out != "" || !errors.As(err, &exit) || exit.ExitCode() != 19 {
			t.Fatalf("ssh-config with failed staging: output = %q, err = %v", out, err)
		}
		if _, err := os.Lstat(staging); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("helper directory not cleaned after failure: %v", err)
		}
	})
	t.Run("legacy doctor", func(t *testing.T) {
		input := filepath.Join(t.TempDir(), "input")
		put(t, input, "unused host stdin", 0o600)
		f, err := os.Open(input)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.Close(); err != nil {
				t.Error(err)
			}
		})
		var out, stderr bytes.Buffer
		c := commands{host: installedHost, name: "devvm-demo-12345678", stdin: f, stderr: &stderr}
		if err := c.guestStage(t.Context(), &out, maxDoctorOutput, "doctor", "first.test", "second.test"); err != nil || out.String() != "doctor output\n" || stderr.Len() != 0 {
			t.Fatalf("doctor output = %q, stderr = %q, err = %v", &out, &stderr, err)
		}
		if _, err := os.Lstat(staging); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staged helper not cleaned: %v", err)
		}
	})
	t.Setenv("TEST_HOST_KEY", "ssh-ed25519 "+strings.Repeat("C", 68))
	out, _, err := run(t, "ssh-config")
	if out != "" || err == nil || !strings.Contains(err.Error(), "SSH host key changed") {
		t.Fatalf("ssh-config with changed pin: output = %q, err = %v", out, err)
	}
	pin, err := os.ReadFile(filepath.Join(state, "known_hosts"))
	if want := "devvm-demo-12345678 " + hostKey + "\n"; err != nil || string(pin) != want {
		t.Fatalf("existing pin changed: pin = %q, err = %v", pin, err)
	}
}

const copyIncus = `#!/bin/sh
set -eu
if [ "$1 $2" = 'file push' ]; then
    test "$#" = 11
    test "$3 $4 $5 $6 $7 $8 $9" = '--mode 0600 --uid 1000 --gid 1001 --'
    test "${10}" = "$TEST_INPUT"
    test "${11}" = 'devvm-demo-12345678/has space'
    exit "${TEST_PUSH_EXIT:-0}"
fi
test "$1 $2 $3 $4" = 'exec -T devvm-demo-12345678 --'
shift 4
case "$1 $2 $3" in
    'test ! -e'|'test ! -L') test "$#" = 8; exec test ! "$3" "$TEST_ROOT$4" "$5" "$6" "$7" "$TEST_ROOT$8" ;;
    'test -f '*) test "$#" = 7; exec test -f "$TEST_ROOT$3" "$4" "$5" "$6" "$TEST_ROOT$7" ;;
    'id -u dev') echo 1000 ;;
    'id -g dev') echo 1001 ;;
    *) if [ "$1" = cat ] && [ "$2" = -- ] && [ "$3" = "$TEST_ODD" ]; then exec cat -- "$TEST_ROOT$3"; fi
       case "$1 $2 $3" in
        'cat -- /eight bytes') printf '12345678' ;;
        'cat -- /nine bytes') printf '123\00056789' ;;
        'cat -- /read-error') printf '123'; exit 19 ;;
        'cat -- /stream') exec cat /dev/zero ;;
        *) exit 23 ;;
    esac ;;
esac
`

const oddGuest = "/- $(false) ' *\nend"

func setupCopy(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("TEST_ROOT", root)
	t.Setenv("TEST_ODD", oddGuest)
	for _, path := range []string{"/eight bytes", "/nine bytes", "/read-error", "/stream", oddGuest} {
		put(t, root+path, "literal", 0600)
	}
	for link, target := range map[string]string{"/link": "eight bytes", "/dangling": "missing"} {
		if err := os.Symlink(target, root+link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(root+"/dir", 0700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(mockPath(t), "incus"), copyIncus, 0o700)
}

func TestCopyPull(t *testing.T) {
	setupCopy(t)
	for _, tc := range []struct {
		name, max, guest, size, wantErr string
	}{
		{name: "literal path", guest: oddGuest, size: "literal"},
		{name: "symlink", guest: "/link", wantErr: "regular guest file"},
		{name: "dangling", guest: "/dangling", wantErr: "regular guest file"},
		{name: "directory", guest: "/dir", wantErr: "regular guest file"},
		{name: "at cap", max: "8", guest: "/eight bytes", size: "12345678"},
		{name: "default cap", guest: "/nine bytes", size: "123\x0056789"},
		{name: "over cap", max: "8", guest: "/nine bytes", wantErr: "larger than DEVVM_CP_MAX (8 bytes)"},
		{name: "continuous input", max: "8", guest: "/stream", wantErr: "larger than DEVVM_CP_MAX (8 bytes)"},
		{name: "read error", max: "8", guest: "/read-error", wantErr: "pull failed; no host file was written"},
		{name: "missing file", max: "8", guest: "/missing", wantErr: "pull requires a regular guest file"},
		{name: "zero cap", max: "0", guest: "/eight bytes", wantErr: "DEVVM_CP_MAX must be"},
		{name: "negative cap", max: "-1", guest: "/eight bytes", wantErr: "DEVVM_CP_MAX must be"},
		{name: "unit suffix cap", max: "1GiB", guest: "/eight bytes", wantErr: "DEVVM_CP_MAX must be"},
		{name: "space prefixed cap", max: " 16", guest: "/eight bytes", wantErr: "DEVVM_CP_MAX must be"},
		{name: "hex cap", max: "0x10", guest: "/eight bytes", wantErr: "DEVVM_CP_MAX must be"},
		{name: "19 digit cap", max: "1234567890123456789", guest: "/eight bytes", wantErr: "DEVVM_CP_MAX must be"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEVVM_CP_MAX", tc.max)
			parent := t.TempDir()
			host := filepath.Join(parent, "new host file")
			_, stderr, err := run(t, "cp", "pull", tc.guest, host)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("pull error = %v; stderr = %q; want %q", err, stderr, tc.wantErr)
				}
				if _, err := os.Lstat(host); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("failed pull left a destination: %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("pull failed: %v; stderr = %q", err, stderr)
				}
				data, err := os.ReadFile(host)
				if err != nil || string(data) != tc.size {
					t.Fatalf("file = %q, err = %v; want %q", data, err, tc.size)
				}
				info, err := os.Stat(host)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0o600 {
					t.Fatalf("file mode = %v", info.Mode())
				}
				if _, _, err := run(t, "cp", "pull", tc.guest, host); err == nil || !strings.Contains(err.Error(), "new host file") {
					t.Fatalf("pull to existing file: err = %v", err)
				}
			}
			dirs, err := filepath.Glob(filepath.Join(parent, ".devvm-pull.*"))
			if err != nil || len(dirs) != 0 {
				t.Fatalf("staging dirs = %v, err = %v", dirs, err)
			}
		})
	}
}

func TestCopyPush(t *testing.T) {
	setupCopy(t)
	host := filepath.Join(t.TempDir(), "source file")
	put(t, host, "data", 0o600)
	t.Setenv("TEST_INPUT", host)
	for _, path := range []string{"/link", "/dangling", "/dir", oddGuest} {
		t.Run(path[1:], func(t *testing.T) {
			if _, _, err := run(t, "cp", "push", host, path); err == nil || !strings.Contains(err.Error(), "new file") {
				t.Fatalf("push to %q: %v", path, err)
			}
		})
	}
	if _, stderr, err := run(t, "cp", "push", host, "/has space"); err != nil {
		t.Fatalf("push failed: %v; stderr = %q", err, stderr)
	}
	t.Setenv("TEST_PUSH_EXIT", "19")
	_, _, err := run(t, "cp", "push", host, "/has space")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 19 {
		t.Fatalf("push err = %v; want Incus exit code 19", err)
	}
}

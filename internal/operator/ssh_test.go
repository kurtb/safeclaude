package operator

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSSHStateErrors(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	home := t.TempDir()
	state := filepath.Join(home, ".ssh", "devvm", doctorVM)
	put(t, filepath.Join(home, "file"), "", 0o600)
	if err := os.MkdirAll(filepath.Join(state, ".lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, home, want string
	}{
		{"no home", "", "resolve SSH state directory"},
		{"home is a file", filepath.Join(home, "file"), "create SSH state directory"},
		{"lock is a directory", home, "open SSH state lock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", tc.home)
			out, _, err := run(t, "ssh-config")
			if out != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ssh-config = %q, %v, want error containing %q", out, err, tc.want)
			}
		})
	}
}

func TestSSHLockFailure(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	state := t.TempDir()
	lock, err := os.Create(filepath.Join(state, ".lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	c := commands{name: doctorVM}
	if err := c.configureSSH(t.Context(), state, lock); !errors.Is(err, syscall.EBADF) || !strings.Contains(err.Error(), "lock SSH state") {
		t.Fatalf("configureSSH with closed lock = %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "identity")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("identity created without lock: %v", err)
	}
}

func TestSSHIdentityErrors(t *testing.T) {
	bin := mockPath(t)
	put(t, filepath.Join(bin, "incus"), "#!/bin/sh\nexit 23\n", 0o700)
	put(t, filepath.Join(bin, "ssh-keygen"), "#!/bin/sh\nexit \"$TEST_KEYGEN_EXIT\"\n", 0o700)
	for _, tc := range []struct {
		name, pub, keygenExit, want string
	}{
		{"generation failed", "", "17", "generate SSH identity: exit status 17"},
		{"no generated public key", "", "0", "set SSH public key permissions"},
		{"private key only", "", "", "read SSH public key"},
		{"multiple keys", "key one\nkey two", "", "invalid devvm public key"},
		{"wrong key type", "ssh-rsa something", "", "invalid devvm public key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("TEST_KEYGEN_EXIT", tc.keygenExit)
			if tc.keygenExit == "" {
				state := filepath.Join(home, ".ssh", "devvm", doctorVM)
				if err := os.MkdirAll(state, 0o700); err != nil {
					t.Fatal(err)
				}
				identity := filepath.Join(state, "identity")
				put(t, identity, "test identity", 0o600)
				if tc.pub != "" {
					put(t, identity+".pub", tc.pub, 0o600)
				}
			}
			out, _, err := run(t, "ssh-config")
			if out != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ssh-config = %q, %v, want error containing %q", out, err, tc.want)
			}
		})
	}
}

func TestSSHIdentitySymlinkLoop(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	identity := filepath.Join(t.TempDir(), "identity")
	if err := os.Symlink(identity, identity); err != nil {
		t.Fatal(err)
	}
	if _, err := (commands{}).identity(t.Context(), identity); !errors.Is(err, syscall.ELOOP) {
		t.Errorf("inspect identity = %v, want ELOOP", err)
	}
}

func TestSSHRejectsGuestKeysBeforePinning(t *testing.T) {
	bin := mockPath(t)
	put(t, filepath.Join(bin, "incus"), `#!/bin/sh
case "$5" in
    test) exit 0 ;;
    /usr/local/bin/devvm-guest) [ "$TEST_HOST_KEY" != endless ] || exec yes "$TEST_PUB"; echo "$TEST_HOST_KEY" ;;
    *) exit 23 ;;
esac
`, 0o700)
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := filepath.Join(home, ".ssh", "devvm", doctorVM)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	key := "ssh-ed25519 " + strings.Repeat("A", 68)
	t.Setenv("TEST_PUB", key)
	put(t, filepath.Join(state, "identity"), "test identity", 0o600)
	put(t, filepath.Join(state, "identity.pub"), key, 0o600)
	for _, tc := range []struct {
		name, hostKey, keygenExit, want string
	}{
		{"multiple lines", key + "\nextra", "0", "invalid guest SSH host key"},
		{"fingerprint rejected", key, "1", "invalid guest SSH host key"},
		{"endless output", "endless", "0", "set up guest SSH: guest editor-setup: output too large (over 256 bytes)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_HOST_KEY", tc.hostKey)
			put(t, filepath.Join(bin, "ssh-keygen"), "#!/bin/sh\nexit "+tc.keygenExit+"\n", 0o700)
			out, _, err := run(t, "ssh-config")
			if out != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ssh-config = %q, %v, want %q", out, err, tc.want)
			}
			if _, err := os.Stat(filepath.Join(state, "known_hosts")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unexpected host key pin: %v", err)
			}
		})
	}
}

func TestHostKeyPinErrors(t *testing.T) {
	dir := t.TempDir()
	if err := pinHostKey(dir, doctorVM, "key"); !errors.Is(err, syscall.EISDIR) {
		t.Errorf("pin over directory = %v, want EISDIR", err)
	}
	link := filepath.Join(dir, "known_hosts")
	if err := os.Symlink("missing", link); err != nil {
		t.Fatal(err)
	}
	if err := pinHostKey(link, doctorVM, "key"); !errors.Is(err, os.ErrExist) {
		t.Errorf("pin over dangling symlink = %v, want EEXIST", err)
	}
	f, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveHostKeyPin(f, "pin"); !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("pin on full filesystem = %v, want ENOSPC", err)
	}
	if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("pin file left open on write failure: %v", err)
	}
}

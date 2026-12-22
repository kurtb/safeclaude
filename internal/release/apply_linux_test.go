package release

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
)

func TestSudoRequiresReadableVerifier(t *testing.T) {
	for _, op := range []string{"open", "stat"} {
		t.Run(op, func(t *testing.T) {
			r := newReleaseRig(t)
			i := r.installer(t)
			i.openFile = func(path string, flags int, mode os.FileMode) (*os.File, error) {
				if path != "/proc/self/exe" || flags != os.O_RDONLY {
					t.Fatalf("unexpected verifier open: %q, flags %d", path, flags)
				}
				if op == "open" {
					return nil, os.ErrPermission
				}
				file, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
				return file, nil
			}
			err := i.applyWithSudo(testTag, archiveDigest, testDigest, strings.NewReader(archiveData))
			if err == nil || !strings.Contains(err.Error(), op+" running release verifier") {
				t.Fatalf("applyWithSudo = %v, want %s error", err, op)
			}
		})
	}
}

func TestRootBridge(t *testing.T) {
	const verifier = `#!/bin/bash
set -eu
[[ $(stat -c %a .) == 700 && $(stat -c %a "$0") == 700 ]]
printf '%s\n' "$@"
cat
`
	digest, err := checksum(strings.NewReader(verifier))
	if err != nil {
		t.Fatal(err)
	}
	const tag = "v1.2.3"
	archiveDigest := strings.Repeat("a", 64)
	archiveBytes := bytes.Repeat([]byte{0x1f, 0x8b, 0, '\n', 0xff}, 20000)
	for _, tt := range []struct {
		name        string
		size        int64
		digest      string
		wantFailure bool
	}{
		{"exact prefix", int64(len(verifier)), digest, false},
		{"changed verifier", int64(len(verifier)), strings.Repeat("0", 64), true},
		{"short prefix", int64(len(verifier) - 1), digest, true},
		{"archive byte in prefix", int64(len(verifier) + 1), digest, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stage := t.TempDir()
			cmd := sudoCommand(strings.NewReader(verifier), tt.size, bytes.NewReader(archiveBytes), tt.digest, tag, archiveDigest)
			// Run the fixed bridge unprivileged with a private staging parent.
			// The native installer matrix exercises real sudo on both architectures.
			args := cmd.Args[3:]
			args[1] = strings.Replace(rootBridge, "mktemp -d /var/lib/", `mktemp -d "$TEST_STAGE"/`, 1)
			if args[1] == rootBridge {
				t.Fatal("could not redirect verifier staging to the test directory")
			}
			bridge := exec.Command("/bin/bash", args...)
			bridge.Env = append(os.Environ(), "TEST_STAGE="+stage)
			bridge.Stdin = cmd.Stdin
			out, err := bridge.CombinedOutput()
			if tt.wantFailure {
				if err == nil || len(out) != 0 {
					t.Fatalf("expected silent checksum rejection, got %v, %d output bytes", err, len(out))
				}
			} else {
				if err != nil {
					t.Fatalf("bridge: %v: %.256s", err, out)
				}
				want := append([]byte("__apply\n"+tag+"\n"+archiveDigest+"\n"), archiveBytes...)
				if !bytes.Equal(out, want) {
					t.Fatal("apply arguments or archive stream changed")
				}
			}
			if entries, err := os.ReadDir(stage); err != nil || len(entries) != 0 {
				t.Fatalf("stage after bridge exit: %v, %v", entries, err)
			}
		})
	}
}

func TestApplyRequiresRoot(t *testing.T) {
	r := newReleaseRig(t)
	i := r.installer(t)
	i.rootUID = os.Geteuid() + 1
	err := i.install([]string{"__apply", testTag, archiveDigest})
	if err == nil || err.Error() != "applying a release requires root" {
		t.Fatalf("unprivileged __apply = %v", err)
	}
	assertEmpty(t, filepath.Dir(i.lockPath))
}

func TestVerifiedInstall(t *testing.T) {
	for _, tt := range []struct {
		name, previous, compare, fail, failure string
	}{
		{name: "first install"},
		{name: "upgrade truncates longer old version", previous: "v1.1.12345", compare: "1"},
		{name: "reinstall", previous: testTag, compare: "1"},
		{name: "downgrade", previous: "v2.0.0", compare: "0", failure: "a newer release (v2.0.0) was installed"},
		{name: "invalid version", previous: "garbage", failure: "invalid version in release install lock"},
		{name: "dpkg failure", previous: testTag, compare: "2", failure: "compare installed release version: exit status 2"},
		{name: "changed after verification", previous: "v1.1.0", compare: "1", fail: "changed", failure: "staged release archive checksum verification failed"},
		{name: "extraction failed", previous: "v1.1.0", compare: "1", fail: "tar", failure: "exit status 23"},
		{name: "installer failed", previous: "v1.1.0", compare: "1", fail: "install", failure: "exit status 24"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newReleaseRig(t)
			i := r.installer(t)
			r.publishRelease(t)
			// Distinguish the caller's PATH from the one used after verification.
			i.path = filepath.Join(t.TempDir(), "trusted-bin")
			if err := os.Symlink(r.bin, i.path); err != nil {
				t.Fatal(err)
			}
			t.Setenv("STUB_ROOT_PATH", i.path)
			previous := ""
			if tt.previous != "" {
				previous = tt.previous + "\n"
				if err := os.WriteFile(i.lockPath, []byte(previous), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("STUB_GH_STATUS", "0")
			t.Setenv("STUB_FAIL", tt.fail)
			t.Setenv("STUB_COMPARE", tt.compare)
			t.Setenv("STUB_PREVIOUS", strings.TrimPrefix(tt.previous, "v"))
			if tt.fail == "changed" {
				r.stub(t, "gh", "echo changed > devvm.tar.gz")
			}
			r.stub(t, "dpkg", `
test "$*" = "--compare-versions $STUB_PREVIOUS gt 1.2.3" || exit 99
exit "$STUB_COMPARE"
`)
			r.stub(t, "tar", `
echo tar >> "$STUB_ASSETS/applied"
test "$PATH" = "$STUB_ROOT_PATH"
test "$*" = "-xzf devvm.tar.gz --no-same-owner"
test "$(/usr/bin/stat -c %a .)" = 700
test "$(/usr/bin/stat -c %a devvm.tar.gz)" = 600
/usr/bin/cmp devvm.tar.gz "$STUB_ASSETS/devvm.tar.gz"
if [ "$STUB_FAIL" = tar ]; then exit 23; fi
/usr/bin/mkdir devvm
/usr/bin/cp "$PATH/install-host.sh" devvm/
`)
			r.stub(t, "install-host.sh", `
echo install >> "$STUB_ASSETS/applied"
if [ "$STUB_FAIL" = install ]; then exit 24; fi
`)
			err := i.install([]string{testTag, testCommit, testDigest})
			if tt.failure == "" && err != nil || tt.failure != "" && (err == nil || !strings.Contains(err.Error(), tt.failure)) {
				t.Fatalf("install = %v, want %q", err, tt.failure)
			}
			wantVersion, wantCalls := previous, ""
			switch {
			case tt.failure == "":
				wantVersion, wantCalls = testTag+"\n", "tar install"
			case tt.fail == "tar":
				wantCalls = "tar"
			case tt.fail == "install":
				wantCalls = "tar install"
			}
			if calls := strings.Join(lines(t, filepath.Join(r.assets, "applied")), " "); calls != wantCalls {
				t.Errorf("apply calls = %q, want %q", calls, wantCalls)
			}
			version, err := os.ReadFile(i.lockPath)
			if err != nil || string(version) != wantVersion {
				t.Errorf("remembered version = %q, %v, want %q", version, err, wantVersion)
			}
			assertEmpty(t, i.downloadDir)
			assertEmpty(t, i.stageDir)
		})
	}
}

func TestApplyLockFailures(t *testing.T) {
	for _, tt := range []struct {
		name, failure string
		prepare       func(t *testing.T, i *installer)
	}{
		{"invalid PATH", "set system path", func(t *testing.T, i *installer) {
			i.path = "invalid\x00path"
		}},
		{"symlink", "open release install lock", func(t *testing.T, i *installer) {
			if err := os.Symlink(i.lockPath+".target", i.lockPath); err != nil {
				t.Fatal(err)
			}
		}},
		{"flock failed", "lock release installer", func(t *testing.T, i *installer) {
			i.flock = func(int, int) error { return syscall.EIO }
		}},
		{"unreadable lock", "read installed release version", func(t *testing.T, i *installer) {
			i.openFile = func(path string, flags int, mode os.FileMode) (*os.File, error) {
				return os.OpenFile(path, os.O_WRONLY|os.O_CREATE, mode)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newReleaseRig(t)
			i := r.installer(t)
			tt.prepare(t, &i)
			input := strings.NewReader(archiveData)
			err := i.apply(testTag, archiveDigest, input)
			if err == nil || !strings.Contains(err.Error(), tt.failure) || input.Len() != len(archiveData) {
				t.Fatalf("apply = %v, want %q before consuming archive", err, tt.failure)
			}
			assertEmpty(t, i.stageDir)
		})
	}
}

func TestApplyRetriesInterruptedLock(t *testing.T) {
	r := newReleaseRig(t)
	i := r.installer(t)
	attempts := 0
	i.flock = func(fd, mode int) error {
		if mode != syscall.LOCK_EX {
			t.Fatalf("expected exclusive lock, got mode %d", mode)
		}
		attempts++
		if attempts == 1 {
			return syscall.EINTR
		}
		return syscall.Flock(fd, mode)
	}
	// A failed copy must release the lock for the next installation.
	err := i.apply(testTag, archiveDigest, io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(syscall.EIO)))
	if attempts != 2 || !errors.Is(err, syscall.EIO) || !strings.Contains(err.Error(), "stage release archive") {
		t.Fatalf("apply after %d attempts = %v, want read error after retry", attempts, err)
	}
	assertEmpty(t, i.stageDir)
	lock, err := os.Open(i.lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Errorf("lock still held after copy failed: %v", err)
	}
}

func TestStagingCreationFailures(t *testing.T) {
	t.Run("missing parent", func(t *testing.T) {
		r := newReleaseRig(t)
		i := r.installer(t)
		i.stageDir = filepath.Join(i.stageDir, "missing")
		err := i.apply(testTag, archiveDigest, strings.NewReader(archiveData))
		if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "create root release staging directory") {
			t.Errorf("apply = %v, want staging error", err)
		}
	})
	t.Run("archive already exists", func(t *testing.T) {
		r := newReleaseRig(t)
		i := r.installer(t)
		i.openFile = func(path string, flags int, mode os.FileMode) (*os.File, error) {
			if filepath.Base(path) == archive {
				if err := os.WriteFile(path, []byte("existing"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			return os.OpenFile(path, flags, mode)
		}
		err := i.apply(testTag, archiveDigest, strings.NewReader(archiveData))
		if !errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), "create staged release archive") {
			t.Errorf("apply = %v, want exclusive creation failure", err)
		}
		assertEmpty(t, i.stageDir)
	})
}

type truncateFailure struct{ *os.File }

func (truncateFailure) Truncate(int64) error { return syscall.EIO }

func TestRememberVersionFailures(t *testing.T) {
	lock, err := os.CreateTemp(t.TempDir(), "lock")
	if err != nil {
		t.Fatal(err)
	}
	if err := rememberVersion(truncateFailure{lock}, testTag); !errors.Is(err, syscall.EIO) ||
		!strings.Contains(err.Error(), "truncate installed release version") {
		t.Errorf("truncate failure = %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rememberVersion(lock, testTag); !errors.Is(err, os.ErrClosed) ||
		!strings.Contains(err.Error(), "remember installed release version") {
		t.Errorf("write failure = %v", err)
	}
}

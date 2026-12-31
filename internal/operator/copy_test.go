package operator

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kurtb/safeclaude/internal/incus"
)

func TestCopyUsage(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing destination", []string{"push", "file"}},
		{"bad direction", []string{"get", "/file", "file"}},
		{"relative guest path", []string{"pull", "file", "file"}},
		{"guest directory", []string{"push", "file", "/dir/"}},
		{"host directory", []string{"pull", "/file", "dir/"}},
		{"stdin", []string{"push", "-", "/file"}},
		{"empty path", []string{"pull", "/file", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := run(t, "cp", tc.args...); err == nil || err.Error() != copyUsage {
				t.Errorf("cp %q = %v, want usage error", tc.args, err)
			}
		})
	}
}

func TestCopyPushErrors(t *testing.T) {
	bin := mockPath(t)
	put(t, filepath.Join(bin, "incus"), `#!/bin/sh
case "$5 $6" in
	"test !") exit 0 ;;
	"id -u") echo 1000; exit "$TEST_UID_EXIT" ;;
	"id -g") [ "$TEST_GID" != endless ] || exec yes 1001; echo "$TEST_GID"; exit "$TEST_GID_EXIT" ;;
	*) exit 23 ;;
esac
`, 0o700)
	dir := t.TempDir()
	host := filepath.Join(dir, "file")
	put(t, host, "data", 0o600)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(host, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, source, uidExit, gidExit, gid, want string
	}{
		{"host symlink", link, "0", "0", "1001", "regular host file"},
		{"UID unavailable", host, "17", "0", "1001", "read guest dev UID: exit status 17"},
		{"GID unavailable", host, "0", "18", "1001", "read guest dev GID: exit status 18"},
		{"malformed GID", host, "0", "0", "1 2", "invalid guest dev UID/GID"},
		{"endless GID", host, "0", "0", "endless", "read guest dev GID: output too large (over 32 bytes)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_UID_EXIT", tc.uidExit)
			t.Setenv("TEST_GID_EXIT", tc.gidExit)
			t.Setenv("TEST_GID", tc.gid)
			if _, _, err := run(t, "cp", "push", tc.source, "/file"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("push = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestPullHostErrors(t *testing.T) {
	setupCopy(t)
	t.Setenv("DEVVM_CP_MAX", "")
	t.Chdir(t.TempDir())
	put(t, "file", "original", 0o600)
	for _, tc := range []struct {
		name, path, want string
	}{
		{"parent is a file", "file/dest", "inspect pull destination"},
		{"missing parent", "missing/dest", "create private pull directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := run(t, "cp", "pull", "/eight bytes", tc.path); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("pull to %q = %v, want %q", tc.path, err, tc.want)
			}
		})
	}
	if err := (commands{}).stagePull(t.Context(), "file", nil, 8); !errors.Is(err, os.ErrExist) {
		t.Errorf("stage over existing file = %v, want EEXIST", err)
	}
	if data, err := os.ReadFile("file"); err != nil || string(data) != "original" {
		t.Errorf("original file = %q, %v", data, err)
	}
}

func TestPullDestinationAppearsDuringTransfer(t *testing.T) {
	bin := mockPath(t)
	put(t, filepath.Join(bin, "incus"), `#!/bin/sh
case "$5" in
	test) exit 0 ;;
	cat) printf original > dest; printf guest ;;
	*) exit 23 ;;
esac
`, 0o700)
	t.Chdir(t.TempDir())
	t.Setenv("DEVVM_CP_MAX", "")
	_, _, err := run(t, "cp", "pull", "/file", "dest")
	if !errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), "publish pulled file") {
		t.Errorf("racing pull = %v, want publish failure", err)
	}
	if data, err := os.ReadFile("dest"); err != nil || string(data) != "original" {
		t.Errorf("destination = %q, %v", data, err)
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 1 {
		t.Errorf("staging directory left behind: %v, %v", entries, err)
	}
}

func TestReceiveErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	for _, tc := range []struct {
		name   string
		stdout io.Writer
	}{
		{"stdout already attached", io.Discard},
		{"cannot start Incus", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), missing)
			cmd.Stdout = tc.stdout
			err := receive(cmd, io.Discard, 8)
			if err == nil || !strings.HasPrefix(err.Error(), "pull failed; no host file was written: ") || errors.Is(err, os.ErrNotExist) != (tc.stdout == nil) {
				t.Errorf("receive() = %v", err)
			}
		})
	}
}

func TestCopyLimitedErrors(t *testing.T) {
	stub := filepath.Join(t.TempDir(), "incus")
	put(t, stub, "#!/bin/sh\nexec cat /dev/zero\n", 0o700)
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { full.Close() })
	for _, tc := range []struct {
		name, path string
		stdout     io.Writer
		dst        io.Writer
		want       string
	}{
		{"stdout already attached", stub, io.Discard, io.Discard, "exec: Stdout already set"},
		{"cannot start", filepath.Join(t.TempDir(), "missing"), nil, io.Discard, "no such file or directory"},
		{"write failure", stub, nil, full, "no space left on device"},
		{"output too large", stub, nil, io.Discard, "output too large (over 8 bytes)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, tc.path)
			cmd.Stdout = tc.stdout
			err := incus.CopyLimited(cmd, tc.dst, 8)
			if err == nil || !strings.Contains(err.Error(), tc.want) || ctx.Err() != nil {
				t.Errorf("CopyLimited() = %v, context = %v, want %q", err, ctx.Err(), tc.want)
			}
		})
	}
}

func TestReceiveStopsOnWriteFailure(t *testing.T) {
	stub := filepath.Join(t.TempDir(), "incus")
	put(t, stub, "#!/bin/sh\nexec cat /dev/zero\n", 0o700)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, stub)
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = receive(cmd, full, 1<<20)
	if closeErr := full.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err == nil || err.Error() != "pull failed; no host file was written" || ctx.Err() != nil || cmd.ProcessState == nil {
		t.Fatalf("receive() = %v, context = %v, process state = %v", err, ctx.Err(), cmd.ProcessState)
	}
	if err := incus.Kill(cmd.Process); err != nil {
		t.Errorf("Kill on completed transfer = %v", err)
	}
}

func TestArchive(t *testing.T) {
	bin := mockPath(t)
	put(t, filepath.Join(bin, "incus"), `#!/bin/sh
set -eu
[ "$1 $2 $3 $4 $5 $6 $7 $8" = "exec -T devvm-demo-12345678 -- runuser -u dev --" ]
shift 8
[ "$#" = 7 ]
[ "$1 $2 $3 $4" = "tar -czf - -C" ]
[ "$5" = "/build output/" ]
[ "$6 $7" = "-- ." ]
printf archive
exit "$TAR_STATUS"
`, 0o700)
	for _, tc := range []struct {
		name, limit, status string
		success             bool
	}{
		{"complete", "7", "0", true},
		{"over cap", "6", "0", false},
		{"tar failed", "7", "1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEVVM_CP_MAX", tc.limit)
			t.Setenv("TAR_STATUS", tc.status)
			dir := t.TempDir()
			dst := filepath.Join(dir, "build.tar.gz")
			_, _, err := run(t, "cp", "archive", "/build output/", dst)
			if (err == nil) != tc.success {
				t.Fatalf("archive: %v", err)
			}
			if !tc.success {
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
					t.Fatalf("leftovers = %v, err = %v", entries, err)
				}
				return
			}
			if data, err := os.ReadFile(dst); err != nil || string(data) != "archive" {
				t.Fatalf("archive = %q, err = %v", data, err)
			}
		})
	}
}

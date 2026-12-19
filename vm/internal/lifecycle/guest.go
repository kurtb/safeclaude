package lifecycle

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

const installedGuest = "/usr/local/bin/devvm-guest"

func openGuestBinary(vmDir string) (*os.File, error) {
	for _, path := range []string{
		filepath.Join(vmDir, "devvm-guest"),
		filepath.Join(vmDir, "bin", "linux-"+runtime.GOARCH, "devvm-guest"),
	} {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("check guest setup binary: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("guest setup binary is not a regular file: %s", path)
		}
		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open guest setup binary: %w", err)
		}
		return file, nil
	}
	return nil, errors.New("missing devvm-guest; install the matching SafeClaude release or build the guest binary from this checkout")
}

func (d driver) installGuestBase(payload *os.File) (err error) {
	// Choose the path on the host; never use guest output to construct a path.
	dir := "/usr/local/lib/devvm-setup-" + rand.Text()
	if cause := context.Cause(d.ctx); cause != nil {
		return cause
	}
	// Wait for mkdir even on interrupt so we only remove a directory we created.
	stage := d
	stage.stdout = io.Discard
	if err := stage.protectedIncus(30*time.Second, "exec", d.name, "-T", "--", "mkdir", "-m", "0700", "--", dir); err != nil {
		return fmt.Errorf("create guest setup directory: %w", err)
	}
	defer func() {
		if cleanupErr := stage.protectedIncus(10*time.Second, "exec", d.name, "-T", "--", "rm", "-rf", "--", dir); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove guest setup directory: %w", cleanupErr))
		}
	}()

	// Push the already-open distribution executable, not a re-opened path or caller stdin.
	binary := dir + "/devvm-guest"
	if err := d.command(payload, io.Discard, d.stderr, d.incusPath, "file", "push",
		"--mode", "0700", "--uid", "0", "--gid", "0", "--", "-", d.name+binary); err != nil {
		return fmt.Errorf("stage guest setup binary: %w", err)
	}
	return d.incus("exec", d.name, "-T", "--", binary, "setup")
}

func (d driver) runGuestLifecycle(verb string) error {
	return d.incus("exec", d.name, "-T", "--", installedGuest, verb)
}

func (d driver) upgrade() error {
	if err := d.command(nil, io.Discard, d.stderr, d.incusPath, "info", d.name); err != nil {
		return err
	}
	payload, err := openGuestBinary(d.vmDir)
	if err != nil {
		return err
	}
	defer payload.Close()
	if _, err := d.start(false); err != nil {
		return err
	}
	ctx, stop := operationContext(d.ctx, "guest upgrade")
	defer stop()
	d.ctx = ctx
	if err := d.installGuestBase(payload); err != nil {
		return err
	}
	// Setup skips tools already installed. Upgrade them in place, preserving the
	// guest's installed Docker package family and the unprivileged Claude user.
	return d.runGuestLifecycle("upgrade")
}

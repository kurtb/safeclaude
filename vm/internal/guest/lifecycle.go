package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/kurtb/safeclaude/vm/internal/devlogin"
)

func (g *guest) upgrade(ctx context.Context) error {
	if g.euid != 0 {
		return errors.New("guest upgrade requires root")
	}
	probe := *g
	probe.in, probe.errOut = nil, io.Discard
	args := []string{"install", "-y", "--only-upgrade"}
	for _, pkg := range []string{"docker-ce", "docker-ce-cli", "containerd.io", "docker-buildx-plugin", "docker-compose-plugin", "docker.io"} {
		status, err := probe.output(ctx, "dpkg-query", "-W", "-f=${db:Status-Status}", pkg)
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				continue
			}
			return fmt.Errorf("check installed package %s: %w", pkg, err)
		}
		if status == "installed" {
			args = append(args, pkg)
		}
	}
	if len(args) > 3 {
		if err := g.withEnv(noninteractive).run(ctx, "apt-get", args...); err != nil {
			return err
		}
	}
	return g.run(ctx, "su", devlogin.Args(guestBin, "update-claude")...)
}

func (g *guest) sanitizeImage(ctx context.Context, root string) error {
	if g.euid != 0 {
		return errors.New("image sanitization requires root")
	}
	if err := g.run(ctx, "systemctl", "stop", "docker.socket", "docker.service", "containerd.service", "systemd-random-seed.service"); err != nil {
		return err
	}
	for _, dir := range []string{"var/lib/docker", "var/lib/containerd"} {
		if err := os.RemoveAll(filepath.Join(root, dir)); err != nil {
			return err
		}
	}
	for _, file := range []string{"etc/docker/key.json", "var/lib/dbus/machine-id", "var/lib/systemd/random-seed"} {
		if err := unlinkImageFile(filepath.Join(root, file)); err != nil {
			return err
		}
	}
	if err := removeImageEntries(filepath.Join(root, "etc/ssh"), "ssh_host_", unlinkImageFile); err != nil {
		return err
	}
	for _, file := range []string{"root/.bash_history", "home/dev/.bash_history"} {
		if err := unlinkImageFile(filepath.Join(root, file)); err != nil {
			return err
		}
	}
	if err := g.run(ctx, "apt-get", "clean"); err != nil {
		return err
	}
	if err := removeImageEntries(filepath.Join(root, "var/lib/apt/lists"), "", os.RemoveAll); err != nil {
		return err
	}
	if err := g.run(ctx, "cloud-init", "clean", "--logs", "--seed", "--machine-id"); err != nil {
		return err
	}
	if err := g.run(ctx, "sync"); err != nil {
		return err
	}
	return g.run(ctx, "fstrim", "--quiet-unsupported", root)
}

func unlinkImageFile(path string) error {
	if err := syscall.Unlink(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return &os.PathError{Op: "unlink", Path: path, Err: err}
	}
	return nil
}

func removeImageEntries(dir, prefix string, remove func(string) error) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".") && strings.HasPrefix(name, prefix) {
			if err := remove(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Command package-vm builds release assets from HEAD:vm using Git and GNU tar.
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

func main() {
	if len(os.Args) != 2 || os.Args[1] == "" {
		fmt.Fprintln(os.Stderr, "usage: go run -C vm ./test/package-vm OUTPUT_DIRECTORY")
		os.Exit(2)
	}
	syscall.Umask(0022)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	done := make(chan error, 1)
	go func() { done <- run(ctx, os.Args[1]) }()
	select {
	case sig := <-signals:
		cancel()
		if err := <-done; err != nil {
			fmt.Fprintln(os.Stderr, "package-vm:", err)
		}
		os.Exit(128 + int(sig.(syscall.Signal)))
	case err := <-done:
		if err == nil {
			return
		}
		fmt.Fprintln(os.Stderr, "package-vm:", err)
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.ExitCode())
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, output string) (err error) {
	dest, err := filepath.Abs(output)
	if err != nil {
		return err
	}
	info, err := os.Stat(dest)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dest)
	}

	show := exec.CommandContext(ctx, "git", "show", "-s", "--format=%H %ct", "HEAD")
	show.Stderr = os.Stderr
	metadata, err := show.Output()
	if err != nil {
		return fmt.Errorf("read HEAD: %w", err)
	}
	commit, mtime, ok := strings.Cut(strings.TrimSpace(string(metadata)), " ")
	if !ok {
		return errors.New("missing commit timestamp")
	}

	tmp, err := filepath.Abs(os.TempDir())
	if err != nil {
		return err
	}
	stage, err := os.MkdirTemp(tmp, "package-vm-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(stage)) }()
	if err := stageSource(ctx, stage, commit); err != nil {
		return err
	}
	vm := filepath.Join(stage, "devvm")
	if err := buildAssets(ctx, vm, dest); err != nil {
		return err
	}

	archive := filepath.Join(dest, "devvm.tar.gz")
	if err := command(exec.CommandContext(ctx, "tar", "--sort=name", "--mtime=@"+mtime, "--owner=0", "--group=0", "--numeric-owner", "-C", stage, "-czf", archive, "devvm")); err != nil {
		return err
	}
	installer, err := os.ReadFile(filepath.Join(vm, "install.sh"))
	if err != nil {
		return err
	}
	script := filepath.Join(dest, "install.sh")
	if err := os.WriteFile(script, installer, 0755); err != nil {
		return err
	}
	if err := os.Chmod(script, 0755); err != nil {
		return err
	}
	return checksum(archive)
}

func stageSource(ctx context.Context, stage, commit string) error {
	root := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel")
	root.Stderr = os.Stderr
	repo, err := root.Output()
	if err != nil {
		return fmt.Errorf("locate repository: %w", err)
	}
	source := filepath.Join(stage, "source.tar")
	if err := command(exec.CommandContext(ctx, "git", "-C", strings.TrimSuffix(string(repo), "\n"), "archive", "--prefix=devvm/", "--output="+source, commit+":vm")); err != nil {
		return err
	}
	if err := command(exec.CommandContext(ctx, "tar", "-xf", source, "-C", stage)); err != nil {
		return err
	}
	vm := filepath.Join(stage, "devvm")
	for _, path := range []string{
		"test", "drivers/linux-incus.sh", "drivers/incus-editor.sh",
		"lib/doctor.sh", "lib/guest-doctor.sh", "lib/guest-editor-setup.sh",
		"lib/host-egress.sh", "lib/host-firewall.sh", "host/install-egress.sh", "host/install-packages.sh",
	} {
		if err := os.RemoveAll(filepath.Join(vm, path)); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(vm, ".release-bundle"), nil, 0644)
}

func buildAssets(ctx context.Context, vm, dest string) error {
	for _, arch := range []string{"amd64", "arm64"} {
		bin := "bin/linux-" + arch + "/"
		if err := os.MkdirAll(filepath.Join(vm, bin), 0755); err != nil {
			return err
		}
		if err := build(ctx, vm, arch, "-o", bin, "./cmd/devvm", "./cmd/devvm-host-network", "./cmd/devvm-guest"); err != nil {
			return err
		}
		if err := build(ctx, vm, arch, "-ldflags=-s -w", "-o", filepath.Join(dest, "devvm-release-linux-"+arch), "./cmd/devvm-release"); err != nil {
			return err
		}
	}
	return nil
}

func build(ctx context.Context, vm, arch string, args ...string) error {
	flags := []string{"build", "-trimpath", "-buildvcs=false", "-mod=readonly"}
	cmd := exec.CommandContext(ctx, "go", append(flags, args...)...)
	cmd.Dir = vm
	cmd.Env = append(cmd.Environ(), "GOTOOLCHAIN=local", "GOWORK=off", "CGO_ENABLED=0", "GOOS=linux",
		"GOARCH="+arch, "GOTMPDIR="+filepath.Dir(vm))
	return command(cmd)
}

func command(cmd *exec.Cmd) error {
	// Include compiler and compressor children when cancelling a build.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", cmd, err)
	}
	return nil
}

func checksum(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	line := fmt.Sprintf("%x  %s\n", h.Sum(nil), filepath.Base(path))
	return os.WriteFile(path+".sha256", []byte(line), 0644)
}

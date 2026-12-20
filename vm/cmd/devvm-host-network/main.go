// devvm-host-network applies the host policy, or restores it before Incus starts.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

type host struct {
	installDir, etcDir, runDir, proxyUnit string
	stdout, stderr                        io.Writer
	rootUID                               int    // uid that must run the command and own trusted files; 0 outside tests
	python                                string // interpreter that runs allowlist.py; /usr/bin/python3 outside tests
}

func main() {
	// Old units and drivers may still invoke the installed compatibility copies.
	// Use the executable itself rather than a caller-controlled argv[0].
	path, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "resolve network command:", err)
		os.Exit(1)
	}
	args := os.Args[1:]
	switch filepath.Base(path) {
	case "host-egress.sh":
		args = append([]string{"apply"}, args...)
	case "host-firewall.sh":
		args = append([]string{"firewall"}, args...)
	}
	os.Exit(run(args))
}

func run(args []string) int {
	h := host{
		installDir: "/usr/local/lib/devvm",
		etcDir:     "/etc/devvm",
		runDir:     "/run",
		proxyUnit:  "/etc/systemd/system/devvm-proxy.service",
		stdout:     os.Stdout,
		stderr:     os.Stderr,
		python:     "/usr/bin/python3",
	}
	return h.run(args)
}

func (h host) run(args []string) int {
	apply := len(args) == 1 && args[0] == "apply"
	firewall := len(args) == 1 && args[0] == "firewall"
	restore := len(args) == 2 && args[0] == "firewall" && args[1] == "--restore"
	if !apply && !firewall && !restore {
		fmt.Fprintln(h.stderr, "usage: devvm-host-network apply | firewall [--restore]")
		return 2
	}
	if os.Geteuid() != h.rootUID {
		fmt.Fprintln(h.stderr, "devvm-host-network must run as root")
		return 1
	}
	var err error
	if apply {
		err = h.apply()
	} else {
		err = h.firewall(restore)
	}
	if err != nil {
		fmt.Fprintln(h.stderr, err)
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() > 0 {
			return exitErr.ExitCode()
		}
		return 1
	}
	return 0
}

func command(stdout, stderr io.Writer, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd.Run()
}

func (h host) trusted(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(h.rootUID) || info.Mode().Perm()&0o022 != 0 ||
		(!info.IsDir() && !info.Mode().IsRegular()) {
		return fmt.Errorf("%s must be root-owned, not group/world-writable, and not a symlink", path)
	}
	return nil
}

func (h host) trustedDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return h.trusted(dir)
}

func lock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	deadline := time.Now().Add(120 * time.Second)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("acquire lock %s: %w", path, err)
		}
		if !time.Now().Before(deadline) {
			f.Close()
			return nil, fmt.Errorf("another devvm operation holds %s (waited 120s)", path)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = f.Chmod(mode)
	if err == nil {
		_, err = f.Write(data)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

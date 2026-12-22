// Package hostnet applies the host policy, or restores it before Incus starts.
package hostnet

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
	rootUID                               int // uid that must run the command and own trusted files; 0 outside tests
}

// Run dispatches the installed network operations after checking privileges.
func Run(args []string) int {
	h := host{
		installDir: "/usr/local/lib/devvm",
		etcDir:     "/etc/devvm",
		runDir:     "/run",
		proxyUnit:  "/etc/systemd/system/devvm-proxy.service",
		stdout:     os.Stdout,
		stderr:     os.Stderr,
	}
	return h.run(args)
}

func (h host) run(args []string) int {
	apply := len(args) == 1 && args[0] == "apply"
	firewall := len(args) == 1 && args[0] == "firewall"
	restore := len(args) == 2 && args[0] == "firewall" && args[1] == "--restore"
	dns := len(args) == 2 && args[0] == "dns"
	usage := len(args) == 2 && args[0] == "usage"
	if !apply && !firewall && !restore && !dns && !usage {
		fmt.Fprintln(h.stderr, "usage: devvm-host-network apply | firewall [--restore] | dns UPSTREAM | usage BRIDGE_CIDR")
		return 2
	}
	if os.Geteuid() != h.rootUID {
		fmt.Fprintln(h.stderr, "devvm-host-network must run as root")
		return 1
	}
	var err error
	switch {
	case usage, dns:
		var result string
		if dns {
			result, err = DNSConfig(h.installDir, h.etcDir, uint32(h.rootUID), args[1])
		} else {
			applied := filepath.Join(h.runDir, "devvm-proxy-applied")
			if err = h.trusted(applied); err == nil {
				result, err = proxyUsage(applied, args[1])
			}
		}
		if err == nil {
			fmt.Fprintln(h.stdout, result)
		}
	case apply:
		err = h.apply()
	default:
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
	return lockUntil(path, time.Now().Add(120*time.Second))
}

func lockUntil(path string, deadline time.Time) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	if err := acquire(f, deadline); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func acquire(f *os.File, deadline time.Time) error {
	path := f.Name()
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return fmt.Errorf("acquire lock %s: %w", path, err)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("another devvm operation holds %s (waited 120s)", path)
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
	return publish(f, path, data, mode)
}

func publish(f *os.File, path string, data []byte, mode os.FileMode) error {
	err := f.Chmod(mode)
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

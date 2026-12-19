// Package hostinstall provisions the Linux host from a trusted VM bundle.
package hostinstall

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const usage = "usage: install-host.sh [--check | --skip-packages]"

type installer struct {
	src, binDir, root string
	uid               int
	stdout, stderr    io.Writer
	run               func(io.Writer, []string, string, ...string) error
	hasCommand        func(string) bool
}

// Run handles the private installer command with SOURCE BINDIR
// [--check | --skip-packages]. The wrapper selects the architecture's binaries
// or builds them from a trusted checkout before invoking Run.
func Run(args []string, stdout, stderr io.Writer) int {
	i := installer{
		uid:    os.Geteuid(),
		stdout: stdout,
		stderr: stderr,
		run: func(out io.Writer, env []string, name string, args ...string) error {
			cmd := exec.Command(name, args...)
			cmd.Stdout = out
			cmd.Stderr = stderr
			cmd.Stdin = os.Stdin
			if len(env) > 0 {
				cmd.Env = append(os.Environ(), env...)
			}
			if err := cmd.Run(); err != nil {
				if _, ok := err.(*exec.ExitError); ok {
					return err
				}
				return fmt.Errorf("%s: %w", name, err)
			}
			return nil
		},
		hasCommand: func(name string) bool {
			_, err := exec.LookPath(name)
			return err == nil
		},
	}
	return i.runHost(args)
}

func (i *installer) runHost(args []string) int {
	if len(args) < 2 || len(args) > 3 || args[0] == "" || args[1] == "" {
		fmt.Fprintln(i.stderr, usage)
		return 2
	}
	i.src, i.binDir = args[0], args[1]
	var mode string
	if len(args) == 3 {
		mode = args[2]
		if mode != "--check" && mode != "--skip-packages" {
			fmt.Fprintln(i.stderr, usage)
			return 2
		}
	}
	if mode != "--check" && i.uid != 0 {
		fmt.Fprintln(i.stderr, "run as root: sudo ./install-host.sh")
		return 1
	}
	if err := i.install(mode); err != nil {
		// A bare child exit has already had its diagnostics forwarded.
		if _, reported := err.(*exec.ExitError); !reported {
			fmt.Fprintln(i.stderr, err)
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				return 128 + int(status.Signal())
			}
			return exit.ExitCode()
		}
		return 1
	}
	return 0
}

func (i *installer) install(mode string) error {
	if mode == "" {
		if err := i.installPackages(); err != nil {
			return err
		}
	}
	fmt.Fprintln(i.stdout, "Checking installed packages against local APT indexes (run sudo apt update first).")
	if err := i.preflight(); err != nil || mode == "--check" {
		return err
	}
	if err := i.installRuntime(); err != nil {
		return err
	}
	fmt.Fprintf(i.stdout, "Installed %s; from a project directory, run: devvm\n", launcher)
	pools, err := i.output("incus", "storage", "list", "--format", "csv", "-c", "n")
	if err != nil {
		fmt.Fprintln(i.stderr, "Could not inspect Incus storage. Check the daemon with: sudo incus info")
	} else if strings.TrimRight(pools, "\n") == "" {
		fmt.Fprintln(i.stdout, "Initialize storage for your first VM with: sudo incus admin init --minimal")
	}
	fmt.Fprintln(i.stdout, "Apply egress now with: devvm allow --refresh   (or the next 'devvm up').")
	return nil
}

func (i *installer) path(name string) string {
	if i.root == "" {
		return name
	}
	return filepath.Join(i.root, name)
}

func (i *installer) command(name string, args ...string) error {
	return i.run(i.stdout, nil, name, args...)
}

func (i *installer) output(name string, args ...string) (string, error) {
	var out bytes.Buffer
	err := i.run(&out, nil, name, args...)
	return out.String(), err
}

func (i *installer) installFile(src, dest, mode string) error {
	return publish(dest, func(staged string) error {
		return i.command("install", "-T", "-o", "root", "-g", "root", "-m", mode, "--", src, staged)
	})
}

func publish(dest string, stage func(string) error) (err error) {
	// Same-directory staging keeps published files intact even if interrupted.
	work, err := os.MkdirTemp(filepath.Dir(dest), ".devvm-install-")
	if err != nil {
		return fmt.Errorf("stage %s: %w", dest, err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(work); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}()
	staged := filepath.Join(work, filepath.Base(dest))
	if err := stage(staged); err != nil {
		return err
	}
	if err := os.Rename(staged, dest); err != nil {
		return fmt.Errorf("replace %s: %w", dest, err)
	}
	return nil
}

func (i *installer) makeDir(path string) error {
	return i.command("install", "-d", "-o", "root", "-g", "root", "-m", "0755", "--", path)
}

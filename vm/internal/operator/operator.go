package operator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

type commands struct {
	ctx            context.Context
	name, vmDir    string
	stdin          *os.File
	stdout, stderr io.Writer
}

// ErrChecksFailed means doctor already printed the failed checks.
var ErrChecksFailed = errors.New("doctor checks failed")

var instanceName = regexp.MustCompile(`^devvm-[a-z0-9-]+$`)

// Run runs an operator command with VERB NAME REPO VMDIR [ARGS...].
func Run(ctx context.Context, args []string, stdin *os.File, stdout, stderr io.Writer) error {
	if len(args) < 4 {
		return errors.New("expected an operator verb, instance name and VM directory")
	}
	if !instanceName.MatchString(args[1]) {
		return errors.New("invalid devvm instance name")
	}
	c := commands{ctx: ctx, name: args[1], vmDir: args[3], stdin: stdin, stdout: stdout, stderr: stderr}
	switch args[0] {
	case "ssh-config":
		return c.sshConfig(args[4:])
	case "cp":
		return c.copyFile(args[4:])
	case "doctor":
		if len(args) != 4 {
			return errors.New("usage: devvm doctor [--name NAME]")
		}
		if _, err := exec.LookPath("incus"); err != nil {
			if errors.Is(err, exec.ErrNotFound) {
				return errors.New("incus not installed")
			}
			return err
		}
		return c.doctor()
	default:
		return fmt.Errorf("unknown operator command: %s", args[0])
	}
}

func (c commands) command(name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(c.ctx, name, args...)
	if c.stdin != nil {
		cmd.Stdin = c.stdin
	}
	cmd.Stdout, cmd.Stderr = c.stdout, c.stderr
	return cmd
}

func (c commands) guest(args ...string) *exec.Cmd {
	return c.command("incus", append([]string{"exec", "-T", c.name, "--"}, args...)...)
}

func (c commands) guestStage(stage, legacy string, args ...string) (*exec.Cmd, error) {
	const guestCLI = "/usr/local/bin/devvm-guest"
	probe := c.guest("test", "-x", guestCLI)
	probe.Stdin, probe.Stdout = nil, io.Discard
	err := probe.Run()
	if err == nil {
		cmd := c.guest(append([]string{guestCLI, stage}, args...)...)
		cmd.Stdin = nil
		return cmd, nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return nil, fmt.Errorf("check guest CLI: %w", err)
	}
	// Pre-port guests don't have the installed guest command yet.
	script, err := os.ReadFile(filepath.Join(c.vmDir, "lib", legacy))
	if err != nil {
		return nil, fmt.Errorf("read guest %s script: %w", stage, err)
	}
	cmd := c.guest(append([]string{"bash", "-s", "--"}, args...)...)
	cmd.Stdin = bytes.NewReader(script)
	return cmd, nil
}

func output(cmd *exec.Cmd) (string, error) {
	cmd.Stdout = nil
	out, err := cmd.Output()
	return strings.TrimRight(string(out), "\n"), err
}

func combinedOutput(cmd *exec.Cmd) (string, error) {
	cmd.Stdout, cmd.Stderr = nil, nil
	out, err := cmd.CombinedOutput()
	return strings.TrimRight(string(out), "\n"), err
}

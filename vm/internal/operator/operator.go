package operator

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/kurtb/safeclaude/vm/internal/incus"
)

type commands struct {
	ctx            context.Context
	cli            incus.Client // zero value: incus on PATH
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
		if _, err := incus.Find(); err != nil {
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

// incus returns an unstarted Incus command attached to the caller's streams.
func (c commands) incus(args ...string) *exec.Cmd {
	return c.command(c.cli.Path(), args...)
}

func (c commands) guest(args ...string) *exec.Cmd {
	return c.incus(append([]string{"exec", "-T", c.name, "--"}, args...)...)
}

func (c commands) guestStage(stdout io.Writer, stage string, args ...string) error {
	const guestCLI = "/usr/local/bin/devvm-guest"
	probe := c.guest("test", "-x", guestCLI)
	probe.Stdin, probe.Stdout = nil, io.Discard
	err := probe.Run()
	if err == nil {
		return c.runGuestStage(stdout, guestCLI, stage, args...)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return fmt.Errorf("check guest CLI: %w", err)
	}
	return c.stageGuestHelper(stdout, stage, args...)
}

func (c commands) stageGuestHelper(stdout io.Writer, stage string, args ...string) (err error) {
	dir := "/usr/local/lib/devvm-helper-" + rand.Text()
	mkdir := c.guest("mkdir", "-m", "0700", "--", dir)
	mkdir.Stdin, mkdir.Stdout = nil, io.Discard
	if err := mkdir.Run(); err != nil {
		return fmt.Errorf("create private guest helper directory: %w", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), 10*time.Second)
		defer cancel()
		c.ctx = ctx
		cleanup := c.guest("rm", "-rf", "--", dir)
		cleanup.Stdin, cleanup.Stdout = nil, io.Discard
		if cleanupErr := cleanup.Run(); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove temporary guest helper: %w", cleanupErr))
		}
	}()
	binary := dir + "/devvm-guest"
	// Only copy the host-installed distribution binary, not checkout files or stdin.
	push := c.incus("file", "push", "--mode", "0700", "--uid", "0", "--gid", "0", "--", installedDir+"/devvm-guest", c.name+binary)
	push.Stdin, push.Stdout = nil, io.Discard
	if err := push.Run(); err != nil {
		return fmt.Errorf("stage installed devvm-guest; reinstall SafeClaude if the host binary is missing: %w", err)
	}
	return c.runGuestStage(stdout, binary, stage, args...)
}

func (c commands) runGuestStage(stdout io.Writer, binary, stage string, args ...string) error {
	cmd := c.guest(append([]string{binary, stage}, args...)...)
	cmd.Stdin, cmd.Stdout = nil, stdout
	return cmd.Run()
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

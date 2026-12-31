// Package operator implements the host commands that inspect or reach into a
// running guest: doctor, ssh, ssh-config and cp.
package operator

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kurtb/safeclaude/internal/devlogin"
	"github.com/kurtb/safeclaude/internal/guestout"
	"github.com/kurtb/safeclaude/internal/incus"
)

type commands struct {
	cli            incus.Client // zero value: incus on PATH
	host           hostState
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
	c := commands{host: installedHost, name: args[1], vmDir: args[3], stdin: stdin, stdout: stdout, stderr: stderr}
	switch args[0] {
	case "ssh", "ssh-config":
		return c.ssh(ctx, args[0], args[4:])
	case "cp":
		return c.copyFile(ctx, args[4:])
	case "doctor":
		if len(args) != 4 {
			return errors.New("usage: devvm doctor [--name NAME]")
		}
		if _, err := incus.Find(); err != nil {
			return err
		}
		return c.doctor(ctx)
	default:
		return fmt.Errorf("unknown operator command: %s", args[0])
	}
}

func (c commands) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	if c.stdin != nil {
		cmd.Stdin = c.stdin
	}
	cmd.Stdout, cmd.Stderr = c.stdout, c.stderr
	return cmd
}

// incus returns an unstarted Incus command attached to the caller's streams.
func (c commands) incus(ctx context.Context, args ...string) *exec.Cmd {
	return c.command(ctx, c.cli.Path(), args...)
}

// guest returns an unstarted non-interactive guest command. Guest root
// controls its output, so both streams reach the caller filtered.
func (c commands) guest(ctx context.Context, args ...string) *exec.Cmd {
	cmd := c.incus(ctx, append([]string{"exec", "-T", c.name, "--"}, args...)...)
	cmd.Stdout, cmd.Stderr = guestout.New(c.stdout), guestout.New(c.stderr)
	// Bound Wait if the filtered streams stay open after a kill.
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// guestStage runs a devvm-guest stage, copying at most limit bytes of its
// standard output to stdout. Its standard error reaches c.stderr filtered.
func (c commands) guestStage(ctx context.Context, stdout io.Writer, limit int64, stage string, args ...string) error {
	probe := c.guest(ctx, "test", "-x", devlogin.GuestBin)
	probe.Stdin, probe.Stdout = nil, io.Discard
	err := probe.Run()
	if err == nil {
		return c.runGuestStage(ctx, stdout, limit, devlogin.GuestBin, stage, args...)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return fmt.Errorf("check guest CLI: %w", err)
	}
	return c.stageGuestHelper(ctx, stdout, limit, stage, args...)
}

func (c commands) stageGuestHelper(ctx context.Context, stdout io.Writer, limit int64, stage string, args ...string) (err error) {
	dir := "/usr/local/lib/devvm-helper-" + rand.Text()
	mkdir := c.guest(ctx, "mkdir", "-m", "0700", "--", dir)
	mkdir.Stdin, mkdir.Stdout = nil, io.Discard
	if err := mkdir.Run(); err != nil {
		return fmt.Errorf("create private guest helper directory: %w", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		cleanup := c.guest(ctx, "rm", "-rf", "--", dir)
		cleanup.Stdin, cleanup.Stdout = nil, io.Discard
		if cleanupErr := cleanup.Run(); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove temporary guest helper: %w", cleanupErr))
		}
	}()
	binary := dir + "/devvm-guest"
	// Only copy the host-installed distribution binary, not checkout files or stdin.
	push := c.incus(ctx, "file", "push", "--mode", "0700", "--uid", "0", "--gid", "0", "--", filepath.Join(c.host.files.Dir, "devvm-guest"), c.name+binary)
	push.Stdin, push.Stdout = nil, io.Discard
	if err := push.Run(); err != nil {
		return fmt.Errorf("stage installed devvm-guest; reinstall SafeClaude if the host binary is missing: %w", err)
	}
	return c.runGuestStage(ctx, stdout, limit, binary, stage, args...)
}

func (c commands) runGuestStage(ctx context.Context, stdout io.Writer, limit int64, binary, stage string, args ...string) error {
	cmd := c.guest(ctx, append([]string{binary, stage}, args...)...)
	cmd.Stdin, cmd.Stdout = nil, nil
	err := incus.CopyLimited(cmd, stdout, limit)
	if errors.Is(err, incus.ErrOutputTooLarge) {
		return fmt.Errorf("guest %s: %w", stage, err)
	}
	return err
}

// guestValue returns a short value that a guest command prints, reading at
// most limit bytes and filtering its standard error.
func (c commands) guestValue(ctx context.Context, limit int64, args ...string) (string, error) {
	cmd := c.guest(ctx, args...)
	cmd.Stdin, cmd.Stdout = nil, nil
	var out strings.Builder
	err := incus.CopyLimited(cmd, &out, limit)
	return strings.TrimRight(out.String(), "\n"), err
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

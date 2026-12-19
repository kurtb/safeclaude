// Command live exercises explicitly selected disposable Incus guests.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
)

var instance = regexp.MustCompile(`^devvm-[a-z]([a-z0-9-]{0,46}[a-z0-9])?-[0-9a-f]{8}$`)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	interrupted := ctx.Err() != nil
	stop()
	if interrupted {
		os.Exit(130)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, usage) {
			os.Exit(2)
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {
			os.Exit(exit.ExitCode())
		}
		os.Exit(1)
	}
}

var usage = errors.New("usage: live {editor|tools} DISPOSABLE_VM | live isolation VM_A VM_B")

func run(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return usage
	}
	for _, name := range args[1:] {
		if !instance.MatchString(name) {
			return fmt.Errorf("invalid project instance %q", name)
		}
	}
	vm := guest(args[1])
	switch {
	case args[0] == "editor" && len(args) == 2:
		return vm.editor(ctx)
	case args[0] == "tools" && len(args) == 2:
		return vm.tools(ctx)
	case args[0] == "isolation" && len(args) == 3 && args[1] != args[2]:
		return isolation(ctx, vm, guest(args[2]))
	default:
		return usage
	}
}

type guest string

func command(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stderr = os.Stderr
	return cmd
}

func (vm guest) exec(ctx context.Context, args ...string) *exec.Cmd {
	return command(ctx, "incus", append([]string{"exec", string(vm), "-T", "--"}, args...)...)
}

func check(cmd *exec.Cmd, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", cmd, err)
	}
	return nil
}

func stream(cmd *exec.Cmd) error {
	cmd.Stdout = os.Stdout
	return check(cmd, cmd.Run())
}

func output(cmd *exec.Cmd) (string, error) {
	out, err := cmd.Output()
	return strings.TrimRight(string(out), "\n"), check(cmd, err)
}

func expect(cmd *exec.Cmd, want string) error {
	got, err := output(cmd)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%s: got %q, want %q", cmd, got, want)
	}
	return nil
}

func refused(reason string, cmd *exec.Cmd) error {
	var stderr strings.Builder
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderr)
	err := stream(cmd)
	if err == nil {
		return fmt.Errorf("unexpected success: %s", cmd)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 && strings.Contains(stderr.String(), reason) {
		return nil
	}
	return err
}

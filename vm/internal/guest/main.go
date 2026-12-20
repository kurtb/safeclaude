// Package guest provisions a SafeClaude Linux guest. It does not run on behalf of the host operator.
package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kurtb/safeclaude/vm/internal/devlogin"
	"github.com/kurtb/safeclaude/vm/internal/guestdoctor"
)

type usageError string

func (e usageError) Error() string { return string(e) }

const guestBin = devlogin.GuestBin

type guest struct {
	in          *os.File
	out, errOut io.Writer
	home        string
	euid        int
	env         []string
}

// Run handles the guest entry point, including installed guest aliases.
func Run(argv []string) int {
	g := &guest{in: os.Stdin, out: os.Stdout, errOut: os.Stderr, home: os.Getenv("HOME"), euid: os.Geteuid(), env: os.Environ()}
	return run(context.Background(), argv, g)
}

// run dispatches argv and returns the process exit status.
func run(ctx context.Context, argv []string, g *guest) int {
	args := guestArgs(argv)
	if len(args) > 0 {
		if signals := cancelSignals(args[0]); len(signals) > 0 {
			var stop context.CancelFunc
			ctx, stop = signal.NotifyContext(ctx, signals...)
			defer stop()
		}
	}
	err := g.dispatch(ctx, args)
	return g.exitStatus(err, ctx.Err() != nil)
}

// cancelSignals returns the signals that cancel a subcommand's context. Other
// subcommands keep the default disposition and die with the signal.
func cancelSignals(command string) []os.Signal {
	switch command {
	case "install-claude", "update-claude":
		// su forwards an interrupt as SIGTERM. Treat both as the
		// same cancellation (exit 130) in these internal helpers.
		return []os.Signal{os.Interrupt, syscall.SIGTERM}
	case "setup", "tools", "cloud-tools", "personal":
		return []os.Signal{os.Interrupt}
	}
	return nil
}

// exitStatus prints err unless its diagnostics were already shown, and maps it
// to a status: 130 for an interrupt, 2 for usage, a child's own status when it
// failed, and 1 otherwise.
func (g *guest) exitStatus(err error, interrupted bool) int {
	if interrupted || errors.Is(err, errLoginInterrupted) {
		if err != nil {
			fmt.Fprintln(g.errOut, err)
		}
		return 128 + int(syscall.SIGINT)
	}
	if err == nil {
		return 0
	}
	if errors.Is(err, guestdoctor.ErrChecksFailed) {
		return 1
	}
	fmt.Fprintln(g.errOut, err)
	var usage usageError
	var child *exec.ExitError
	switch {
	case errors.As(err, &usage):
		return 2
	case errors.As(err, &child):
		if status, ok := child.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return child.ExitCode()
	default:
		return 1
	}
}

func (g *guest) dispatch(ctx context.Context, args []string) error {
	const usage = "usage: devvm-guest {setup | tools [GROUP ...] | cloud-tools | personal GROUP [...] | gh-auth-setup | editor-setup PUBLIC_KEY | doctor [DOMAIN ...]}"
	if len(args) == 0 {
		return usageError(usage)
	}
	switch args[0] {
	case "--help", "-h":
		fmt.Fprintln(g.out, usage)
		return nil
	case "setup":
		return g.setup(ctx)
	case "install-claude":
		return g.installClaude(ctx)
	case "update-claude":
		return g.updateClaude(ctx)
	case "upgrade":
		return g.upgrade(ctx)
	case "sanitize-image":
		return g.sanitizeImage(ctx, "/")
	case "tools":
		return g.tools(ctx, args[1:])
	case "cloud-tools":
		return g.cloudTools(ctx)
	case "personal":
		return g.personal(ctx, args[1:])
	case "gh-auth-setup":
		return g.auth(ctx)
	case "editor-setup":
		if len(args) != 2 {
			return usageError("usage: devvm-guest editor-setup PUBLIC_KEY")
		}
		return g.editorSetup(ctx, args[1])
	case "check-login-tools":
		return guestdoctor.CheckTools(g.errOut)
	case "doctor":
		return guestdoctor.Run(ctx, args[1:], g.out, g.errOut)
	default:
		return usageError(usage)
	}
}

func (g *guest) getenv(key string) string {
	for _, entry := range g.env {
		if k, v, ok := strings.Cut(entry, "="); ok && k == key {
			return v
		}
	}
	return ""
}

func (g *guest) withEnv(changes ...string) *guest {
	next := *g
	next.env = make([]string, 0, len(g.env)+len(changes))
	for _, entry := range g.env {
		key, _, _ := strings.Cut(entry, "=")
		keep := true
		for _, change := range changes {
			k, _, _ := strings.Cut(change, "=")
			if key == k {
				keep = false
				break
			}
		}
		if keep {
			next.env = append(next.env, entry)
		}
	}
	for _, change := range changes {
		if strings.Contains(change, "=") {
			next.env = append(next.env, change)
		}
	}
	return &next
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && syscall.Access(path, 1) == nil
}

func (g *guest) lookup(name string) string {
	if strings.Contains(name, "/") {
		if executable(name) {
			return name
		}
		return ""
	}
	for _, dir := range filepath.SplitList(g.getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if path := filepath.Join(dir, name); executable(path) {
			return path
		}
	}
	return ""
}

func (g *guest) command(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
	path := g.lookup(name)
	if path == "" {
		return nil, fmt.Errorf("%s: %w", name, exec.ErrNotFound)
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = g.env, g.in, g.out, g.errOut
	return cmd, nil
}

func (g *guest) run(ctx context.Context, name string, args ...string) error {
	cmd, err := g.command(ctx, name, args...)
	if err == nil {
		err = cmd.Run()
	}
	return commandError(name, err)
}

func (g *guest) output(ctx context.Context, name string, args ...string) (string, error) {
	cmd, err := g.command(ctx, name, args...)
	if err != nil {
		return "", err
	}
	cmd.Stdout = nil
	data, err := cmd.Output()
	return strings.TrimRight(string(data), "\n"), commandError(name, err)
}

func (g *guest) quiet(ctx context.Context, name string, args ...string) bool {
	silent := *g
	silent.out, silent.errOut = io.Discard, io.Discard
	return silent.run(ctx, name, args...) == nil
}

func (g *guest) step(name string) { fmt.Fprintf(g.out, "\n==> %s\n", name) }

func commandError(name string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", name, err)
}

func envDefault(g *guest, key, fallback string) string {
	if v := g.getenv(key); v != "" {
		return v
	}
	return fallback
}

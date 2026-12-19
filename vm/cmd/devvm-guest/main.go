// devvm-guest provisions a SafeClaude Linux guest. It does not run on behalf of the host operator.
package main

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
	ctx         context.Context
	in          *os.File
	out, errOut io.Writer
	home        string
	euid        int
	env         []string
}

func main() {
	args := os.Args[1:]
	if filepath.Base(os.Args[0]) == "gh-auth-setup" {
		args = append([]string{"gh-auth-setup"}, args...)
	}
	ctx := context.Background()
	stop := func() {}
	if len(args) > 0 {
		switch args[0] {
		case "install-claude", "update-claude":
			// su forwards an interrupt as SIGTERM. Treat both as the
			// same cancellation (exit 130) in these internal helpers.
			ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		case "setup", "tools", "cloud-tools", "personal":
			ctx, stop = signal.NotifyContext(ctx, os.Interrupt)
		}
	}
	g := &guest{ctx: ctx, in: os.Stdin, out: os.Stdout, errOut: os.Stderr, home: os.Getenv("HOME"), euid: os.Geteuid(), env: os.Environ()}
	err := g.dispatch(args)
	interrupted := ctx.Err() != nil
	stop()
	if interrupted || errors.Is(err, errLoginInterrupted) {
		if err != nil {
			fmt.Fprintln(g.errOut, err)
		}
		os.Exit(128 + int(syscall.SIGINT))
	}
	if err != nil {
		if errors.Is(err, guestdoctor.ErrChecksFailed) {
			os.Exit(1)
		}
		fmt.Fprintln(g.errOut, err)
		var usage usageError
		var child *exec.ExitError
		switch {
		case errors.As(err, &usage):
			os.Exit(2)
		case errors.As(err, &child):
			if status, ok := child.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				os.Exit(128 + int(status.Signal()))
			}
			os.Exit(child.ExitCode())
		default:
			os.Exit(1)
		}
	}
}

func (g *guest) dispatch(args []string) error {
	const usage = "usage: devvm-guest {setup | tools [GROUP ...] | cloud-tools | personal GROUP [...] | gh-auth-setup | editor-setup PUBLIC_KEY | doctor [DOMAIN ...]}"
	if len(args) == 0 {
		return usageError(usage)
	}
	switch args[0] {
	case "--help", "-h":
		fmt.Fprintln(g.out, usage)
		return nil
	case "setup":
		return g.setup()
	case "install-claude":
		return g.installClaude()
	case "update-claude":
		return g.updateClaude()
	case "upgrade":
		return g.upgrade()
	case "sanitize-image":
		return g.sanitizeImage("/")
	case "tools":
		return g.tools(args[1:])
	case "cloud-tools":
		return g.cloudTools()
	case "personal":
		return g.personal(args[1:])
	case "gh-auth-setup":
		return g.auth()
	case "editor-setup":
		if len(args) != 2 {
			return usageError("usage: devvm-guest editor-setup PUBLIC_KEY")
		}
		return g.editorSetup(args[1])
	case "check-login-tools":
		return guestdoctor.CheckTools(g.errOut)
	case "doctor":
		return guestdoctor.Run(g.ctx, args[1:], g.out, g.errOut)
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
	copy := *g
	copy.env = make([]string, 0, len(g.env)+len(changes))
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
			copy.env = append(copy.env, entry)
		}
	}
	for _, change := range changes {
		if strings.Contains(change, "=") {
			copy.env = append(copy.env, change)
		}
	}
	return &copy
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

func (g *guest) command(name string, args ...string) (*exec.Cmd, error) {
	path := g.lookup(name)
	if path == "" {
		return nil, fmt.Errorf("%s: %w", name, exec.ErrNotFound)
	}
	ctx := g.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = g.env, g.in, g.out, g.errOut
	return cmd, nil
}

func (g *guest) run(name string, args ...string) error {
	cmd, err := g.command(name, args...)
	if err == nil {
		err = cmd.Run()
	}
	return commandError(name, err)
}

func (g *guest) output(name string, args ...string) (string, error) {
	cmd, err := g.command(name, args...)
	if err != nil {
		return "", err
	}
	cmd.Stdout = nil
	data, err := cmd.Output()
	return strings.TrimRight(string(data), "\n"), commandError(name, err)
}

func (g *guest) quiet(name string, args ...string) bool {
	copy := *g
	copy.out, copy.errOut = io.Discard, io.Discard
	return copy.run(name, args...) == nil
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

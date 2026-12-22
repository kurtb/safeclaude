package guest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unicode"
	"unsafe"
)

var errLoginInterrupted = errors.New("guest login interrupted")

func (g *guest) auth(ctx context.Context) error {
	if g.euid == 0 {
		return errors.New("run gh-auth-setup as dev inside the VM, not root")
	}
	if g.lookup("gh") == "" {
		return errors.New("gh is missing; run guest setup first")
	}
	defer syscall.Umask(syscall.Umask(0077))

	// Check persistent guest state without credentials from the current shell.
	gh := g.withEnv("GH_TOKEN", "GITHUB_TOKEN", "GH_DEBUG")
	if !gh.quiet(ctx, "gh", "auth", "token", "--hostname", "github.com") {
		token, err := g.guestToken()
		if err != nil {
			return err
		}
		token = strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, token)
		if token == "" {
			fmt.Fprintln(g.errOut, "Skipped GitHub login.")
			return nil
		}
		cmd, err := gh.command(ctx, "gh", "auth", "login", "--hostname", "github.com", "--git-protocol", "https", "--with-token")
		if err != nil {
			return err
		}
		cmd.Stdin = strings.NewReader(token)
		if err := cmd.Run(); err != nil {
			return commandError("gh auth login", err)
		}
	}
	// Retry setup-git when login succeeded but Git configuration did not.
	if err := gh.run(ctx, "gh", "auth", "setup-git", "--hostname", "github.com"); err != nil {
		return err
	}
	fmt.Fprintln(g.errOut, "GitHub credentials configured for HTTPS Git in this guest.")
	return nil
}

func (g *guest) guestToken() (string, error) {
	token := envDefault(g, "GH_TOKEN", g.getenv("GITHUB_TOKEN"))
	var attr syscall.Termios
	err := termios(g.in, syscall.TCGETS, &attr)
	switch {
	case errors.Is(err, syscall.ENOTTY):
		data, err := io.ReadAll(g.in)
		if err != nil {
			return "", fmt.Errorf("read token from guest stdin: %w", err)
		}
		// Bash command substitution drops trailing newlines before fallback.
		if input := strings.TrimRight(string(data), "\n"); input != "" {
			token = input
		}
		return token, nil
	case err != nil:
		return "", fmt.Errorf("check guest terminal: %w", err)
	case token != "":
		return token, nil
	default:
		return g.promptToken(attr)
	}
}

func (g *guest) promptToken(attr syscall.Termios) (token string, retErr error) {
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGTSTP)
	defer signal.Stop(interrupted)
	hidden := attr
	hidden.Lflag &^= syscall.ECHO | syscall.ECHONL
	if err := termios(g.in, syscall.TCSETS, &hidden); err != nil {
		return "", fmt.Errorf("disable terminal echo: %w", err)
	}
	defer func() {
		if err := termios(g.in, syscall.TCSETS, &attr); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("restore terminal echo: %w", err))
		}
		fmt.Fprintln(g.errOut)
	}()
	fmt.Fprint(g.errOut, "Paste a GitHub PAT for this VM (Enter to skip): ")
	type result struct {
		line string
		err  error
	}
	read := make(chan result, 1)
	go func() {
		line, err := bufio.NewReader(g.in).ReadString('\n')
		read <- result{line: line, err: err}
	}()
	select {
	case input := <-read:
		if input.err != nil && !errors.Is(input.err, io.EOF) {
			return "", fmt.Errorf("read token from guest terminal: %w", input.err)
		}
		return input.line, nil
	case sig := <-interrupted:
		if sig == syscall.SIGINT {
			return "", errLoginInterrupted
		}
		return "", fmt.Errorf("guest login interrupted: %s", sig)
	}
}

func termios(file *os.File, op uintptr, attr *syscall.Termios) error {
	return retryInterrupted(func() syscall.Errno {
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), op, uintptr(unsafe.Pointer(attr)))
		return errno
	})
}

func retryInterrupted(call func() syscall.Errno) error {
	for {
		errno := call()
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return errno
		}
		return nil
	}
}

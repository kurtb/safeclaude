package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// Before the login helpers existed, both names returned the guest CLI's
// usage error. Never treat a partial upgrade or failed helper as legacy.
func loginTools(dev func(string) *exec.Cmd) error {
	if err := stream(dev(`set -e
test "$(id -un)" = dev
test "$HOME" = /home/dev
test "$(command -v claude)" = "$HOME/.local/bin/claude"
test -O "$HOME/.local/bin/claude"
type -P git gh curl jq docker claude`)); err != nil {
		return err
	}
	legacy := false
	for _, helper := range []string{"check-login-tools", "install-claude"} {
		cmd := dev("/usr/local/bin/devvm-guest " + helper)
		cmd.Stderr = nil
		out, err := cmd.Output()
		var exit *exec.ExitError
		unsupported := errors.As(err, &exit) && exit.ExitCode() == 2 && strings.HasPrefix(string(exit.Stderr), "usage: devvm-guest {")
		if err != nil && !unsupported {
			if exit != nil {
				return fmt.Errorf("%s: %w: %s", helper, err, exit.Stderr)
			}
			return check(cmd, err)
		}
		if helper == "check-login-tools" {
			legacy = unsupported
			continue
		}
		if unsupported != legacy {
			return fmt.Errorf("inconsistent guest login helper support")
		}
		if legacy {
			// Integration provisions the current guest, never a pre-helper image.
			if os.Getenv("DEVVM_TEST_GUEST_TOOLS") == "1" {
				return errors.New("current guest lacks required login helpers")
			}
			fmt.Println("Legacy guest: login helpers unavailable; checking installed Claude")
			return stream(dev("claude --version"))
		}
		if strings.TrimSuffix(string(out), "\n") != "already installed" {
			return fmt.Errorf("unexpected repeat Claude install output: %q", out)
		}
	}
	fmt.Println("PASS: dev login, Claude ownership and repeat installation")
	return nil
}

func (vm guest) tools(ctx context.Context) error {
	// Login Bash loads the managed aliases and fnm environment.
	dev := func(script string) *exec.Cmd { return vm.exec(ctx, "su", "-", "dev", "-s", "/bin/bash", "-c", script) }
	if err := loginTools(dev); err != nil {
		return err
	}
	if err := stream(dev(`mkdir -p ~/.claude && printf "%s\n" "{}" > ~/.claude/settings.json`)); err != nil {
		return err
	}
	for pass := 1; pass <= 2; pass++ {
		fmt.Println("Guest tool installation, pass", pass)
		if err := stream(dev("DEVVM_KEEP_BYPASS_PROMPT=1 /usr/local/bin/devvm-guest tools")); err != nil {
			return err
		}
		if err := stream(dev(`set -e
type -P zsh rg fzf jq tmux nvim delta shellcheck hadolint node npm bun mise claude codex gemini agent
alias yolo-claude yolo-codex yolo-gemini yolo-cursor
sudo -n true
id -nG | tr " " "\n" | grep -Fx docker
grep -Fx "{}" ~/.claude/settings.json
node -e "process.exit(process.release.lts ? 0 : 1)"`)); err != nil {
			return err
		}
	}
	original, err := output(dev("node --version"))
	if err != nil {
		return err
	}
	if !regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(original) {
		return fmt.Errorf("unexpected node version %q", original)
	}
	major := "22"
	if strings.HasPrefix(original, "v22.") {
		major = "24"
	}
	if err = stream(dev("NODE_VERSION=" + major + " /usr/local/bin/devvm-guest tools node")); err != nil {
		return err
	}
	current, err := output(dev("node --version"))
	if err != nil {
		return err
	}
	if !strings.HasPrefix(current, "v"+major+".") {
		return fmt.Errorf("expected node %s, got %q", major, current)
	}
	return expect(dev("fnm exec --using "+original+" node --version"), original)
}

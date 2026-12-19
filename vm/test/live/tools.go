package main

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

func (vm guest) tools(ctx context.Context) error {
	// Login Bash loads the managed aliases and fnm environment.
	dev := func(script string) *exec.Cmd { return vm.exec(ctx, "su", "-", "dev", "-s", "/bin/bash", "-c", script) }
	if err := expect(dev(`set -e
test "$(id -un)" = dev
test "$HOME" = /home/dev
test "$(command -v claude)" = "$HOME/.local/bin/claude"
test -O "$HOME/.local/bin/claude"
/usr/local/bin/devvm-guest check-login-tools
/usr/local/bin/devvm-guest install-claude`), "already installed"); err != nil {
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

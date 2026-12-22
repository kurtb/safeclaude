package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

const personalUsage = "Usage: devvm-guest personal GROUP [...]   (dotzsh | dotvim | dotclaude | gstack)\n" +
	"Override a source with GROUP_REPO (credential-free HTTPS) and GROUP_REF (branch/tag), e.g. DOTVIM_REF=main."

func (g *guest) personal(ctx context.Context, groups []string) error {
	if len(groups) > 0 && (groups[0] == "--help" || groups[0] == "-h") {
		fmt.Fprintln(g.out, personalUsage)
		return nil
	}
	if len(groups) == 0 {
		return usageError(personalUsage)
	}
	for _, group := range groups {
		switch group {
		case "dotzsh", "dotvim", "dotclaude", "gstack":
		default:
			return usageError(personalUsage)
		}
	}
	if g.euid == 0 {
		return errors.New("guest-personal: run inside the guest as dev, not root")
	}
	if g.home == "" {
		return errors.New("HOME is unset")
	}
	if err := g.needPersonal("git"); err != nil {
		return err
	}
	for _, group := range groups {
		fmt.Fprintln(g.out, "==>", group)
		if err := g.installPersonal(ctx, group); err != nil {
			return fmt.Errorf("guest-personal: %w", err)
		}
	}
	return nil
}

func (g *guest) needPersonal(names ...string) error {
	for _, name := range names {
		if g.lookup(name) == "" {
			return fmt.Errorf("missing %s; run devvm-guest tools base node, then open a new guest shell", name)
		}
	}
	return nil
}

func (g *guest) installPersonal(ctx context.Context, group string) error {
	repo := "https://github.com/kurtb/" + group
	dir := filepath.Join(g.home, "dev", group)
	ref := ""
	switch group {
	case "gstack":
		if err := g.needPersonal("bun", "node", "sudo"); err != nil {
			return err
		}
		repo, dir = "https://github.com/garrytan/gstack", filepath.Join(g.home, ".claude/skills/gstack")
	case "dotclaude":
		ref = "main"
	case "dotzsh":
		if err := g.needPersonal("zsh"); err != nil {
			return err
		}
	case "dotvim":
		if err := g.needPersonal("nvim"); err != nil {
			return err
		}
	}
	key := strings.ToUpper(group)
	if err := g.checkout(ctx, dir, envDefault(g, key+"_REPO", repo), envDefault(g, key+"_REF", ref)); err != nil {
		return err
	}
	if group == "gstack" {
		return g.installGstack(ctx, dir)
	}
	installer := filepath.Join(dir, "install.sh")
	if !executable(installer) {
		return fmt.Errorf("%s is missing or not executable", installer)
	}
	// Don't let Oh My Zsh replace the rc file managed by the guest toolbox.
	dotfiles := g.withEnv("KEEP_ZSHRC=yes", "CHSH=no", "RUNZSH=no")
	return dotfiles.runIn(ctx, dir, installer)
}

var personalRepo = regexp.MustCompile(`^https://[a-zA-Z0-9.-]+/[^?#@]+$`)

func (g *guest) checkout(ctx context.Context, dir, repo, ref string) error {
	if !personalRepo.MatchString(repo) || strings.IndexFunc(repo, unicode.IsSpace) >= 0 {
		return errors.New("use an HTTPS repository URL without credentials (authenticate in the guest)")
	}
	args := []string{"clone", "--depth", "1", "--single-branch"}
	if ref != "" {
		if err := g.run(ctx, "git", "check-ref-format", "refs/heads/"+ref); err != nil {
			return fmt.Errorf("invalid branch or tag: %w", err)
		}
		args = append(args, "--branch", ref)
	}

	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(dir), 0755); err != nil {
			return err
		}
		if err := g.withEnv("GIT_TERMINAL_PROMPT=0").run(ctx, "git", append(args, "--", repo, dir)...); err != nil {
			return fmt.Errorf("clone failed; check the repo/ref, egress and guest-local GitHub auth: %w", err)
		}
		return nil
	}
	if err != nil {
		return err
	}
	// Never pull, change refs, or replace an existing checkout on setup.
	mismatch := fmt.Errorf("not the requested checkout: %s; move it aside or select its source", dir)
	if !info.IsDir() {
		return mismatch
	}
	gitDir, err := os.Stat(filepath.Join(dir, ".git"))
	if err != nil || !gitDir.IsDir() {
		return mismatch
	}
	origin, err := g.output(ctx, "git", "-C", dir, "config", "--get", "remote.origin.url")
	if err != nil || origin != repo {
		return mismatch
	}
	if ref == "" {
		return nil
	}
	commit, err := g.output(ctx, "git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+ref+"^{commit}")
	if err != nil {
		commit, err = g.output(ctx, "git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/tags/"+ref+"^{commit}")
		if err != nil {
			return fmt.Errorf("%s is not at requested branch/tag %s", dir, ref)
		}
	}
	head, err := g.output(ctx, "git", "-C", dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if head != commit {
		return fmt.Errorf("%s is not at %s", dir, ref)
	}
	return nil
}

func (g *guest) runIn(ctx context.Context, dir, command string, args ...string) error {
	cmd, err := g.command(ctx, command, args...)
	if err != nil {
		return err
	}
	cmd.Dir = dir
	return commandError(command, cmd.Run())
}

func (g *guest) installGstack(ctx context.Context, dir string) (retErr error) {
	if err := g.runIn(ctx, dir, filepath.Join(dir, "setup"), "--host", "claude", "--no-browser"); err != nil {
		return err
	}
	// Upstream setup can return success without a browser. Require both checks.
	const playwright = "node_modules/playwright/cli.js"
	if err := g.runIn(ctx, dir, "node", playwright, "install-deps", "chromium"); err != nil {
		return err
	}
	if err := g.runIn(ctx, dir, "node", playwright, "install", "chromium"); err != nil {
		return err
	}
	browse := filepath.Join(dir, "browse/dist/browse")
	if !executable(browse) {
		return errors.New("gstack browse binary is missing")
	}
	if err := g.runIn(ctx, dir, filepath.Join(dir, "bin/gstack-browser-ensure"), "--check"); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "devvm-gstack-")
	if err != nil {
		return err
	}
	defer cleanupDir(tmp, &retErr)
	state := filepath.Join(tmp, ".gstack/browse.json")
	smoke := g.withEnv("BROWSE_STATE_FILE=" + state)
	defer func() {
		if _, err := os.Stat(state); err == nil {
			smoke.out, smoke.errOut = io.Discard, io.Discard
			// Stop the browser even when the readiness check was interrupted.
			if err := smoke.runIn(context.WithoutCancel(ctx), tmp, browse, "stop"); err != nil {
				fmt.Fprintln(g.errOut, "could not stop the gstack readiness browser:", err)
			}
		}
	}()
	if err := smoke.runIn(ctx, tmp, browse, "goto", "about:blank"); err != nil {
		return fmt.Errorf("gstack browse cannot launch; see vm/PERSONAL.md (Chromium sandbox): %w", err)
	}
	return nil
}

package guest

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kurtb/safeclaude/vm/internal/devlogin"
)

//go:embed workspace-profile.sh
var workspaceProfile []byte

const noninteractive = "DEBIAN_FRONTEND=noninteractive"

func (g *guest) setup(ctx context.Context) error {
	return g.setupAt(ctx, "/", os.Executable)
}

func (g *guest) setupAt(ctx context.Context, root string, executable func() (string, error)) error {
	if g.euid != 0 {
		return errors.New("run as root (in the VM): sudo devvm-guest setup")
	}
	if g.quiet(ctx, "systemctl", "is-active", "--quiet", "systemd-resolved.service") {
		g.step("Guest DNS cache")
		if err := os.MkdirAll(filepath.Join(root, "etc/systemd/resolved.conf.d"), 0755); err != nil {
			return err
		}
		// Resolve the original name via bridge DNS, not a cached off-list CNAME.
		if err := os.WriteFile(filepath.Join(root, "etc/systemd/resolved.conf.d/60-devvm-no-cache.conf"), []byte("[Resolve]\nCache=no\n"), 0644); err != nil {
			return err
		}
		if err := g.run(ctx, "systemctl", "restart", "systemd-resolved.service"); err != nil {
			return err
		}
	}

	g.step("Base packages (curl, git, jq, gh)")
	g = g.withEnv(noninteractive)
	if err := g.run(ctx, "apt-get", "update"); err != nil {
		return err
	}
	if err := g.run(ctx, "apt-get", "install", "-y", "ca-certificates", "curl", "git", "jq", "gh"); err != nil {
		return err
	}

	g.step("Guest-local GitHub login helper (not a login)")
	self, err := executable()
	if err != nil {
		return fmt.Errorf("locate guest setup binary: %w", err)
	}
	if self != guestBin {
		if err := g.run(ctx, "install", "-T", "-m", "0755", self, guestBin); err != nil {
			return err
		}
	}
	if err := g.run(ctx, "ln", "-sfnT", guestBin, "/usr/local/bin/gh-auth-setup"); err != nil {
		return err
	}

	g.step("Docker")
	if g.lookup("docker") != "" {
		version, _ := g.output(ctx, "docker", "--version")
		fmt.Fprintf(g.out, "already installed: %s\n", version)
	} else if err := g.installDocker(ctx, root); err != nil {
		return err
	}

	g.step("User 'dev' (docker group, passwordless sudo)")
	if !g.quiet(ctx, "id", "dev") {
		if err := g.run(ctx, "useradd", "-m", "-s", "/bin/bash", "dev"); err != nil {
			return err
		}
	}
	if err := g.run(ctx, "usermod", "-aG", "docker", "dev"); err != nil {
		return err
	}
	if err := writeMode(filepath.Join(root, "etc/sudoers.d/dev"), []byte("dev ALL=(ALL) NOPASSWD:ALL\n"), 0440); err != nil {
		return err
	}
	if err := g.run(ctx, "install", "-d", "-o", "dev", "-g", "dev", "-m", "0755", "/home/dev/workspace"); err != nil {
		return err
	}
	if err := writeMode(filepath.Join(root, "etc/profile.d/devvm-workspace.sh"), workspaceProfile, 0644); err != nil {
		return err
	}

	g.step("Claude Code (for dev)")
	if err := g.run(ctx, "su", devlogin.Args(guestBin, "install-claude")...); err != nil {
		return err
	}

	g.step("Done")
	dockerVersion, _ := g.output(ctx, "docker", "--version")
	claudeVersion, _ := g.output(ctx, "su", devlogin.Args("claude", "--version")...)
	fmt.Fprintf(g.out, "docker: %s\nclaude: %s\n", dockerVersion, claudeVersion)
	fmt.Fprintln(g.out, "Next: exit, re-enter with 'devvm shell' (now logs in as dev), then: gh-auth-setup; claude login")
	return nil
}

var aptToken = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

func ubuntuCodename(data string) (string, error) {
	values := make(map[string]string)
	for line := range strings.SplitSeq(data, "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok && (key == "UBUNTU_CODENAME" || key == "VERSION_CODENAME") {
			values[key] = strings.Trim(strings.TrimSpace(value), "\"'")
		}
	}
	suite := values["UBUNTU_CODENAME"]
	if suite == "" {
		suite = values["VERSION_CODENAME"]
	}
	if !aptToken.MatchString(suite) {
		return "", errors.New("missing or invalid Ubuntu codename in /etc/os-release")
	}
	return suite, nil
}

func (g *guest) installDocker(ctx context.Context, root string) (retErr error) {
	const repo = "https://download.docker.com/linux/ubuntu"
	keyring := filepath.Join(root, "etc/apt/keyrings/docker.asc")
	data, err := os.ReadFile(filepath.Join(root, "etc/os-release"))
	if err != nil {
		return err
	}
	suite, err := ubuntuCodename(string(data))
	if err != nil {
		return err
	}
	arch, err := g.output(ctx, "dpkg", "--print-architecture")
	if err != nil {
		return err
	}
	if !aptToken.MatchString(arch) {
		return errors.New("invalid architecture from dpkg")
	}
	tmp, err := os.MkdirTemp("", "devvm-docker-")
	if err != nil {
		return err
	}
	defer cleanupDir(tmp, &retErr)
	key := filepath.Join(tmp, "docker.asc")
	if err := g.fetchHTTPS(ctx, repo+"/gpg", key); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(keyring), 0755); err != nil {
		return err
	}
	if err := g.run(ctx, "install", "-m", "0644", key, keyring); err != nil {
		return err
	}
	source := fmt.Sprintf("deb [arch=%s signed-by=%s] %s %s stable\n", arch, keyring, repo, suite)
	if err := os.WriteFile(filepath.Join(root, "etc/apt/sources.list.d/docker.list"), []byte(source), 0644); err != nil {
		return err
	}
	if err := g.run(ctx, "apt-get", "-o", "APT::Update::Error-Mode=any", "update"); err != nil {
		return err
	}
	return g.run(ctx, "apt-get", "install", "-y", "docker-ce", "docker-ce-cli", "containerd.io", "docker-ce-rootless-extras",
		"docker-buildx-plugin", "docker-compose-plugin", "docker-model-plugin")
}

// curlArgs returns curl options that fail on an HTTP error and refuse any
// non-HTTPS URL or redirect, followed by the caller's options.
func curlArgs(options ...string) []string {
	return append([]string{"--proto", "=https", "--proto-redir", "=https", "-fsSL"}, options...)
}

func (g *guest) fetchHTTPS(ctx context.Context, url, path string) error {
	return g.run(ctx, "curl", curlArgs("--retry", "3", "-o", path, "--", url)...)
}

func writeMode(path string, data []byte, mode os.FileMode) error {
	if err := os.WriteFile(path, data, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

func cleanupDir(path string, retErr *error) {
	if err := os.RemoveAll(path); err != nil {
		*retErr = errors.Join(*retErr, err)
	}
}

func (g *guest) claudePath() (string, error) {
	if g.euid == 0 || !filepath.IsAbs(g.home) {
		return "", errors.New("installing or updating Claude Code requires an unprivileged login with an absolute HOME")
	}
	return filepath.Join(g.home, ".local/bin/claude"), nil
}

func (g *guest) updateClaude(ctx context.Context) error {
	path, err := g.claudePath()
	if err != nil {
		return err
	}
	return g.run(ctx, path, "update")
}

func (g *guest) installClaude(ctx context.Context) (retErr error) {
	path, err := g.claudePath()
	if err != nil {
		return err
	}
	if executable(path) {
		fmt.Fprintln(g.out, "already installed")
		return nil
	}
	// Never execute a partial script if the download fails.
	dir, err := os.MkdirTemp("", "devvm-claude-")
	if err != nil {
		return err
	}
	defer cleanupDir(dir, &retErr)
	installer := filepath.Join(dir, "install.sh")
	if err := g.fetchHTTPS(ctx, "https://claude.ai/install.sh", installer); err != nil {
		return err
	}
	if err := g.run(ctx, "bash", installer); err != nil {
		return err
	}
	if !executable(path) {
		return fmt.Errorf("setup did not install Claude Code (%s is missing); fix the cause above and re-run setup", path)
	}
	return nil
}

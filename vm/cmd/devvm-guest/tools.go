package main

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

//go:embed toolbox-profile.sh
var toolboxProfile []byte

type toolbox struct {
	*guest
	bin, opt, rc, fnm, bun, npm, tmp    string
	gnuArch, altArch, fnmArch, miseArch string
}

func (g *guest) tools(groups []string) (retErr error) {
	if g.euid == 0 {
		return errors.New("run as dev, not root (it uses sudo where needed): devvm-guest tools")
	}
	if g.lookup("sudo") == "" {
		return errors.New("sudo not found; run guest setup first")
	}
	if g.home == "" {
		return errors.New("HOME is unset")
	}
	t := toolbox{
		guest: g,
		bin:   filepath.Join(g.home, ".local/bin"),
		opt:   filepath.Join(g.home, ".local/opt"),
		rc:    filepath.Join(g.home, ".config/devvm/shellrc.sh"),
		fnm:   filepath.Join(g.home, ".local/share/fnm"),
		bun:   filepath.Join(g.home, ".bun"),
		npm:   filepath.Join(g.home, ".npm-global"),
	}
	switch runtime.GOARCH {
	case "amd64":
		t.gnuArch, t.altArch, t.fnmArch, t.miseArch = "x86_64", "x86_64", "linux", "x64"
	case "arm64":
		t.gnuArch, t.altArch, t.fnmArch, t.miseArch = "aarch64", "arm64", "arm64", "arm64"
	default:
		return fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
	}

	for _, dir := range []string{t.bin, filepath.Dir(t.rc)} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	tmp, err := os.MkdirTemp("", "devvm-tools-")
	if err != nil {
		return err
	}
	t.tmp = tmp
	defer cleanupDir(tmp, &retErr)
	if err := t.writeRC(); err != nil {
		return err
	}
	t.refreshPath()
	if len(groups) == 0 {
		groups = []string{"base", "node", "mise", "agents", "git"}
	}
	install := map[string]func() error{
		"base": t.base, "node": t.node, "mise": t.mise, "agents": t.agents, "git": t.git,
	}
	for _, name := range groups {
		if fn := install[name]; fn == nil {
			return fmt.Errorf("unknown group: %s (base | node | mise | agents | git)", name)
		} else if err := fn(); err != nil {
			return err
		}
		t.refreshPath()
		if name == "node" {
			t.preferDefaultNode()
		}
	}

	t.step("Done")
	for _, name := range strings.Fields("zsh rg fzf jq tmux nvim delta shellcheck hadolint node npm bun mise claude codex gemini agent") {
		path := t.lookup(name)
		if path == "" {
			path = "MISSING"
		}
		fmt.Fprintf(t.out, "  %-11s %s\n", name, path)
	}
	if len(groups) < 5 {
		fmt.Fprintln(t.out, "(MISSING only means that tool's group hasn't been run in this VM yet.)")
	}
	fmt.Fprintf(t.out, "Open a new shell (or: . %s) to pick up PATH and the yolo-* aliases.\n", t.rc)
	return nil
}

func (t *toolbox) refreshPath() {
	path := filepath.SplitList(t.getenv("PATH"))
	for _, dir := range []string{t.bin, filepath.Join(t.npm, "bin"), t.fnm,
		filepath.Join(t.fnm, "aliases/default/bin"), filepath.Join(t.bun, "bin")} {
		present := false
		for _, entry := range path {
			if entry == dir {
				present = true
				break
			}
		}
		if info, err := os.Stat(dir); !present && err == nil && info.IsDir() {
			path = append([]string{dir}, path...)
		}
	}
	t.guest = t.withEnv("PATH="+strings.Join(path, string(os.PathListSeparator)), "NPM_CONFIG_PREFIX="+t.npm, "FNM_DIR="+t.fnm)
}

func (t *toolbox) writeRC() error {
	if err := os.WriteFile(t.rc, toolboxProfile, 0644); err != nil {
		return err
	}
	quoted := "'" + strings.ReplaceAll(t.rc, "'", "'\\''") + "'"
	line := fmt.Sprintf("\n[ -r %s ] && . %s   # devvm guest-tools\n", quoted, quoted)
	for _, name := range []string{".bashrc", ".zshrc", ".profile"} {
		path := filepath.Join(t.home, name)
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if bytes.Contains(data, []byte(t.rc)) {
			continue
		}
		if err := appendText(path, line); err != nil {
			return err
		}
	}
	return nil
}

func (t *toolbox) preferDefaultNode() {
	// An inherited fnm shell may still point to the previously selected version.
	dir := filepath.Join(t.fnm, "aliases/default/bin")
	path := []string{dir}
	for _, entry := range filepath.SplitList(t.getenv("PATH")) {
		if entry != dir {
			path = append(path, entry)
		}
	}
	t.guest = t.withEnv("PATH=" + strings.Join(path, string(os.PathListSeparator)))
}

func appendText(path, text string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}

func (t *toolbox) fetch(url, name string) error {
	// The allowlisted proxy can transiently fail a TLS handshake.
	return t.run("curl", "-fsSL", "--retry", "5", "--retry-delay", "2", "--retry-all-errors", "-o", t.temp(name), "--", url)
}

func (t *toolbox) temp(name string) string { return filepath.Join(t.tmp, name) }

func (t *toolbox) apt(args ...string) error {
	return t.run("sudo", append([]string{"env", noninteractive, "apt-get"}, args...)...)
}

func (t *toolbox) base() error {
	t.step("Base packages (shell tools, compilers, Python, shellcheck)")
	if err := t.apt("update"); err != nil {
		return err
	}
	if err := t.apt("install", "-y", "--no-install-recommends",
		"ca-certificates", "curl", "gnupg", "git", "openssh-client", "rsync", "zsh", "fzf", "ripgrep",
		"jq", "unzip", "wget", "xz-utils", "less", "tmux", "tree", "htop", "lsof", "file",
		"build-essential", "python3", "python3-venv", "python3-dev", "python3-pip", "shellcheck"); err != nil {
		return err
	}
	if t.quiet("apt-cache", "show", "git-delta") {
		if err := t.apt("install", "-y", "--no-install-recommends", "git-delta"); err != nil {
			return err
		}
	} else {
		fmt.Fprintln(t.out, "NOTE: git-delta isn't packaged for this release; skipping (git keeps its default pager)")
	}

	version := envDefault(t.guest, "HADOLINT_VERSION", "2.12.0")
	t.step("hadolint " + version)
	if t.lookup("hadolint") != "" {
		fmt.Fprintln(t.out, "already installed")
	} else {
		name := "hadolint-Linux-" + t.altArch
		url := "https://github.com/hadolint/hadolint/releases/download/v" + version + "/" + name
		if err := t.fetch(url, name); err != nil {
			return err
		}
		if err := t.fetch(url+".sha256", "hadolint.sha256"); err != nil {
			return err
		}
		if err := verifyManifest(t.temp(name), t.temp("hadolint.sha256")); err != nil {
			return fmt.Errorf("hadolint checksum verification failed: %w", err)
		}
		if err := t.run("install", "-m", "0755", t.temp(name), filepath.Join(t.bin, "hadolint")); err != nil {
			return err
		}
	}

	t.step("Neovim (latest stable)")
	if t.lookup("nvim") != "" {
		fmt.Fprintln(t.out, "already installed")
		return nil
	}
	name := "nvim-linux-" + t.altArch
	if err := t.fetch("https://github.com/neovim/neovim/releases/latest/download/"+name+".tar.gz", "nvim.tgz"); err != nil {
		return err
	}
	if err := os.MkdirAll(t.opt, 0755); err != nil {
		return err
	}
	dest := filepath.Join(t.opt, name)
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	if err := t.run("tar", "-xzf", t.temp("nvim.tgz"), "-C", t.opt); err != nil {
		return err
	}
	return t.run("ln", "-sfnT", filepath.Join(dest, "bin/nvim"), filepath.Join(t.bin, "nvim"))
}

func (t *toolbox) node() error {
	version := envDefault(t.guest, "NODE_VERSION", "lts")
	t.step("fnm + Node.js (" + version + ")")
	fnm := filepath.Join(t.fnm, "fnm")
	if !executable(fnm) {
		if t.lookup("unzip") == "" {
			return errors.New("unzip missing; run the 'base' group first")
		}
		if err := t.fetch("https://github.com/Schniz/fnm/releases/latest/download/fnm-"+t.fnmArch+".zip", "fnm.zip"); err != nil {
			return err
		}
		if err := os.MkdirAll(t.fnm, 0755); err != nil {
			return err
		}
		if err := t.run("unzip", "-oq", t.temp("fnm.zip"), "fnm", "-d", t.fnm); err != nil {
			return err
		}
		if err := os.Chmod(fnm, 0755); err != nil {
			return err
		}
	}
	path := filepath.Join(t.fnm, "aliases/default/bin/node")
	var before string
	if executable(path) {
		v, err := t.output(path, "--version")
		if err != nil {
			return err
		}
		before = " (was " + v + ")"
	}
	install, makeDefault := []string{"install", "--", version}, []string{"default", "--", version}
	if version == "lts" {
		install, makeDefault = []string{"install", "--lts"}, []string{"default", "lts-latest"}
	}
	if err := t.run(fnm, install...); err != nil {
		return err
	}
	if err := t.run(fnm, makeDefault...); err != nil {
		return err
	}
	current, err := t.output(path, "--version")
	if err != nil {
		return err
	}
	fmt.Fprintf(t.out, "default node: %s%s\n", current, before)

	t.step("Bun")
	bun := filepath.Join(t.bun, "bin/bun")
	if executable(bun) {
		fmt.Fprintln(t.out, "already installed")
		return nil
	}
	if t.lookup("unzip") == "" {
		return errors.New("unzip missing; run the 'base' group first")
	}
	if err := t.fetch("https://bun.sh/install", "bun-install.sh"); err != nil {
		return err
	}
	b := t.withEnv("BUN_INSTALL="+t.bun, "SHELL=/bin/false")
	var log bytes.Buffer
	b.out, b.errOut = &log, &log
	err = b.run("bash", t.temp("bun-install.sh"))
	if err != nil || !executable(bun) {
		fmt.Fprint(t.errOut, log.String())
		return errors.Join(errors.New("bun did not install (installer output above)"), err)
	}
	return nil
}

var miseTag = regexp.MustCompile(`^v[0-9][0-9.]*$`)

func (t *toolbox) mise() error {
	t.step("mise")
	if t.lookup("mise") != "" {
		version, _ := t.output("mise", "--version")
		line, _, _ := strings.Cut(version, "\n")
		fmt.Fprintln(t.out, "already installed:", line)
		return nil
	}
	const releases = "https://github.com/jdx/mise/releases/"
	resolved, err := t.output("curl", "-fsSL", "--retry", "5", "--retry-delay", "2", "--retry-all-errors", "-o",
		"/dev/null", "-w", "%{url_effective}", releases+"latest")
	if err != nil {
		return err
	}
	tag := filepath.Base(resolved)
	if !miseTag.MatchString(tag) {
		return fmt.Errorf("could not resolve the latest mise release (got %q)", tag)
	}
	name := "mise-" + tag + "-linux-" + t.miseArch
	url := releases + "download/" + tag + "/"
	if err := t.fetch(url+name, name); err != nil {
		return err
	}
	if err := t.fetch(url+"SHASUMS256.txt", "mise.sums"); err != nil {
		return err
	}
	if err := verifyManifest(t.temp(name), t.temp("mise.sums")); err != nil {
		return fmt.Errorf("mise checksum verification failed: %w", err)
	}
	return t.run("install", "-m", "0755", t.temp(name), filepath.Join(t.bin, "mise"))
}

func (t *toolbox) agents() error {
	t.step("Codex CLI")
	if t.lookup("codex") != "" {
		fmt.Fprintln(t.out, "already installed")
	} else {
		name := "codex-" + t.gnuArch + "-unknown-linux-musl"
		if err := t.fetch("https://github.com/openai/codex/releases/latest/download/"+name+".tar.gz", "codex.tgz"); err != nil {
			return err
		}
		if err := t.run("tar", "-xzf", t.temp("codex.tgz"), "-C", t.tmp); err != nil {
			return err
		}
		if err := t.run("install", "-m", "0755", t.temp(name), filepath.Join(t.bin, "codex")); err != nil {
			return err
		}
	}

	t.step("Gemini CLI")
	if t.lookup("gemini") != "" {
		fmt.Fprintln(t.out, "already installed")
	} else {
		if t.lookup("npm") == "" {
			return errors.New("npm missing; run the 'node' group first")
		}
		if err := t.run("npm", "install", "-g", "@google/gemini-cli"); err != nil {
			return err
		}
	}

	t.step("Cursor CLI")
	if t.lookup("cursor-agent") != "" || t.lookup("agent") != "" {
		fmt.Fprintln(t.out, "already installed")
	} else {
		if err := t.fetch("https://cursor.com/install", "cursor-install.sh"); err != nil {
			return err
		}
		if err := t.run("bash", t.temp("cursor-install.sh")); err != nil {
			return err
		}
	}
	return t.claudeSettings()
}

func (t *toolbox) claudeSettings() error {
	t.step("Claude Code: pre-accept the bypass-permissions prompt")
	s := filepath.Join(t.home, ".claude/settings.json")
	if t.getenv("DEVVM_KEEP_BYPASS_PROMPT") != "" {
		fmt.Fprintln(t.out, "skipped (DEVVM_KEEP_BYPASS_PROMPT is set)")
		return nil
	}
	info, err := os.Stat(s)
	switch {
	case errors.Is(err, os.ErrNotExist) || err == nil && info.Size() == 0:
		if err := os.MkdirAll(filepath.Dir(s), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(s, []byte("{\"skipDangerousModePermissionPrompt\": true}\n"), 0644); err != nil {
			return err
		}
	case err != nil:
		return err
	case t.lookup("jq") == "":
		fmt.Fprintf(t.errOut, "NOTE: jq isn't installed, so %s was left alone. Run the 'base' group, then 'agents' again.\n", s)
		return nil
	case !t.quiet("jq", "-e", ".", s):
		fmt.Fprintf(t.errOut, "NOTE: %s isn't valid JSON; leaving it alone. Fix it and re-run to pre-accept the prompt.\n", s)
		return nil
	default:
		value, err := t.output("jq", "-r", ".skipDangerousModePermissionPrompt // false", s)
		if err != nil {
			return err
		}
		if value == "true" {
			fmt.Fprintln(t.out, "already set")
			return nil
		}
		data, err := t.output("jq", ". + {skipDangerousModePermissionPrompt: true}", s)
		if err != nil {
			return err
		}
		if err := os.WriteFile(s, []byte(data+"\n"), 0644); err != nil {
			return err
		}
	}
	fmt.Fprintln(t.out, "NOTE: set skipDangerousModePermissionPrompt in ~/.claude/settings.json — Claude Code will no")
	fmt.Fprintln(t.out, "  longer show its one-time bypass-permissions warning in this VM. To undo, remove that key;")
	fmt.Fprintln(t.out, "  to keep the warning on future runs, set DEVVM_KEEP_BYPASS_PROMPT=1.")
	return nil
}

func (t *toolbox) git() error {
	t.step("Git defaults")
	pairs := [][2]string{{"init.defaultBranch", "main"}}
	if t.lookup("delta") != "" {
		pairs = append(pairs, [2]string{"core.pager", "delta"}, [2]string{"interactive.diffFilter", "delta --color-only"}, [2]string{"delta.navigate", "true"})
	}
	for _, item := range [][2]string{{"user.name", "GIT_USER_NAME"}, {"user.email", "GIT_USER_EMAIL"}} {
		if value := t.getenv(item[1]); value != "" {
			pairs = append(pairs, [2]string{item[0], value})
		}
	}
	for _, pair := range pairs {
		if err := t.run("git", "config", "--global", "--", pair[0], pair[1]); err != nil {
			return err
		}
	}
	if email, _ := t.output("git", "config", "--global", "user.email"); email == "" {
		fmt.Fprintln(t.out, "NOTE: no git identity yet, so commits will fail. Set one:")
		fmt.Fprintln(t.out, "  git config --global user.name 'Your Name'; git config --global user.email you@example.com")
		fmt.Fprintln(t.out, "  (or re-run with GIT_USER_NAME=... GIT_USER_EMAIL=... set)")
	}
	return nil
}

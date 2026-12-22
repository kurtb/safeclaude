package guest

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// gitStub logs each git invocation to $HOME/git. A clone must not be allowed
// to prompt; it creates the checkout, with an install.sh of mode
// $INSTALLER_MODE when that is set, unless $CLONE_STATUS makes it fail.
const gitStub = `
echo "$*" >>"$HOME/git"
if [ "$1" != clone ]; then exit 0; fi
test "${GIT_TERMINAL_PROMPT:-}" = 0
if [ "${CLONE_STATUS:-0}" != 0 ]; then exit "$CLONE_STATUS"; fi
for dir; do :; done
mkdir "$dir"
if [ -n "${INSTALLER_MODE:-}" ]; then
  printf '#!/bin/sh\necho "$KEEP_ZSHRC $CHSH $RUNZSH $(pwd)" >"$HOME/installer"\nexit "${INSTALLER_STATUS:-0}"\n' >"$dir/install.sh"
  chmod "$INSTALLER_MODE" "$dir/install.sh"
fi`

func TestPersonalPreconditions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		groups  []string
		prepare func(*guest) *guest
		usage   bool
		want    string
	}{
		{name: "no group", usage: true, want: personalUsage},
		{name: "unknown group", groups: []string{"dotfiles"}, usage: true, want: personalUsage},
		{name: "unknown group after a valid one", groups: []string{"dotzsh", "Gstack"}, usage: true, want: personalUsage},
		{name: "help after a group is not help", groups: []string{"dotzsh", "--help"}, usage: true, want: personalUsage},
		{name: "root", groups: []string{"dotzsh"}, prepare: func(g *guest) *guest { g.euid = 0; return g }, want: "as dev, not root"},
		{name: "HOME unset", groups: []string{"dotzsh"}, prepare: func(g *guest) *guest { g.home = ""; return g }, want: "HOME is unset"},
		{name: "git missing", groups: []string{"dotzsh"}, prepare: func(g *guest) *guest {
			if err := os.Remove(filepath.Join(g.home, "bin/git")); err != nil {
				t.Fatal(err)
			}
			return g
		}, want: "missing git; run devvm-guest tools base node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, _ := sampleGuest(t)
			home := g.home
			stub(t, g, "git", gitStub)
			stub(t, g, "zsh", "exit 0")
			g = hostTools(t, g)
			if tc.prepare != nil {
				g = tc.prepare(g)
			}
			err := g.personal(t.Context(), tc.groups)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("personal(%q) = %v; want %q", tc.groups, err, tc.want)
			}
			var usage usageError
			if got := errors.As(err, &usage); got != tc.usage {
				t.Errorf("usage error = %t; want %t", got, tc.usage)
			}
			if calls := lines(t, filepath.Join(home, "git")); calls != nil {
				t.Errorf("git ran before the refusal: %q", calls)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q; want nothing", stdout.String())
			}
		})
	}

	for _, flag := range []string{"--help", "-h"} {
		t.Run(flag, func(t *testing.T) {
			g, stdout, _ := sampleGuest(t)
			g.euid = 0
			if err := g.personal(t.Context(), []string{flag, "ignored"}); err != nil {
				t.Fatal(err)
			}
			if stdout.String() != personalUsage+"\n" {
				t.Errorf("stdout = %q; want the usage text", stdout.String())
			}
		})
	}
}

func TestCheckoutRejectsUnsafeURL(t *testing.T) {
	for _, tc := range []struct{ name, repo string }{
		{"plain HTTP", "http://github.com/kurtb/dotzsh"},
		{"SSH URL", "ssh://git@github.com/kurtb/dotzsh"},
		{"SCP-style", "git@github.com:kurtb/dotzsh.git"},
		{"local path", "/srv/git/dotzsh"},
		{"file URL", "file:///srv/git/dotzsh"},
		{"option", "--upload-pack=touch /tmp/pwned"},
		{"git remote helper", "ext::sh -c id"},
		{"user and password", "https://dev:hunter2@github.com/kurtb/dotzsh"},
		{"token as user", "https://ghp_token@github.com/kurtb/dotzsh"},
		{"credentials in path", "https://github.com/kurtb@evil.example/dotzsh"},
		{"query string", "https://github.com/kurtb/dotzsh?token=ghp_x"},
		{"fragment", "https://github.com/kurtb/dotzsh#main"},
		{"space", "https://github.com/kurtb/dot zsh"},
		{"tab", "https://github.com/kurtb/dotzsh\t--upload-pack=x"},
		{"trailing newline", "https://github.com/kurtb/dotzsh\n"},
		{"embedded newline", "https://github.com/kurtb/dotzsh\nhttps://evil.example/x"},
		{"leading space", " https://github.com/kurtb/dotzsh"},
		{"no path", "https://github.com"},
		{"empty path", "https://github.com/"},
		{"port", "https://github.com:8443/kurtb/dotzsh"},
		{"upper-case scheme", "HTTPS://github.com/kurtb/dotzsh"},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			stub(t, g, "git", gitStub)
			dir := filepath.Join(g.home, "dev/dotzsh")
			err := hostTools(t, g).checkout(t.Context(), dir, tc.repo, "main")
			if err == nil || !strings.Contains(err.Error(), "HTTPS repository URL without credentials") {
				t.Errorf("checkout(%q) = %v; want the URL rejected", tc.repo, err)
			}
			if calls := lines(t, filepath.Join(g.home, "git")); calls != nil {
				t.Errorf("git ran for a rejected URL: %q", calls)
			}
			if _, err := os.Lstat(filepath.Dir(dir)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("rejected URL created %s: %v", filepath.Dir(dir), err)
			}
		})
	}
}

func TestCheckoutClone(t *testing.T) {
	const repo = "https://git.example.com/team/dot-files.git"
	for _, tc := range []struct {
		name, ref, env string
		wantErr        string
		wantStatus     int
		wantCalls      func(dir string) []string
	}{
		{
			name: "default branch",
			wantCalls: func(dir string) []string {
				return []string{"clone --depth 1 --single-branch -- " + repo + " " + dir}
			},
		},
		{
			name: "branch or tag",
			ref:  "release/v1.2",
			wantCalls: func(dir string) []string {
				return []string{
					"check-ref-format refs/heads/release/v1.2",
					"clone --depth 1 --single-branch --branch release/v1.2 -- " + repo + " " + dir,
				}
			},
		},
		{
			name:       "clone fails",
			env:        "CLONE_STATUS=128",
			wantErr:    "clone failed; check the repo/ref, egress and guest-local GitHub auth: git: exit status 128",
			wantStatus: 128,
			wantCalls: func(dir string) []string {
				return []string{"clone --depth 1 --single-branch -- " + repo + " " + dir}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			stub(t, g, "git", gitStub)
			dir := filepath.Join(g.home, "a/b/checkout")
			err := hostTools(t, g).withEnv(tc.env).checkout(t.Context(), dir, repo, tc.ref)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("checkout = %v; want error %q", err, tc.wantErr)
			}
			var exit *exec.ExitError
			if tc.wantStatus != 0 && (!errors.As(err, &exit) || exit.ExitCode() != tc.wantStatus) {
				t.Errorf("checkout = %v; want git's exit status %d", err, tc.wantStatus)
			}
			if got, want := lines(t, filepath.Join(g.home, "git")), tc.wantCalls(dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("git calls = %q; want %q", got, want)
			}
			if _, err := os.Stat(dir); (err == nil) != (tc.wantErr == "") {
				t.Errorf("checkout directory after %q: %v", tc.name, err)
			}
		})
	}
}

// realGit returns a guest that runs the host's git without the machine's configuration.
func realGit(t *testing.T, g *guest) *guest {
	t.Helper()
	return hostTools(t, g, "git").withEnv("GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.invalid")
}

func TestCheckoutRejectsInvalidRef(t *testing.T) {
	for _, ref := range []string{"bad..ref", "main lock", "trailing.lock", "a^{commit}", "/main", "@{-1}"} {
		t.Run(ref, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			g = realGit(t, g)
			// Only the ref check reaches the real git; a clone would use the network.
			stub(t, g, "git", `
if [ "$1" = clone ]; then echo "$*" >>"$HOME/git"; exit 1; fi
exec "$HOME/host/git" "$@"`)
			dir := filepath.Join(g.home, "dev/dotzsh")
			err := g.checkout(t.Context(), dir, "https://example.invalid/kurtb/dotzsh", ref)
			if err == nil || !strings.Contains(err.Error(), "invalid branch or tag") {
				t.Errorf("checkout with ref %q = %v; want it rejected", ref, err)
			}
			if calls := lines(t, filepath.Join(g.home, "git")); calls != nil {
				t.Errorf("clone attempted with an invalid ref: %q", calls)
			}
			if _, err := os.Lstat(filepath.Dir(dir)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("invalid ref created %s: %v", filepath.Dir(dir), err)
			}
		})
	}
}

func TestCheckoutExisting(t *testing.T) {
	const origin = "https://github.com/kurtb/dotzsh"
	const mismatch = "not the requested checkout"
	// repo builds: commit one (branch old, tag v1, annotated tag a1), then commit two on main.
	repo := func(t *testing.T, g *guest, dir string) {
		for _, args := range [][]string{
			{"init", "-q", "-b", "main", dir},
			{"-C", dir, "remote", "add", "origin", origin},
			{"-C", dir, "commit", "-q", "--allow-empty", "-m", "one"},
			{"-C", dir, "branch", "old"},
			{"-C", dir, "tag", "v1"},
			{"-C", dir, "tag", "-a", "-m", "annotated", "a1"},
			{"-C", dir, "commit", "-q", "--allow-empty", "-m", "two"},
			{"-C", dir, "tag", "v2"},
		} {
			if err := g.run(t.Context(), "git", args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name string
		// prepare creates dir; when nil the standard repository is built.
		prepare func(t *testing.T, g *guest, dir string)
		// detach checks out this revision before the call.
		detach, repo, ref string
		wantErr           string
	}{
		{name: "same origin, no ref", repo: origin},
		{name: "branch at HEAD", repo: origin, ref: "main"},
		{name: "tag at HEAD", repo: origin, ref: "v2"},
		{name: "detached at a tag", detach: "v1", repo: origin, ref: "v1"},
		{name: "detached at an annotated tag", detach: "a1", repo: origin, ref: "a1"},
		{name: "detached at a branch tip", detach: "old", repo: origin, ref: "old"},
		{name: "branch behind HEAD", repo: origin, ref: "old", wantErr: "is not at old"},
		{name: "tag behind HEAD", repo: origin, ref: "v1", wantErr: "is not at v1"},
		{name: "branch ahead of HEAD", detach: "v1", repo: origin, ref: "main", wantErr: "is not at main"},
		{name: "unknown ref", repo: origin, ref: "release", wantErr: "is not at requested branch/tag release"},
		{name: "different origin", repo: "https://github.com/someone/dotzsh", wantErr: mismatch},
		{name: "origin differs by suffix", repo: origin + ".git", wantErr: mismatch},
		{name: "origin differs by case", repo: "https://github.com/Kurtb/dotzsh", wantErr: mismatch},
		{
			name:    "regular file",
			prepare: func(t *testing.T, _ *guest, dir string) { put(t, dir, "notes", 0644) },
			repo:    origin, wantErr: mismatch,
		},
		{
			name: "directory without git",
			prepare: func(t *testing.T, _ *guest, dir string) {
				put(t, filepath.Join(dir, "install.sh"), "#!/bin/sh\n", 0755)
			},
			repo: origin, wantErr: mismatch,
		},
		{
			name:    "empty directory",
			prepare: func(t *testing.T, _ *guest, dir string) { put(t, filepath.Join(dir, ".keep"), "", 0644) },
			repo:    origin, wantErr: mismatch,
		},
		{
			name: "git file instead of directory",
			prepare: func(t *testing.T, _ *guest, dir string) {
				put(t, filepath.Join(dir, ".git"), "gitdir: /elsewhere\n", 0644)
			},
			repo: origin, wantErr: mismatch,
		},
		{
			name: "repository without origin",
			prepare: func(t *testing.T, g *guest, dir string) {
				if err := g.run(t.Context(), "git", "init", "-q", dir); err != nil {
					t.Fatal(err)
				}
			},
			repo: origin, wantErr: mismatch,
		},
		{
			name: "symlink to a matching checkout",
			prepare: func(t *testing.T, g *guest, dir string) {
				repo(t, g, dir+".real")
				if err := os.Symlink(dir+".real", dir); err != nil {
					t.Fatal(err)
				}
			},
			repo: origin, wantErr: mismatch,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			g = realGit(t, g)
			dir := filepath.Join(g.home, "dev/dotzsh")
			if err := os.MkdirAll(filepath.Dir(dir), 0755); err != nil {
				t.Fatal(err)
			}
			standard := tc.prepare == nil
			if standard {
				repo(t, g, dir)
			} else {
				tc.prepare(t, g, dir)
			}
			if tc.detach != "" {
				if err := g.run(t.Context(), "git", "-C", dir, "checkout", "-q", "--detach", tc.detach); err != nil {
					t.Fatal(err)
				}
			}
			before := snapshot(t, dir)
			var head string
			if standard {
				head = gitState(t, g, dir)
			}

			err := g.checkout(t.Context(), dir, tc.repo, tc.ref)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("checkout = %v; want error %q", err, tc.wantErr)
			}
			if after := snapshot(t, dir); after != before {
				t.Errorf("existing path was modified:\nbefore:\n%s\nafter:\n%s", before, after)
			}
			if standard {
				if got := gitState(t, g, dir); got != head {
					t.Errorf("checkout state changed from %q to %q", head, got)
				}
			}
		})
	}
}

// gitState describes what an existing checkout points at.
func gitState(t *testing.T, g *guest, dir string) string {
	t.Helper()
	var state []string
	for _, args := range [][]string{
		{"rev-parse", "HEAD"}, {"rev-parse", "--abbrev-ref", "HEAD"},
		{"config", "--get", "remote.origin.url"}, {"for-each-ref"}, {"status", "--porcelain"},
	} {
		out, err := g.output(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		state = append(state, out)
	}
	return strings.Join(state, "\n")
}

// snapshot lists the working-tree entries under path, without git's own bookkeeping.
func snapshot(t *testing.T, path string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b.WriteString(p + " " + info.Mode().String())
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			b.WriteString(" " + sha(string(data)))
		}
		b.WriteString("\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestInstallPersonal(t *testing.T) {
	for _, tc := range []struct {
		name, group string
		tools       []string
		env         []string
		wantErr     string
		wantStatus  int
		// wantClone is the expected clone call, with DIR for the checkout path under HOME.
		wantClone, wantDir string
		wantInstaller      bool
	}{
		{
			name: "dotzsh", group: "dotzsh", tools: []string{"zsh"}, env: []string{"INSTALLER_MODE=755"},
			wantClone: "clone --depth 1 --single-branch -- https://github.com/kurtb/dotzsh DIR", wantDir: "dev/dotzsh", wantInstaller: true,
		},
		{
			name: "dotvim", group: "dotvim", tools: []string{"nvim"}, env: []string{"INSTALLER_MODE=755"},
			wantClone: "clone --depth 1 --single-branch -- https://github.com/kurtb/dotvim DIR", wantDir: "dev/dotvim", wantInstaller: true,
		},
		{
			name: "dotclaude follows main", group: "dotclaude", env: []string{"INSTALLER_MODE=755"},
			wantClone: "clone --depth 1 --single-branch --branch main -- https://github.com/kurtb/dotclaude DIR", wantDir: "dev/dotclaude", wantInstaller: true,
		},
		{
			name: "source override", group: "dotvim", tools: []string{"nvim"},
			env:       []string{"INSTALLER_MODE=755", "DOTVIM_REPO=https://git.example.com/me/vim", "DOTVIM_REF=v2", "DOTZSH_REF=ignored"},
			wantClone: "clone --depth 1 --single-branch --branch v2 -- https://git.example.com/me/vim DIR", wantDir: "dev/dotvim", wantInstaller: true,
		},
		{
			name: "override with credentials", group: "dotvim", tools: []string{"nvim"},
			env:     []string{"DOTVIM_REPO=https://me:secret@git.example.com/me/vim"},
			wantErr: "guest-personal: use an HTTPS repository URL without credentials",
		},
		{name: "dotzsh without zsh", group: "dotzsh", wantErr: "guest-personal: missing zsh; run devvm-guest tools base node"},
		{name: "dotvim without nvim", group: "dotvim", tools: []string{"zsh"}, wantErr: "guest-personal: missing nvim"},
		{name: "gstack without bun", group: "gstack", tools: []string{"node", "sudo"}, wantErr: "guest-personal: missing bun"},
		{name: "gstack without node", group: "gstack", tools: []string{"bun", "sudo"}, wantErr: "guest-personal: missing node"},
		{name: "gstack without sudo", group: "gstack", tools: []string{"bun", "node"}, wantErr: "guest-personal: missing sudo"},
		{
			name: "gstack checkout runs upstream setup", group: "gstack", tools: []string{"bun", "node", "sudo"},
			wantClone: "clone --depth 1 --single-branch -- https://github.com/garrytan/gstack DIR", wantDir: ".claude/skills/gstack",
			wantErr: "guest-personal: " + "HOME/.claude/skills/gstack/setup: executable file not found",
		},
		{
			name: "installer missing", group: "dotzsh", tools: []string{"zsh"},
			wantClone: "clone --depth 1 --single-branch -- https://github.com/kurtb/dotzsh DIR", wantDir: "dev/dotzsh",
			wantErr: "HOME/dev/dotzsh/install.sh is missing or not executable",
		},
		{
			name: "installer not executable", group: "dotzsh", tools: []string{"zsh"}, env: []string{"INSTALLER_MODE=644"},
			wantClone: "clone --depth 1 --single-branch -- https://github.com/kurtb/dotzsh DIR", wantDir: "dev/dotzsh",
			wantErr: "HOME/dev/dotzsh/install.sh is missing or not executable",
		},
		{
			name: "installer fails", group: "dotzsh", tools: []string{"zsh"}, env: []string{"INSTALLER_MODE=755", "INSTALLER_STATUS=6"},
			wantClone: "clone --depth 1 --single-branch -- https://github.com/kurtb/dotzsh DIR", wantDir: "dev/dotzsh",
			wantErr: "install.sh: exit status 6", wantStatus: 6, wantInstaller: true,
		},
		{
			name: "clone fails", group: "dotzsh", tools: []string{"zsh"}, env: []string{"CLONE_STATUS=128"},
			wantClone: "clone --depth 1 --single-branch -- https://github.com/kurtb/dotzsh DIR", wantDir: "dev/dotzsh",
			wantErr: "guest-personal: clone failed", wantStatus: 128,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, _ := sampleGuest(t)
			stub(t, g, "git", gitStub)
			for _, name := range tc.tools {
				stub(t, g, name, "exit 99")
			}
			g = hostTools(t, g).withEnv(tc.env...)
			dir := filepath.Join(g.home, tc.wantDir)

			err := g.personal(t.Context(), []string{tc.group})
			wantErr := strings.ReplaceAll(tc.wantErr, "HOME", g.home)
			if wantErr == "" && err != nil || wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)) {
				t.Fatalf("personal(%s) = %v; want error %q", tc.group, err, wantErr)
			}
			var exit *exec.ExitError
			if tc.wantStatus != 0 && (!errors.As(err, &exit) || exit.ExitCode() != tc.wantStatus) {
				t.Errorf("personal(%s) = %v; want the child's exit status %d", tc.group, err, tc.wantStatus)
			}
			var clone string
			for _, call := range lines(t, filepath.Join(g.home, "git")) {
				if strings.HasPrefix(call, "clone ") {
					clone = call
				}
			}
			if want := strings.ReplaceAll(tc.wantClone, "DIR", dir); clone != want {
				t.Errorf("clone = %q; want %q", clone, want)
			}
			installer, err := os.ReadFile(filepath.Join(g.home, "installer"))
			switch {
			case !tc.wantInstaller:
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("installer ran: %q, %v", installer, err)
				}
			case err != nil:
				t.Error(err)
			default:
				// Oh My Zsh must not replace the rc file the toolbox manages, change the shell or start zsh.
				if want := "yes no no " + dir + "\n"; string(installer) != want {
					t.Errorf("installer saw %q; want %q", installer, want)
				}
			}
			if !strings.HasPrefix(stdout.String(), "==> "+tc.group+"\n") {
				t.Errorf("stdout = %q; want the group announced", stdout.String())
			}
		})
	}
}

func TestPersonalStopsAtFirstFailingGroup(t *testing.T) {
	g, stdout, _ := sampleGuest(t)
	stub(t, g, "git", gitStub)
	stub(t, g, "zsh", "exit 0")
	g = hostTools(t, g).withEnv("INSTALLER_MODE=755")
	err := g.personal(t.Context(), []string{"dotclaude", "dotvim", "dotzsh"})
	if err == nil || !strings.Contains(err.Error(), "missing nvim") {
		t.Fatalf("personal = %v; want the dotvim prerequisite reported", err)
	}
	if got, want := stdout.String(), "==> dotclaude\n==> dotvim\n"; got != want {
		t.Errorf("stdout = %q; want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(g.home, "dev/dotzsh")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("group after the failure was installed: %v", err)
	}
}

// gstackCheckout creates a gstack checkout whose programs log to $HOME/calls
// and fail the step named by $FAIL. "browse goto" writes its state file unless
// $STATE is none.
func gstackCheckout(t *testing.T, g *guest) string {
	t.Helper()
	dir := filepath.Join(g.home, ".claude/skills/gstack")
	script := func(body string) string { return "#!/bin/sh\nset -eu\n" + body + "\n" }
	put(t, filepath.Join(dir, "setup"), script(`
echo "setup $* in $(pwd)" >>"$HOME/calls"
if [ "$FAIL" = setup ]; then exit 7; fi`), 0755)
	put(t, filepath.Join(dir, "bin/gstack-browser-ensure"), script(`
echo "ensure $* in $(pwd)" >>"$HOME/calls"
if [ "$FAIL" = ensure ]; then exit 7; fi`), 0755)
	put(t, filepath.Join(dir, "browse/dist/browse"), script(`
echo "browse $*" >>"$HOME/calls"
case "$1" in
  goto)
    test "$(pwd)" != "`+dir+`"
    if [ "$STATE" != none ]; then mkdir -p "$(dirname "$BROWSE_STATE_FILE")"; : >"$BROWSE_STATE_FILE"; fi
    if [ "$FAIL" = hang ]; then echo started; exec sleep 30; fi
    if [ "$FAIL" = goto ]; then exit 7; fi ;;
  stop)
    test -e "$BROWSE_STATE_FILE"
    echo noise; echo noise >&2
    if [ "$FAIL" = stop ]; then exit 7; fi ;;
esac`), 0755)
	stub(t, g, "node", `
echo "node $* in $(pwd)" >>"$HOME/calls"
if [ "$FAIL" = "$2" ]; then exit 7; fi`)
	return dir
}

func TestInstallGstack(t *testing.T) {
	steps := func(dir string) []string {
		return []string{
			"setup --host claude --no-browser in " + dir,
			"node node_modules/playwright/cli.js install-deps chromium in " + dir,
			"node node_modules/playwright/cli.js install chromium in " + dir,
			"ensure --check in " + dir,
			"browse goto about:blank",
			"browse stop",
		}
	}
	for _, tc := range []struct {
		name, fail, state string
		prepare           func(t *testing.T, dir string)
		wantErr           string
		wantStatus        int
		// wantSteps is how many of the steps run; wantStop adds the browser stop after them.
		wantSteps  int
		wantStop   bool
		wantErrOut string
	}{
		{name: "ready", wantSteps: 5, wantStop: true},
		{name: "ready without browser state", state: "none", wantSteps: 5},
		{name: "upstream setup fails", fail: "setup", wantErr: "setup: exit status 7", wantStatus: 7, wantSteps: 1},
		{name: "browser dependencies fail", fail: "install-deps", wantErr: "node: exit status 7", wantStatus: 7, wantSteps: 2},
		{name: "browser download fails", fail: "install", wantErr: "node: exit status 7", wantStatus: 7, wantSteps: 3},
		{
			name: "browse binary missing",
			prepare: func(t *testing.T, dir string) {
				if err := os.Remove(filepath.Join(dir, "browse/dist/browse")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "gstack browse binary is missing", wantSteps: 3,
		},
		{
			name: "browse binary not executable",
			prepare: func(t *testing.T, dir string) {
				if err := os.Chmod(filepath.Join(dir, "browse/dist/browse"), 0644); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "gstack browse binary is missing", wantSteps: 3,
		},
		{name: "browser check fails", fail: "ensure", wantErr: "gstack-browser-ensure: exit status 7", wantStatus: 7, wantSteps: 4},
		{
			name: "browser cannot launch", fail: "goto",
			wantErr: "gstack browse cannot launch; see vm/PERSONAL.md (Chromium sandbox)", wantStatus: 7, wantSteps: 5, wantStop: true,
		},
		{
			name: "browser cannot launch and left no state", fail: "goto", state: "none",
			wantErr: "gstack browse cannot launch", wantStatus: 7, wantSteps: 5,
		},
		{
			name: "readiness browser will not stop", fail: "stop", wantSteps: 5, wantStop: true,
			wantErrOut: "could not stop the gstack readiness browser: ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, stderr := sampleGuest(t)
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			dir := gstackCheckout(t, g)
			if tc.prepare != nil {
				tc.prepare(t, dir)
			}
			g = hostTools(t, g).withEnv("FAIL="+tc.fail, "STATE="+tc.state)

			err := g.installGstack(t.Context(), dir)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("installGstack = %v; want error %q", err, tc.wantErr)
			}
			var exit *exec.ExitError
			if tc.wantStatus != 0 && (!errors.As(err, &exit) || exit.ExitCode() != tc.wantStatus) {
				t.Errorf("installGstack = %v; want the child's exit status %d", err, tc.wantStatus)
			}
			want := steps(dir)[:tc.wantSteps]
			if tc.wantStop {
				want = append(want, "browse stop")
			}
			if got := lines(t, filepath.Join(g.home, "calls")); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("steps = %q; want %q", got, want)
			}
			if !strings.Contains(stderr.String(), tc.wantErrOut) || tc.wantErrOut == "" && stderr.Len() != 0 {
				t.Errorf("stderr = %q; want %q", stderr.String(), tc.wantErrOut)
			}
			if strings.Contains(stdout.String()+stderr.String(), "noise") {
				t.Errorf("output of stopping the readiness browser was shown: %q %q", stdout.String(), stderr.String())
			}
			if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
				t.Errorf("temporary files remain: %v, %v", files, err)
			}
		})
	}
}

func TestInstallGstackInterruptStopsBrowser(t *testing.T) {
	g, _, _ := sampleGuest(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	dir := gstackCheckout(t, g)
	g = hostTools(t, g, "sleep").withEnv("FAIL=hang", "STATE=")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g.out = outputFunc(func(data []byte) (int, error) {
		if bytes.Contains(data, []byte("started")) {
			cancel()
		}
		return len(data), nil
	})

	err := g.installGstack(ctx, dir)
	if err == nil || ctx.Err() == nil {
		t.Fatalf("installGstack = %v; cancellation = %v", err, ctx.Err())
	}
	calls := lines(t, filepath.Join(g.home, "calls"))
	if len(calls) == 0 || calls[len(calls)-1] != "browse stop" {
		t.Errorf("steps = %q; want the readiness browser stopped after the interrupt", calls)
	}
	if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
		t.Errorf("temporary files remain: %v, %v", files, err)
	}
}

func TestCheckoutLocalFailures(t *testing.T) {
	g, _, _ := sampleGuest(t)
	const repo = "https://example.invalid/repo"
	stub(t, g, "git", `
case "$*" in
    check-ref-format*) exit 0 ;;
    *"config --get remote.origin.url") echo https://example.invalid/repo ;;
    *"rev-parse HEAD") exit 19 ;;
    *"rev-parse --verify"*) echo commit ;;
    *) exit 23 ;;
esac`)
	link := filepath.Join(g.home, "parent")
	if err := os.Symlink("absent", link); err != nil {
		t.Fatal(err)
	}
	if err := g.checkout(t.Context(), filepath.Join(link, "repo"), repo, ""); !errors.Is(err, os.ErrExist) {
		t.Errorf("create parent over dangling symlink = %v", err)
	}
	file := filepath.Join(g.home, "file")
	put(t, file, "original", 0600)
	if err := g.checkout(t.Context(), filepath.Join(file, "repo"), repo, ""); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("inspect checkout = %v", err)
	}
	dir := filepath.Join(g.home, "checkout")
	makeDir(t, filepath.Join(dir, ".git"))
	if err := g.checkout(t.Context(), dir, repo, "main"); err == nil || !strings.Contains(err.Error(), "git: exit status 19") {
		t.Errorf("unreadable HEAD = %v", err)
	}
}

func TestGstackNeedsSmokeDirectory(t *testing.T) {
	g, _, _ := sampleGuest(t)
	dir := gstackCheckout(t, g)
	g = g.withEnv("FAIL=")
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("TMPDIR", missing)
	if err := g.installGstack(t.Context(), dir); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), missing) {
		t.Errorf("installGstack = %v", err)
	}
	if calls := read(t, filepath.Join(g.home, "calls")); strings.Contains(calls, "browse goto") {
		t.Errorf("launched browser without a state directory: %s", calls)
	}
}

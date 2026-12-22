package guest

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// hostTools limits PATH to the guest's stub directory plus the named host
// programs, so a tool that happens to be installed on the test machine cannot
// satisfy a lookup. It skips the test when a named program is unavailable.
func hostTools(t *testing.T, g *guest, names ...string) *guest {
	t.Helper()
	dir := filepath.Join(g.home, "host")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	// The stubs themselves need these.
	for _, name := range append([]string{"cat", "mkdir", "cp", "chmod", "dirname"}, names...) {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("host has no %s: %v", name, err)
		}
		if err := os.Symlink(path, filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrExist) {
			t.Fatal(err)
		}
	}
	return g.withEnv("PATH=" + filepath.Join(g.home, "bin") + string(os.PathListSeparator) + dir)
}

// serve stubs curl to answer each URL with the file named after its last path
// element, and to fail like curl -f for anything else. Requested URLs are
// logged to $HOME/urls. A request discarding its body prints the "effective"
// entry instead, as curl -w '%{url_effective}' would after redirects.
func serve(t *testing.T, g *guest, files map[string]string) {
	t.Helper()
	for name, data := range files {
		put(t, filepath.Join(g.home, "serve", name), data, 0644)
	}
	stub(t, g, "curl", `
test "$1 $2 $3 $4 $5" = "--proto =https --proto-redir =https -fsSL"
out= prev= url=
for arg; do
  if [ "$prev" = -o ]; then out=$arg; fi
  prev=$arg url=$arg
done
echo "$url" >>"$HOME/urls"
if [ "$out" = /dev/null ]; then cat "$HOME/serve/effective"; exit 0; fi
src="$HOME/serve/${url##*/}"
test -f "$src" || exit 22
cat "$src" >"$out"`)
}

// stubTar makes tar "extract" an archive by copying it to member, or to the
// member named on the command line, as an executable file.
func stubTar(t *testing.T, g *guest, member string) {
	t.Helper()
	stub(t, g, "tar", `
test "$1" = -xzf && test "$3" = -C
member=${5:-`+member+`}
mkdir -p "$(dirname "$4/$member")"
cp "$2" "$4/$member"
chmod 755 "$4/$member"`)
}

// stubSudo logs each sudo invocation to $HOME/sudo and fails the one containing $SUDO_FAIL.
func stubSudo(t *testing.T, g *guest) {
	t.Helper()
	stub(t, g, "sudo", `
echo "$*" >>"$HOME/sudo"
if [ -n "${SUDO_FAIL:-}" ]; then case "$*" in *"$SUDO_FAIL"*) exit 42 ;; esac; fi`)
}

func sampleToolbox(t *testing.T, g *guest) *toolbox {
	t.Helper()
	box := &toolbox{
		guest:   g,
		bin:     filepath.Join(g.home, ".local/bin"),
		opt:     filepath.Join(g.home, ".local/opt"),
		rc:      filepath.Join(g.home, ".config/devvm/shellrc.sh"),
		fnm:     filepath.Join(g.home, ".local/share/fnm"),
		bun:     filepath.Join(g.home, ".bun"),
		npm:     filepath.Join(g.home, ".npm-global"),
		tmp:     t.TempDir(),
		gnuArch: "x86_64", altArch: "x86_64", fnmArch: "linux", miseArch: "x64",
	}
	if err := os.MkdirAll(box.bin, 0755); err != nil {
		t.Fatal(err)
	}
	return box
}

// lines returns the lines of a log file written by a stub, or nil when the stub never ran.
func lines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func sha(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }

func TestToolsRefusesBeforeChangingAnything(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*guest) *guest
		groups  []string
		want    string
	}{
		{"root", func(g *guest) *guest { g.euid = 0; return g }, nil, "run as dev, not root"},
		{"sudo missing", func(g *guest) *guest {
			if err := os.Remove(filepath.Join(g.home, "bin/sudo")); err != nil {
				t.Fatal(err)
			}
			return g
		}, nil, "sudo not found"},
		{"HOME unset", func(g *guest) *guest { g.home = ""; return g }, nil, "HOME is unset"},
		{"unknown group", nil, []string{"nosuch"}, "unknown group: nosuch (base | node | mise | agents | git)"},
		{"unknown group after valid ones", nil, []string{"base", "git", "Node"}, "unknown group: Node"},
		{"empty group", nil, []string{""}, "unknown group: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, _ := sampleGuest(t)
			home := g.home
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			stubSudo(t, g)
			g = hostTools(t, g)
			if tc.prepare != nil {
				g = tc.prepare(g)
			}
			if err := g.tools(t.Context(), tc.groups); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("tools(%q) = %v; want %q", tc.groups, err, tc.want)
			}
			for _, name := range []string{"sudo", ".config", ".local", ".bashrc", ".zshrc", ".profile"} {
				if _, err := os.Lstat(filepath.Join(home, name)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s exists after a refused run: %v", name, err)
				}
			}
			if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
				t.Errorf("temporary files after a refused run: %v, %v", files, err)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q; want nothing", stdout.String())
			}
		})
	}
}

// Guests set up by the Bash guest-tools.sh hold its double-quoted source line.
func TestToolsKeepsTheBashProfileLine(t *testing.T) {
	g, _, _ := sampleGuest(t)
	t.Setenv("TMPDIR", t.TempDir())
	stub(t, g, "sudo", "exit 1")
	g = hostTools(t, g, "git")
	g = g.withEnv("HOME="+g.home, "GIT_CONFIG_NOSYSTEM=1", "GIT_USER_EMAIL=dev@example.invalid")
	rc := filepath.Join(g.home, ".config/devvm/shellrc.sh")
	old := fmt.Sprintf("# mine\n\n[ -r %q ] && . %q   # devvm guest-tools\n", rc, rc)
	for _, name := range []string{".bashrc", ".zshrc", ".profile"} {
		put(t, filepath.Join(g.home, name), old, 0600)
	}
	if err := g.tools(t.Context(), []string{"git"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".bashrc", ".zshrc", ".profile"} {
		if got := read(t, filepath.Join(g.home, name)); got != old {
			t.Errorf("%s changed to %q; want the existing source line kept as the only one", name, got)
		}
	}
}

func TestToolsShellProfile(t *testing.T) {
	for _, tc := range []struct {
		name, home string
	}{
		{name: "plain home", home: "home"},
		{name: "home with a space", home: "my home"},
		{name: "home with a quote", home: "dev's home"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, _ := sampleGuest(t)
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			stub(t, g, "sudo", "exit 1")
			g = hostTools(t, g, "git")
			g.home = filepath.Join(g.home, tc.home)
			g = g.withEnv("HOME="+g.home, "GIT_CONFIG_NOSYSTEM=1", "GIT_USER_EMAIL=dev@example.invalid")
			put(t, filepath.Join(g.home, ".bashrc"), "# mine\n", 0600)

			for range 3 {
				if err := g.tools(t.Context(), []string{"git"}); err != nil {
					t.Fatal(err)
				}
			}
			rc := filepath.Join(g.home, ".config/devvm/shellrc.sh")
			if got := read(t, rc); got != string(toolboxProfile) {
				t.Errorf("%s does not hold the embedded profile", rc)
			}
			for _, name := range []string{".bashrc", ".zshrc", ".profile"} {
				if got := strings.Count(read(t, filepath.Join(g.home, name)), "# devvm guest-tools"); got != 1 {
					t.Errorf("%s sources the profile %d times after three runs; want 1", name, got)
				}
			}
			if got := read(t, filepath.Join(g.home, ".bashrc")); !strings.HasPrefix(got, "# mine\n") {
				t.Errorf(".bashrc lost its contents: %q", got)
			}
			// The appended line must source the profile whatever HOME contains.
			put(t, rc, "echo profile sourced\n", 0644)
			out, err := exec.CommandContext(t.Context(), "/bin/sh", filepath.Join(g.home, ".profile")).CombinedOutput()
			if err != nil || string(out) != "profile sourced\n" {
				t.Errorf("sourcing .profile printed %q, %v", out, err)
			}
			if want := "Open a new shell (or: . " + rc + ") to pick up PATH"; !strings.Contains(stdout.String(), want) {
				t.Errorf("stdout = %q; want %q", stdout.String(), want)
			}
			if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
				t.Errorf("temporary files remain: %v, %v", files, err)
			}
		})
	}
}

func TestToolsStopsWhenStartupFileIsUnreadable(t *testing.T) {
	g, _, _ := sampleGuest(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	stub(t, g, "sudo", "exit 1")
	stub(t, g, "git", `echo "$*" >>"$HOME/git"`)
	g = hostTools(t, g)
	// A directory cannot be read as a startup file, whoever runs the test.
	if err := os.Mkdir(filepath.Join(g.home, ".zshrc"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := g.tools(t.Context(), []string{"git"}); err == nil || !strings.Contains(err.Error(), ".zshrc") {
		t.Fatalf("tools = %v; want the unreadable .zshrc reported", err)
	}
	if calls := lines(t, filepath.Join(g.home, "git")); calls != nil {
		t.Errorf("group ran without a shell profile: %q", calls)
	}
	if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
		t.Errorf("temporary files remain: %v, %v", files, err)
	}
}

func TestToolsSummary(t *testing.T) {
	g, stdout, _ := sampleGuest(t)
	t.Setenv("TMPDIR", t.TempDir())
	stub(t, g, "sudo", "exit 1")
	g = hostTools(t, g, "git").withEnv("GIT_CONFIG_NOSYSTEM=1")
	if err := g.tools(t.Context(), []string{"git", "git"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"\n==> Done\n",
		"  hadolint    MISSING\n",
		"  claude      MISSING\n",
		"(MISSING only means that tool's group hasn't been run in this VM yet.)\n",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout.String())
		}
	}
}

func TestToolsAllGroupsAlreadyInstalled(t *testing.T) {
	g, stdout, stderr := sampleGuest(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	stubSudo(t, g)
	stub(t, g, "apt-cache", `test "$*" = "show git-delta"`)
	stub(t, g, "curl", `echo "$*" >>"$HOME/urls"; exit 22`)
	stub(t, g, "mise", `printf '2026.1.0 linux-x64\nupdate available\n'`)
	for _, name := range []string{"hadolint", "nvim", "codex", "gemini", "cursor-agent", "delta"} {
		stub(t, g, name, "exit 0")
	}
	put(t, filepath.Join(g.home, ".local/share/fnm/fnm"), "#!/bin/sh\nexit 0\n", 0755)
	put(t, filepath.Join(g.home, ".local/share/fnm/aliases/default/bin/node"), "#!/bin/sh\necho v24.15.0\n", 0755)
	put(t, filepath.Join(g.home, ".bun/bin/bun"), "#!/bin/sh\nexit 0\n", 0755)
	g = hostTools(t, g, "git").withEnv("GIT_CONFIG_NOSYSTEM=1", "DEVVM_KEEP_BYPASS_PROMPT=1")

	if err := g.tools(t.Context(), nil); err != nil {
		t.Fatalf("tools: %v\n%s", err, stderr.String())
	}
	if urls := lines(t, filepath.Join(g.home, "urls")); urls != nil {
		t.Errorf("downloaded %q although every tool is installed", urls)
	}
	out := stdout.String()
	for _, step := range []string{"hadolint 2.12.0", "Neovim (latest stable)", "Bun", "Codex CLI", "Gemini CLI", "Cursor CLI"} {
		if !strings.Contains(out, "\n==> "+step+"\nalready installed\n") {
			t.Errorf("step %q did not report already installed:\n%s", step, out)
		}
	}
	for _, want := range []string{
		"\n==> mise\nalready installed: 2026.1.0 linux-x64\n",
		"  node        " + filepath.Join(g.home, ".local/share/fnm/aliases/default/bin/node") + "\n",
		"  bun         " + filepath.Join(g.home, ".bun/bin/bun") + "\n",
		"  mise        " + filepath.Join(g.home, "bin/mise") + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "MISSING only means") {
		t.Errorf("a full run explained missing groups:\n%s", out)
	}
	if got, err := g.output(t.Context(), "git", "config", "--global", "core.pager"); err != nil || got != "delta" {
		t.Errorf("core.pager = %q, %v; want delta", got, err)
	}
	if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
		t.Errorf("temporary files remain: %v, %v", files, err)
	}
}

func TestRefreshPath(t *testing.T) {
	g, _, _ := sampleGuest(t)
	box := sampleToolbox(t, g)
	box.guest = g.withEnv("PATH=/usr/bin:/bin")
	defaultNode := filepath.Join(box.fnm, "aliases/default/bin")
	for _, dir := range []string{box.fnm, defaultNode} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	// A file is not a usable PATH entry, and the Bun directory does not exist yet.
	put(t, filepath.Join(box.npm, "bin"), "", 0644)

	join := func(dirs ...string) string { return strings.Join(dirs, string(os.PathListSeparator)) }
	want := join(defaultNode, box.fnm, box.bin, "/usr/bin", "/bin")
	for range 2 {
		box.refreshPath()
		if got := box.getenv("PATH"); got != want {
			t.Fatalf("PATH = %q; want %q", got, want)
		}
	}
	if got := box.getenv("NPM_CONFIG_PREFIX"); got != box.npm {
		t.Errorf("NPM_CONFIG_PREFIX = %q; want %q", got, box.npm)
	}
	if got := box.getenv("FNM_DIR"); got != box.fnm {
		t.Errorf("FNM_DIR = %q; want %q", got, box.fnm)
	}

	// A group that installs Bun makes it visible to the groups after it.
	bun := filepath.Join(box.bun, "bin")
	if err := os.MkdirAll(bun, 0755); err != nil {
		t.Fatal(err)
	}
	box.refreshPath()
	if got, want := box.getenv("PATH"), join(bun, want); got != want {
		t.Fatalf("PATH = %q; want %q", got, want)
	}

	old := "/run/user/1000/fnm_multishells/1/bin"
	box.guest = box.withEnv("PATH=" + join(old, bun, defaultNode, "/usr/bin"))
	for range 2 {
		box.preferDefaultNode()
		if got, want := box.getenv("PATH"), join(defaultNode, old, bun, "/usr/bin"); got != want {
			t.Fatalf("PATH after preferDefaultNode = %q; want %q", got, want)
		}
	}
}

func TestToolboxBase(t *testing.T) {
	const (
		apt      = "env DEBIAN_FRONTEND=noninteractive apt-get "
		hadolint = "hadolint-Linux-x86_64"
		release  = "https://github.com/hadolint/hadolint/releases/download/v2.12.0/" + hadolint
		neovim   = "https://github.com/neovim/neovim/releases/latest/download/nvim-linux-x86_64.tar.gz"
		payload  = "#!/bin/sh\necho hadolint\n"
	)
	manifest := sha(payload) + "  " + hadolint + "\n"
	for _, tc := range []struct {
		name               string
		installed          []string
		deltaPackaged      bool
		env                []string
		files              map[string]string
		wantErr            string
		wantStatus         int
		wantSudo           int
		wantURLs           []string
		wantOut            []string
		wantHadolint, nvim bool
	}{
		{
			name:          "everything present",
			installed:     []string{"hadolint", "nvim"},
			deltaPackaged: true,
			wantSudo:      3,
			wantOut:       []string{"==> hadolint 2.12.0\nalready installed\n", "==> Neovim (latest stable)\nalready installed\n"},
		},
		{
			name:      "git-delta not packaged",
			installed: []string{"hadolint", "nvim"},
			wantSudo:  2,
			wantOut:   []string{"NOTE: git-delta isn't packaged for this release; skipping"},
		},
		{
			name:          "fresh install",
			deltaPackaged: true,
			files:         map[string]string{hadolint: payload, hadolint + ".sha256": manifest, "nvim-linux-x86_64.tar.gz": "#!/bin/sh\necho nvim\n"},
			wantSudo:      3,
			wantURLs:      []string{release, release + ".sha256", neovim},
			wantHadolint:  true,
			nvim:          true,
		},
		{
			name:         "hadolint version override",
			installed:    []string{"nvim"},
			env:          []string{"HADOLINT_VERSION=2.14.0"},
			files:        map[string]string{hadolint: payload, hadolint + ".sha256": manifest},
			wantSudo:     2,
			wantURLs:     []string{strings.Replace(release, "2.12.0", "2.14.0", 1), strings.Replace(release, "2.12.0", "2.14.0", 1) + ".sha256"},
			wantOut:      []string{"==> hadolint 2.14.0\n"},
			wantHadolint: true,
		},
		{
			name:     "hadolint checksum mismatch",
			files:    map[string]string{hadolint: "tampered", hadolint + ".sha256": manifest, "nvim-linux-x86_64.tar.gz": "nvim"},
			wantErr:  "hadolint checksum verification failed: SHA-256 mismatch for " + hadolint,
			wantSudo: 2,
			wantURLs: []string{release, release + ".sha256"},
		},
		{
			name:     "hadolint manifest for another file",
			files:    map[string]string{hadolint: payload, hadolint + ".sha256": sha(payload) + "  hadolint-Linux-arm64\n"},
			wantErr:  "hadolint checksum verification failed: no matching digest",
			wantSudo: 2,
			wantURLs: []string{release, release + ".sha256"},
		},
		{name: "Neovim download failed", installed: []string{"hadolint"}, wantErr: "curl: exit status 22", wantStatus: 22, wantSudo: 2, wantURLs: []string{neovim}},
		{
			name:       "hadolint manifest unavailable",
			files:      map[string]string{hadolint: payload},
			wantErr:    "curl: exit status 22",
			wantStatus: 22,
			wantSudo:   2,
			wantURLs:   []string{release, release + ".sha256"},
		},
		{
			name:       "apt update fails",
			env:        []string{"SUDO_FAIL=apt-get update"},
			wantErr:    "sudo: exit status 42",
			wantStatus: 42,
			wantSudo:   1,
		},
		{
			name:       "package install fails",
			env:        []string{"SUDO_FAIL=build-essential"},
			wantErr:    "sudo: exit status 42",
			wantStatus: 42,
			wantSudo:   2,
		},
		{
			name:          "git-delta install fails",
			deltaPackaged: true,
			env:           []string{"SUDO_FAIL=git-delta"},
			wantErr:       "sudo: exit status 42",
			wantStatus:    42,
			wantSudo:      3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, _ := sampleGuest(t)
			stubSudo(t, g)
			serve(t, g, tc.files)
			stubTar(t, g, "nvim-linux-x86_64/bin/nvim")
			if tc.deltaPackaged {
				stub(t, g, "apt-cache", `test "$*" = "show git-delta"`)
			} else {
				stub(t, g, "apt-cache", `echo "N: No packages found" >&2; exit 100`)
			}
			for _, name := range tc.installed {
				stub(t, g, name, "exit 0")
			}
			g = hostTools(t, g, "install", "ln").withEnv(tc.env...)
			box := sampleToolbox(t, g)
			stale := filepath.Join(box.opt, "nvim-linux-x86_64/stale")
			put(t, stale, "previous release", 0644)

			err := box.base(t.Context())
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("base = %v; want error %q", err, tc.wantErr)
			}
			var exit *exec.ExitError
			if tc.wantStatus != 0 && (!errors.As(err, &exit) || exit.ExitCode() != tc.wantStatus) {
				t.Errorf("base = %v; want the child's exit status %d", err, tc.wantStatus)
			}

			sudo := lines(t, filepath.Join(g.home, "sudo"))
			if len(sudo) != tc.wantSudo {
				t.Fatalf("sudo ran %d times, want %d: %q", len(sudo), tc.wantSudo, sudo)
			}
			if sudo[0] != apt+"update" {
				t.Errorf("first sudo call = %q; want apt-get update", sudo[0])
			}
			if len(sudo) > 1 {
				// Later groups rely on these packages.
				for _, pkg := range []string{"curl", "git", "jq", "unzip", "zsh", "shellcheck"} {
					if !strings.HasPrefix(sudo[1], apt+"install -y --no-install-recommends ") || !strings.Contains(sudo[1]+" ", " "+pkg+" ") {
						t.Errorf("package install %q lacks %s", sudo[1], pkg)
					}
				}
			}
			if len(sudo) > 2 && sudo[2] != apt+"install -y --no-install-recommends git-delta" {
				t.Errorf("third sudo call = %q; want the git-delta install", sudo[2])
			}
			if got := lines(t, filepath.Join(g.home, "urls")); !reflect.DeepEqual(got, tc.wantURLs) {
				t.Errorf("downloads = %q; want %q", got, tc.wantURLs)
			}
			for _, want := range tc.wantOut {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("stdout lacks %q:\n%s", want, stdout.String())
				}
			}

			installed := filepath.Join(box.bin, "hadolint")
			if !tc.wantHadolint {
				if _, err := os.Lstat(installed); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("hadolint installed unexpectedly: %v", err)
				}
			} else if got := read(t, installed); got != payload || !executable(installed) {
				t.Errorf("installed hadolint = %q, executable=%t", got, executable(installed))
			}
			link := filepath.Join(box.bin, "nvim")
			if !tc.nvim {
				if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("nvim linked unexpectedly: %v", err)
				}
				if got := read(t, stale); got != "previous release" {
					t.Errorf("existing Neovim release changed without a new install: %q", got)
				}
				return
			}
			if target, err := os.Readlink(link); err != nil || target != filepath.Join(box.opt, "nvim-linux-x86_64/bin/nvim") || !executable(link) {
				t.Errorf("nvim link = %q, %v, executable=%t", target, err, executable(link))
			}
			if _, err := os.Lstat(stale); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("previous Neovim release not replaced: %v", err)
			}
		})
	}
}

func TestToolboxNode(t *testing.T) {
	const (
		fnmURL = "https://github.com/Schniz/fnm/releases/latest/download/fnm-linux.zip"
		bunURL = "https://bun.sh/install"
	)
	// unzip "extracts" the downloaded archive as the fnm program.
	const unzip = `test "$1 $3 $4" = "-oq fnm -d"; cp "$2" "$5/fnm"; chmod 644 "$5/fnm"`
	const fnm = `#!/bin/sh
echo "$*" >>"$HOME/fnm-calls"
if [ "$1" = default ]; then
  mkdir -p "$FNM_DIR/aliases/default/bin"
  printf '#!/bin/sh\necho v24.15.0\n' >"$FNM_DIR/aliases/default/bin/node"
  chmod 755 "$FNM_DIR/aliases/default/bin/node"
fi
`
	const bunInstaller = `set -eu
echo "installing bun for $SHELL"
if [ "${BUN_FAIL:-}" = status ]; then echo "bun: unsupported platform" >&2; exit 9; fi
if [ "${BUN_FAIL:-}" = silent ]; then exit 0; fi
mkdir -p "$BUN_INSTALL/bin"
printf '#!/bin/sh\n' >"$BUN_INSTALL/bin/bun"
chmod 755 "$BUN_INSTALL/bin/bun"
`
	for _, tc := range []struct {
		name       string
		unzip      bool
		env        []string
		files      map[string]string
		wantErr    string
		wantURLs   []string
		wantErrOut string
		wantBun    bool
	}{
		{
			name:     "fresh install",
			unzip:    true,
			files:    map[string]string{"fnm-linux.zip": fnm, "install": bunInstaller},
			wantURLs: []string{fnmURL, bunURL},
			wantBun:  true,
		},
		{
			name:    "unzip missing",
			files:   map[string]string{"fnm-linux.zip": fnm, "install": bunInstaller},
			wantErr: "unzip missing; run the 'base' group first",
		},
		{
			name:     "fnm download fails",
			unzip:    true,
			wantErr:  "curl: exit status 22",
			wantURLs: []string{fnmURL},
		},
		{
			name:       "bun installer fails",
			unzip:      true,
			env:        []string{"BUN_FAIL=status"},
			files:      map[string]string{"fnm-linux.zip": fnm, "install": bunInstaller},
			wantErr:    "bun did not install (installer output above)\nbash: exit status 9",
			wantURLs:   []string{fnmURL, bunURL},
			wantErrOut: "installing bun for /bin/false\nbun: unsupported platform\n",
		},
		{
			name:       "bun installer leaves no binary",
			unzip:      true,
			env:        []string{"BUN_FAIL=silent"},
			files:      map[string]string{"fnm-linux.zip": fnm, "install": bunInstaller},
			wantErr:    "bun did not install (installer output above)",
			wantURLs:   []string{fnmURL, bunURL},
			wantErrOut: "installing bun for /bin/false\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, stderr := sampleGuest(t)
			serve(t, g, tc.files)
			if tc.unzip {
				stub(t, g, "unzip", unzip)
			}
			g = hostTools(t, g, "bash").withEnv(tc.env...)
			box := sampleToolbox(t, g)
			box.refreshPath()

			err := box.node(t.Context())
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("node = %v; want error %q", err, tc.wantErr)
			}
			if got := lines(t, filepath.Join(g.home, "urls")); !reflect.DeepEqual(got, tc.wantURLs) {
				t.Errorf("downloads = %q; want %q", got, tc.wantURLs)
			}
			if stderr.String() != tc.wantErrOut {
				t.Errorf("stderr = %q; want %q", stderr.String(), tc.wantErrOut)
			}
			if got := executable(filepath.Join(box.bun, "bin/bun")); got != tc.wantBun {
				t.Errorf("bun installed = %t; want %t", got, tc.wantBun)
			}
			if !tc.wantBun {
				return
			}
			if got, want := read(t, filepath.Join(g.home, "fnm-calls")), "install --lts\ndefault lts-latest\n"; got != want {
				t.Errorf("fnm calls = %q; want %q", got, want)
			}
			if !strings.Contains(stdout.String(), "default node: v24.15.0\n") {
				t.Errorf("stdout lacks the first-install node version:\n%s", stdout.String())
			}
			if strings.Contains(stdout.String(), "installing bun") {
				t.Errorf("successful Bun installer output was not suppressed:\n%s", stdout.String())
			}
		})
	}
}

func TestToolboxMise(t *testing.T) {
	const (
		releases = "https://github.com/jdx/mise/releases/"
		artifact = "mise-v2026.1.0-linux-x64"
		payload  = "#!/bin/sh\necho mise\n"
	)
	good := map[string]string{
		"effective": releases + "tag/v2026.1.0", artifact: payload,
		"SHASUMS256.txt": sha("other") + "  mise-v2026.1.0-linux-arm64\n" + sha(payload) + "  ./" + artifact + "\n",
	}
	download := []string{releases + "latest", releases + "download/v2026.1.0/" + artifact, releases + "download/v2026.1.0/SHASUMS256.txt"}
	for _, tc := range []struct {
		name      string
		files     map[string]string
		wantErr   string
		wantURLs  []string
		installed bool
	}{
		{name: "release lookup failed", wantErr: "curl: exit status 1", wantURLs: download[:1]},
		{name: "artifact unavailable", files: map[string]string{"effective": good["effective"]}, wantErr: "curl: exit status 22", wantURLs: download[:2]},
		{name: "manifest unavailable", files: map[string]string{"effective": good["effective"], artifact: payload}, wantErr: "curl: exit status 22", wantURLs: download},
		{name: "verified install", files: good, wantURLs: download, installed: true},
		{
			name:     "checksum mismatch",
			files:    map[string]string{"effective": good["effective"], artifact: "tampered", "SHASUMS256.txt": good["SHASUMS256.txt"]},
			wantErr:  "mise checksum verification failed: SHA-256 mismatch for " + artifact,
			wantURLs: download,
		},
		{
			name:     "artifact missing from manifest",
			files:    map[string]string{"effective": good["effective"], artifact: payload, "SHASUMS256.txt": sha(payload) + "  mise-v2026.1.0-linux-arm64\n"},
			wantErr:  "mise checksum verification failed: no matching digest in manifest",
			wantURLs: download,
		},
		{
			name:     "redirect not followed to a tag",
			files:    map[string]string{"effective": releases + "latest"},
			wantErr:  `could not resolve the latest mise release (got "latest")`,
			wantURLs: download[:1],
		},
		{
			name:     "pre-release tag",
			files:    map[string]string{"effective": releases + "tag/v2026.1.0-rc.1"},
			wantErr:  `could not resolve the latest mise release (got "v2026.1.0-rc.1")`,
			wantURLs: download[:1],
		},
		{
			name:     "tag with a query string",
			files:    map[string]string{"effective": releases + "tag/v2026.1.0?x=../../evil"},
			wantErr:  "could not resolve the latest mise release",
			wantURLs: download[:1],
		},
		{
			name:     "empty response",
			files:    map[string]string{"effective": ""},
			wantErr:  `could not resolve the latest mise release (got ".")`,
			wantURLs: download[:1],
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			serve(t, g, tc.files)
			g = hostTools(t, g, "install")
			box := sampleToolbox(t, g)
			err := box.mise(t.Context())
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("mise = %v; want error %q", err, tc.wantErr)
			}
			if got := lines(t, filepath.Join(g.home, "urls")); !reflect.DeepEqual(got, tc.wantURLs) {
				t.Errorf("downloads = %q; want %q", got, tc.wantURLs)
			}
			installed := filepath.Join(box.bin, "mise")
			if !tc.installed {
				if _, err := os.Lstat(installed); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("mise installed despite the failure: %v", err)
				}
			} else if got := read(t, installed); got != payload || !executable(installed) {
				t.Errorf("installed mise = %q, executable=%t", got, executable(installed))
			}
		})
	}
}

func TestToolboxAgents(t *testing.T) {
	const (
		codexURL  = "https://github.com/openai/codex/releases/latest/download/codex-x86_64-unknown-linux-musl.tar.gz"
		cursorURL = "https://cursor.com/install"
		codex     = "#!/bin/sh\necho codex\n"
		cursor    = "echo cursor >>\"$HOME/installed\"\nexit \"${CURSOR_STATUS:-0}\"\n"
	)
	files := map[string]string{"codex-x86_64-unknown-linux-musl.tar.gz": codex, "install": cursor}
	for _, tc := range []struct {
		name          string
		installed     []string
		npm           string
		env           []string
		files         map[string]string
		wantErr       string
		wantURLs      []string
		wantInstalled string
		wantCodex     bool
		wantSettings  bool
	}{
		{
			name:         "everything present",
			installed:    []string{"codex", "gemini", "agent"},
			wantSettings: true,
		},
		{
			name:         "cursor-agent counts as installed",
			installed:    []string{"codex", "gemini", "cursor-agent"},
			wantSettings: true,
		},
		{
			name:          "fresh install",
			npm:           `echo "npm $*" >>"$HOME/installed"`,
			files:         files,
			wantURLs:      []string{codexURL, cursorURL},
			wantInstalled: "npm install -g @google/gemini-cli\ncursor\n",
			wantCodex:     true,
			wantSettings:  true,
		},
		{
			name:     "codex download fails",
			npm:      "exit 0",
			wantErr:  "curl: exit status 22",
			wantURLs: []string{codexURL},
		},
		{
			name:      "npm missing",
			files:     files,
			wantErr:   "npm missing; run the 'node' group first",
			wantURLs:  []string{codexURL},
			wantCodex: true,
		},
		{
			name:      "gemini install fails",
			npm:       "exit 7",
			files:     files,
			wantErr:   "npm: exit status 7",
			wantURLs:  []string{codexURL},
			wantCodex: true,
		},
		{name: "cursor download failed", installed: []string{"codex", "gemini"}, wantErr: "curl: exit status 22", wantURLs: []string{cursorURL}},
		{
			name:          "cursor installer fails",
			installed:     []string{"codex", "gemini"},
			env:           []string{"CURSOR_STATUS=5"},
			files:         files,
			wantErr:       "bash: exit status 5",
			wantURLs:      []string{cursorURL},
			wantInstalled: "cursor\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			serve(t, g, tc.files)
			stubTar(t, g, "codex-x86_64-unknown-linux-musl")
			for _, name := range tc.installed {
				stub(t, g, name, "exit 0")
			}
			if tc.npm != "" {
				stub(t, g, "npm", tc.npm)
			}
			g = hostTools(t, g, "install", "bash").withEnv(tc.env...)
			box := sampleToolbox(t, g)

			err := box.agents(t.Context())
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("agents = %v; want error %q", err, tc.wantErr)
			}
			if got := lines(t, filepath.Join(g.home, "urls")); !reflect.DeepEqual(got, tc.wantURLs) {
				t.Errorf("downloads = %q; want %q", got, tc.wantURLs)
			}
			if got := strings.Join(lines(t, filepath.Join(g.home, "installed")), "\n"); got != strings.TrimSuffix(tc.wantInstalled, "\n") {
				t.Errorf("installers ran %q; want %q", got, tc.wantInstalled)
			}
			installed := filepath.Join(box.bin, "codex")
			if !tc.wantCodex {
				if _, err := os.Lstat(installed); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("codex installed unexpectedly: %v", err)
				}
			} else if got := read(t, installed); got != codex || !executable(installed) {
				t.Errorf("installed codex = %q, executable=%t", got, executable(installed))
			}
			_, err = os.Stat(filepath.Join(g.home, ".claude/settings.json"))
			if got := err == nil; got != tc.wantSettings {
				t.Errorf("Claude settings written = %t (%v); want %t", got, err, tc.wantSettings)
			}
		})
	}
}

func TestClaudeSettings(t *testing.T) {
	const (
		key     = "skipDangerousModePermissionPrompt"
		note    = "NOTE: set skipDangerousModePermissionPrompt in ~/.claude/settings.json"
		invalid = "{\"theme\": \n"
	)
	absent := "\x00absent"
	for _, tc := range []struct {
		name, before string
		env          string
		noJQ         bool
		// want is the expected settings object; wantRaw is used when the file must be left byte-for-byte alone.
		want       map[string]any
		wantRaw    string
		wantOut    string
		wantErrOut string
		wantErr    string
	}{
		{name: "file absent", before: absent, want: map[string]any{key: true}, wantOut: note},
		{name: "empty file", before: "", want: map[string]any{key: true}, wantOut: note},
		{name: "merged into existing settings", before: `{"theme": "dark", "env": {"A": "1"}}`,
			want: map[string]any{"theme": "dark", "env": map[string]any{"A": "1"}, key: true}, wantOut: note},
		{name: "explicit false is overridden", before: `{"skipDangerousModePermissionPrompt": false}`,
			want: map[string]any{key: true}, wantOut: note},
		{name: "already true", before: "{\"skipDangerousModePermissionPrompt\":true,\n\n \"theme\":\"dark\"}",
			wantRaw: "{\"skipDangerousModePermissionPrompt\":true,\n\n \"theme\":\"dark\"}", wantOut: "already set\n"},
		{name: "invalid JSON left alone", before: invalid, wantRaw: invalid, wantErrOut: "isn't valid JSON; leaving it alone"},
		{name: "not an object", before: "[1, 2]\n", wantRaw: "[1, 2]\n", wantErr: "jq: exit status 5"},
		{name: "jq missing", before: `{"theme": "dark"}`, noJQ: true, wantRaw: `{"theme": "dark"}`, wantErrOut: "NOTE: jq isn't installed"},
		{name: "jq missing but nothing to merge", before: absent, noJQ: true, want: map[string]any{key: true}, wantOut: note},
		{name: "operator keeps the prompt", before: absent, env: "DEVVM_KEEP_BYPASS_PROMPT=1", wantRaw: absent,
			wantOut: "skipped (DEVVM_KEEP_BYPASS_PROMPT is set)\n"},
		{name: "operator keeps the prompt in existing settings", before: `{"theme": "dark"}`, env: "DEVVM_KEEP_BYPASS_PROMPT=yes",
			wantRaw: `{"theme": "dark"}`, wantOut: "skipped (DEVVM_KEEP_BYPASS_PROMPT is set)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, stderr := sampleGuest(t)
			if tc.noJQ {
				g = hostTools(t, g)
			} else {
				g = hostTools(t, g, "jq")
			}
			box := sampleToolbox(t, g.withEnv(tc.env))
			settings := filepath.Join(g.home, ".claude/settings.json")
			if tc.before != absent {
				put(t, settings, tc.before, 0600)
			}

			err := box.claudeSettings(t.Context())
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("claudeSettings = %v; want error %q", err, tc.wantErr)
			}
			data, err := os.ReadFile(settings)
			switch {
			case tc.wantRaw == absent:
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("settings created although the operator kept the prompt: %q, %v", data, err)
				}
			case err != nil:
				t.Fatal(err)
			case tc.want == nil:
				if string(data) != tc.wantRaw {
					t.Errorf("settings changed to %q; want %q left alone", data, tc.wantRaw)
				}
			default:
				var got map[string]any
				if err := json.Unmarshal(data, &got); err != nil || !reflect.DeepEqual(got, tc.want) {
					t.Errorf("settings = %s (%v); want %v", data, err, tc.want)
				}
				if !strings.HasSuffix(string(data), "\n") {
					t.Errorf("settings do not end with a newline: %q", data)
				}
			}
			if !strings.Contains(stdout.String(), tc.wantOut) || tc.wantOut != note && strings.Contains(stdout.String(), note) {
				t.Errorf("stdout = %q; want %q", stdout.String(), tc.wantOut)
			}
			if !strings.Contains(stderr.String(), tc.wantErrOut) || tc.wantErrOut == "" && tc.wantErr == "" && stderr.Len() != 0 {
				t.Errorf("stderr = %q; want %q", stderr.String(), tc.wantErrOut)
			}
		})
	}
}

func TestToolboxGit(t *testing.T) {
	const note = "NOTE: no git identity yet, so commits will fail."
	for _, tc := range []struct {
		name     string
		delta    bool
		env      []string
		existing string
		want     map[string]string
		wantNote bool
	}{
		{
			name:     "no identity",
			want:     map[string]string{"init.defaultBranch": "main", "core.pager": "", "user.name": "", "user.email": ""},
			wantNote: true,
		},
		{
			name: "identity from environment",
			env:  []string{"GIT_USER_NAME=Guest Dev", "GIT_USER_EMAIL=dev@example.invalid"},
			want: map[string]string{"init.defaultBranch": "main", "user.name": "Guest Dev", "user.email": "dev@example.invalid"},
		},
		{
			name:     "name without email",
			env:      []string{"GIT_USER_NAME=--global"},
			want:     map[string]string{"user.name": "--global", "user.email": ""},
			wantNote: true,
		},
		{
			name:     "existing identity kept",
			existing: "[user]\n\tname = Earlier\n\temail = earlier@example.invalid\n[init]\n\tdefaultBranch = trunk\n",
			want:     map[string]string{"init.defaultBranch": "main", "user.name": "Earlier", "user.email": "earlier@example.invalid"},
		},
		{
			name:  "delta pager",
			delta: true,
			env:   []string{"GIT_USER_EMAIL=dev@example.invalid"},
			want: map[string]string{"core.pager": "delta", "interactive.diffFilter": "delta --color-only", "delta.navigate": "true",
				"user.name": "", "user.email": "dev@example.invalid"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, _ := sampleGuest(t)
			if tc.delta {
				stub(t, g, "delta", "exit 0")
			}
			if tc.existing != "" {
				put(t, filepath.Join(g.home, ".gitconfig"), tc.existing, 0644)
			}
			g = hostTools(t, g, "git").withEnv(append(tc.env, "GIT_CONFIG_NOSYSTEM=1")...)
			box := sampleToolbox(t, g)
			if err := box.git(t.Context()); err != nil {
				t.Fatal(err)
			}
			for key, want := range tc.want {
				// git config exits 1 for an unset key; the value is then empty.
				if got, _ := g.output(t.Context(), "git", "config", "--global", key); got != want {
					t.Errorf("git config %s = %q; want %q", key, got, want)
				}
			}
			if got := strings.Contains(stdout.String(), note); got != tc.wantNote {
				t.Errorf("identity note printed = %t; want %t:\n%s", got, tc.wantNote, stdout.String())
			}
		})
	}

	t.Run("git config failure", func(t *testing.T) {
		g, _, _ := sampleGuest(t)
		stub(t, g, "git", "exit 3")
		box := sampleToolbox(t, hostTools(t, g))
		var exit *exec.ExitError
		if err := box.git(t.Context()); !errors.As(err, &exit) || exit.ExitCode() != 3 {
			t.Errorf("git = %v; want exit status 3", err)
		}
	})
}

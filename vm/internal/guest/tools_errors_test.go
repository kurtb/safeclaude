package guest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestToolDownloadsForArchitecture(t *testing.T) {
	for _, tc := range []struct {
		arch, suffix string
	}{
		{"arm64", "hadolint-Linux-arm64"},
		{"amd64", "hadolint-Linux-x86_64"},
		{"riscv64", ""},
	} {
		t.Run(tc.arch, func(t *testing.T) {
			g, stdout, _ := sampleGuest(t)
			stubSudo(t, g)
			serve(t, g, nil)
			g = hostTools(t, g)
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			err := g.toolsForArch(t.Context(), []string{"base", "git"}, tc.arch)
			urls := lines(t, filepath.Join(g.home, "urls"))
			if tc.suffix == "" {
				if err == nil || !strings.Contains(err.Error(), "unsupported architecture: "+tc.arch) || len(urls) > 0 {
					t.Errorf("unsupported platform = %v, downloads = %v", err, urls)
				}
				return
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 22 || len(urls) != 1 || !strings.HasSuffix(urls[0], "/"+tc.suffix) {
				t.Errorf("missing artifact = %v, downloads = %v, want %s", err, urls, tc.suffix)
			}
			if strings.Contains(stdout.String(), "Git defaults") {
				t.Error("continued after failed download")
			}
			if entries, err := os.ReadDir(tmp); err != nil || len(entries) > 0 {
				t.Errorf("tool staging not removed: %v, %v", entries, err)
			}
		})
	}
}

func TestToolDirectoryFailures(t *testing.T) {
	for _, tc := range []struct {
		name, conflict string
	}{
		{"bin is a file", ".local/bin"},
		{"invalid temp directory", "tmp"},
		{"shell profile is a directory", ".config/devvm/shellrc.sh"},
		{"dangling bashrc", ".bashrc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			stubSudo(t, g)
			g = hostTools(t, g)
			path := filepath.Join(g.home, tc.conflict)
			switch tc.conflict {
			case "tmp":
				t.Setenv("TMPDIR", path)
			case ".bashrc":
				if err := os.Symlink("missing/rc", path); err != nil {
					t.Fatal(err)
				}
			case ".local/bin":
				put(t, path, "existing", 0600)
			default:
				makeDir(t, path)
			}
			err := g.tools(t.Context(), []string{"base"})
			if err == nil || !strings.Contains(err.Error(), tc.conflict) {
				t.Errorf("tools = %v, want %q", err, tc.conflict)
			}
			if calls := lines(t, filepath.Join(g.home, "sudo")); len(calls) > 0 {
				t.Errorf("installed despite failure: %v", calls)
			}
		})
	}
}

func TestToolArchiveFailures(t *testing.T) {
	const hadolint = "hadolint-Linux-x86_64"
	for _, tc := range []struct {
		name, tool, fail string
	}{
		{"hadolint install", "hadolint", "install"},
		{"Neovim extraction", "nvim", "tar"},
		{"Codex extraction", "codex", "tar"},
		{"Codex install", "codex", "install"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			stubSudo(t, g)
			serve(t, g, map[string]string{
				hadolint: "program", hadolint + ".sha256": sha("program") + "  " + hadolint + "\n",
				"nvim-linux-x86_64.tar.gz": "archive", "codex-x86_64-unknown-linux-musl.tar.gz": "archive",
			})
			stubTar(t, g, "codex-x86_64-unknown-linux-musl")
			stub(t, g, tc.fail, "exit 17")
			box := sampleToolbox(t, hostTools(t, g))
			install := box.base
			if tc.tool == "codex" {
				install = box.agents
			}
			if tc.tool == "nvim" {
				stub(t, g, "hadolint", "exit 0")
			}
			err := install(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.fail+": exit status 17") {
				t.Errorf("install = %v", err)
			}
			if _, err := os.Lstat(filepath.Join(box.bin, tc.tool)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("tool published despite failure: %v", err)
			}
		})
	}
}

func TestNeovimInstallDirectoryConflict(t *testing.T) {
	g, _, _ := sampleGuest(t)
	stubSudo(t, g)
	stub(t, g, "hadolint", "exit 0")
	serve(t, g, map[string]string{"nvim-linux-x86_64.tar.gz": "archive"})
	box := sampleToolbox(t, hostTools(t, g))
	put(t, box.opt, "existing", 0600)
	if err := box.base(t.Context()); err == nil || !strings.Contains(err.Error(), box.opt) {
		t.Errorf("create install directory = %v", err)
	}
	if err := box.unpackNeovim(t.Context(), "nvim-linux-x86_64"); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("remove previous release = %v", err)
	}
	if read(t, box.opt) != "existing" {
		t.Error("replaced existing file")
	}
}

func TestFnmUnpackFailures(t *testing.T) {
	for _, tc := range []struct {
		name, unzip, want string
		conflict          bool
	}{
		{"directory conflict", "exit 0", "/share/fnm", true},
		{"unzip failed", "exit 13", "unzip: exit status 13", false},
		{"missing archive member", "exit 0", "chmod", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			stub(t, g, "unzip", tc.unzip)
			serve(t, g, map[string]string{"fnm-linux.zip": "archive"})
			box := sampleToolbox(t, hostTools(t, g))
			if tc.conflict {
				put(t, box.fnm, "existing", 0600)
			}
			if err := box.node(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("node = %v, want %q", err, tc.want)
			}
			if urls := lines(t, filepath.Join(g.home, "urls")); len(urls) != 1 {
				t.Errorf("unexpected downloads: %v", urls)
			}
		})
	}
}

func TestNodeSelectionFailures(t *testing.T) {
	for _, tc := range []struct {
		name, fail, want string
		node, unzip      bool
	}{
		{"previous node fails", "version", "node: exit status 12", true, false},
		{"install fails", "install", "fnm: exit status 14", false, false},
		{"select default fails", "default", "fnm: exit status 14", false, false},
		{"new node missing", "", "bin/node", false, false},
		{"Bun needs unzip", "", "unzip missing", true, false},
		{"Bun download failed", "", "curl: exit status 22", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			serve(t, g, nil)
			box := sampleToolbox(t, hostTools(t, g).withEnv("FAIL="+tc.fail))
			put(t, filepath.Join(box.fnm, "fnm"), "#!/bin/sh\nif [ \"$1\" = \"$FAIL\" ]; then exit 14; fi\n", 0755)
			if tc.node {
				put(t, filepath.Join(box.fnm, "aliases/default/bin/node"), "#!/bin/sh\nif [ \"$FAIL\" = version ]; then exit 12; fi\necho v24\n", 0755)
			}
			if tc.unzip {
				stub(t, g, "unzip", "exit 0")
			}
			if err := box.node(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("node = %v, want %q", err, tc.want)
			}
			if executable(filepath.Join(box.bun, "bin/bun")) {
				t.Error("installed Bun after node failure")
			}
		})
	}
}

func TestClaudeSettingsFileFailures(t *testing.T) {
	for _, tc := range []struct {
		name, link, target string
		want               error
	}{
		{"missing parent", ".claude", "absent", os.ErrExist},
		{"dangling file", ".claude/settings.json", "absent/file", os.ErrNotExist},
		{"link loop", ".claude/settings.json", "settings.json", syscall.ELOOP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, out, _ := sampleGuest(t)
			box := sampleToolbox(t, hostTools(t, g))
			path := filepath.Join(g.home, tc.link)
			makeDir(t, filepath.Dir(path))
			if err := os.Symlink(tc.target, path); err != nil {
				t.Fatal(err)
			}
			if err := box.claudeSettings(t.Context()); !errors.Is(err, tc.want) || strings.Contains(out.String(), "NOTE: set") {
				t.Errorf("settings = %v, stdout=%q", err, out)
			}
		})
	}
	for _, tc := range []struct{ name, merge, want string }{
		{"merge failed", "exit 16", "jq: exit status 16"},
		{"settings moved during merge", `mv "$2" "$2.old"; mkdir "$2"; echo '{}'`, "settings.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, out, _ := sampleGuest(t)
			box := sampleToolbox(t, hostTools(t, g, "mv"))
			path := filepath.Join(g.home, ".claude/settings.json")
			put(t, path, "{}", 0600)
			stub(t, g, "jq", `case "$1" in -e) exit 0 ;; -r) echo false ;; *) `+tc.merge+` ;; esac`)
			if err := box.claudeSettings(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(out.String(), "NOTE: set") {
				t.Errorf("settings = %v, stdout=%q", err, out)
			}
		})
	}
}

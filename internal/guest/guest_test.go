package guest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func sampleGuest(t *testing.T) (*guest, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := in.Close(); err != nil {
			t.Error(err)
		}
	})
	out, stderr := new(bytes.Buffer), new(bytes.Buffer)
	return &guest{in: in, out: out, errOut: stderr, euid: 1000, home: home,
		env: []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}}, out, stderr
}

func put(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func stub(t *testing.T, g *guest, name, body string) {
	t.Helper()
	put(t, filepath.Join(g.home, "bin", name), "#!/bin/sh\nset -eu\n"+body+"\n", 0755)
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestUbuntuCodename(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
	}{
		{"ubuntu wins", "UBUNTU_CODENAME=noble\nVERSION_CODENAME=jammy\n", "noble"},
		{"quoted fallback", "UBUNTU_CODENAME=\nVERSION_CODENAME=\"noble\"\n", "noble"},
		{"missing", "NAME=Ubuntu\n", ""},
		{"not a source token", "VERSION_CODENAME=noble main\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ubuntuCodename(tc.input)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("ubuntuCodename() = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestSetupStopsOnFailedAPT(t *testing.T) {
	g, _, _ := sampleGuest(t)
	stub(t, g, "systemctl", "exit 3")
	stub(t, g, "apt-get", `test "$DEBIAN_FRONTEND" = noninteractive; test "$*" = update; exit 42`)
	if err := g.setup(t.Context()); err == nil || !strings.Contains(err.Error(), "run as root") {
		t.Fatalf("non-root setup error = %v", err)
	}
	g.euid = 0
	var exit *exec.ExitError
	if err := g.setup(t.Context()); !errors.As(err, &exit) || exit.ExitCode() != 42 {
		t.Fatalf("setup error = %v; want child status 42", err)
	}
}

func TestEditorRejectsActiveNetworkSSH(t *testing.T) {
	g, stdout, _ := sampleGuest(t)
	g.euid = 0
	stub(t, g, "id", `test "$*" = dev`)
	stub(t, g, "systemctl", `echo "$*" >> "$HOME/systemctl"; test "$*" = "is-active --quiet ssh.socket"`)
	key := "ssh-ed25519 " + strings.Repeat("A", 68)
	err := g.editorSetup(t.Context(), key+"\n")
	if err == nil || !strings.Contains(err.Error(), "invalid editor public key") {
		t.Fatalf("editor setup error = %v; want invalid key", err)
	}
	err = g.editorSetup(t.Context(), key)
	if err == nil || !strings.Contains(err.Error(), "ssh.socket already active") {
		t.Fatalf("editor setup error = %v; want active-unit rejection", err)
	}
	if got := read(t, filepath.Join(g.home, "systemctl")); got != "is-active --quiet ssh.socket\n" {
		t.Fatalf("unexpected systemctl invocations: %s", got)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout not reserved for public key: %q", stdout.String())
	}
}

func TestToolboxNodeSwitchAndProfile(t *testing.T) {
	for _, tc := range []struct {
		name, version, install, def string
	}{
		{"lts", "", "install --lts", "default lts-latest"},
		{"specified", "24", "install -- 24", "default -- 24"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, _ := sampleGuest(t)
			stub(t, g, "sudo", "exit 1")
			fnm := filepath.Join(g.home, ".local/share/fnm/fnm")
			put(t, fnm, "#!/bin/sh\necho \"$*\" >> \"$HOME/fnm-calls\"\n", 0755)
			put(t, filepath.Join(g.home, ".local/share/fnm/aliases/default/bin/node"), "#!/bin/sh\necho v24.15.0\n", 0755)
			put(t, filepath.Join(g.home, ".bun/bin/bun"), "#!/bin/sh\nexit 0\n", 0755)
			g = g.withEnv("NODE_VERSION="+tc.version, "GIT_USER_NAME=Guest Test", "GIT_USER_EMAIL=test@example.invalid", "GIT_CONFIG_NOSYSTEM=1")
			put(t, filepath.Join(g.home, ".zshrc"), "# existing\n", 0600)
			for range 2 {
				if err := g.tools(t.Context(), []string{"node", "git"}); err != nil {
					t.Fatal(err)
				}
			}
			if got, want := read(t, filepath.Join(g.home, "fnm-calls")), strings.Repeat(tc.install+"\n"+tc.def+"\n", 2); got != want {
				t.Errorf("fnm calls = %q; want %q", got, want)
			}
			profile := read(t, filepath.Join(g.home, ".zshrc"))
			if !strings.HasPrefix(profile, "# existing\n") || strings.Count(profile, "# devvm guest-tools") != 1 {
				t.Errorf("profile changed or appended twice: %q", profile)
			}
			if !strings.Contains(stdout.String(), "default node: v24.15.0 (was v24.15.0)") {
				t.Errorf("missing node version in output: %s", stdout)
			}
			if got, err := g.output(t.Context(), "git", "config", "--global", "user.email"); err != nil || got != "test@example.invalid" {
				t.Errorf("guest identity = %q, %v", got, err)
			}
		})
	}
}

func TestToolboxAgentsUsesNewDefaultNode(t *testing.T) {
	g, _, _ := sampleGuest(t)
	fnm := filepath.Join(g.home, ".local/share/fnm")
	current := filepath.Join(fnm, "aliases/default/bin")
	old := filepath.Join(g.home, "previous-node/bin")
	put(t, filepath.Join(current, "node"), "#!/bin/sh\necho v24.15.0\n", 0755)
	put(t, filepath.Join(current, "npm"), "#!/bin/sh\nnode --version > \"$HOME/gemini-node\"\n", 0755)
	put(t, filepath.Join(old, "node"), "#!/bin/sh\necho v22.1.0\n", 0755)
	put(t, filepath.Join(old, "npm"), "#!/bin/sh\nnode --version > \"$HOME/gemini-node\"\n", 0755)
	put(t, filepath.Join(fnm, "fnm"), "#!/bin/sh\nexit 0\n", 0755)
	put(t, filepath.Join(g.home, ".bun/bin/bun"), "#!/bin/sh\nexit 0\n", 0755)
	for _, name := range []string{"sudo", "codex", "agent"} {
		stub(t, g, name, "exit 0")
	}
	g = g.withEnv("PATH="+old+":"+current+":"+g.getenv("PATH"), "NODE_VERSION=24", "DEVVM_KEEP_BYPASS_PROMPT=1")
	if err := g.tools(t.Context(), []string{"node", "agents"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(g.home, "gemini-node")); got != "v24.15.0\n" {
		t.Errorf("Gemini npm used Node %q; want v24.15.0", got)
	}
}

func TestCloudChecksumBeforeExtraction(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			stub(t, g, "dpkg", "echo "+arch)
			stub(t, g, "gcloud", "exit 0")
			stub(t, g, "kubectl", "exit 0")
			stub(t, g, "curl", `
test "$1 $2 $3 $4" = "--proto =https --proto-redir =https"
while [ "$1" != "-o" ]; do shift; done
printf 'mock release' > "$2"
echo "$4" > "$HOME/download"
`)
			stub(t, g, "tar", `touch "$HOME/extracted"`)
			err := g.cloudTools(t.Context())
			if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
				t.Fatalf("cloudTools error = %v; want checksum mismatch", err)
			}
			if _, err := os.Stat(filepath.Join(g.home, "extracted")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("extraction should not run, stat error: %v", err)
			}
			want := "https://get.pulumi.com/releases/sdk/pulumi-v" + pulumiVersion + "-linux-" + cloudReleases[arch].pulumiArch + ".tar.gz\n"
			if got := read(t, filepath.Join(g.home, "download")); got != want {
				t.Errorf("Pulumi URL = %q; want %q", got, want)
			}
			if paths, err := filepath.Glob(filepath.Join(g.home, ".local/.devvm-cloud.*")); err != nil || len(paths) != 0 {
				t.Errorf("temp directories remain: %v, %v", paths, err)
			}
		})
	}
}

type outputFunc func(data []byte) (int, error)

func (f outputFunc) Write(data []byte) (int, error) { return f(data) }

func TestCloudInterruptionCleansDownload(t *testing.T) {
	g, _, _ := sampleGuest(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g.out = outputFunc(func(data []byte) (int, error) {
		if bytes.Contains(data, []byte("download started")) {
			cancel()
		}
		return len(data), nil
	})
	stub(t, g, "dpkg", "echo amd64")
	stub(t, g, "gcloud", "exit 0")
	stub(t, g, "kubectl", "exit 0")
	stub(t, g, "curl", `
while [ "$1" != "-o" ]; do shift; done
printf 'partial release' > "$2"
echo 'download started'
exec sleep 30
`)
	if err := g.cloudTools(ctx); err == nil || ctx.Err() == nil {
		t.Fatalf("cloudTools error = %v; cancellation = %v", err, ctx.Err())
	}
	if paths, err := filepath.Glob(filepath.Join(g.home, ".local/.devvm-cloud.*")); err != nil || len(paths) != 0 {
		t.Errorf("interrupted downloads remain: %v, %v", paths, err)
	}
}

func TestVerifyManifest(t *testing.T) {
	for _, tc := range []struct {
		name, filename, payload string
		ok                      bool
	}{
		{"bare filename", "tool", "tool payload", true},
		{"publisher path", "./tool", "tool payload", true},
		{"binary marker", "*tool", "tool payload", true},
		{"different tool", "another-tool", "tool payload", false},
		{"mismatch", "tool", "other payload", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			artifact, manifest := filepath.Join(dir, "tool"), filepath.Join(dir, "checksums")
			put(t, artifact, tc.payload, 0600)
			put(t, manifest, fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("tool payload")), tc.filename), 0600)
			if err := verifyManifest(artifact, manifest); (err == nil) != tc.ok {
				t.Errorf("verifyManifest = %v; want success=%t", err, tc.ok)
			}
		})
	}
}

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0755); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestNextTag(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	write(t, filepath.Join(bin, "git"), `#!/bin/sh
case "$*" in
 'for-each-ref --sort=-version:refname --count=1 --format=%(refname:short) refs/tags/v*.*.*')
   [ "$LATEST" != error ] || exit 2
   echo "$LATEST" ;;
 'tag --list v1.2.3') echo v1.2.3 ;;
 'tag --list v9.9.9') exit 2 ;;
 'tag --list v'*) ;;
 *) exit 42 ;;
esac
`)
	for _, tc := range []struct{ name, latest, bump, override, want string }{
		{"first", "", "patch", "", "v0.0.1"},
		{"patch", "v1.2.9", "patch", "", "v1.2.10"},
		{"minor", "v1.2.9", "minor", "", "v1.3.0"},
		{"major", "v1.2.9", "major", "", "v2.0.0"},
		{"override", "error", "ignored", "3.0.0", "v3.0.0"},
		{"prefixed", "error", "", "v3.0.0", "v3.0.0"},
		{"duplicate", "", "", "1.2.3", ""},
		{"duplicate bump", "v1.2.2", "patch", "", ""},
		{"git lookup error", "error", "minor", "", ""},
		{"duplicate check error", "", "", "9.9.9", ""},
		{"bad bump", "v1.2.3", "next", "", ""},
		{"bad latest", "v1.2.3-alpha", "patch", "", ""},
		{"overflow", "v1.2.18446744073709551615", "patch", "", ""},
		{"leading zero", "", "", "v1.02.3", ""},
		{"double prefix", "", "", "vv1.2.3", ""},
		{"newline", "", "", "v1.2.3\ntag=v2.0.0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LATEST", tc.latest)
			got, err := nextTag(tc.override, tc.bump)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("nextTag = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestPackagerEntrypoint(t *testing.T) {
	cmd := exec.Command("go", "build", "-o", os.DevNull, packager)
	cmd.Dir = "../.."
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build packager: %v\n%s", err, out)
	}
}

func TestBuild(t *testing.T) {
	root := t.TempDir()
	for _, sub := range []string{"vm", "runner temp"} {
		if err := os.Mkdir(filepath.Join(root, sub), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(filepath.Join(root, "vm"))
	dir := filepath.Join(root, "runner temp")
	output := filepath.Join(root, "output")
	t.Setenv("PATH", root)
	t.Setenv("RUNNER_TEMP", dir)
	t.Setenv("GITHUB_OUTPUT", output)
	t.Setenv("OVERRIDE", "1.2.3")
	write(t, filepath.Join(root, "git"), "#!/bin/sh\nexit 0\n")
	write(t, filepath.Join(root, "go"), `#!/bin/sh
set -eu
[ "$#" = 3 ] && [ "$1" = run ] && [ "$2" = ./test/package-vm ] || exit 42
shift 2
printf abc > "$1/devvm.tar.gz"
printf '%s\n' "$MANIFEST" > "$1/devvm.tar.gz.sha256"
`)
	const digest = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	for _, tc := range []struct{ name, manifest, want string }{
		{"wrong digest", strings.Repeat("0", 64) + "  devvm.tar.gz", ""},
		{"wrong file", digest + "  install.sh", ""},
		{"valid", digest + "  devvm.tar.gz", "tag=v1.2.3\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(t, output, "prior\n")
			t.Setenv("MANIFEST", tc.manifest)
			if err := run([]string{"build"}); (err != nil) != (tc.want == "") {
				t.Fatalf("build: %v", err)
			}
			if got := read(t, output); got != "prior\n"+tc.want {
				t.Fatalf("output = %q", got)
			}
		})
	}
}

func stubGH(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("RUNNER_TEMP", dir)
	t.Setenv("GITHUB_REPOSITORY", "owner/repo")
	t.Setenv("GITHUB_SHA", "abc123")
	t.Setenv("PATH", dir)
	write(t, filepath.Join(dir, "gh"), `#!/bin/sh
set -eu
printf '%s\n' "$@" >> calls
if [ "$1" = attestation ]; then
 [ -s release-provenance.json ] && [ "$3" != "$FAIL_ASSET" ] || exit 1
fi
`)
	write(t, filepath.Join(dir, "calls"), "")
	return dir
}

func TestVerify(t *testing.T) {
	assets := []string{"install.sh", "devvm.tar.gz", "devvm-release-linux-amd64", "devvm-release-linux-arm64"}
	for _, tc := range []struct {
		name, fail string
		calls      int
		ok         bool
	}{
		{"missing", "", 0, false}, {"empty", "", 0, false}, {"invalid", assets[2], 3, false}, {"valid", "", 4, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := stubGH(t)
			path := filepath.Join(t.TempDir(), "bundle")
			t.Setenv("BUNDLE_PATH", path)
			t.Setenv("FAIL_ASSET", tc.fail)
			if tc.name != "missing" {
				write(t, path, "bundle data")
			}
			if tc.name == "empty" {
				write(t, path, "")
			}
			if err := run([]string{"verify"}); (err == nil) != tc.ok {
				t.Fatalf("verify: %v", err)
			}
			if tc.calls > 0 && read(t, filepath.Join(dir, "release-provenance.json")) != "bundle data" {
				t.Fatal("wrong bundle")
			}
			var want string
			for _, asset := range assets[:tc.calls] {
				want += strings.Join([]string{"attestation", "verify", asset, "--hostname", "github.com", "--bundle", "release-provenance.json",
					"--repo", "owner/repo", "--source-ref", "refs/heads/main", "--source-digest", "abc123",
					"--signer-workflow", "owner/repo/.github/workflows/release.yml", "--deny-self-hosted-runners"}, "\n") + "\n"
			}
			if got := read(t, filepath.Join(dir, "calls")); got != want {
				t.Fatalf("gh arguments = %q, want %q", got, want)
			}
		})
	}
}

func TestPublishArguments(t *testing.T) {
	dir := stubGH(t)
	t.Setenv("TAG", "--draft")
	if err := run([]string{"publish"}); err == nil {
		t.Fatal("accepted invalid tag")
	}
	t.Setenv("TAG", "v2.0.0")
	if err := run([]string{"publish"}); err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{"release", "create", "v2.0.0", "--repo", "owner/repo", "--target", "abc123", "--title", "v2.0.0", "--generate-notes", "--notes",
		"To install or upgrade on Linux, install Git and GitHub CLI 2.72.0 or later (no sign-in needed), then [verify and run install.sh](https://github.com/owner/repo/blob/v2.0.0/README.md#verify-a-release).",
		"install.sh", "devvm.tar.gz", "devvm-release-linux-amd64", "devvm-release-linux-arm64", "devvm.tar.gz.sha256", "release-provenance.json"}, "\n") + "\n"
	if got := read(t, filepath.Join(dir, "calls")); got != want {
		t.Fatalf("gh arguments = %q, want %q", got, want)
	}
}

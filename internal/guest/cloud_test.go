package guest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// cloudProgram is served as every pinned cloud download; once installed it logs its own name and arguments.
const cloudProgram = `#!/bin/sh
echo "${0##*/} $* skip-update-check=${PULUMI_SKIP_UPDATE_CHECK:-}" >>"$HOME/versions"
if [ "${VERSION_FAIL:-}" = "${0##*/}" ]; then exit 9; fi
`

// pinCloudProgram makes cloudProgram the pinned release for arch until the test ends.
func pinCloudProgram(t *testing.T, arch string) cloudRelease {
	t.Helper()
	original := cloudReleases[arch]
	t.Cleanup(func() { cloudReleases[arch] = original })
	release := original
	release.pulumiSHA, release.helmSHA, release.minikubeSHA = sha(cloudProgram), sha(cloudProgram), sha(cloudProgram)
	cloudReleases[arch] = release
	return release
}

// cloudGuest returns a guest of the given architecture whose curl serves
// cloudProgram for every pinned release and whose sudo "installs" gcloud and
// kubectl, keeping what it would have written under /etc in $HOME/etc.
func cloudGuest(t *testing.T, arch string) *guest {
	t.Helper()
	g, _, _ := sampleGuest(t)
	release := cloudReleases[arch]
	serve(t, g, map[string]string{
		"apt-key.gpg": "google signing key\n",
		"pulumi-v" + pulumiVersion + "-linux-" + release.pulumiArch + ".tar.gz": cloudProgram,
		"helm-" + helmVersion + "-linux-" + arch + ".tar.gz":                    cloudProgram,
		"minikube-linux-" + arch: cloudProgram,
	})
	stubTar(t, g, "pulumi/pulumi")
	stub(t, g, "dpkg", `test "$*" = --print-architecture; echo `+arch)
	stub(t, g, "sudo", `
echo "$*" >>"$HOME/sudo"
if [ -n "${SUDO_FAIL:-}" ]; then case "$*" in *"$SUDO_FAIL"*) exit 42 ;; esac; fi
case "$*" in
  "install -m 0644 "*) mkdir -p "$HOME/etc"; cp "$4" "$HOME/etc/${5##*/}" ;;
  *"apt-get install"*)
    for tool in gcloud kubectl; do cp "$HOME/serve/minikube-linux-`+arch+`" "$HOME/bin/$tool"; chmod 755 "$HOME/bin/$tool"; done ;;
esac`)
	return hostTools(t, g, "ln")
}

func TestCloudToolsInstall(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			release := pinCloudProgram(t, arch)
			g := cloudGuest(t, arch)
			if err := g.cloudTools(t.Context()); err != nil {
				t.Fatal(err)
			}

			const keyring = "/etc/apt/keyrings/devvm-google-cloud.asc"
			sudo := lines(t, filepath.Join(g.home, "sudo"))
			if len(sudo) != 5 || sudo[0] != "install -d -m 0755 /etc/apt/keyrings" ||
				!strings.HasPrefix(sudo[1], "install -m 0644 ") || !strings.HasSuffix(sudo[1], " "+keyring) ||
				!strings.HasSuffix(sudo[2], " /etc/apt/sources.list.d/google-cloud-sdk.list") ||
				sudo[3] != "apt-get update" ||
				sudo[4] != "env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends google-cloud-cli kubectl" {
				t.Errorf("sudo calls = %q", sudo)
			}
			if got := read(t, filepath.Join(g.home, "etc/devvm-google-cloud.asc")); got != "google signing key\n" {
				t.Errorf("installed keyring = %q", got)
			}
			source := "deb [arch=" + arch + " signed-by=" + keyring + "] https://packages.cloud.google.com/apt cloud-sdk main\n"
			if got := read(t, filepath.Join(g.home, "etc/google-cloud-sdk.list")); got != source {
				t.Errorf("apt source = %q; want %q", got, source)
			}

			urls := []string{
				"https://packages.cloud.google.com/apt/doc/apt-key.gpg",
				"https://get.pulumi.com/releases/sdk/pulumi-v" + pulumiVersion + "-linux-" + release.pulumiArch + ".tar.gz",
				"https://get.helm.sh/helm-" + helmVersion + "-linux-" + arch + ".tar.gz",
				"https://github.com/kubernetes/minikube/releases/download/" + minikubeVersion + "/minikube-linux-" + arch,
			}
			if got := lines(t, filepath.Join(g.home, "urls")); !reflect.DeepEqual(got, urls) {
				t.Errorf("downloads = %q; want %q", got, urls)
			}

			bin := filepath.Join(g.home, ".local/bin")
			for _, name := range []string{"pulumi", "helm", "minikube"} {
				if path := filepath.Join(bin, name); read(t, path) != cloudProgram || !executable(path) {
					t.Errorf("%s is not the verified download or is not executable", path)
				}
			}
			pulumi := filepath.Join(g.home, ".local/opt/pulumi-"+pulumiVersion, "pulumi")
			if target, err := os.Readlink(filepath.Join(bin, "pulumi")); err != nil || target != pulumi {
				t.Errorf("pulumi link = %q, %v; want %q", target, err, pulumi)
			}
			if info, err := os.Stat(filepath.Join(g.home, ".minikube/cache/preloaded-tarball")); err != nil || !info.IsDir() {
				t.Errorf("minikube preload cache: %v", err)
			}
			versions := "gcloud version skip-update-check=\npulumi version skip-update-check=true\n" +
				"kubectl version --client skip-update-check=\nhelm version --short skip-update-check=\nminikube version skip-update-check=\n"
			if got := read(t, filepath.Join(g.home, "versions")); got != versions {
				t.Errorf("version checks = %q; want %q", got, versions)
			}
			if paths, err := filepath.Glob(filepath.Join(g.home, ".local/.devvm-cloud.*")); err != nil || len(paths) != 0 {
				t.Errorf("temporary directories remain: %v, %v", paths, err)
			}

			// A second run finds everything in place and only relinks what an operator removed.
			if err := os.Remove(filepath.Join(bin, "pulumi")); err != nil {
				t.Fatal(err)
			}
			if err := g.cloudTools(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := lines(t, filepath.Join(g.home, "urls")); !reflect.DeepEqual(got, urls) {
				t.Errorf("rerun downloaded again: %q", got)
			}
			if got := lines(t, filepath.Join(g.home, "sudo")); len(got) != len(sudo) {
				t.Errorf("rerun used sudo again: %q", got[len(sudo):])
			}
			if target, err := os.Readlink(filepath.Join(bin, "pulumi")); err != nil || target != pulumi {
				t.Errorf("pulumi link after rerun = %q, %v; want %q", target, err, pulumi)
			}
			if got := read(t, filepath.Join(g.home, "versions")); got != versions+versions {
				t.Errorf("rerun did not verify the tools again: %q", got)
			}
		})
	}
}

func TestCloudToolsRefuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, g *guest) *guest
		want    string
	}{
		{"root", func(_ *testing.T, g *guest) *guest { g.euid = 0; return g }, "inside the VM as dev"},
		{"HOME unset", func(_ *testing.T, g *guest) *guest { g.home = ""; return g }, "HOME is unset"},
		{"unsupported architecture", func(t *testing.T, g *guest) *guest {
			stub(t, g, "dpkg", "echo riscv64")
			return g
		}, "unsupported guest architecture: riscv64"},
		{"dpkg fails", func(t *testing.T, g *guest) *guest {
			stub(t, g, "dpkg", "exit 2")
			return g
		}, "dpkg: exit status 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := cloudGuest(t, "amd64")
			home := g.home
			g = tc.prepare(t, g)
			if err := g.cloudTools(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("cloudTools = %v; want %q", err, tc.want)
			}
			for _, name := range []string{".local", ".minikube", "sudo", "urls"} {
				if _, err := os.Lstat(filepath.Join(home, name)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s exists after a refused run: %v", name, err)
				}
			}
		})
	}
}

func TestCloudToolsStopsOnFailure(t *testing.T) {
	const program = "minikube-linux-amd64"
	for _, tc := range []struct {
		name string
		// tamper names a served file to replace, so its pinned digest no longer matches.
		tamper, env  string
		wantErr      string
		wantStatus   int
		wantSudo     int
		wantVersions int
		// wantTools are the tools expected in ~/.local/bin afterwards.
		wantTools []string
	}{
		{name: "key download fails", tamper: "apt-key.gpg", wantErr: "curl: exit status 22", wantStatus: 22},
		{name: "keyring directory fails", env: "SUDO_FAIL=install -d", wantErr: "sudo: exit status 42", wantStatus: 42, wantSudo: 1},
		{name: "keyring install fails", env: "SUDO_FAIL=devvm-google-cloud.asc", wantErr: "sudo: exit status 42", wantStatus: 42, wantSudo: 2},
		{name: "apt source install fails", env: "SUDO_FAIL=google-cloud-sdk.list", wantErr: "sudo: exit status 42", wantStatus: 42, wantSudo: 3},
		{name: "apt update fails", env: "SUDO_FAIL=apt-get update", wantErr: "sudo: exit status 42", wantStatus: 42, wantSudo: 4},
		{name: "package install fails", env: "SUDO_FAIL=google-cloud-cli", wantErr: "sudo: exit status 42", wantStatus: 42, wantSudo: 5},
		{
			name: "helm digest mismatch", tamper: "helm-" + helmVersion + "-linux-amd64.tar.gz",
			wantErr: "SHA-256 mismatch for helm.tgz", wantSudo: 5, wantTools: []string{"pulumi"},
		},
		{
			name: "minikube digest mismatch", tamper: program,
			wantErr: "SHA-256 mismatch for minikube", wantSudo: 5, wantTools: []string{"helm", "pulumi"},
		},
		{
			name: "installed gcloud cannot run", env: "VERSION_FAIL=gcloud",
			wantErr: "gcloud: exit status 9", wantStatus: 9, wantSudo: 5, wantVersions: 1, wantTools: []string{"helm", "minikube", "pulumi"},
		},
		{
			name: "installed pulumi cannot run", env: "VERSION_FAIL=pulumi",
			wantErr: "pulumi: exit status 9", wantStatus: 9, wantSudo: 5, wantVersions: 2, wantTools: []string{"helm", "minikube", "pulumi"},
		},
		{
			name: "installed minikube cannot run", env: "VERSION_FAIL=minikube",
			wantErr: "minikube: exit status 9", wantStatus: 9, wantSudo: 5, wantVersions: 5, wantTools: []string{"helm", "minikube", "pulumi"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinCloudProgram(t, "amd64")
			g := cloudGuest(t, "amd64")
			if tc.tamper == program {
				// gcloud and kubectl are copied from this file; leave them runnable.
				stub(t, g, "gcloud", "exit 0")
				stub(t, g, "kubectl", "exit 0")
				tc.wantSudo = 0
			}
			if tc.tamper == "apt-key.gpg" {
				if err := os.Remove(filepath.Join(g.home, "serve", tc.tamper)); err != nil {
					t.Fatal(err)
				}
			} else if tc.tamper != "" {
				put(t, filepath.Join(g.home, "serve", tc.tamper), cloudProgram+"# tampered\n", 0644)
			}
			g = g.withEnv(tc.env)

			err := g.cloudTools(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("cloudTools = %v; want %q", err, tc.wantErr)
			}
			var exit *exec.ExitError
			if tc.wantStatus != 0 && (!errors.As(err, &exit) || exit.ExitCode() != tc.wantStatus) {
				t.Errorf("cloudTools = %v; want the child's exit status %d", err, tc.wantStatus)
			}
			if got := lines(t, filepath.Join(g.home, "sudo")); len(got) != tc.wantSudo {
				t.Errorf("sudo ran %d times, want %d: %q", len(got), tc.wantSudo, got)
			}
			if got := lines(t, filepath.Join(g.home, "versions")); len(got) != tc.wantVersions {
				t.Errorf("version checks = %q; want %d", got, tc.wantVersions)
			}
			entries, err := os.ReadDir(filepath.Join(g.home, ".local/bin"))
			if err != nil {
				t.Fatal(err)
			}
			var tools []string
			for _, entry := range entries {
				tools = append(tools, entry.Name())
			}
			if !reflect.DeepEqual(tools, tc.wantTools) {
				t.Errorf("installed tools = %q; want %q", tools, tc.wantTools)
			}
			if paths, err := filepath.Glob(filepath.Join(g.home, ".local/.devvm-cloud.*")); err != nil || len(paths) != 0 {
				t.Errorf("temporary directories remain: %v, %v", paths, err)
			}
		})
	}
}

func TestCloudToolsInstallsGoogleCloudWhenOneToolIsMissing(t *testing.T) {
	for _, present := range []string{"gcloud", "kubectl"} {
		t.Run(present+" only", func(t *testing.T) {
			pinCloudProgram(t, "amd64")
			g := cloudGuest(t, "amd64")
			stub(t, g, present, "exit 0")
			if err := g.cloudTools(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := lines(t, filepath.Join(g.home, "sudo")); len(got) != 5 {
				t.Errorf("sudo calls = %q; want the Google Cloud packages installed", got)
			}
		})
	}
}

func TestCloudStagingErrors(t *testing.T) {
	g := cloudGuest(t, "amd64")
	release := pinCloudProgram(t, "amd64")
	tmp := t.TempDir()
	local := filepath.Join(g.home, ".local")
	if err := g.installCloudTools(t.Context(), "amd64", local, release); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staging without .local = %v", err)
	}
	put(t, filepath.Join(local, "bin"), "existing", 0600)
	if err := g.cloudTools(t.Context()); err == nil || !strings.Contains(err.Error(), ".local/bin") {
		t.Errorf("bin directory conflict = %v", err)
	}
	makeDir(t, filepath.Join(tmp, "google.list"))
	if err := g.installGoogleCloud(t.Context(), "amd64", tmp); err == nil || !strings.Contains(err.Error(), "google.list") {
		t.Errorf("write repository source = %v", err)
	}
	if calls := lines(t, filepath.Join(g.home, "sudo")); len(calls) != 2 {
		t.Errorf("unexpected sudo after source failure: %q", calls)
	}

	dest := filepath.Join(tmp, "existing")
	put(t, dest, "previous", 0600)
	if err := publishExecutable(filepath.Join(tmp, "missing"), dest); !errors.Is(err, os.ErrNotExist) || read(t, dest) != "previous" {
		t.Errorf("publish missing minikube = %v", err)
	}
}

func TestCloudExtractionFailures(t *testing.T) {
	for _, tc := range []struct {
		name, tool, tar, block, want string
	}{
		{"Pulumi extraction", "pulumi", "exit 19", "", "tar: exit status 19"},
		{"Pulumi install directory", "pulumi", "exit 0", ".local/opt", ".local/opt"},
		{"Pulumi archive lacks program", "pulumi", "exit 0", "", "rename"},
		{"Helm extraction", "helm", "exit 21", "", "tar: exit status 21"},
		{"minikube cache", "minikube", "exit 0", ".minikube/cache", ".minikube/cache"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := cloudGuest(t, "amd64")
			pinCloudProgram(t, "amd64")
			for _, tool := range []string{"gcloud", "kubectl", "pulumi", "helm", "minikube"} {
				if tool != tc.tool {
					stub(t, g, tool, "exit 0")
				}
			}
			stub(t, g, "tar", tc.tar)
			if tc.block != "" {
				put(t, filepath.Join(g.home, tc.block), "existing", 0600)
			}
			if err := g.cloudTools(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("cloudTools = %v, want %q", err, tc.want)
			}
			if paths, err := filepath.Glob(filepath.Join(g.home, ".local/.devvm-cloud.*")); err != nil || len(paths) > 0 {
				t.Errorf("staging files remain: %v, %v", paths, err)
			}
			if calls := lines(t, filepath.Join(g.home, "versions")); len(calls) > 0 {
				t.Errorf("version checks ran after failure: %v", calls)
			}
		})
	}
}

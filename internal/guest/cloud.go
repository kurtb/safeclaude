package guest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const (
	pulumiVersion   = "3.276.0"
	helmVersion     = "v4.3.2"
	minikubeVersion = "v1.39.0"
)

type cloudRelease struct {
	pulumiArch, pulumiSHA, helmSHA, minikubeSHA string
}

var cloudReleases = map[string]cloudRelease{
	"amd64": {
		pulumiArch:  "x64",
		pulumiSHA:   "99f6b4626be083a3326517a46ba33b995f44812058143a018d9dffaa027ec3bf",
		helmSHA:     "d1c0278d46beab79582d7e50f5b3dc206944ba8e577cde618513fd07daa53983",
		minikubeSHA: "b738496da01be06bbaf80c688f57ce25acd3849fbb518155f3a88e03ef555aa4",
	},
	"arm64": {
		pulumiArch:  "arm64",
		pulumiSHA:   "dbf8d1efd39f3fc3f0d9cefa37c6caba8fdf937562dbaa93b6c284ded4f2c904",
		helmSHA:     "df31cb61680ef728f82c770e5280dd565617bee6b039d37e85c677288be4bbb0",
		minikubeSHA: "202f331cb677761c5aec81c58472d16d65707358b9f66226210be3fe3275b1c3",
	},
}

func (g *guest) cloudTools(ctx context.Context) error {
	if g.euid == 0 {
		return errors.New("run this inside the VM as dev after guest setup")
	}
	if g.home == "" {
		return errors.New("HOME is unset")
	}
	arch, err := g.output(ctx, "dpkg", "--print-architecture")
	if err != nil {
		return err
	}
	release, ok := cloudReleases[arch]
	if !ok {
		return fmt.Errorf("unsupported guest architecture: %s", arch)
	}
	local := filepath.Join(g.home, ".local")
	bin := filepath.Join(local, "bin")
	g = g.withEnv("PATH=" + bin + string(os.PathListSeparator) + g.getenv("PATH"))
	if err := os.MkdirAll(bin, 0755); err != nil {
		return err
	}
	return g.installCloudTools(ctx, arch, local, release)
}

func (g *guest) installCloudTools(ctx context.Context, arch, local string, release cloudRelease) (retErr error) {
	tmp, err := os.MkdirTemp(local, ".devvm-cloud.")
	if err != nil {
		return err
	}
	defer cleanupDir(tmp, &retErr)
	if g.lookup("gcloud") == "" || g.lookup("kubectl") == "" {
		if err := g.installGoogleCloud(ctx, arch, tmp); err != nil {
			return err
		}
	}
	for _, tool := range []struct {
		name    string
		install func(ctx context.Context, release cloudRelease, arch, local, tmp string) error
	}{
		{"pulumi", g.installPulumi}, {"helm", g.installHelm}, {"minikube", g.installMinikube},
	} {
		if g.lookup(tool.name) != "" {
			continue
		}
		if err := tool.install(ctx, release, arch, local, tmp); err != nil {
			return err
		}
	}
	// The first start may assume this cache exists after a rate-limited checksum lookup.
	if err := os.MkdirAll(filepath.Join(g.home, ".minikube/cache/preloaded-tarball"), 0755); err != nil {
		return err
	}
	return g.reportCloudVersions(ctx)
}

// installPulumi keeps each release in its own directory so a rerun can relink it.
func (g *guest) installPulumi(ctx context.Context, release cloudRelease, _, local, tmp string) error {
	fmt.Fprintf(g.out, "Installing Pulumi %s\n", pulumiVersion)
	opt := filepath.Join(local, "opt")
	dir := filepath.Join(opt, "pulumi-"+pulumiVersion)
	exe := filepath.Join(dir, "pulumi")
	if !executable(exe) {
		url := fmt.Sprintf("https://get.pulumi.com/releases/sdk/pulumi-v%s-linux-%s.tar.gz", pulumiVersion, release.pulumiArch)
		archive := filepath.Join(tmp, "pulumi.tgz")
		if err := g.fetchVerified(ctx, url, archive, release.pulumiSHA); err != nil {
			return err
		}
		if err := g.run(ctx, "tar", "-xzf", archive, "-C", tmp); err != nil {
			return err
		}
		if err := os.MkdirAll(opt, 0755); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(tmp, "pulumi"), dir); err != nil {
			return err
		}
	}
	return g.run(ctx, "ln", "-sfnT", exe, filepath.Join(local, "bin/pulumi"))
}

func (g *guest) installHelm(ctx context.Context, release cloudRelease, arch, local, tmp string) error {
	fmt.Fprintf(g.out, "Installing Helm %s\n", helmVersion)
	url := fmt.Sprintf("https://get.helm.sh/helm-%s-linux-%s.tar.gz", helmVersion, arch)
	archive := filepath.Join(tmp, "helm.tgz")
	if err := g.fetchVerified(ctx, url, archive, release.helmSHA); err != nil {
		return err
	}
	name := "linux-" + arch + "/helm"
	if err := g.run(ctx, "tar", "-xzf", archive, "-C", tmp, name); err != nil {
		return err
	}
	return os.Rename(filepath.Join(tmp, name), filepath.Join(local, "bin/helm"))
}

func (g *guest) installMinikube(ctx context.Context, release cloudRelease, arch, local, tmp string) error {
	fmt.Fprintf(g.out, "Installing minikube %s\n", minikubeVersion)
	url := fmt.Sprintf("https://github.com/kubernetes/minikube/releases/download/%s/minikube-linux-%s", minikubeVersion, arch)
	path := filepath.Join(tmp, "minikube")
	if err := g.fetchVerified(ctx, url, path, release.minikubeSHA); err != nil {
		return err
	}
	return publishExecutable(path, filepath.Join(local, "bin/minikube"))
}

func publishExecutable(path, dest string) error {
	if err := os.Chmod(path, 0755); err != nil {
		return err
	}
	return os.Rename(path, dest)
}

// reportCloudVersions fails when an installed tool cannot run.
func (g *guest) reportCloudVersions(ctx context.Context) error {
	if err := g.run(ctx, "gcloud", "version"); err != nil {
		return err
	}
	if err := g.withEnv("PULUMI_SKIP_UPDATE_CHECK=true").run(ctx, "pulumi", "version"); err != nil {
		return err
	}
	for _, check := range [][]string{
		{"kubectl", "version", "--client"}, {"helm", "version", "--short"}, {"minikube", "version"},
	} {
		if err := g.run(ctx, check[0], check[1:]...); err != nil {
			return err
		}
	}
	fmt.Fprintln(g.out, "To start a local cluster, run as dev: minikube start --driver=docker")
	return nil
}

func (g *guest) fetchVerified(ctx context.Context, url, path, digest string) error {
	if err := g.fetchHTTPS(ctx, url, path); err != nil {
		return err
	}
	return verifySHA256(path, digest)
}

func (g *guest) installGoogleCloud(ctx context.Context, arch, tmp string) error {
	const repo = "https://packages.cloud.google.com/apt"
	const keyring = "/etc/apt/keyrings/devvm-google-cloud.asc"
	fmt.Fprintln(g.out, "Installing gcloud and kubectl from Google's apt repository")
	key := filepath.Join(tmp, "google.asc")
	if err := g.fetchHTTPS(ctx, repo+"/doc/apt-key.gpg", key); err != nil {
		return err
	}
	if err := g.run(ctx, "sudo", "install", "-d", "-m", "0755", "/etc/apt/keyrings"); err != nil {
		return err
	}
	if err := g.run(ctx, "sudo", "install", "-m", "0644", key, keyring); err != nil {
		return err
	}
	sources := filepath.Join(tmp, "google.list")
	line := fmt.Sprintf("deb [arch=%s signed-by=%s] %s cloud-sdk main\n", arch, keyring, repo)
	if err := os.WriteFile(sources, []byte(line), 0644); err != nil {
		return err
	}
	if err := g.run(ctx, "sudo", "install", "-m", "0644", sources, "/etc/apt/sources.list.d/google-cloud-sdk.list"); err != nil {
		return err
	}
	if err := g.run(ctx, "sudo", "apt-get", "update"); err != nil {
		return err
	}
	return g.run(ctx, "sudo", "env", noninteractive, "apt-get", "install", "-y", "--no-install-recommends", "google-cloud-cli", "kubectl")
}

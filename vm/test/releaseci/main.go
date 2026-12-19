// Command releaseci runs the release workflow's local steps. Like the other
// tools under test, it is excluded from the shipped VM archive.
package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const packager = "./test/package-vm"
const bundle = "release-provenance.json"

var subjects = []string{"install.sh", "devvm.tar.gz", "devvm-release-linux-amd64", "devvm-release-linux-arm64"}
var version = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "releaseci:", err)
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {
			os.Exit(exit.ExitCode())
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	dir := os.Getenv("RUNNER_TEMP")
	if !filepath.IsAbs(dir) {
		return errors.New("RUNNER_TEMP must be an absolute path")
	}
	if len(args) != 1 {
		return errors.New("usage: releaseci build|verify|publish")
	}
	repo, sha := os.Getenv("GITHUB_REPOSITORY"), os.Getenv("GITHUB_SHA")
	switch args[0] {
	case "build":
		return build(dir)
	case "verify", "publish":
		if repo == "" || sha == "" {
			return errors.New("missing GITHUB_REPOSITORY or GITHUB_SHA")
		}
		if args[0] == "verify" {
			return verify(dir, repo, sha)
		}
		return publish(dir, repo, sha, os.Getenv("TAG"))
	default:
		return fmt.Errorf("unknown step %q", args[0])
	}
}

func git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

func bumpVersion(latest, bump string) (string, error) {
	if latest == "" {
		latest = "v0.0.0"
	}
	parts := version.FindStringSubmatch(latest)
	if parts == nil {
		return "", fmt.Errorf("invalid latest tag: %q", latest)
	}
	for i, name := range []string{"major", "minor", "patch"} {
		if bump != name {
			continue
		}
		n, err := strconv.ParseUint(parts[i+1], 10, 64)
		if err != nil || n == ^uint64(0) {
			return "", fmt.Errorf("cannot increment %s in %q", name, latest)
		}
		parts[i+1] = strconv.FormatUint(n+1, 10)
		for j := i + 2; j < len(parts); j++ {
			parts[j] = "0"
		}
		return "v" + strings.Join(parts[1:], "."), nil
	}
	return "", fmt.Errorf("invalid bump: %q", bump)
}

func nextTag(override, bump string) (string, error) {
	tag := "v" + strings.TrimPrefix(override, "v")
	if override == "" {
		latest, err := git("for-each-ref", "--sort=-version:refname", "--count=1", "--format=%(refname:short)", "refs/tags/v*.*.*")
		if err != nil {
			return "", err
		}
		tag, err = bumpVersion(latest, bump)
		if err != nil {
			return "", err
		}
	}
	if !version.MatchString(tag) {
		return "", fmt.Errorf("invalid version: %q", tag)
	}
	existing, err := git("tag", "--list", tag)
	if err != nil {
		return "", err
	}
	if existing != "" {
		return "", fmt.Errorf("tag already exists: %s", tag)
	}
	return tag, nil
}

func build(dir string) error {
	outputPath := os.Getenv("GITHUB_OUTPUT")
	if outputPath == "" {
		return errors.New("missing GITHUB_OUTPUT")
	}
	tag, err := nextTag(os.Getenv("OVERRIDE"), os.Getenv("BUMP"))
	if err != nil {
		return err
	}
	cmd := exec.Command("go", "run", packager, dir)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("package VM: %w", err)
	}
	if err := checkArchive(dir); err != nil {
		return err
	}
	output, err := os.OpenFile(outputPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "tag=%s\n", tag)
	return errors.Join(err, output.Close())
}

func checkArchive(dir string) error {
	manifest, err := os.ReadFile(filepath.Join(dir, "devvm.tar.gz.sha256"))
	if err != nil {
		return err
	}
	f, err := os.Open(filepath.Join(dir, "devvm.tar.gz"))
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	// Require exactly the archive entry, not a valid digest for a different file.
	if string(manifest) != fmt.Sprintf("%x  devvm.tar.gz\n", h.Sum(nil)) {
		return errors.New("invalid checksum for devvm.tar.gz")
	}
	fmt.Println("devvm.tar.gz: OK")
	return nil
}

func gh(dir string, args ...string) error {
	cmd := exec.Command("gh", args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gh %s %s: %w", args[0], args[1], err)
	}
	return nil
}

func verify(dir, repo, sha string) error {
	path := os.Getenv("BUNDLE_PATH")
	if path == "" {
		return errors.New("missing BUNDLE_PATH")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return errors.New("empty provenance bundle")
	}
	if err := os.WriteFile(filepath.Join(dir, bundle), data, 0644); err != nil {
		return err
	}
	for _, asset := range subjects {
		if err := gh(dir, "attestation", "verify", asset, "--hostname", "github.com", "--bundle", bundle,
			"--repo", repo, "--source-ref", "refs/heads/main", "--source-digest", sha,
			"--signer-workflow", repo+"/.github/workflows/release.yml", "--deny-self-hosted-runners"); err != nil {
			return fmt.Errorf("verify %s: %w", asset, err)
		}
	}
	return nil
}

func publish(dir, repo, sha, tag string) error {
	if !version.MatchString(tag) {
		return fmt.Errorf("invalid tag: %q", tag)
	}
	notes := fmt.Sprintf("To install or upgrade on Linux, install Git and GitHub CLI 2.72.0 or later (no sign-in needed), then [verify and run install.sh](https://github.com/%s/blob/%s/README.md#verify-a-release).", repo, tag)
	args := []string{"release", "create", tag, "--repo", repo, "--target", sha, "--title", tag, "--generate-notes", "--notes", notes}
	args = append(args, subjects...)
	return gh(dir, append(args, "devvm.tar.gz.sha256", bundle)...)
}

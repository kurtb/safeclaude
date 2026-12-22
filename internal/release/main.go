// Package release verifies a SafeClaude release archive and installs it on the host.
package release

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

const (
	repo       = "kurtb/safeclaude"
	releases   = "https://github.com/" + repo + "/releases/download/"
	archive    = "devvm.tar.gz"
	provenance = "release-provenance.json"
	systemPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

var (
	tagPattern    = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
	commitPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
	digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Run verifies and installs a release. Args excludes the program name.
func Run(args []string) int {
	return hostInstaller().run(args)
}

// Only hostInstaller supplies the privilege boundary and host paths. None
// of these settings come from the caller's environment or release assets.
type installer struct {
	rootUID                               int
	path, lockPath, stageDir, downloadDir string
	executable                            string
	openFile                              func(string, int, os.FileMode) (*os.File, error)
	flock                                 func(int, int) error
}

func hostInstaller() installer {
	return installer{
		rootUID:     0,
		path:        systemPath,
		lockPath:    "/run/devvm-release-install.lock",
		stageDir:    "/var/lib",
		downloadDir: "/tmp",
		executable:  "/proc/self/exe",
		openFile:    os.OpenFile,
		flock:       syscall.Flock,
	}
}

func (i installer) run(args []string) int {
	if err := i.install(args); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {
			// A bare child exit already printed its own diagnostics.
			if err != error(exit) {
				fmt.Fprintln(os.Stderr, err)
			}
			return exit.ExitCode()
		}
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func (i installer) install(args []string) error {
	switch {
	case len(args) == 3 && args[0] == "__apply" && tagPattern.MatchString(args[1]) && digestPattern.MatchString(args[2]):
		return i.apply(args[1], args[2], os.Stdin)
	case len(args) == 3 && tagPattern.MatchString(args[0]) && commitPattern.MatchString(args[1]) && digestPattern.MatchString(args[2]):
		return i.installRelease(args[0], args[1], args[2])
	default:
		return errors.New("invalid SafeClaude release installer arguments")
	}
}

func (i installer) installRelease(tag, commit, verifierDigest string) (err error) {
	work, err := os.MkdirTemp(i.downloadDir, "devvm-release-")
	if err != nil {
		return fmt.Errorf("create release download directory: %w", err)
	}
	defer clean(&err, work)

	for _, name := range []string{archive, archive + ".sha256"} {
		if err := fetch(work, tag, name); err != nil {
			return err
		}
	}
	file, err := i.openFile(filepath.Join(work, archive), os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("open release archive: %w", err)
	}
	defer closeFile(&err, file)

	got, err := checksum(file)
	if err != nil {
		return fmt.Errorf("hash release archive: %w", err)
	}
	if !matchesManifest(filepath.Join(work, archive+".sha256"), got+"  "+archive+"\n") {
		return fmt.Errorf("SafeClaude %s archive checksum verification failed", tag)
	}
	if err := fetch(work, tag, provenance); err != nil {
		return fmt.Errorf("could not download SafeClaude %s release provenance (unsigned releases cannot be installed with this script): %w", tag, err)
	}
	verify := exec.Command("gh", "attestation", "verify", archive, "--hostname", "github.com",
		"--bundle", provenance, "--repo", repo, "--source-ref", "refs/heads/main",
		"--source-digest", commit, "--signer-workflow", repo+"/.github/workflows/release.yml",
		"--deny-self-hosted-runners")
	verify.Dir, verify.Stdout, verify.Stderr = work, os.Stdout, os.Stderr
	verify.Env = append(slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return slices.Contains([]string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}, key)
	}), "GH_CONFIG_DIR="+filepath.Join(work, "gh"), "GH_PROMPT_DISABLED=1")
	if err := verify.Run(); err != nil {
		return fmt.Errorf("SafeClaude %s archive provenance verification failed (no host changes were made): %w", tag, err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind release archive: %w", err)
	}
	fmt.Printf("Verified the %s archive checksum and build provenance. Installing host packages, devvm and systemd firewall services.\n", tag)
	fmt.Println("The host installer configures the signed Zabbly stable APT source for Incus if needed.")
	if os.Geteuid() == i.rootUID {
		err = i.apply(tag, got, file)
	} else {
		err = i.applyWithSudo(tag, got, verifierDigest, file)
	}
	if err != nil {
		return err
	}
	fmt.Printf("Installed SafeClaude %s on the host\n", tag)
	return nil
}

func fetch(work, tag, name string) error {
	cmd := exec.Command("curl", "--disable", "--fail", "--silent", "--show-error", "--location",
		"--proto", "=https", "--proto-redir", "=https", "--connect-timeout", "15", "--max-time", "180", "--retry", "3",
		"--output", name, releases+tag+"/"+name)
	cmd.Dir, cmd.Stderr = work, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	return nil
}

func checksum(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func matchesManifest(path, want string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(want)+1)))
	return errors.Join(err, f.Close()) == nil && bytes.Equal(data, []byte(want))
}

func clean(err *error, dir string) {
	if cleanup := os.RemoveAll(dir); cleanup != nil {
		*err = errors.Join(*err, cleanup)
	}
}

func closeFile(err *error, file *os.File) {
	if cleanup := file.Close(); cleanup != nil {
		*err = errors.Join(*err, cleanup)
	}
}

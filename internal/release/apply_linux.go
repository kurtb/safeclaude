package release

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/kurtb/safeclaude/internal/hostinstall"
	"github.com/kurtb/safeclaude/vm"
)

// No trusted Go helper is installed on a fresh host. Keep only the privileged
// copy, digest check and lifetime of the root-owned executable in Bash.
// GNU head consumes just the executable prefix of the pipe, leaving the
// archive on stdin. The checksum here-string must not consume that stream.
const rootBridge = `
set -euo pipefail
export PATH=` + systemPath + `
stage=$(mktemp -d /var/lib/devvm-verifier.XXXXXXXXXX)
trap 'rm -rf -- "$stage"' EXIT
cd "$stage"
head -c "$1" > verifier
sha256sum --check --status <<<"$2"
chmod 0700 verifier
./verifier "${@:3}"
`

func (i installer) applyWithSudo(tag, archiveDigest, verifierDigest string, archiveFile io.Reader) (err error) {
	self, err := i.openFile("/proc/self/exe", os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("open running release verifier: %w", err)
	}
	defer closeFile(&err, self)
	info, err := self.Stat()
	if err != nil {
		return fmt.Errorf("stat running release verifier: %w", err)
	}
	cmd := sudoCommand(self, info.Size(), archiveFile, verifierDigest, tag, archiveDigest)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func sudoCommand(self io.Reader, size int64, archiveFile io.Reader, verifierDigest, tag, archiveDigest string) *exec.Cmd {
	// Pass a complete sha256sum record for the fixed staging filename.
	cmd := exec.Command("sudo", "--", "/bin/bash", "-c", rootBridge, "devvm-install",
		strconv.FormatInt(size, 10), verifierDigest+"  verifier", "__apply", tag, archiveDigest)
	cmd.Stdin = io.MultiReader(io.LimitReader(self, size), archiveFile)
	return cmd
}

// Set by the release build. A checkout has its own installer.
var releaseTag string

// Install applies the running release without downloading a second copy.
func Install(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: devvm install")
		return 2
	}
	return hostInstaller().installBinary(releaseTag, hostinstall.Run)
}

func (i installer) installBinary(tag string, run func(string, []string, io.Writer, io.Writer) int) int {
	if !tagPattern.MatchString(tag) {
		fmt.Fprintln(os.Stderr, "devvm install requires a release build")
		return 1
	}
	var status int
	err := i.withLock(tag, func(stage string) error {
		if err := vm.Stage(stage, i.executable); err != nil {
			return err
		}
		status = run(stage, []string{stage, "devvm install"}, os.Stdout, os.Stderr)
		if status != 0 {
			return fmt.Errorf("host installer exited with status %d", status)
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "install SafeClaude %s: %v\n", tag, err)
		if status != 0 {
			return status
		}
		return 1
	}
	fmt.Printf("Installed SafeClaude %s on the host\n", tag)
	return 0
}

// Earlier saved bootstrap scripts still invoke the archive verifier.
func (i installer) apply(tag, digest string, input io.Reader) error {
	return i.withLock(tag, func(stage string) error {
		return i.applyArchive(stage, digest, input)
	})
}

func (i installer) withLock(tag string, install func(stage string) error) (err error) {
	if os.Geteuid() != i.rootUID {
		return errors.New("applying a release requires root")
	}
	if err := os.Setenv("PATH", i.path); err != nil {
		return fmt.Errorf("set system path: %w", err)
	}
	lock, err := i.openFile(i.lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return fmt.Errorf("open release install lock: %w", err)
	}
	defer closeFile(&err, lock)
	for {
		err := i.flock(int(lock.Fd()), syscall.LOCK_EX)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("lock release installer: %w", err)
		}
		break
	}
	previous, err := io.ReadAll(io.LimitReader(lock, 4096))
	if err != nil {
		return fmt.Errorf("read installed release version: %w", err)
	}
	if previousTag, _, ok := strings.Cut(string(previous), "\n"); ok {
		if !tagPattern.MatchString(previousTag) {
			return errors.New("invalid version in release install lock")
		}
		err := exec.Command("dpkg", "--compare-versions", previousTag[1:], "gt", tag[1:]).Run()
		var exit *exec.ExitError
		switch {
		case err == nil:
			return fmt.Errorf("a newer release (%s) was installed; rerun the installer", previousTag)
		case !errors.As(err, &exit) || exit.ExitCode() != 1:
			return fmt.Errorf("compare installed release version: %w", err)
		}
	}

	stage, err := os.MkdirTemp(i.stageDir, "devvm-install.")
	if err != nil {
		return fmt.Errorf("create root release staging directory: %w", err)
	}
	defer clean(&err, stage)
	if err := install(stage); err != nil {
		return err
	}
	return rememberVersion(lock, tag)
}

func (i installer) applyArchive(stage, digest string, input io.Reader) error {
	file, err := i.openFile(filepath.Join(stage, archive), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("create staged release archive: %w", err)
	}
	got, err := checksum(io.TeeReader(input, file))
	if err := errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("stage release archive: %w", err)
	}
	if got != digest {
		return errors.New("staged release archive checksum verification failed")
	}
	for _, args := range [][]string{
		{"tar", "-xzf", archive, "--no-same-owner"},
		{"./devvm/install-host.sh"},
	} {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = stage, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return err
		}
	}
	return nil
}

type versionFile interface {
	io.WriterAt
	Truncate(int64) error
}

func rememberVersion(lock versionFile, tag string) error {
	if _, err := lock.WriteAt([]byte(tag+"\n"), 0); err != nil {
		return fmt.Errorf("remember installed release version: %w", err)
	}
	if err := lock.Truncate(int64(len(tag) + 1)); err != nil {
		return fmt.Errorf("truncate installed release version: %w", err)
	}
	return nil
}

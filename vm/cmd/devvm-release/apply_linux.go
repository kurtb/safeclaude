package main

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
)

// Recheck the authenticated executable's digest in root-owned staging before
// running it as root. GNU head reads exactly the executable bytes from stdin;
// the authenticated Go command then reads the remainder as the archive.
const rootBridge = `
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
stage=$(mktemp -d /var/lib/devvm-verifier.XXXXXXXXXX)
trap 'rm -rf -- "$stage"' EXIT
cd "$stage"
head -c "$1" > verifier
printf '%s  verifier\n' "$2" | sha256sum --check --status
chmod 0700 verifier
./verifier __apply "$3" "$4"
`

func applyWithSudo(tag, archiveDigest, verifierDigest string, archiveFile io.Reader) (err error) {
	self, err := os.Open("/proc/self/exe")
	if err != nil {
		return fmt.Errorf("open running release verifier: %w", err)
	}
	defer closeFile(&err, self)
	info, err := self.Stat()
	if err != nil {
		return fmt.Errorf("stat running release verifier: %w", err)
	}
	cmd := exec.Command("sudo", "--", "/bin/bash", "-c", rootBridge, "devvm-install",
		strconv.FormatInt(info.Size(), 10), verifierDigest, tag, archiveDigest)
	cmd.Stdin = io.MultiReader(io.LimitReader(self, info.Size()), archiveFile)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func apply(tag, digest string, input io.Reader) (err error) {
	if os.Geteuid() != 0 {
		return errors.New("applying a release requires root")
	}
	if err := os.Setenv("PATH", systemPath); err != nil {
		return fmt.Errorf("set system path: %w", err)
	}
	lock, err := os.OpenFile("/run/devvm-release-install.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return fmt.Errorf("open release install lock: %w", err)
	}
	defer closeFile(&err, lock)
	for {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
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
			return fmt.Errorf("A newer release (%s) was installed. Rerun the installer", previousTag)
		case !errors.As(err, &exit) || exit.ExitCode() != 1:
			return fmt.Errorf("compare installed release version: %w", err)
		}
	}

	stage, err := os.MkdirTemp("/var/lib", "devvm-install.")
	if err != nil {
		return fmt.Errorf("create root release staging directory: %w", err)
	}
	defer clean(&err, stage)
	file, err := os.OpenFile(filepath.Join(stage, archive), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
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
	if _, err := lock.WriteAt([]byte(tag+"\n"), 0); err != nil {
		return fmt.Errorf("remember installed release version: %w", err)
	}
	if err := lock.Truncate(int64(len(tag) + 1)); err != nil {
		return fmt.Errorf("truncate installed release version: %w", err)
	}
	return nil
}

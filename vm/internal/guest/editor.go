package guest

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const editorHostKey = "/etc/ssh/ssh_host_ed25519_key"
const editorConfig = "/etc/ssh/devvm_sshd_config"

//go:embed sshd_config
var sshdConfig []byte

var editorPublicKey = regexp.MustCompile(`^ssh-ed25519 [A-Za-z0-9+/]{68}$`)

func (g *guest) editorSetup(ctx context.Context, publicKey string) error {
	return g.editorSetupAt(ctx, "/", publicKey)
}

func (g *guest) editorSetupAt(ctx context.Context, root, publicKey string) error {
	if g.euid != 0 {
		return errors.New("run editor setup as root in the VM")
	}
	if !g.quiet(ctx, "id", "dev") {
		return errors.New("run guest setup inside the VM first (missing dev user)")
	}
	if !editorPublicKey.MatchString(publicKey) {
		return errors.New("invalid editor public key")
	}
	// Stdout is reserved for the host's public key, not installation logs.
	setup := *g
	setup.out = g.errOut
	if err := setup.configureEditor(ctx, root, publicKey); err != nil {
		return err
	}
	key, err := g.output(ctx, "ssh-keygen", "-y", "-f", filepath.Join(root, editorHostKey))
	if err != nil {
		return err
	}
	fields := strings.Fields(key)
	if len(fields) < 2 {
		return errors.New("ssh-keygen did not return a public key")
	}
	_, err = fmt.Fprintln(g.out, strings.Join(fields[:2], " "))
	return err
}

func (g *guest) configureEditor(ctx context.Context, root, publicKey string) error {
	// Mask network SSH before the package post-install can start a listener.
	for _, unit := range []string{"ssh.socket", "ssh.service"} {
		if g.quiet(ctx, "systemctl", "is-active", "--quiet", unit) {
			return fmt.Errorf("guest %s already active; stop network SSH before enabling Incus-only editor access", unit)
		}
	}
	if err := g.run(ctx, "systemctl", "mask", "ssh.socket", "ssh.service"); err != nil {
		return err
	}
	sshd := filepath.Join(root, "usr/sbin/sshd")
	if !executable(sshd) {
		apt := g.withEnv(noninteractive)
		if err := apt.run(ctx, "apt-get", "update"); err != nil {
			return err
		}
		if err := apt.run(ctx, "apt-get", "install", "-y", "--no-install-recommends", "openssh-server"); err != nil {
			return err
		}
	}
	hostKey := filepath.Join(root, editorHostKey)
	if info, err := os.Stat(hostKey); errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		if err := g.run(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", hostKey); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	tmpfiles := filepath.Join(root, "etc/tmpfiles.d/devvm-sshd.conf")
	if err := os.WriteFile(tmpfiles, []byte("d /run/sshd 0755 root root -\n"), 0644); err != nil {
		return err
	}
	if err := g.run(ctx, "systemd-tmpfiles", "--create", tmpfiles); err != nil {
		return err
	}
	if err := writeMode(filepath.Join(root, "etc/ssh/devvm_authorized_keys"), []byte(publicKey+"\n"), 0644); err != nil {
		return err
	}
	config := filepath.Join(root, editorConfig)
	if err := os.WriteFile(config, sshdConfig, 0644); err != nil {
		return err
	}
	return g.run(ctx, sshd, "-t", "-f", config)
}

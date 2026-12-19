package main

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func (vm guest) editor(ctx context.Context) (err error) {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	// devvm uses the working directory for ssh-config and cp, not the argument.
	digest := sha1.Sum([]byte(dir))
	if !strings.HasSuffix(string(vm), fmt.Sprintf("-%x", digest[:4])) {
		return fmt.Errorf("%s does not match project directory %s", vm, dir)
	}
	tmp, err := os.MkdirTemp("", "devvm-editor-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	config, err := output(command(ctx, "devvm", "ssh-config"))
	if err != nil {
		return err
	}
	if !strings.HasPrefix(config, "Host "+string(vm)+"\n") {
		return errors.New("SSH config does not match selected guest")
	}
	path := filepath.Join(tmp, "config")
	if err = os.WriteFile(path, []byte(config+"\n"), 0600); err != nil {
		return err
	}
	if err = expect(command(ctx, "devvm", "ssh-config"), config); err != nil {
		return err
	}
	if err = vm.withoutHelper(ctx, config); err != nil {
		return err
	}
	if err = vm.ssh(ctx, path, tmp); err != nil {
		return err
	}
	fmt.Println("PASS: SSH as dev, no agent or TCP/22 listener, wrong pin, reverse and socket forwards refused")
	return vm.copyFiles(ctx, tmp)
}

func (vm guest) withoutHelper(ctx context.Context, config string) (err error) {
	const cli = "/usr/local/bin/devvm-guest"
	const backup = cli + ".editor-test"
	if err = stream(vm.exec(ctx, "mv", "-T", "--", cli, backup)); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, stream(vm.exec(context.WithoutCancel(ctx), "mv", "-T", "--", backup, cli)))
	}()
	if err = expect(command(ctx, "devvm", "ssh-config"), config); err != nil {
		return err
	}
	return expect(vm.exec(ctx, "find", "/usr/local/lib", "-maxdepth", "1", "-name", "devvm-helper-*", "-print", "-quit"), "")
}

func (vm guest) ssh(ctx context.Context, path, tmp string) error {
	args := []string{"-F", path, "-o", "BatchMode=yes"}
	if err := stream(command(ctx, "ssh", append(args, string(vm), `test "$(id -un)" = dev && test -z "${SSH_AUTH_SOCK:-}" && cd ~/workspace`)...)); err != nil {
		return err
	}
	if err := expect(vm.exec(ctx, "ss", "-H", "-ltn", "sport = :22"), ""); err != nil {
		return err
	}
	key := filepath.Join(tmp, "unrelated")
	if err := stream(command(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key)); err != nil {
		return err
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		return err
	}
	pin := filepath.Join(tmp, "wrong-pin")
	if err = os.WriteFile(pin, []byte(string(vm)+" "+string(pub)), 0600); err != nil {
		return err
	}
	if err = refused("Host key verification failed", command(ctx, "ssh", append(args, "-o", "UserKnownHostsFile="+pin, "-T", "-n", string(vm))...)); err != nil {
		return err
	}
	if err = refused("remote port forwarding failed", command(ctx, "ssh", append(args, "-o", "ExitOnForwardFailure=yes", "-R", "0:127.0.0.1:22", "-T", "-n", string(vm))...)); err != nil {
		return err
	}
	cfg, err := output(vm.exec(ctx, "/usr/sbin/sshd", "-T", "-f", "/etc/ssh/devvm_sshd_config", "-C", "user=dev"))
	if err != nil {
		return err
	}
	if !strings.Contains("\n"+cfg+"\n", "\nallowstreamlocalforwarding no\n") {
		return errors.New("socket forwarding not disabled")
	}
	return nil
}

func (vm guest) copyFiles(ctx context.Context, tmp string) (err error) {
	dir, err := output(vm.exec(ctx, "su", "-s", "/bin/sh", "dev", "-c", "mktemp -d /tmp/devvm-editor.XXXXXXXX"))
	if err != nil {
		return err
	}
	if !regexp.MustCompile(`^/tmp/devvm-editor\.[a-zA-Z0-9]{8}$`).MatchString(dir) {
		return fmt.Errorf("unsafe guest temp directory %q", dir)
	}
	defer func() { err = errors.Join(err, stream(vm.exec(context.WithoutCancel(ctx), "rm", "-rf", "--", dir))) }()
	const data = "one-off\x00payload\xff\n"
	in, out, remote := filepath.Join(tmp, "input"), filepath.Join(tmp, "output"), dir+"/has space"
	if err = os.WriteFile(in, []byte(data), 0600); err != nil {
		return err
	}
	if err = stream(command(ctx, "devvm", "cp", "push", in, remote)); err != nil {
		return err
	}
	if err = stream(command(ctx, "devvm", "cp", "pull", remote, out)); err != nil {
		return err
	}
	got, err := os.ReadFile(out)
	if err != nil {
		return err
	}
	info, err := os.Lstat(out)
	if err != nil {
		return err
	}
	if string(got) != data || info.Mode() != 0600 {
		return errors.New("copy changed payload or output mode")
	}
	if err = expect(vm.exec(ctx, "stat", "-c", "%a %U", remote), "600 dev"); err != nil {
		return err
	}
	if err = refused("pull destination must be a new host file", command(ctx, "devvm", "cp", "pull", remote, out)); err != nil {
		return err
	}
	if err = refused("guest destination must be a new file", command(ctx, "devvm", "cp", "push", in, remote)); err != nil {
		return err
	}
	link, dest := dir+"/symlink", filepath.Join(tmp, "not-created")
	if err = stream(vm.exec(ctx, "ln", "-s", "has space", link)); err != nil {
		return err
	}
	if err = refused("pull requires a regular guest file", command(ctx, "devvm", "cp", "pull", link, dest)); err != nil {
		return err
	}
	if _, statErr := os.Lstat(dest); !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("cannot confirm absence of %s: %v", dest, statErr)
	}
	fmt.Println("PASS: binary round trip, dev ownership, private modes, no overwrite or symlink import")
	return nil
}

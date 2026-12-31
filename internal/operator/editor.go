package operator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/kurtb/safeclaude/internal/incus"
)

var publicKey = regexp.MustCompile(`^ssh-ed25519 [A-Za-z0-9+/]{68}$`)

// Caps on guest output the host reads before validating it.
const (
	maxHostKeyOutput = 256
	maxIDOutput      = 32
)

func (c commands) ssh(ctx context.Context, verb string, args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: devvm %s [--name NAME]", verb)
	}
	if err := c.prepareSSH(ctx); err != nil {
		return err
	}
	options := fmt.Sprintf(sshOptions, c.name)
	if verb == "ssh-config" {
		_, err := fmt.Fprintf(c.stdout, "Host %s\n%s", c.name, options)
		return err
	}
	// Supply the same options directly, leaving stdin free for the session.
	argv := []string{"-F", "none"}
	for line := range strings.Lines(options) {
		argv = append(argv, "-o", strings.TrimSpace(line))
	}
	return c.command(ctx, "ssh", append(argv, c.name)...).Run()
}

// Release the state lock before starting an interactive session.
func (c commands) prepareSSH(ctx context.Context) (err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve SSH state directory: %w", err)
	}
	state := filepath.Join(home, ".ssh", "devvm", c.name)
	if err := os.MkdirAll(state, 0o700); err != nil {
		return fmt.Errorf("create SSH state directory: %w", err)
	}
	lock, err := os.OpenFile(filepath.Join(state, ".lock"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open SSH state lock: %w", err)
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	return c.configureSSH(ctx, state, lock)
}

func (c commands) configureSSH(ctx context.Context, state string, lock *os.File) error {
	var err error
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("lock SSH state: %w", err)
	}
	pub, err := c.identity(ctx, filepath.Join(state, "identity"))
	if err != nil {
		return err
	}
	var keyOutput bytes.Buffer
	if err := c.guestStage(ctx, &keyOutput, maxHostKeyOutput, "editor-setup", pub); err != nil {
		return fmt.Errorf("set up guest SSH: %w", err)
	}
	hostKey := strings.TrimRight(keyOutput.String(), "\n")
	if !publicKey.MatchString(hostKey) {
		return errors.New("invalid guest SSH host key")
	}
	check := c.command(ctx, "ssh-keygen", "-lf", "-")
	check.Stdin, check.Stdout = strings.NewReader(hostKey+"\n"), io.Discard
	if err := check.Run(); err != nil {
		return errors.New("invalid guest SSH host key")
	}
	return pinHostKey(filepath.Join(state, "known_hosts"), c.name, hostKey)
}

func (c commands) identity(ctx context.Context, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("inspect SSH identity: %w", err)
	}
	if info == nil || !info.Mode().IsRegular() {
		keygen := c.command(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "", "-f", path)
		keygen.Stdin = nil
		if err := keygen.Run(); err != nil {
			return "", fmt.Errorf("generate SSH identity: %w", err)
		}
		if err := os.Chmod(path+".pub", 0o600); err != nil {
			return "", fmt.Errorf("set SSH public key permissions: %w", err)
		}
	}
	data, err := os.ReadFile(path + ".pub")
	if err != nil {
		return "", fmt.Errorf("read SSH public key: %w", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 1 {
		return "", errors.New("invalid devvm public key")
	}
	fields := strings.SplitN(lines[0], " ", 3)
	pub := strings.Join(fields[:min(len(fields), 2)], " ")
	if !publicKey.MatchString(pub) {
		return "", errors.New("invalid devvm public key")
	}
	return pub, nil
}

func pinHostKey(path, name, key string) error {
	pin := name + " " + key
	previous, err := os.ReadFile(path)
	switch {
	case err == nil:
		if strings.TrimRight(string(previous), "\n") != pin {
			return fmt.Errorf("SSH host key changed for %s; if you verified the VM was replaced, remove %q and rerun", name, path)
		}
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("read guest SSH host key pin: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create guest SSH host key pin: %w", err)
	}
	return saveHostKeyPin(f, pin)
}

func saveHostKeyPin(f *os.File, pin string) error {
	_, writeErr := fmt.Fprintln(f, pin)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return fmt.Errorf("save guest SSH host key pin: %w", err)
	}
	return nil
}

const sshOptions = `    User dev
    ProxyCommand incus exec -T %[1]s -- /usr/sbin/sshd -i -f /etc/ssh/devvm_sshd_config
    IdentityFile ~/.ssh/devvm/%[1]s/identity
    IdentitiesOnly yes
    IdentityAgent none
    ForwardAgent no
    ForwardX11 no
    PreferredAuthentications publickey
    HostKeyAlias %[1]s
    UserKnownHostsFile ~/.ssh/devvm/%[1]s/known_hosts
    GlobalKnownHostsFile none
    StrictHostKeyChecking yes
    UpdateHostKeys no
`

var (
	decimal = regexp.MustCompile(`^[0-9]+$`)
	byteCap = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)
)

const copyUsage = "usage: devvm cp push HOST_FILE /GUEST_FILE | devvm cp pull /GUEST_FILE HOST_FILE | devvm cp archive /GUEST_DIR HOST.tar.gz"

func (c commands) copyFile(ctx context.Context, args []string) error {
	if len(args) != 3 {
		return errors.New(copyUsage)
	}
	direction, host, guest := args[0], args[1], args[2]
	switch direction {
	case "push":
	case "pull", "archive":
		host, guest = guest, host
	default:
		return errors.New(copyUsage)
	}
	// Absolute paths cannot be parsed as operators by either GNU test expression.
	if !strings.HasPrefix(guest, "/") || (direction != "archive" && strings.HasSuffix(guest, "/")) ||
		host == "" || host == "-" || strings.HasSuffix(host, "/") {
		return errors.New(copyUsage)
	}
	if direction == "push" {
		return c.push(ctx, host, guest)
	}
	return c.pull(ctx, host, guest, direction == "archive")
}

func (c commands) push(ctx context.Context, host, guest string) error {
	info, err := os.Lstat(host)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("push requires a regular host file, not a symlink")
	}
	if c.guest(ctx, "test", "!", "-e", guest, "-a", "!", "-L", guest).Run() != nil {
		return errors.New("cannot push: guest destination must be a new file in the running VM")
	}
	uid, err := c.guestValue(ctx, maxIDOutput, "id", "-u", "dev")
	if err != nil {
		return fmt.Errorf("read guest dev UID: %w", err)
	}
	gid, err := c.guestValue(ctx, maxIDOutput, "id", "-g", "dev")
	if err != nil {
		return fmt.Errorf("read guest dev GID: %w", err)
	}
	if !decimal.MatchString(uid) || !decimal.MatchString(gid) {
		return errors.New("invalid guest dev UID/GID")
	}
	if err := c.incus(ctx, "file", "push", "--mode", "0600", "--uid", uid, "--gid", gid, "--", host, c.name+guest).Run(); err != nil {
		return fmt.Errorf("push host file: %w", err)
	}
	return nil
}

func (c commands) pull(ctx context.Context, host, guest string, archive bool) (err error) {
	maxText := os.Getenv("DEVVM_CP_MAX")
	if maxText == "" {
		maxText = "1073741824"
	}
	maxBytes, err := strconv.ParseInt(maxText, 10, 64)
	if err != nil || !byteCap.MatchString(maxText) {
		return errors.New("DEVVM_CP_MAX must be a positive number of bytes")
	}
	if _, err := os.Lstat(host); err == nil {
		return errors.New("pull destination must be a new host file")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect pull destination: %w", err)
	}
	// The guest can change the path after this advisory check; receive caps the actual stream.
	source := []string{"cat", "--", guest}
	if archive {
		source = []string{"runuser", "-u", "dev", "--", "tar", "-czf", "-", "-C", guest, "--", "."}
	} else if c.guest(ctx, "test", "-f", guest, "-a", "!", "-L", guest).Run() != nil {
		return errors.New("pull requires a regular guest file, not a directory or symlink")
	}

	parent, _ := filepath.Split(host)
	if parent == "" {
		parent = "."
	}
	dir, err := os.MkdirTemp(parent, ".devvm-pull.")
	if err != nil {
		return fmt.Errorf("create private pull directory: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	// Preserve the parent's literal path through symlinks and '..'.
	staged := dir + "/file"
	if err := c.stagePull(ctx, staged, source, maxBytes); err != nil {
		return err
	}
	// Publish only a complete regular file, without replacing the destination.
	if err := os.Link(staged, host); err != nil {
		return fmt.Errorf("publish pulled file: %w", err)
	}
	return nil
}

func (c commands) stagePull(ctx context.Context, staged string, source []string, maxBytes int64) error {
	f, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create staged pull file: %w", err)
	}
	cmd := c.guest(ctx, source...)
	cmd.Stdin, cmd.Stdout = nil, nil
	copyErr := receive(cmd, f, maxBytes)
	if copyErr == nil {
		// Match the explicit chmod in the shell implementation even with a restrictive umask.
		copyErr = f.Chmod(0o600)
	}
	return errors.Join(copyErr, f.Close())
}

func receive(cmd *exec.Cmd, dst io.Writer, maxBytes int64) error {
	err := incus.CopyLimited(cmd, dst, maxBytes)
	switch {
	case errors.Is(err, incus.ErrOutputTooLarge):
		return fmt.Errorf("pull refused: guest file is larger than DEVVM_CP_MAX (%d bytes); no host file was written", maxBytes)
	case err != nil && cmd.Process == nil:
		return fmt.Errorf("pull failed; no host file was written: %w", err)
	case err != nil:
		// Keep the fixed pull error and status, rather than the Incus status.
		return errors.New("pull failed; no host file was written")
	default:
		return nil
	}
}

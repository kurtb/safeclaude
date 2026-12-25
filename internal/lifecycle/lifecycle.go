// Package lifecycle implements the Linux Incus lifecycle driver.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/kurtb/safeclaude/internal/guestout"
	"github.com/kurtb/safeclaude/internal/incus"
)

const (
	ubuntuImage = "images:ubuntu/24.04/cloud"
	baseAlias   = "safeclaude-base-ubuntu-24.04-v1"
	baseDisk    = "10GiB"
	legacyNet   = "devvmbr0"
)

// HostFiles locates the files install-host.sh manages and the driver trusts.
type HostFiles struct {
	Dir   string // runtime directory holding the base allowlist and egress command
	Etc   string // machine configuration holding the allowlist extras
	Owner uint32 // uid that must own the installed policy
}

// Installed is where install-host.sh puts those files, owned by root.
var Installed = HostFiles{Dir: "/usr/local/lib/devvm", Etc: "/etc/devvm", Owner: 0}

var (
	projectHash   = regexp.MustCompile(`^[0-9a-f]{8}$`)
	snapshotLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	repoDirName   = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	decimalID     = regexp.MustCompile(`^[0-9]{1,10}$`)
	bootState     = regexp.MustCompile(`^[a-z]{1,32}$`)
)

type driver struct {
	cli               incus.Client
	host              HostFiles
	size              sizing
	name, repo, vmDir string
	stdin             io.Reader
	stdout, stderr    io.Writer
}

// Run handles a driver invocation: VERB NAME REPO VMDIR [ARGS...].
// For an interactive shell on standard streams it replaces the process with Incus.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) < 4 || args[1] == "" || args[3] == "" {
		return errors.New("expected lifecycle verb, instance name, repository and runtime directory")
	}
	verb, name := args[0], args[1]
	var label string
	var size sizing
	switch verb {
	case "ensure", "up", "resize":
		if err := size.parse(args[4:]); err != nil {
			return err
		}
		if verb == "resize" && size == (sizing{}) {
			return errors.New("specify --cpus N, --memory SIZE or --disk SIZE")
		}
	case "snapshot", "restore":
		if len(args) != 5 || !snapshotLabel.MatchString(args[4]) {
			return errors.New("missing or invalid snapshot label")
		}
		label = args[4]
	default:
		if len(args) != 4 {
			return fmt.Errorf("unexpected argument for %s: %s", verb, args[4])
		}
	}
	cli, err := incus.Find()
	if err != nil {
		return err
	}
	d := driver{cli: cli, host: Installed, size: size, name: name, repo: args[2], vmDir: args[3],
		stdin: stdin, stdout: stdout, stderr: stderr}
	switch verb {
	case "ensure":
		return d.ensure(ctx)
	case "up":
		if err := d.ensure(ctx); err != nil {
			return err
		}
		return d.shell(ctx)
	case "shell":
		return d.shell(ctx)
	case "stop":
		return d.incus(ctx, "stop", name)
	case "resize":
		return d.resize(ctx)
	case "rm":
		return d.remove(ctx)
	case "snapshot":
		return d.incus(ctx, "snapshot", "create", name, label)
	case "restore":
		return d.restore(ctx, label)
	case "upgrade":
		return d.upgrade(ctx)
	case "rebuild-image":
		return d.rebuildImage(ctx)
	case "refresh":
		return d.refresh(ctx)
	default:
		return fmt.Errorf("unknown lifecycle verb: %s", verb)
	}
}

func (d driver) command(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, path string, args ...string) error {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		// Arguments may include multi-line DNS config or the guest clone URL.
		return fmt.Errorf("%s %s: %w", filepath.Base(path), args[0], err)
	}
	return nil
}

func (d driver) incus(ctx context.Context, args ...string) error {
	return d.cli.Run(ctx, nil, d.stdout, d.stderr, args...)
}

// guestRun runs a non-interactive guest command, filtering the output that
// guest root controls.
func (d driver) guestRun(ctx context.Context, args ...string) error {
	return d.cli.Run(ctx, nil, guestout.Stream(d.stdout), guestout.Stream(d.stderr), args...)
}

func (d driver) probe(ctx context.Context, args ...string) bool {
	return d.cli.OK(ctx, args...)
}

func (d driver) output(ctx context.Context, args ...string) (string, error) {
	return d.cli.Output(ctx, d.stderr, args...)
}

// guestOutput reads a short value from a guest command, which guest root can
// replace with one that writes without end.
func (d driver) guestOutput(ctx context.Context, args ...string) (string, error) {
	const maxGuestOutput = 64
	return d.cli.OutputLimit(ctx, guestout.New(d.stderr), maxGuestOutput, args...)
}

// guestID reads the decimal ID that `id FLAG dev` prints in the guest.
func (d driver) guestID(ctx context.Context, flag string) (string, error) {
	out, err := d.guestOutput(ctx, "exec", d.name, "--", "id", flag, "dev")
	if err != nil {
		return "", err
	}
	if !decimalID.MatchString(out) {
		return "", fmt.Errorf("guest id %s dev is not a decimal ID", flag)
	}
	return out, nil
}

func (d driver) running(ctx context.Context) (bool, error) {
	inst, err := d.cli.Instance(ctx, d.stderr, d.name)
	return inst.Running(), err
}

func (d driver) waitAgent(ctx context.Context) error {
	for range 150 {
		if d.probe(ctx, "exec", d.name, "--", "true") {
			return nil
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(2 * time.Second):
		}
	}
	return errors.New("guest agent not ready after 5 minutes; check incus list and retry devvm up on the same VM")
}

func (d driver) waitCloudInit(ctx context.Context) error {
	if err := d.guestRun(ctx, "exec", d.name, "-T", "--", "timeout", "120", "cloud-init", "status", "--wait"); err != nil {
		return fmt.Errorf("cloud-init did not finish cleanly for %s (inspect: incus exec %s -- cloud-init status --long): %w", d.name, d.name, err)
	}
	return nil
}

func (d driver) start(ctx context.Context, create bool) (string, error) {
	base, err := d.prepare(ctx, create)
	if err != nil {
		return "", err
	}
	running, err := d.running(ctx)
	if err != nil {
		return "", err
	}
	if !running {
		lock, err := d.sizingLock(syscall.LOCK_SH)
		if err != nil {
			return "", err
		}
		err = d.incus(ctx, "start", d.name)
		lock.Close()
		if err != nil {
			return "", err
		}
	}
	return base, d.waitAgent(ctx)
}

func (d driver) ensure(ctx context.Context) error {
	// Reject creation-only flags before preparing the project's networks.
	if d.size != (sizing{}) && d.probe(ctx, "info", d.name) {
		return fmt.Errorf("%s already exists; use devvm resize while stopped or devvm up without sizing flags", d.name)
	}
	base, err := d.start(ctx, true)
	if err != nil {
		return err
	}
	if base == baseAlias {
		if err := d.waitCloudInit(ctx); err != nil {
			return err
		}
	}
	if !d.hasDevUser(ctx) {
		fmt.Fprintf(d.stderr, "NOTE: %s is a bare VM (root shell). Exit and run devvm upgrade from this project on the host to install the base setup.\n", d.name)
	}
	return d.clone(ctx)
}

func (d driver) hasDevUser(ctx context.Context) bool {
	return d.probe(ctx, "exec", d.name, "--", "id", "-u", "dev")
}

// bareWorkspace preserves the old root clone layout on guests without dev.
// A missing workspace or unavailable GNU find must not prevent opening a shell.
func (d driver) bareWorkspace(ctx context.Context) string {
	const root = "/root/workspace"
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := d.cli.Command(ctx, "exec", d.name, "-T", "--", "find", "-H", root,
		"-mindepth", "1", "-maxdepth", "1", "!", "-name", ".*", "-xtype", "d", "-printf", `%f\0`)
	pipe, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return ""
	}
	// NAME_MAX (255) plus NUL; don't buffer an untrusted guest listing.
	const maxRecord = 256
	data, err := io.ReadAll(io.LimitReader(pipe, maxRecord+1))
	if err != nil || len(data) > maxRecord {
		cancel()
	}
	if waitErr := cmd.Wait(); waitErr != nil || err != nil || len(data) > maxRecord {
		return ""
	}
	name, ok := strings.CutSuffix(string(data), "\x00")
	if !ok || name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, "/\x00") || !utf8.ValidString(name) {
		return ""
	}
	return root + "/" + name
}

func (d driver) shell(ctx context.Context) error {
	args := []string{"exec", d.name}
	if d.hasDevUser(ctx) {
		args = append(args, "--", "su", "-", "dev")
	} else {
		if cwd := d.bareWorkspace(ctx); cwd != "" {
			args = append(args, "--cwd", cwd)
		}
		args = append(args, "--", "bash", "-l")
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if d.stdin == os.Stdin && d.stdout == os.Stdout && d.stderr == os.Stderr {
		return syscall.Exec(d.cli.Path(), append([]string{"incus"}, args...), os.Environ())
	}
	return d.cli.Run(ctx, d.stdin, d.stdout, d.stderr, args...)
}

func (d driver) remove(ctx context.Context) error {
	net, err := projectBridge(d.name)
	if err != nil {
		return err
	}
	if d.probe(ctx, "info", d.name) {
		if err := d.incus(ctx, "delete", "-f", d.name); err != nil {
			return err
		}
	}
	if !d.probe(ctx, "network", "show", net) {
		return context.Cause(ctx)
	}
	owner, err := d.output(ctx, "network", "get", net, "user.devvm.owner")
	if err != nil {
		return err
	}
	if owner != d.name {
		return fmt.Errorf("leaving bridge %s owned by another project", net)
	}
	return d.incus(ctx, "network", "delete", net)
}

func (d driver) restore(ctx context.Context, label string) error {
	if err := d.cli.Run(ctx, nil, io.Discard, d.stderr, "snapshot", "show", d.name, label); err != nil {
		return err
	}
	if _, err := d.prepare(ctx, false); err != nil {
		return err
	}
	if err := d.incus(ctx, "snapshot", "restore", d.name, label, "--diskonly"); err != nil {
		return err
	}
	running, err := d.running(ctx)
	if err != nil || !running {
		return err
	}
	if err := d.waitAgent(ctx); err != nil {
		return err
	}
	return d.waitRestoredBoot(ctx)
}

func (d driver) waitRestoredBoot(ctx context.Context) error {
	state, err := d.guestOutput(ctx, "exec", d.name, "-T", "--", "timeout", "120", "systemctl", "is-system-running", "--wait")
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if errors.Is(err, incus.ErrOutputTooLarge) {
		return fmt.Errorf("read guest boot state after restore: %w", err)
	}
	// systemctl returns a nonzero status for "degraded", which is still booted.
	var exit *exec.ExitError
	if (state == "running" && err == nil) ||
		(state == "degraded" && errors.As(err, &exit) && exit.ExitCode() == 1) {
		return nil
	}
	// The guest controls the state text, so print only a systemd state word.
	if !bootState.MatchString(state) {
		state = "unknown"
	}
	return fmt.Errorf("guest boot did not finish after restore (state: %s)", state)
}

func (d driver) clone(ctx context.Context) error {
	if d.repo == "" {
		fmt.Fprintln(d.stdout, "no git origin in $PWD; starting empty workspace")
		return nil
	}
	repo, ok := strings.CutPrefix(d.repo, "https://")
	if !ok {
		fmt.Fprintf(d.stderr, "origin '%s' is not https://; skipping clone (use the HTTPS URL).\n", d.repo)
		return nil
	}
	// Strip userinfo before using the origin in guest arguments or diagnostics.
	end := strings.IndexAny(repo, "/?#")
	if end < 0 {
		end = len(repo)
	}
	repo = "https://" + repo[strings.LastIndexByte(repo[:end], '@')+1:]
	base := filepath.Base(strings.TrimSuffix(repo, ".git"))
	if base == "." || base == ".." || !repoDirName.MatchString(base) {
		return fmt.Errorf("refusing odd repo dir name derived from origin: '%s'", base)
	}
	if !d.hasDevUser(ctx) {
		return context.Cause(ctx)
	}
	uid, err := d.guestID(ctx, "-u")
	if err != nil {
		return err
	}
	gid, err := d.guestID(ctx, "-g")
	if err != nil {
		return err
	}
	dir := "/home/dev/workspace/" + base
	if d.probe(ctx, "exec", d.name, "--", "test", "-d", dir+"/.git") {
		return nil
	}
	fmt.Fprintf(d.stdout, "Cloning into the guest (%s) ...\n", dir)
	args := []string{"exec", d.name, "--user", uid, "--group", gid, "--env", "HOME=/home/dev", "--cwd", "/home/dev"}
	err = d.guestRun(ctx, append(args, "--", "mkdir", "-p", "/home/dev/workspace")...)
	if err == nil {
		err = d.guestRun(ctx, append(args, "--env", "GIT_TERMINAL_PROMPT=0", "--", "git", "clone", "--", repo, dir)...)
	}
	if err != nil {
		fmt.Fprintf(d.stderr, "clone skipped (private repo?). In the VM: gh auth login --with-token && gh auth setup-git && git clone %s\n", repo)
	}
	return context.Cause(ctx)
}

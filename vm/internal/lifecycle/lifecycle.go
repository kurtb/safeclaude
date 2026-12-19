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
)

const (
	ubuntuImage = "images:ubuntu/24.04/cloud"
	baseAlias   = "safeclaude-base-ubuntu-24.04-v1"
	baseDisk    = "10GiB"
	legacyNet   = "devvmbr0"
	installed   = "/usr/local/lib/devvm"
	python      = "/usr/bin/python3"
)

var (
	projectHash   = regexp.MustCompile(`^[0-9a-f]{8}$`)
	snapshotLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	repoDirName   = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
)

type driver struct {
	ctx               context.Context
	incusPath         string
	name, repo, vmDir string
	stdin             io.Reader
	stdout, stderr    io.Writer
}

// Run handles a driver invocation: VERB NAME REPO VMDIR [LABEL].
// For an interactive shell on standard streams it replaces the process with Incus.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) < 4 || args[1] == "" || args[3] == "" {
		return errors.New("expected lifecycle verb, instance name, repository and runtime directory")
	}
	verb, name := args[0], args[1]
	var label string
	if verb == "snapshot" || verb == "restore" {
		if len(args) != 5 || !snapshotLabel.MatchString(args[4]) {
			return errors.New("missing or invalid snapshot label")
		}
		label = args[4]
	} else if len(args) != 4 {
		return fmt.Errorf("unexpected argument for %s: %s", verb, args[4])
	}
	path, err := exec.LookPath("incus")
	if errors.Is(err, exec.ErrNotFound) {
		return errors.New("incus not installed")
	}
	if err != nil {
		return err
	}
	d := driver{ctx: ctx, incusPath: path, name: name, repo: args[2], vmDir: args[3],
		stdin: stdin, stdout: stdout, stderr: stderr}
	switch verb {
	case "ensure":
		return d.ensure()
	case "up":
		if err := d.ensure(); err != nil {
			return err
		}
		return d.shell()
	case "shell":
		return d.shell()
	case "stop":
		return d.incus("stop", name)
	case "rm":
		return d.remove()
	case "snapshot":
		return d.command(nil, stdout, stderr, path, "snapshot", "create", name, label)
	case "restore":
		return d.restore(label)
	case "upgrade":
		return d.upgrade()
	case "rebuild-image":
		return d.rebuildImage()
	case "refresh":
		return d.refresh()
	default:
		return fmt.Errorf("unknown lifecycle verb: %s", verb)
	}
}

func (d driver) command(stdin io.Reader, stdout, stderr io.Writer, path string, args ...string) error {
	cmd := exec.CommandContext(d.ctx, path, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		if cause := context.Cause(d.ctx); cause != nil {
			return cause
		}
		// Arguments may include multi-line DNS config or the guest clone URL.
		return fmt.Errorf("%s %s: %w", filepath.Base(path), args[0], err)
	}
	return nil
}

func (d driver) incus(args ...string) error {
	return d.command(nil, d.stdout, d.stderr, d.incusPath, args...)
}

func (d driver) probe(args ...string) bool {
	return d.command(nil, io.Discard, io.Discard, d.incusPath, args...) == nil
}

func (d driver) output(args ...string) (string, error) {
	var out strings.Builder
	err := d.command(nil, &out, d.stderr, d.incusPath, args...)
	return strings.TrimRight(out.String(), "\n"), err
}

func (d driver) running() (bool, error) {
	info, err := d.output("info", d.name)
	if err != nil {
		return false, err
	}
	return strings.Contains(strings.ToLower(info), "status: running"), nil
}

func (d driver) waitAgent() error {
	for range 150 {
		if d.probe("exec", d.name, "--", "true") {
			return nil
		}
		select {
		case <-d.ctx.Done():
			return context.Cause(d.ctx)
		case <-time.After(2 * time.Second):
		}
	}
	return errors.New("guest agent not ready after 5 minutes. Check incus list and retry devvm up on the same VM")
}

func (d driver) waitCloudInit() error {
	if err := d.incus("exec", d.name, "-T", "--", "timeout", "120", "cloud-init", "status", "--wait"); err != nil {
		return fmt.Errorf("cloud-init did not finish cleanly for %s: %w. Inspect: incus exec %s -- cloud-init status --long", d.name, err, d.name)
	}
	return nil
}

func (d driver) start(create bool) (string, error) {
	base, err := d.prepare(create)
	if err != nil {
		return "", err
	}
	running, err := d.running()
	if err != nil {
		return "", err
	}
	if !running {
		if err := d.incus("start", d.name); err != nil {
			return "", err
		}
	}
	return base, d.waitAgent()
}

func (d driver) ensure() error {
	base, err := d.start(true)
	if err != nil {
		return err
	}
	if base == baseAlias {
		if err := d.waitCloudInit(); err != nil {
			return err
		}
	}
	if !d.hasDevUser() {
		fmt.Fprintf(d.stderr, "NOTE: %s is a bare VM (root shell). Exit and run devvm upgrade from this project on the host to install the base setup.\n", d.name)
	}
	return d.clone()
}

func (d driver) hasDevUser() bool {
	return d.probe("exec", d.name, "--", "id", "-u", "dev")
}

// bareWorkspace preserves the old root clone layout on guests without dev.
// A missing workspace or unavailable GNU find must not prevent opening a shell.
func (d driver) bareWorkspace() string {
	const root = "/root/workspace"
	ctx, cancel := context.WithTimeout(d.ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, d.incusPath, "exec", d.name, "-T", "--", "find", "-H", root,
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

func (d driver) shell() error {
	args := []string{"exec", d.name}
	if d.hasDevUser() {
		args = append(args, "--", "su", "-", "dev")
	} else {
		if cwd := d.bareWorkspace(); cwd != "" {
			args = append(args, "--cwd", cwd)
		}
		args = append(args, "--", "bash", "-l")
	}
	if err := context.Cause(d.ctx); err != nil {
		return err
	}
	if d.stdin == os.Stdin && d.stdout == os.Stdout && d.stderr == os.Stderr {
		return syscall.Exec(d.incusPath, append([]string{"incus"}, args...), os.Environ())
	}
	return d.command(d.stdin, d.stdout, d.stderr, d.incusPath, args...)
}

func (d driver) remove() error {
	net, err := projectBridge(d.name)
	if err != nil {
		return err
	}
	if d.probe("info", d.name) {
		if err := d.incus("delete", "-f", d.name); err != nil {
			return err
		}
	}
	if !d.probe("network", "show", net) {
		return context.Cause(d.ctx)
	}
	owner, err := d.output("network", "get", net, "user.devvm.owner")
	if err != nil {
		return err
	}
	if owner != d.name {
		return fmt.Errorf("leaving bridge %s owned by another project", net)
	}
	return d.incus("network", "delete", net)
}

func (d driver) restore(label string) error {
	if err := d.command(nil, io.Discard, d.stderr, d.incusPath, "snapshot", "show", d.name, label); err != nil {
		return err
	}
	if _, err := d.prepare(false); err != nil {
		return err
	}
	if err := d.incus("snapshot", "restore", d.name, label, "--diskonly"); err != nil {
		return err
	}
	running, err := d.running()
	if err != nil || !running {
		return err
	}
	if err := d.waitAgent(); err != nil {
		return err
	}
	return d.waitRestoredBoot()
}

func (d driver) waitRestoredBoot() error {
	state, err := d.output("exec", d.name, "-T", "--", "timeout", "120", "systemctl", "is-system-running", "--wait")
	if cause := context.Cause(d.ctx); cause != nil {
		return cause
	}
	// systemctl returns a nonzero status for "degraded", which is still booted.
	var exit *exec.ExitError
	if (state == "running" && err == nil) ||
		(state == "degraded" && errors.As(err, &exit) && exit.ExitCode() == 1) {
		return nil
	}
	if state == "" {
		state = "unknown"
	}
	return fmt.Errorf("guest boot did not finish after restore (state: %s)", state)
}

func (d driver) clone() error {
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
	if !d.hasDevUser() {
		return context.Cause(d.ctx)
	}
	uid, err := d.output("exec", d.name, "--", "id", "-u", "dev")
	if err != nil {
		return err
	}
	gid, err := d.output("exec", d.name, "--", "id", "-g", "dev")
	if err != nil {
		return err
	}
	dir := "/home/dev/workspace/" + base
	if d.probe("exec", d.name, "--", "test", "-d", dir+"/.git") {
		return nil
	}
	fmt.Fprintf(d.stdout, "Cloning into the guest (%s) ...\n", dir)
	args := []string{"exec", d.name, "--user", uid, "--group", gid, "--env", "HOME=/home/dev", "--cwd", "/home/dev"}
	err = d.incus(append(args, "--", "mkdir", "-p", "/home/dev/workspace")...)
	if err == nil {
		err = d.incus(append(args, "--env", "GIT_TERMINAL_PROMPT=0", "--", "git", "clone", "--", repo, dir)...)
	}
	if err != nil {
		fmt.Fprintf(d.stderr, "clone skipped (private repo?). In the VM: gh auth login --with-token && gh auth setup-git && git clone %s\n", repo)
	}
	return context.Cause(d.ctx)
}

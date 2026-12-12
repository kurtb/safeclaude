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
	switch verb {
	case "snapshot", "restore":
		if len(args) != 5 || !snapshotLabel.MatchString(args[4]) {
			return errors.New("missing or invalid snapshot label")
		}
		label = args[4]
	case "ensure", "up", "shell", "stop", "rm", "upgrade", "rebuild-image", "refresh":
		if len(args) != 4 {
			return fmt.Errorf("unexpected argument for %s: %s", verb, args[4])
		}
	default:
		return fmt.Errorf("unknown lifecycle verb: %s", verb)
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
	}
	panic("unhandled lifecycle verb")
}

func (d driver) command(stdin io.Reader, stdout, stderr io.Writer, path string, args ...string) error {
	cmd := exec.CommandContext(d.ctx, path, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		if d.ctx.Err() != nil {
			return d.ctx.Err()
		}
		// Arguments may include multi-line DNS config or the guest clone URL.
		return fmt.Errorf("%s %s: %w", filepath.Base(path), args[0], err)
	}
	return nil
}

func (d driver) incus(args ...string) error {
	return d.command(d.stdin, d.stdout, d.stderr, d.incusPath, args...)
}

func (d driver) probe(args ...string) bool {
	return d.command(d.stdin, io.Discard, io.Discard, d.incusPath, args...) == nil
}

func (d driver) output(args ...string) (string, error) {
	cmd := exec.CommandContext(d.ctx, d.incusPath, args...)
	cmd.Stdin, cmd.Stderr = d.stdin, d.stderr
	out, err := cmd.Output()
	if err != nil {
		if d.ctx.Err() != nil {
			return "", d.ctx.Err()
		}
		return "", fmt.Errorf("incus %s: %w", args[0], err)
	}
	return strings.TrimRight(string(out), "\n"), nil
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
			return d.ctx.Err()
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
	if !d.probe("exec", d.name, "--", "id", "-u", "dev") {
		fmt.Fprintf(d.stderr, "NOTE: %s is a bare VM (root shell). Exit and run devvm upgrade from this project on the host to install the base setup.\n", d.name)
	}
	return d.clone()
}

func (d driver) shell() error {
	args := []string{"exec", d.name, "--"}
	if d.probe("exec", d.name, "--", "id", "-u", "dev") {
		args = append(args, "su", "-", "dev")
	} else {
		args = append(args, "bash", "-lc", `d=(/root/workspace/*/); [ ${#d[@]} -eq 1 ] && [ -d "${d[0]}" ] && cd "${d[0]}"; exec bash -l`)
	}
	if err := d.ctx.Err(); err != nil {
		return err
	}
	if d.stdin == os.Stdin && d.stdout == os.Stdout && d.stderr == os.Stderr {
		return syscall.Exec(d.incusPath, append([]string{"incus"}, args...), os.Environ())
	}
	return d.incus(args...)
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
		return d.ctx.Err()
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
	if err := d.command(d.stdin, io.Discard, d.stderr, d.incusPath, "snapshot", "show", d.name, label); err != nil {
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
	return d.incus("exec", d.name, "--", "sh", "-c", `
state=$(timeout 120 systemctl is-system-running --wait)
case "$state" in running|degraded) exit 0 ;; esac
echo "guest boot did not finish after restore (state: ${state:-unknown})" >&2
exit 1
`)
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
	if !d.probe("exec", d.name, "--", "id", "-u", "dev") {
		return d.ctx.Err()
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
	if err := d.incus("exec", d.name, "--user", uid, "--group", gid, "--env", "HOME=/home/dev", "--cwd", "/home/dev", "--",
		"sh", "-c", `mkdir -p "$1" && GIT_TERMINAL_PROMPT=0 git clone -- "$2" "$3"`, "_", "/home/dev/workspace", repo, dir); err != nil {
		fmt.Fprintf(d.stderr, "clone skipped (private repo?). In the VM: gh auth login --with-token && gh auth setup-git && git clone %s\n", repo)
	}
	return d.ctx.Err()
}

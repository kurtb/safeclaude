// devvm is the host CLI for SafeClaude project VMs on Linux with Incus.
package main

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"

	"github.com/kurtb/safeclaude/internal/guest"
	"github.com/kurtb/safeclaude/internal/hostinstall"
	"github.com/kurtb/safeclaude/internal/hostnet"
	"github.com/kurtb/safeclaude/internal/incus"
	"github.com/kurtb/safeclaude/internal/inventory"
	"github.com/kurtb/safeclaude/internal/lifecycle"
	"github.com/kurtb/safeclaude/internal/operator"
	"github.com/kurtb/safeclaude/internal/release"
)

const help = `Usage: devvm [COMMAND] [--name PROJECT]
With no command, create or start the project's VM and enter a shell.

  up [SIZING]        Create or resume the VM and enter a shell
  resize SIZING      Change a stopped VM's CPU, RAM or disk size
  shell              Attach to a running VM without starting it or cloning
  stop               Stop the VM
  rm                 Delete the VM and all of its snapshots
  clean [--yes]      Preview all local project VM and bridge removals; --yes deletes them
  list               List devvm VMs and their states in the current Incus project
  stats              Show CPU and RAM allocations and host usage in the local Incus project
  snapshot LABEL     Save a disk snapshot
  restore LABEL      Replace the VM disk with a snapshot (reboots a running VM)
  upgrade            Start the existing VM and update its base setup
  install            Install this release on the host (requires root)
  rebuild-image      Build a private local base image for new VMs
  doctor             Check host enforcement, guest tools and allowlisted HTTPS
  ssh                Set up SSH and log in as dev over Incus
  ssh-config         Print an SSH config for the running guest
  cp push HOST_FILE /GUEST_FILE   Copy a single file into the guest
  cp pull /GUEST_FILE HOST_FILE   Copy a single file to a new host path
  cp archive /GUEST_DIR HOST.tar.gz  Save directory contents as a new gzip tar archive
  help               Show this help
  allow [HOST ...]   List base and local domains or add hosts machine-wide
  allow --rm HOST ...  Remove extras
  allow --refresh    Reapply host egress rules

By default the current directory identifies the VM. Use the same --name on later
commands to select a named VM. SIZING accepts --cpus N, --memory SIZE and
--disk SIZE (grow only), for example: devvm resize --cpus 6 --memory 12GiB
On up, sizing flags are for creation only and override DEVVM_CPUS (default 4),
DEVVM_MEMORY (8GiB) and DEVVM_DISK (40GiB).
cp pull and cp archive refuse transfers over DEVVM_CP_MAX bytes (default 1073741824).
With the installed CLI, set DEVVM_CHECKOUT to a safeclaude checkout for
doctor to compare its base allowlist against the installed one.
`

var (
	labelPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	slugPattern  = regexp.MustCompile(`[^a-z0-9]+`)
	urlScheme    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
)

type invocation struct {
	verb    string
	project string
	args    []string
}

func parse(args []string) (invocation, error) {
	if len(args) > 0 && args[0] == "allow" {
		return invocation{verb: "allow", args: args[1:]}, nil
	}
	var inv invocation
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] != "--name" {
			positional = append(positional, args[i])
			continue
		}
		if i+1 == len(args) || args[i+1] == "" || inv.project != "" {
			return inv, errors.New("devvm: expected one --name PROJECT")
		}
		i++
		inv.project = args[i]
	}
	inv.verb = "up"
	if len(positional) > 0 {
		if positional[0] != "" {
			inv.verb = positional[0]
		}
		inv.args = positional[1:]
	}
	switch inv.verb {
	case "rebuild-image", "stats":
		if inv.project != "" || len(inv.args) != 0 {
			return inv, fmt.Errorf("usage: devvm %s", inv.verb)
		}
	case "clean":
		if inv.project != "" || len(inv.args) > 1 || len(inv.args) == 1 && inv.args[0] != "--yes" {
			return inv, errors.New("usage: devvm clean [--yes]")
		}
	case "snapshot", "restore":
		if len(inv.args) != 1 || !labelPattern.MatchString(inv.args[0]) {
			return inv, fmt.Errorf("usage: devvm %s LABEL [--name PROJECT] (letters, digits, dots, underscores, hyphens)", inv.verb)
		}
	case "cp":
		// The driver checks the copy direction and paths.
	case "up", "resize":
		// The lifecycle driver validates sizing before contacting Incus.
		if len(inv.args) > 0 && !strings.HasPrefix(inv.args[0], "--") {
			return inv, fmt.Errorf("devvm %s: unexpected argument: %s", inv.verb, inv.args[0])
		}
	case "shell", "stop", "rm", "list", "upgrade", "doctor", "ssh", "ssh-config", "help", "--help", "-h":
		if len(inv.args) != 0 {
			return inv, fmt.Errorf("devvm %s: unexpected argument: %s", inv.verb, inv.args[0])
		}
	default:
		return inv, fmt.Errorf("devvm: unknown command: %s (see devvm help)", inv.verb)
	}
	return inv, nil
}

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

func projectName(dir, override string) string {
	slug, identity := strings.TrimRight(filepath.Base(dir), "\n"), dir
	if override != "" {
		slug, identity = override, "name:"+override
	}
	slug = strings.Trim(slugPattern.ReplaceAllString(asciiLower(slug), "-"), "-")
	if slug == "" || slug[0] < 'a' || slug[0] > 'z' {
		slug = "vm-" + slug
	}
	if len(slug) > 48 {
		slug = slug[:48]
	}
	digest := sha1.Sum([]byte(identity)) // Keep existing VM identifiers.
	return fmt.Sprintf("devvm-%s-%x", strings.TrimSuffix(slug, "-"), digest[:4])
}

func scrubOrigin(origin string) (string, bool) {
	scheme := urlScheme.FindString(origin)
	if scheme == "" {
		return origin, false
	}
	rest := origin[len(scheme):]
	end := strings.IndexAny(rest, "/?#")
	if end == -1 {
		end = len(rest)
	}
	at := strings.LastIndexByte(rest[:end], '@')
	if at == -1 {
		return origin, false
	}
	switch asciiLower(scheme) {
	case "http://", "https://":
	default:
		if !strings.Contains(rest[:at], ":") {
			return origin, false
		}
	}
	return scheme + rest[at+1:], true
}

func driverName(goos, versionPath string) (string, error) {
	switch goos {
	case "linux":
		version, _ := os.ReadFile(versionPath) // An unavailable procfs does not identify WSL.
		if v := asciiLower(string(version)); strings.Contains(v, "microsoft") || strings.Contains(v, "wsl") {
			return "windows-wsl2", nil
		}
		return "linux-incus", nil
	case "darwin":
		return "darwin-lima", nil
	default:
		return "", fmt.Errorf("unsupported OS: %s", goos)
	}
}

func refuseDriver(driver string) int {
	fmt.Fprintf(os.Stderr, "devvm: no %s driver; devvm needs a Linux host with Incus (see vm/README.md).\n", driver)
	return 2
}

// sudo returns a privileged command attached to the caller's terminal.
func sudo(args ...string) *exec.Cmd {
	cmd := exec.Command("sudo", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd
}

func commandStatus(err error, name string) int {
	return commandStatusTo(os.Stderr, err, name)
}

func commandStatusTo(stderr io.Writer, err error, name string) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exit.ExitCode()
	}
	fmt.Fprintf(stderr, "%s: %v\n", name, err)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, exec.ErrNotFound) {
		return 127
	}
	return 126
}

func listInstances(lookPath func(string) (string, error), replace func(string, []string) error, stderr io.Writer) int {
	path, err := lookPath("incus")
	switch {
	case err == nil:
		args := []string{"incus", "list", "devvm-", "type=virtual-machine", "-c", "ns", "--format", "compact"}
		return commandStatusTo(stderr, replace(path, args), "devvm list")
	case errors.Is(err, exec.ErrNotFound):
		fmt.Fprintln(stderr, "incus not installed")
		return 1
	case errors.Is(err, exec.ErrDot):
		fmt.Fprintf(stderr, "devvm list: %v; use an absolute Incus directory in PATH\n", err)
		return 126
	default:
		return commandStatusTo(stderr, err, "devvm list")
	}
}

func driverStatus(verb string, err error) int {
	if err == nil {
		return 0
	}
	if errors.Is(err, operator.ErrChecksFailed) || errors.Is(err, lifecycle.ErrDNSMasq) {
		return 1
	}
	// A bare child exit already printed its own diagnostics; a wrapped one has context to add.
	var child *exec.ExitError
	if !errors.As(err, &child) || err != error(child) {
		fmt.Fprintf(os.Stderr, "devvm %s: %v\n", verb, err)
	}
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) && coded.ExitCode() > 0 {
		return coded.ExitCode()
	}
	if child != nil {
		return commandStatus(child, "incus")
	}
	if errors.Is(err, exec.ErrDot) {
		return 126
	}
	return 1
}

// ignoreBrokenPipe makes a write to a closed stdout or stderr fail with EPIPE
// instead of killing devvm, so filtered guest output cannot skip cleanup.
// Child processes keep the default SIGPIPE action.
func ignoreBrokenPipe() {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
}

func runNative(dir, verb, name, repo string, args []string) int {
	ctx := context.Background()
	switch verb {
	case "clean", "stats":
		cli, err := incus.Find()
		if errors.Is(err, incus.ErrNotInstalled) {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err != nil {
			return commandStatus(err, "devvm "+verb)
		}
		if verb == "clean" {
			err = inventory.Clean(ctx, cli, len(args) == 1 && args[0] == "--yes", os.Stdout, os.Stderr)
		} else {
			err = inventory.Stats(ctx, cli, os.Stdout, os.Stderr)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "devvm %s: %v\n", verb, err)
			return 1
		}
		return 0
	}
	ignoreBrokenPipe()
	driverArgs := append([]string{verb, name, repo, dir}, args...)
	switch verb {
	case "cp":
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
		defer stop()
		err := operator.Run(ctx, driverArgs, os.Stdin, os.Stdout, os.Stderr)
		if ctx.Err() != nil {
			return 128 + int(syscall.SIGINT)
		}
		return driverStatus(verb, err)
	case "doctor", "ssh", "ssh-config":
		return driverStatus(verb, operator.Run(ctx, driverArgs, os.Stdin, os.Stdout, os.Stderr))
	default:
		return driverStatus(verb, runLifecycle(ctx, driverArgs, os.Stdin, os.Stdout, os.Stderr))
	}
}

func run(dir string, args []string, goos, versionPath string) int {
	if len(args) > 0 && args[0] == "install" {
		return release.Install(args[1:])
	}
	if len(args) > 0 && args[0] == "__install-host" {
		return hostinstall.Run(dir, args[1:], os.Stdout, os.Stderr)
	}
	inv, err := parse(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	switch inv.verb {
	case "help", "--help", "-h":
		fmt.Print(help)
		return 0
	}
	driver, err := driverName(goos, versionPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if inv.verb == "allow" {
		return allow(inv.args, func() int {
			if driver != "linux-incus" {
				return refuseDriver(driver)
			}
			return runNative(dir, "refresh", "_", "", nil)
		})
	}
	if driver != "linux-incus" {
		return refuseDriver(driver)
	}
	if inv.verb == "list" {
		// Incus inherits the terminal, signals and exit status via exec.
		return listInstances(exec.LookPath, func(path string, argv []string) error {
			return replaceProcess(path, argv, os.Environ())
		}, os.Stderr)
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "devvm: determine working directory: %v\n", err)
		return 1
	}
	name := projectName(cwd, inv.project)
	if inv.verb == "up" {
		git := exec.Command("git", "-C", cwd, "remote", "get-url", "origin")
		if errors.Is(git.Err, exec.ErrDot) {
			fmt.Fprintf(os.Stderr, "devvm up: %v; use an absolute Git directory in PATH\n", git.Err)
			return 126
		}
		output, err := git.Output()
		origin := ""
		if err == nil {
			var scrubbed bool
			origin, scrubbed = scrubOrigin(strings.TrimRight(string(output), "\n"))
			if scrubbed {
				fmt.Fprintln(os.Stderr, "devvm: removed credentials from the origin URL before using it. Keep Git tokens in a credential helper, not in the remote URL.")
			}
		}
		if status := runNative(dir, "ensure", name, origin, inv.args); status != 0 {
			return status
		}
		return runNative(dir, "shell", name, "", nil)
	}
	return runNative(dir, inv.verb, name, "", inv.args)
}

// Tests replace the process boundaries that can exec Incus or exit the CLI.
var (
	replaceProcess = syscall.Exec
	runLifecycle   = lifecycle.Run
	exitProcess    = os.Exit
)

func entry(executable string, err error) int {
	if err != nil {
		fmt.Fprintf(os.Stderr, "devvm: locate runtime directory: %v\n", err)
		return 1
	}
	return dispatch(executable, os.Args[1:])
}

// Compatibility copies select the command by executable path. Each privileged
// entry point validates its own caller and uses fixed installed paths.
func dispatch(executable string, args []string) int {
	switch filepath.Base(executable) {
	case "devvm-guest":
		return guest.Run(append([]string{os.Args[0]}, args...))
	case "devvm-release", "devvm-release-linux-amd64", "devvm-release-linux-arm64", "verifier":
		// The privileged bootstrap re-checks a copy staged as "verifier".
		return release.Run(args)
	case "devvm-host-network":
		return hostnet.Run(args)
	case "host-egress.sh":
		return hostnet.Run(append([]string{"apply"}, args...))
	case "host-firewall.sh":
		return hostnet.Run(append([]string{"firewall"}, args...))
	}
	return run(filepath.Dir(executable), args, runtime.GOOS, "/proc/version")
}

func main() {
	exitProcess(entry(os.Executable()))
}

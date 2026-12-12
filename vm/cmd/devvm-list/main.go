package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

func main() {
	err := listInstances()
	switch {
	case err == nil:
		return
	case errors.Is(err, exec.ErrNotFound):
		fmt.Fprintln(os.Stderr, "incus not installed")
		os.Exit(1)
	case errors.Is(err, exec.ErrDot):
		fmt.Fprintf(os.Stderr, "devvm list: %v; use an absolute Incus directory in PATH\n", err)
		os.Exit(126)
	default:
		fmt.Fprintf(os.Stderr, "devvm list: %v\n", err)
		// Match shell statuses when Incus or its interpreter disappears or cannot run.
		if errors.Is(err, os.ErrNotExist) {
			os.Exit(127)
		}
		os.Exit(126)
	}
}

func listInstances() error {
	path, err := exec.LookPath("incus")
	if err != nil {
		return err
	}
	// Replace the process so Incus controls the terminal and exit status.
	// Keep the arguments in sync with the Bash fallback and ci/test-devvm-list.sh.
	return syscall.Exec(path, []string{"incus", "list", "devvm-", "type=virtual-machine", "-c", "ns", "--format", "compact"}, os.Environ())
}

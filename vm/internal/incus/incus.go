// Package incus runs the Incus CLI and decodes the instance JSON devvm relies on.
package incus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// ErrNotInstalled means no incus executable is on PATH.
var ErrNotInstalled = errors.New("incus not installed")

// Client runs one Incus CLI. The zero value runs the incus found on PATH when
// each command is built, and reports a failed lookup when the command runs.
type Client struct {
	path string
}

// Find locates incus on PATH.
func Find() (Client, error) {
	path, err := exec.LookPath("incus")
	if errors.Is(err, exec.ErrNotFound) {
		return Client{}, ErrNotInstalled
	}
	if err != nil {
		return Client{}, err
	}
	return Client{path}, nil
}

// New returns a client for the CLI at path.
func New(path string) Client {
	return Client{path}
}

// Path returns the CLI path, for callers that replace the process with Incus.
func (c Client) Path() string {
	if c.path == "" {
		return "incus"
	}
	return c.path
}

// Command returns an unstarted incus command with no streams attached.
func (c Client) Command(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, c.Path(), args...)
}

// Run runs incus with the given streams. A canceled context reports its cause
// rather than the killed child. Any other failure names only the subcommand,
// because arguments may hold multi-line DNS config or a clone URL.
func (c Client) Run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	cmd := c.Command(ctx, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return fmt.Errorf("incus %s: %w", args[0], err)
	}
	return nil
}

// Output runs incus and returns its standard output without trailing newlines.
func (c Client) Output(ctx context.Context, stderr io.Writer, args ...string) (string, error) {
	var out strings.Builder
	err := c.Run(ctx, nil, &out, stderr, args...)
	return strings.TrimRight(out.String(), "\n"), err
}

// ErrOutputTooLarge means a command wrote more standard output than its reader allows.
var ErrOutputTooLarge = errors.New("output too large")

// OutputLimit is Output for a value an untrusted guest controls. It stops incus
// once standard output exceeds limit bytes and returns ErrOutputTooLarge.
// Any other failure still returns what incus wrote.
func (c Client) OutputLimit(ctx context.Context, stderr io.Writer, limit int64, args ...string) (string, error) {
	cmd := c.Command(ctx, args...)
	cmd.Stderr = stderr
	var out strings.Builder
	err := CopyLimited(cmd, &out, limit)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return "", cause
		}
		err = fmt.Errorf("incus %s: %w", args[0], err)
	}
	if errors.Is(err, ErrOutputTooLarge) {
		return "", err
	}
	return strings.TrimRight(out.String(), "\n"), err
}

// CopyLimited runs cmd and copies at most limit bytes of its standard output
// to dst. Rather than read more, it kills cmd and returns ErrOutputTooLarge, so
// a guest that writes without end cannot exhaust host memory. cmd.Stdout must
// be unset.
func CopyLimited(cmd *exec.Cmd, dst io.Writer, limit int64) error {
	stream, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	// Bound Wait if a guest child keeps a copied stderr pipe open after a kill.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	overflow, copyErr := copyAtMost(dst, stream, limit)
	if copyErr == nil && !overflow {
		return cmd.Wait()
	}
	killErr := Kill(cmd.Process)
	// Reap the killed process; its status adds nothing to the copy failure.
	_ = cmd.Wait()
	if overflow {
		return errors.Join(fmt.Errorf("%w (over %d bytes)", ErrOutputTooLarge, limit), killErr)
	}
	return errors.Join(copyErr, killErr)
}

// Kill stops a started process, treating one that already exited as stopped.
// copyAtMost copies up to limit bytes from src and reports whether src had
// more. A failed read of the extra byte is an error, not a complete stream.
func copyAtMost(dst io.Writer, src io.Reader, limit int64) (overflow bool, err error) {
	if _, err := io.Copy(dst, io.LimitReader(src, limit)); err != nil {
		return false, err
	}
	var extra [1]byte
	switch _, err := io.ReadFull(src, extra[:]); {
	case err == nil:
		return true, nil
	case errors.Is(err, io.EOF):
		return false, nil
	default:
		return false, err
	}
}

// Kill kills process, ignoring one that has already exited.
func Kill(process *os.Process) error {
	err := process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

// OK reports whether incus exits successfully, discarding its output.
func (c Client) OK(ctx context.Context, args ...string) bool {
	return c.Run(ctx, nil, io.Discard, io.Discard, args...) == nil
}

// ErrNoInstance means Incus has no instance with exactly the requested name.
var ErrNoInstance = errors.New("no such Incus instance")

// Device is the part of an effective instance device that devvm checks.
type Device struct {
	Type, Network, Path, Pool, Source string
}

// Instance is the part of `incus list --format json` that devvm relies on.
type Instance struct {
	Name, Status string
	// Config holds only the instance's own keys.
	Config map[string]string
	// ExpandedConfig stays raw so a malformed value fails Isolated, not decoding.
	ExpandedConfig json.RawMessage   `json:"expanded_config"`
	Devices        map[string]Device `json:"expanded_devices"`
}

// Instance reads the named instance in the current project.
func (c Client) Instance(ctx context.Context, stderr io.Writer, name string) (Instance, error) {
	// The positional argument is a filter that also matches longer names.
	out, err := c.Output(ctx, stderr, "list", name, "--format", "json")
	if err != nil {
		return Instance{}, err
	}
	return findInstance([]byte(out), name)
}

func findInstance(data []byte, name string) (Instance, error) {
	var instances []Instance
	if err := json.Unmarshal(data, &instances); err != nil {
		return Instance{}, fmt.Errorf("read Incus instances: %w", err)
	}
	for _, inst := range instances {
		if inst.Name == name {
			return inst, nil
		}
	}
	return Instance{}, fmt.Errorf("%w: %s", ErrNoInstance, name)
}

// Running reports whether the instance was running when it was read.
// The API status, unlike `incus info` output, is not translated by the CLI.
func (i Instance) Running() bool {
	return strings.EqualFold(i.Status, "Running")
}

// An IsolationError says why an instance could reach more than its project bridge.
// Its text is a complete operator diagnostic.
type IsolationError struct {
	problem, instance string
}

func (e *IsolationError) Error() string {
	return fmt.Sprintf("%s; inspect: incus config show %s --expanded", e.problem, e.instance)
}

// Isolated checks that the instance's effective devices are one managed root
// disk and a NIC on network, and that no raw.* key, its own or inherited from a
// profile, can add anything devvm cannot inspect. A failure is an *IsolationError.
func (i Instance) Isolated(network string) error {
	var count int
	var rootDisk bool
	for _, dev := range i.Devices {
		if dev.Type != "none" {
			count++
		}
		if dev.Type == "disk" && dev.Path == "/" && dev.Pool != "" && dev.Source == "" {
			rootDisk = true
		}
	}
	nic := i.Devices["eth0"]
	if nic.Type != "nic" || nic.Network != network || count != 2 || !rootDisk {
		return &IsolationError{"expected one managed root disk and only the project NIC on " + network, i.Name}
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(i.ExpandedConfig, &config); err != nil || config == nil {
		return &IsolationError{"could not read the effective config of " + i.Name, i.Name}
	}
	var raw []string
	for key := range config {
		if strings.HasPrefix(key, "raw.") {
			raw = append(raw, key)
		}
	}
	if len(raw) > 0 {
		slices.Sort(raw)
		return &IsolationError{fmt.Sprintf("%s has raw Incus config devvm cannot check: %s; remove it from the instance or its profiles",
			i.Name, strings.Join(raw, ", ")), i.Name}
	}
	return nil
}

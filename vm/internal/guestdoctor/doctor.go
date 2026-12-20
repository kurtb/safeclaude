// Package guestdoctor checks, from inside a guest, that the base tools are
// installed and that only allowlisted names resolve and answer over HTTPS.
package guestdoctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/kurtb/safeclaude/vm/internal/devlogin"
)

// ErrChecksFailed means Run already printed the failed checks.
var ErrChecksFailed = errors.New("guest doctor checks failed")

var hostname = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// IsHostname recognizes an exact hostname accepted by the allowlist parser.
func IsHostname(name string) bool {
	return len(name) <= 253 && hostname.MatchString(name)
}

// Run checks the base guest tools and tests DNS and HTTPS in the guest.
func Run(ctx context.Context, domains []string, stdout, stderr io.Writer) error {
	return run(ctx, domains, stdout, stderr, os.Executable)
}

func run(ctx context.Context, domains []string, stdout, stderr io.Writer, executable func() (string, error)) error {
	if len(domains) == 0 {
		return errors.New("guest doctor requires at least one allowlisted domain")
	}
	for _, domain := range domains {
		if !IsHostname(domain) {
			return fmt.Errorf("guest doctor requires an exact hostname, got %q", domain)
		}
	}
	failed := false
	self, err := executable()
	if err != nil {
		return fmt.Errorf("locate guest doctor: %w", err)
	}
	if !checkLoginTools(ctx, stderr, self) {
		fmt.Fprintln(stderr, "FAIL  base guest setup for dev (run devvm upgrade)")
		failed = true
	} else {
		fmt.Fprintln(stdout, "OK    base guest tools for dev")
	}
	for _, tool := range []string{"getent", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			fmt.Fprintf(stderr, "FAIL  guest check needs %s\n", tool)
			return ErrChecksFailed
		}
	}
	denied := deniedName(domains)
	switch {
	case denied == "":
		fmt.Fprintln(stderr, "FAIL  every denied-test domain is explicitly allowed; cannot verify denial")
		failed = true
	case resolves(ctx, stderr, denied) || head(ctx, stderr, denied, "8") == nil:
		fmt.Fprintf(stderr, "FAIL  denied name resolved or returned a response: %s\n", denied)
		failed = true
	default:
		if err := ctx.Err(); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "OK    denied name blocked: %s\n", denied)
	}

	if probeAll(ctx, stderr, domains) {
		fmt.Fprintf(stdout, "OK    HTTPS response from all %d allowlisted domains\n", len(domains))
	} else {
		failed = true
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if failed {
		return ErrChecksFailed
	}
	return nil
}

var baseTools = []string{"git", "gh", "curl", "jq", "docker", "claude"}

// CheckTools runs inside dev's login, never against the parent process's PATH.
func CheckTools(stderr io.Writer) error {
	var result error
	for _, tool := range baseTools {
		if _, err := exec.LookPath(tool); err != nil {
			fmt.Fprintf(stderr, "FAIL  missing guest tool: %s\n", tool)
			result = ErrChecksFailed
		}
	}
	return result
}

func checkLoginTools(ctx context.Context, stderr io.Writer, self string) bool {
	if self == devlogin.GuestBin {
		cmd := exec.CommandContext(ctx, "su", devlogin.Args(self, "check-login-tools")...)
		cmd.Stderr = stderr
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				fmt.Fprintf(stderr, "check dev login tools: %v\n", err)
			}
			return false
		}
		return true
	}
	// On older guests the host stages doctor in a root-only directory.
	// Keep lookup inside dev's shell rather than exposing the staged binary.
	ok := true
	for _, tool := range baseTools {
		cmd := exec.CommandContext(ctx, "su", "-", "dev", "-s", "/bin/bash", "-c", `command -v "$1" >/dev/null`, "--", "devvm-doctor", tool)
		cmd.Stderr = stderr
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				fmt.Fprintln(stderr, err)
				return false
			}
			fmt.Fprintf(stderr, "FAIL  missing guest tool: %s\n", tool)
			ok = false
		}
	}
	return ok
}

func deniedName(domains []string) string {
	for _, candidate := range []string{"example.com", "example.org", "example.net", "iana.org"} {
		if !slices.Contains(domains, candidate) {
			return candidate
		}
	}
	return ""
}

func resolves(ctx context.Context, stderr io.Writer, domain string) bool {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "getent", "ahostsv4", domain)
	cmd.Stderr = stderr
	return cmd.Run() == nil
}

func head(ctx context.Context, stderr io.Writer, domain, timeout string) error {
	// Do not read curlrc, use proxies, follow redirects or send credentials.
	cmd := exec.CommandContext(ctx, "curl", "-q", "--ipv4", "--noproxy", "*", "-sI", "--max-time", timeout, "--output", "/dev/null", "https://"+domain+"/")
	cmd.Stderr = stderr
	return cmd.Run()
}

func probeAll(ctx context.Context, stderr io.Writer, domains []string) bool {
	jobs := make(chan int)
	type result struct {
		stderr bytes.Buffer
		pass   bool
	}
	results := make([]result, len(domains))
	var wg sync.WaitGroup
	for range min(8, len(domains)) {
		wg.Go(func() {
			for i := range jobs {
				results[i].pass = probe(ctx, &results[i].stderr, domains[i])
			}
		})
	}
	for i := range domains {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	pass := true
	for i := range results {
		_, err := results[i].stderr.WriteTo(stderr)
		pass = pass && results[i].pass && err == nil
	}
	return pass
}

func probe(ctx context.Context, stderr io.Writer, domain string) bool {
	if !resolves(ctx, stderr, domain) {
		fmt.Fprintf(stderr, "FAIL  DNS: %s (no IPv4 answer)\n", domain)
		return false
	}
	err := head(ctx, stderr, domain, "12")
	if err == nil {
		return true
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		fmt.Fprintf(stderr, "FAIL  HTTPS: %s (resolved, curl exit %d)\n", domain, exit.ExitCode())
	} else {
		fmt.Fprintf(stderr, "FAIL  HTTPS: %s (resolved, %v)\n", domain, err)
	}
	return false
}

package main

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGuestAliases(t *testing.T) {
	args := []string{"two words", "", "*", "--flag", "a\nb"}
	if got := guestArgs(append([]string{guestBin}, args...)); !slices.Equal(got, args) {
		t.Fatalf("canonical invocation changed arguments: %q", got)
	}
	for name, command := range map[string]string{
		"guest-setup.sh": "setup", "guest-tools.sh": "tools",
		"guest-cloud-tools.sh": "cloud-tools", "guest-personal.sh": "personal",
		"gh-auth-setup": "gh-auth-setup",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "with spaces", name)
			want := append([]string{command}, args...)
			if got := guestArgs(append([]string{path}, args...)); !slices.Equal(got, want) {
				t.Fatalf("native args = %q, want %q", got, want)
			}

			// Redirect the fixed guest path only in the test copy.
			stub := filepath.Join(dir, "devvm-guest")
			script := read(t, filepath.Join("../..", name))
			if strings.Count(script, guestBin) != 2 {
				t.Fatal("expected a check and an exec of the installed guest binary")
			}
			put(t, path, strings.ReplaceAll(script, guestBin, "'"+stub+"'"), 0755)
			out, err := exec.Command(path).CombinedOutput()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 ||
				string(out) != "Guest tooling is not installed. Run devvm upgrade from the project on the host.\n" {
				t.Fatalf("missing helper: %q, %v", out, err)
			}

			put(t, stub, `#!/bin/sh
printf '%s\0' "$@"
echo diagnostic >&2
exit 37
`, 0755)
			for _, prefix := range [][]string{{path}, {"sh", path}, {"bash", path}} {
				cmd := exec.Command(prefix[0], append(prefix[1:], args...)...)
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 37 ||
					string(out) != strings.Join(want, "\x00")+"\x00" || stderr.String() != "diagnostic\n" {
					t.Errorf("%q: stdout %q, stderr %q, error %v", prefix, out, stderr.String(), err)
				}
			}
		})
	}
}

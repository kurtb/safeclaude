package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestInterruptCleansStage(t *testing.T) {
	if os.Getenv("PACKAGE_VM_HELPER") == "1" {
		os.Args = []string{"package-vm", "."}
		main()
		return
	}
	tmp := t.TempDir()
	for name, script := range map[string]string{
		"git": `case "$1" in show) echo "abcd 123";; rev-parse) pwd;; esac`,
		"tar": `mkdir "$4/devvm"`,
		"go": `
set -e
test "$GOTMPDIR/devvm" = "$PWD"
mkdir "$GOTMPDIR/go-build"
sleep 30 &
kill -INT "$PPID"
wait
`,
	} {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte("#!/bin/sh\n"+script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInterruptCleansStage$")
	// A surviving compiler would keep the combined output pipe open.
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = append(os.Environ(), "PACKAGE_VM_HELPER=1", "TMPDIR="+tmp, "PATH="+tmp+":"+os.Getenv("PATH"))
	start := time.Now()
	output, err := cmd.CombinedOutput()
	if time.Since(start) >= cmd.WaitDelay {
		t.Fatalf("compiler did not exit promptly: %s", output)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 130 {
		t.Fatalf("want interrupt status 130, got %v: %s", err, output)
	}
	if paths, err := filepath.Glob(filepath.Join(tmp, "package-vm-*")); err != nil || len(paths) != 0 {
		t.Fatalf("staging cleanup: paths=%v err=%v", paths, err)
	}
}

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
	git := `#!/bin/sh
case "$1" in
 show) echo "abcd 123" ;;
 rev-parse) pwd ;;
 -C) kill -INT "$PPID"; exec sleep 30 ;;
 *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(tmp, "git"), []byte(git), 0755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInterruptCleansStage$")
	cmd.Env = append(os.Environ(), "PACKAGE_VM_HELPER=1", "TMPDIR="+tmp, "PATH="+tmp+":"+os.Getenv("PATH"))
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 130 {
		t.Fatalf("want interrupt status 130, got %v: %s", err, output)
	}
	if paths, err := filepath.Glob(filepath.Join(tmp, "package-vm-*")); err != nil || len(paths) != 0 {
		t.Fatalf("staging cleanup: paths=%v err=%v", paths, err)
	}
}

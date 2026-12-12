package main

import (
	"errors"
	"os"
	"os/exec"
	"testing"
)

func TestListRejectsMissingOrRelativeIncus(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("incus", []byte("#!/bin/sh\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		path string
		want error
	}{
		{"missing", dir + "/absent", exec.ErrNotFound},
		{"current directory", ".", exec.ErrDot},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PATH", tt.path)
			t.Setenv("GODEBUG", "execerrdot=1")
			if err := listInstances(); !errors.Is(err, tt.want) {
				t.Fatalf("listInstances() = %v, want %v", err, tt.want)
			}
		})
	}
}

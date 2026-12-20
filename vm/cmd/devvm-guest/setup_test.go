package main

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestWriteMode(t *testing.T) {
	// A restrictive umask must not narrow the requested mode.
	defer syscall.Umask(syscall.Umask(0077))
	for _, tc := range []struct {
		name     string
		existing os.FileMode
		mode     os.FileMode
	}{
		{name: "new file", mode: 0644},
		{name: "new read-only file", mode: 0440},
		{name: "existing private file widened", existing: 0600, mode: 0644},
		{name: "existing open file narrowed", existing: 0666, mode: 0440},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "file")
			if tc.existing != 0 {
				put(t, path, "previous contents, longer than the new ones", tc.existing)
				if err := os.Chmod(path, tc.existing); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeMode(path, []byte("data\n"), tc.mode); err != nil {
				t.Fatal(err)
			}
			if got := read(t, path); got != "data\n" {
				t.Errorf("contents = %q; want %q", got, "data\n")
			}
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != tc.mode {
				t.Errorf("mode = %v, %v; want %v", info.Mode().Perm(), err, tc.mode)
			}
		})
	}

	t.Run("missing directory", func(t *testing.T) {
		err := writeMode(filepath.Join(t.TempDir(), "absent/file"), []byte("data\n"), 0644)
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("writeMode = %v; want a not-exist error", err)
		}
	})
}

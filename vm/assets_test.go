package vm

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStageRefusesConflictingAsset(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "allowlist.conf"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := Stage(dir, "/proc/self/exe"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("stage conflicting asset: %v", err)
	}
}

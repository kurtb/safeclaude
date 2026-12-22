// Package vm supplies the host files embedded in each release binary.
package vm

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
)

//go:embed allowlist.conf proxy/*.cfg proxy/*.lst proxy/*.service proxy/*.conf
//go:embed devvm.sh guest-*.sh gh-auth-setup
var assets embed.FS

// Stage creates a self-contained installation source in a private directory.
// Read the running image, never a sibling executable in the download directory.
func Stage(dir, executable string) error {
	if err := os.CopyFS(dir, assets); err != nil {
		return fmt.Errorf("stage host assets: %w", err)
	}
	image, err := os.ReadFile(executable)
	if err != nil {
		return fmt.Errorf("read running executable: %w", err)
	}
	return os.WriteFile(filepath.Join(dir, "devvm"), image, 0o700)
}

package lifecycle

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

func openGuestBinary(vmDir string) (*os.File, error) {
	for _, path := range []string{
		filepath.Join(vmDir, "devvm-guest"),
		filepath.Join(vmDir, "bin", "linux-"+runtime.GOARCH, "devvm-guest"),
	} {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("check guest setup binary: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("guest setup binary is not a regular file: %s", path)
		}
		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open guest setup binary: %w", err)
		}
		return file, nil
	}
	return nil, errors.New("missing devvm-guest; install the matching SafeClaude release or build the guest binary from this checkout")
}

func (d driver) installGuestBase(payload *os.File) error {
	// Stage only the distribution executable, never the host environment or auth.
	return d.command(payload, d.stdout, d.stderr, d.incusPath, "exec", d.name, "-T", "--",
		"bash", "-ceu", `
stage=$(mktemp -d)
cleanup() { rm -rf -- "$stage"; }
trap cleanup EXIT
cat > "$stage/devvm-guest"
chmod 0700 "$stage/devvm-guest"
"$stage/devvm-guest" setup
`)
}

func (d driver) upgrade() error {
	if err := d.command(d.stdin, io.Discard, d.stderr, d.incusPath, "info", d.name); err != nil {
		return err
	}
	payload, err := openGuestBinary(d.vmDir)
	if err != nil {
		return err
	}
	defer payload.Close()
	if _, err := d.start(false); err != nil {
		return err
	}
	if err := d.installGuestBase(payload); err != nil {
		return err
	}
	// Setup skips tools already installed. Upgrade them in place, preserving the
	// guest's installed Docker package family and the unprivileged Claude user.
	return d.command(nil, d.stdout, d.stderr, d.incusPath, "exec", d.name, "-T", "--",
		"bash", "-ceu", `
packages=()
for pkg in docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin docker.io; do
  if [ "$(dpkg-query -W -f='${db:Status-Status}' "$pkg" 2>/dev/null)" = installed ]; then
    packages+=("$pkg")
  fi
done
if [ "${#packages[@]}" -gt 0 ]; then
  DEBIAN_FRONTEND=noninteractive apt-get install -y --only-upgrade "${packages[@]}"
fi
su - dev -s /bin/bash -c 'exec "$HOME/.local/bin/claude" update'
`)
}

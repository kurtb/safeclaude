package hostnet

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

// ValidHostLabels checks the labels only so the CLI can still remove legacy
// overlong names. Enforce the full DNS length limit when adding or applying.
func ValidHostLabels(name string) bool {
	return hostname.MatchString(name)
}

var hostname = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// DNSConfig validates both lists before returning any dnsmasq directives.
func DNSConfig(dir, etc string, owner uint32, upstream string) (string, error) {
	if addr, err := netip.ParseAddr(upstream); err != nil || !addr.Is4() {
		return "", errors.New("DEVVM_DNS_UPSTREAM must be an IPv4 address")
	}
	// A fresh host may have no local policy yet. Rendering DNS must not
	// create directories, even when the installed helper runs under sudo.
	h := host{rootUID: int(owner)}
	if err := h.trusted(dir); err != nil {
		return "", fmt.Errorf("missing or unsafe installed allowlist files; run install-host.sh: %w", err)
	}
	if err := h.trusted(etc); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("check installed allowlist extras: %w", err)
	}
	names, err := domains(dir, etc, owner, nil)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString("no-resolv")
	for _, name := range names {
		fmt.Fprintf(&out, "\nserver=/%s/%s", name, upstream)
	}
	return out.String(), nil
}

func domains(dir, etc string, owner uint32, warnings io.Writer) ([]string, error) {
	names := make(map[string]bool)
	if err := readList(filepath.Join(dir, "allowlist.conf"), owner, names, warnings); err != nil {
		return nil, fmt.Errorf("missing or unsafe installed allowlist files; run sudo ./vm/install-host.sh from a trusted checkout: %w", err)
	}
	if err := readList(filepath.Join(etc, "allowlist.local"), owner, names, warnings); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("check installed allowlist extras: %w", err)
	}
	if len(names) == 0 {
		return nil, errors.New("the allowlist is empty; refusing to apply")
	}
	return slices.Sorted(maps.Keys(names)), nil
}

func readList(path string, owner uint32, names map[string]bool, warnings io.Writer) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return fmt.Errorf("%s must be root-owned and not a symlink", path)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return parseList(f, owner, names, warnings)
}

func parseList(f *os.File, owner uint32, names map[string]bool, warnings io.Writer) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Sys().(*syscall.Stat_t).Uid != owner {
		return fmt.Errorf("%s must be root-owned and not group/world-writable", f.Name())
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	for i, line := range strings.Split(string(data), "\n") {
		name := strings.Trim(line, " \t\r\v\f")
		if name == "" || name[0] == '#' {
			continue
		}
		if stripped, legacy := strings.CutPrefix(name, "cidr:"); legacy {
			name = stripped
			if warnings != nil {
				fmt.Fprintln(warnings, "note: 'cidr:' prefixes in the allowlist are ignored")
				warnings = nil
			}
		}
		// Reject non-ASCII before folding so Unicode equivalents never become permitted names.
		if strings.ContainsFunc(name, func(r rune) bool { return r > 127 }) {
			return fmt.Errorf("%s:%d: not a plain host name in the allowlist", f.Name(), i+1)
		}
		name = strings.ToLower(name)
		if len(name) > 253 || !ValidHostLabels(name) {
			return fmt.Errorf("%s:%d: not a plain host name in the allowlist", f.Name(), i+1)
		}
		names[name] = true
	}
	return nil
}

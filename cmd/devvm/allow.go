package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/kurtb/safeclaude/internal/hostnet"
)

// localAllowlist holds the machine-wide extras; tests point it at a temporary file.
var localAllowlist = "/etc/devvm/allowlist.local"

func normalizeHost(input string) (host string, legacy, valid bool) {
	host = asciiLower(input)
	host = strings.TrimPrefix(host, "http://")
	host = strings.TrimPrefix(host, "https://")
	host, _, _ = strings.Cut(host, "/")
	host = strings.TrimSuffix(host, ".")
	host, legacy = strings.CutPrefix(host, "cidr:")
	return host, legacy, hostnet.ValidHostLabels(host)
}

// Match the policy reader's ASCII whitespace rules.
const asciiSpace = " \t\n\v\f\r"

// allowlistEntry returns the name a line contributes, including legacy entries.
func allowlistEntry(line string) string {
	return asciiLower(strings.TrimPrefix(strings.Trim(line, asciiSpace), "cidr:"))
}

func allowedIn(path, host string) bool {
	lines, err := os.ReadFile(path)
	if err != nil {
		// The Bash CLI treated unreadable lists as no match. The host
		// enforcement path still validates both lists before applying.
		return false
	}
	return containsHost(string(lines), host)
}

func containsHost(lines, host string) bool {
	for line := range strings.SplitSeq(lines, "\n") {
		if allowlistEntry(line) == host {
			return true
		}
	}
	return false
}

func printAllowlist(local, base string) int {
	installed, err := listDomains(base)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devvm allow: %v\n", err)
		return 2
	}
	extras, err := listDomains(local)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "devvm allow: %v\n", err)
		return 2
	}
	fmt.Printf("Base domains (%s):\n", base)
	printDomains(installed)
	fmt.Printf("\nLocal additions (%s):\n", local)
	printDomains(extras)
	return 0
}

func listDomains(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var domains []string
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.Trim(line, asciiSpace)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		host := allowlistEntry(line)
		if len(host) > 253 || !hostnet.ValidHostLabels(host) {
			return nil, fmt.Errorf("%s:%d: not a plain host name in the allowlist", path, i+1)
		}
		domains = append(domains, host)
	}
	return domains, nil
}

func printDomains(domains []string) {
	if len(domains) == 0 {
		fmt.Println("  (none)")
	}
	for _, host := range domains {
		fmt.Println("  " + host)
	}
}

func updateAllowlist(file, host string, remove bool) int {
	// Only a validated hostname may enter a privileged file operation.
	if !hostnet.ValidHostLabels(host) {
		fmt.Fprintln(os.Stderr, "devvm allow: refusing to write an invalid hostname")
		return 1
	}
	if remove {
		pattern := "/" + entryPattern(host) + "/d"
		return commandStatus(sudo("sed", "-i", "-E", "-e", pattern, file).Run(), "sudo")
	}
	if status := commandStatus(sudo("install", "-d", "-o", "root", "-g", "root", "-m", "0755", filepath.Dir(file)).Run(), "sudo"); status != 0 {
		return status
	}
	entry := host + "\n"
	if unterminated(file) {
		// Appending as is would join host to the last entry and allow neither.
		entry = "\n" + entry
	}
	cmd := sudo("tee", "-a", file)
	cmd.Stdin, cmd.Stdout = strings.NewReader(entry), io.Discard
	if status := commandStatus(cmd.Run(), "sudo"); status != 0 {
		return status
	}
	if status := commandStatus(sudo("chown", "root:root", file).Run(), "sudo"); status != 0 {
		return status
	}
	return commandStatus(sudo("chmod", "0644", file).Run(), "sudo")
}

// entryPattern returns a POSIX extended regular expression for every line that
// allowlistEntry reads as host, or a removed entry would stay allowed. It names
// each ASCII character itself: sed's [[:space:]] and case-insensitive matching
// follow the locale, which adds Unicode space and, in Turkish, unpairs I and i.
func entryPattern(host string) string {
	// A line holds no newline, and sed would read one as the end of the expression.
	space := "[" + strings.ReplaceAll(asciiSpace, "\n", "") + "]*"
	var name strings.Builder
	for _, c := range []byte(host) {
		switch {
		case 'a' <= c && c <= 'z':
			name.Write([]byte{'[', c, c - 'a' + 'A', ']'})
		case c == '.':
			name.WriteString(`\.`)
		default:
			name.WriteByte(c)
		}
	}
	return "^" + space + "(cidr:)?" + name.String() + space + "$"
}

// unterminated reports whether file may hold content that does not end in a
// newline. A list only root can read counts: the parser skips a blank line,
// but a joined entry would allow a name nobody asked for.
func unterminated(file string) bool {
	data, err := os.ReadFile(file)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	return len(data) > 0 && data[len(data)-1] != '\n'
}

func allow(args []string, refresh func() int) int {
	remove := false
	if len(args) > 0 {
		switch args[0] {
		case "--rm":
			remove, args = true, args[1:]
		case "--refresh":
			if len(args) != 1 {
				fmt.Fprintln(os.Stderr, "devvm allow --refresh takes no hosts (it changes nothing, only re-applies)")
				return 1
			}
			return refresh()
		case "-h", "--help":
			fmt.Println("usage: devvm allow [host ...] | --rm host ... | --refresh")
			return 0
		default:
			if strings.HasPrefix(args[0], "-") {
				fmt.Fprintf(os.Stderr, "devvm allow: unknown option: %s\n", args[0])
				return 1
			}
		}
	}
	installDir := os.Getenv("DEVVM_INSTALL_DIR")
	if installDir == "" {
		installDir = "/usr/local/lib/devvm"
	}
	base := installDir + "/allowlist.conf"
	if len(args) == 0 {
		if remove {
			fmt.Fprintln(os.Stderr, "devvm allow --rm: name at least one host")
			return 1
		}
		return printAllowlist(localAllowlist, base)
	}
	// Read the installed base once before any edits to the machine-wide extras.
	data, err := os.ReadFile(base)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devvm allow: no installed allowlist at %s — from a trusted safeclaude checkout run sudo ./vm/install-host.sh\n", base)
		return 1
	}
	hosts, ok := allowHosts(args, remove)
	if !ok {
		return 1
	}
	baseList := string(data)
	for _, host := range hosts {
		if status := changeAllowlist(baseList, host, remove); status != 0 {
			return status
		}
	}
	if refresh() != 0 {
		fmt.Fprintln(os.Stderr, "devvm allow: the list was saved but was NOT fully applied — DNS and the proxy may now")
		fmt.Fprintln(os.Stderr, "  disagree (it still fails closed). Fix the error above, then run: devvm allow --refresh")
		return 1
	}
	return 0
}

// allowHosts normalizes every argument before any of them changes the list.
func allowHosts(args []string, remove bool) ([]string, bool) {
	hosts := make([]string, 0, len(args))
	for _, arg := range args {
		host, legacy, valid := normalizeHost(arg)
		if legacy {
			fmt.Fprintf(os.Stderr, "note: 'cidr:' is no longer needed (addresses are resolved per connection); adding %s as a plain host\n", host)
		}
		// Allow removal of overlong entries written by earlier releases.
		if !valid || (!remove && len(host) > 253) {
			fmt.Fprintf(os.Stderr, "devvm allow: not a host name: '%s' (exact names only — no wildcards, IPs or ports)\n", host)
			return nil, false
		}
		hosts = append(hosts, host)
	}
	return hosts, true
}

// changeAllowlist adds host to the extras or removes it, and reports what it did.
func changeAllowlist(baseList, host string, remove bool) int {
	extraAllowed := allowedIn(localAllowlist, host)
	baseAllowed := containsHost(baseList, host)
	switch {
	case remove && extraAllowed:
		if status := updateAllowlist(localAllowlist, host, true); status != 0 {
			return status
		}
		fmt.Printf("removed: %s\n", host)
	case remove && baseAllowed:
		fmt.Fprintf(os.Stderr, "%s is on the base list (vm/allowlist.conf), not an extra — edit that file and re-run install-host.sh\n", host)
	case remove:
		fmt.Printf("not in the extras: %s\n", host)
	case extraAllowed || baseAllowed:
		fmt.Printf("already allowed: %s\n", host)
	default:
		if status := updateAllowlist(localAllowlist, host, false); status != 0 {
			return status
		}
		fmt.Printf("added: %s\n", host)
	}
	return 0
}

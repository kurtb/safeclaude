// Command release-version validates a release override or bumps the latest tag.
package main

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var version = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: release-version LATEST BUMP OVERRIDE")
		os.Exit(2)
	}
	tag, err := nextTag(os.Args[1], os.Args[2], os.Args[3])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(tag)
}

func nextTag(latest, bump, override string) (string, error) {
	if override != "" {
		tag := "v" + strings.TrimPrefix(override, "v")
		if !version.MatchString(tag) {
			return "", fmt.Errorf("invalid version: %q", tag)
		}
		return tag, nil
	}
	if latest == "" {
		latest = "v0.0.0"
	}
	parts := version.FindStringSubmatch(latest)
	if parts == nil {
		return "", fmt.Errorf("invalid latest tag: %q", latest)
	}
	for i, name := range []string{"major", "minor", "patch"} {
		if bump != name {
			continue
		}
		n, err := strconv.ParseUint(parts[i+1], 10, 64)
		if err != nil || n == ^uint64(0) {
			return "", fmt.Errorf("cannot increment %s in %q", name, latest)
		}
		parts[i+1] = strconv.FormatUint(n+1, 10)
		for j := i + 2; j < len(parts); j++ {
			parts[j] = "0"
		}
		return "v" + strings.Join(parts[1:], "."), nil
	}
	return "", fmt.Errorf("invalid bump: %q", bump)
}

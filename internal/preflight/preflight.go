// Package preflight checks the local Debian/Ubuntu package database and APT
// indexes without installing anything or executing the binaries under review.
package preflight

import (
	"context"
	"crypto/md5" // dpkg's md5sums format, independent of Release signature verification.
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Distro reads the distribution ID and suite from os-release.
func Distro(release []byte) (id, codename string) {
	for line := range strings.SplitSeq(string(release), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[0] == value[len(value)-1] {
			value = value[1 : len(value)-1]
		}
		switch key {
		case "ID":
			id = value
		case "VERSION_CODENAME":
			codename = value
		}
	}
	return id, codename
}

type checker struct {
	jammy     bool
	output    func(context.Context, string, ...string) (string, error)
	keyrings  string
	zabblyKey string
}

func host() checker {
	return checker{output: command, keyrings: "/usr/share/keyrings", zabblyKey: zabblyKey}
}

func command(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "/usr/bin/"+name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return string(data), fmt.Errorf("%s: %w", name, err)
	}
	return string(data), nil
}

type installed struct{ version, state string }

// Query the whole database so an absent optional package is distinguishable
// from a failed query. Packages left with only config files are uninstalled.
func (c checker) packages(ctx context.Context) (map[string]installed, error) {
	data, err := c.output(ctx, "dpkg-query", "--show", "-f=${binary:Package}\t${Version}\t${db:Status-Status} ${db:Status-Eflag}\n")
	if err != nil {
		return nil, err
	}
	pkgs := make(map[string]installed)
	for line := range strings.Lines(data) {
		fields := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(fields) != 3 || fields[0] == "" || fields[2] == "" {
			return nil, errors.New("invalid dpkg package metadata")
		}
		if !strings.HasPrefix(fields[2], "config-files ") && !strings.HasPrefix(fields[2], "not-installed ") {
			pkgs[fields[0]] = installed{fields[1], fields[2]}
		}
	}
	if len(pkgs) == 0 {
		return nil, errors.New("empty dpkg package database")
	}
	return pkgs, nil
}

// CheckDNSMasq is the quiet lifecycle check. The caller reports any failure.
func CheckDNSMasq(ctx context.Context) error {
	return host().checkDNSMasq(ctx)
}

func (c checker) checkDNSMasq(ctx context.Context) error {
	pkgs, err := c.packages(ctx)
	if err == nil {
		_, err = c.service(ctx, pkgs)
	}
	if err != nil {
		return fmt.Errorf("FAIL dnsmasq: %w", err)
	}
	return nil
}

func (c checker) service(ctx context.Context, pkgs map[string]installed) (string, error) {
	if _, ok := pkgs["dnsmasq"]; !ok {
		return "no full service package installed", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	state, err := c.output(ctx, "systemctl", "show", "--property=LoadState,ActiveState,UnitFileState", "dnsmasq.service")
	if err != nil {
		return "", err
	}
	properties := strings.Split(strings.TrimSuffix(state, "\n"), "\n")
	slices.Sort(properties)
	observed := strings.Join(properties, ", ")
	switch observed {
	case "ActiveState=inactive, LoadState=loaded, UnitFileState=disabled":
		return "standalone service inactive and disabled", nil
	case "ActiveState=inactive, LoadState=masked, UnitFileState=masked":
		return "standalone service inactive and persistently masked", nil
	}
	return "", fmt.Errorf("standalone dnsmasq.service must be inactive and either disabled or persistently masked. "+
		"Observed %s. It can conflict with Incus DNS/DHCP. Stop running guests with devvm stop in each project. "+
		"Check systemctl status dnsmasq.service and keep any required host service intact.", observed)
}

type requirement struct{ name, binary, minimum string }

// Run reports every package check on stdout. Failures reading the databases
// themselves go to stderr. In candidates mode the tools need not be installed.
func Run(ctx context.Context, candidates bool, stdout, stderr io.Writer) error {
	c := host()
	// If the host cannot be identified, keep the regular HAProxy minimum.
	release, err := os.ReadFile("/etc/os-release")
	id, codename := Distro(release)
	c.jammy = err == nil && id == "ubuntu" && codename == "jammy"
	return c.run(ctx, candidates, stdout, stderr)
}

func (c checker) run(ctx context.Context, candidates bool, stdout, stderr io.Writer) error {
	pkgs, err := c.packages(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "FAIL dpkg: %v\n", err)
		return err
	}
	service, failed := c.service(ctx, pkgs)
	if failed != nil {
		fmt.Fprintf(stdout, "FAIL dnsmasq: %v\n", failed)
	} else {
		fmt.Fprintf(stdout, "OK   dnsmasq: %s\n", service)
	}
	checks := []requirement{
		{"incus", "", "7.5.1"}, {"incus-client", "incus", "7.5.1"},
		{"haproxy", "haproxy", "2.8"}, {"nftables", "nft", ""},
		{"dnsmasq-base", "dnsmasq", ""}, {"jq", "jq", ""}, {"bind9-dnsutils", "dig", ""},
	}
	if _, ok := pkgs["incus-base"]; ok {
		checks = slices.Insert(checks, 1, requirement{"incus-base", "", "7.5.1"})
	}
	if _, err := exec.LookPath("git"); candidates && err != nil {
		checks = append(checks, requirement{"git", "", ""})
	}
	cache, err := c.metadata(ctx, checks, candidates)
	if err != nil {
		fmt.Fprintf(stderr, "FAIL APT: %v\n", err)
		return err
	}
	for _, check := range checks {
		details, err := cache.check(ctx, check, pkgs[check.name], candidates)
		if err == nil {
			fmt.Fprintf(stdout, "OK   %s: %s\n", check.name, details)
			continue
		}
		fix := "sudo apt update && sudo apt install --reinstall " + check.name
		if strings.HasPrefix(check.name, "incus") {
			fix += " (Zabbly stable recommended: https://github.com/zabbly/incus#stable-repository)"
		}
		fmt.Fprintf(stdout, "FAIL %s: %v; %s\n", check.name, err, fix)
		failed = errors.Join(failed, fmt.Errorf("%s: %w", check.name, err))
	}
	return failed
}

func (c checker) checkBinary(ctx context.Context, pkg, binary string) error {
	found, err := exec.LookPath(binary)
	if err != nil {
		return fmt.Errorf("%s not on PATH", binary)
	}
	sums, err := c.output(ctx, "dpkg-query", "--control-show", pkg, "md5sums")
	if err != nil {
		return err
	}
	path, err := filepath.EvalSymlinks(found)
	if err != nil {
		return err
	}
	for line := range strings.Lines(sums) {
		sum, file, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		listed := filepath.Join("/", strings.TrimLeft(file, " "))
		if !ok || filepath.Base(listed) != filepath.Base(path) {
			continue
		}
		// Resolve merged-/usr directory aliases, never the listed leaf itself.
		dir, err := filepath.EvalSymlinks(filepath.Dir(listed))
		if err != nil || filepath.Join(dir, filepath.Base(listed)) != path {
			continue
		}
		return verifyChecksum(path, sum)
	}
	return fmt.Errorf("%s is not the binary from %s (remove the snap/local override)", found, pkg)
}

func verifyChecksum(path, sum string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	digest := md5.New()
	_, err = io.Copy(digest, file)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if fmt.Sprintf("%x", digest.Sum(nil)) != sum {
		return fmt.Errorf("%s differs from the packaged binary", path)
	}
	return nil
}

package preflight

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0700); err != nil {
		t.Fatal(err)
	}
}

func wantError(t *testing.T, err error, message string) {
	t.Helper()
	if message == "" && err != nil {
		t.Fatal(err)
	}
	if message != "" && (err == nil || !strings.Contains(err.Error(), message)) {
		t.Fatalf("got %v, want error containing %q", err, message)
	}
}

const goodStatus = "[GNUPG:] NEWSIG\n[GNUPG:] GOODSIG 123 signing key\n" +
	"[GNUPG:] VALIDSIG 123 2026-01-01 1 0 4 0 1 10 01 " + zabblyKey + "\n"
const disabled = "LoadState=loaded\nActiveState=inactive\nUnitFileState=disabled\n"

type fixture struct {
	checker
	dir, status, service, policy, broken, versions, targets, fail string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	f := &fixture{checker: host(), dir: dir, service: disabled}
	f.keyrings = dir
	f.output = f.process
	write(t, filepath.Join(dir, "ubuntu-archive-keyring.gpg"), "archive")
	write(t, filepath.Join(dir, "mirror.list"), "deb http://mirror.example/ubuntu noble main\n")
	write(t, filepath.Join(dir, "mirror_InRelease"), "release")
	const suffix = "main_binary-amd64_Packages"
	file := filepath.Join(dir, "mirror_"+suffix)
	f.targets = file + "\tmain/binary-amd64/Packages\t" + dir + "/mirror.list:1\thttp://mirror.example/ubuntu/\thttp://mirror.example/ubuntu/dists/noble/\tyes\tUbuntu\tUbuntu\tnoble\n"
	for _, name := range []string{"incus", "incus-client", "incus-base", "haproxy", "nftables", "dnsmasq-base", "jq", "bind9-dnsutils", "git"} {
		f.status += name + "\t1:7.5.1-1\tinstalled ok\n"
		f.policy += name + ":\n  Installed: 1:7.5.1-1\n  Candidate: 1:7.5.1-1\n  Version table:\n"
		f.versions += "Package: " + name + "\nVersions: \n1:7.5.1-1 (" + file + ".lz4) (/var/lib/dpkg/status)\n Description Language: en\n\nReverse Depends: \nDependencies: \n1:7.5.1-1 - libc6\n"
	}
	for _, binary := range []string{"incus", "haproxy", "nft", "dnsmasq", "jq", "dig"} {
		write(t, filepath.Join(dir, binary), "packaged")
	}
	return f
}

func (f *fixture) process(ctx context.Context, name string, args ...string) (string, error) {
	if name == f.fail {
		return "", fmt.Errorf("failed %s", name)
	}
	switch name {
	case "dpkg-query":
		switch args[0] {
		case "--show":
			return f.status, nil
		case "--control-show":
			binary := map[string]string{"incus-client": "incus", "nftables": "nft", "dnsmasq-base": "dnsmasq", "bind9-dnsutils": "dig"}[args[1]]
			if binary == "" {
				binary = args[1]
			}
			return fmt.Sprintf("%x  %s\n", md5.Sum([]byte("packaged")), strings.TrimPrefix(filepath.Join(f.dir, binary), "/")), nil
		}
	case "systemctl":
		if slices.Equal(args, []string{"show", "--property=LoadState,ActiveState,UnitFileState", "dnsmasq.service"}) {
			return f.service, nil
		}
	case "apt-config":
		return "STATUS='/var/lib/dpkg/status'\n", nil
	case "apt-cache":
		if slices.Contains(args, "?broken") {
			if f.fail == "broken" {
				return "", errors.New("failed broken")
			}
			return f.broken, nil
		}
		if slices.Contains(args, "policy") {
			return f.policy, nil
		}
		if slices.Contains(args, "showpkg") {
			if f.fail == "showpkg" {
				return "", errors.New("failed showpkg")
			}
			return f.versions, nil
		}
	case "apt-get":
		if slices.Contains(args, "indextargets") {
			return f.targets, nil
		}
	case "dpkg":
		// dpkg's comparison mode is a pure Debian version comparison.
		if args[0] == "--compare-versions" {
			return command(ctx, name, args...)
		}
	case "gpgv":
		return goodStatus, nil
	}
	return "", fmt.Errorf("unexpected command %s %v", name, args)
}

func TestRun(t *testing.T) {
	f := newFixture(t)
	f.status += "dnsmasq\t2.8\tinstalled ok\n"
	var out, diagnostics bytes.Buffer
	wantError(t, f.run(t.Context(), false, &out, &diagnostics), "")
	if diagnostics.Len() != 0 || strings.Count(out.String(), "OK   ") != 9 || !strings.Contains(out.String(), "OK   incus-base: 1:7.5.1-1 (mirror.example, Ubuntu/noble)") {
		t.Fatalf("unexpected report %s %s", out.String(), diagnostics.String())
	}
	out.Reset()
	f.fail = "systemctl"
	f.broken = "jq:\n  Installed: 1:7.5.1-1\n"
	f.policy = strings.Replace(f.policy, "Candidate: 1:7.5.1-1", "Candidate: 7.6", 1)
	wantError(t, f.run(t.Context(), false, &out, &diagnostics), "failed systemctl")
	for _, want := range []string{"FAIL dnsmasq: failed systemctl", "FAIL incus: installed 1:7.5.1-1; APT candidate 7.6", "Zabbly stable recommended", "FAIL jq: broken package dependencies; sudo apt update && sudo apt install --reinstall jq", "OK   bind9-dnsutils:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %s", want, out.String())
		}
	}
}

func TestCandidates(t *testing.T) {
	f := newFixture(t)
	f.status = "dnsmasq\t2.8\tconfig-files ok\nbase-files\t1\tinstalled ok\n"
	f.fail = "systemctl"
	var out bytes.Buffer
	wantError(t, f.run(t.Context(), true, &out, io.Discard), "")
	if !strings.Contains(out.String(), "OK   git: 1:7.5.1-1\n") || strings.Contains(out.String(), "incus-base:") {
		t.Fatal(out.String())
	}
	write(t, filepath.Join(f.dir, "git"), "local")
	out.Reset()
	f.policy = ""
	wantError(t, f.run(t.Context(), true, &out, io.Discard), "no APT candidate")
	if strings.Contains(out.String(), "git:") {
		t.Fatal(out.String())
	}
}

func TestUnavailableMetadata(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"dpkg-query", "apt-config", "apt-cache", "broken", "showpkg", "apt-get"} {
		f.fail = name
		var stderr bytes.Buffer
		wantError(t, f.run(t.Context(), false, io.Discard, &stderr), "failed "+name)
		if !strings.HasPrefix(stderr.String(), "FAIL ") {
			t.Error(stderr.String())
		}
	}
	f.fail = ""
	f.versions = "Package: incus\nVersions:\n7.5.1 (missing\n"
	wantError(t, f.run(t.Context(), false, io.Discard, io.Discard), "cannot read APT index metadata")
	for _, data := range []string{"", "malformed record\n"} {
		f.status = data
		wantError(t, f.checkDNSMasq(t.Context()), "FAIL dnsmasq:")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Run(ctx, false, io.Discard, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := CheckDNSMasq(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestDNSMasq(t *testing.T) {
	f := newFixture(t)
	f.fail = "systemctl"
	wantError(t, f.checkDNSMasq(t.Context()), "")
	f.status += "dnsmasq\t2.8\tinstalled ok\n"
	wantError(t, f.checkDNSMasq(t.Context()), "FAIL dnsmasq: failed systemctl")
	f.fail = ""
	f.output = func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "systemctl" {
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("systemctl without a deadline")
			}
			return "", context.DeadlineExceeded
		}
		return f.process(ctx, name, args...)
	}
	if err := f.checkDNSMasq(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	f.output = f.process
	pkgs, err := f.packages(t.Context())
	wantError(t, err, "")
	for _, tc := range []struct{ load, active, unit, want string }{
		{"loaded", "inactive", "disabled", "disabled"},
		{"masked", "inactive", "masked", "persistently masked"},
		{"masked", "active", "masked", ""}, {"masked", "failed", "masked", ""},
		{"masked", "inactive", "masked-runtime", ""}, {"loaded", "inactive", "enabled", ""},
		{"loaded", "active", "disabled", ""}, {"loaded", "activating", "disabled", ""},
		{"loaded", "failed", "disabled", ""}, {"loaded", "inactive", "masked", ""},
		{"loaded", "active", "enabled", ""}, {"not-found", "inactive", "", ""},
	} {
		f.service = fmt.Sprintf("LoadState=%s\nActiveState=%s\nUnitFileState=%s\n", tc.load, tc.active, tc.unit)
		if tc.want == "" {
			wantError(t, f.checkDNSMasq(t.Context()), "must be inactive")
		} else {
			detail, err := f.checker.service(t.Context(), pkgs)
			wantError(t, err, "")
			if detail != "standalone service inactive and "+tc.want {
				t.Fatal(detail)
			}
		}
	}
}

func TestJammyHAProxy(t *testing.T) {
	for _, tc := range []struct {
		name, suite, version, want string
		jammy                      bool
	}{
		{"updates", "jammy-updates", "2.4.30-0ubuntu0.22.04.4", "", true},
		{"security", "jammy-security", "2.4.31-1", "", true},
		{"old patch", "jammy-security", "2.4.29-1", "need >= 2.4.30", true},
		{"unsupported branch", "jammy-updates", "2.7.1", "need >= 2.8", true},
		{"different source", "focal-updates", "2.4.30-1", "requires Ubuntu 22.04", true},
		{"different host", "jammy-updates", "2.4.30-1", "need >= 2.8", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.jammy = tc.jammy
			f.targets = strings.ReplaceAll(f.targets, "noble", tc.suite)
			req := requirement{"haproxy", "haproxy", "2.8"}
			m, err := f.metadata(t.Context(), []requirement{req}, false)
			wantError(t, err, "")
			m.versions[req.name] = map[string][]string{tc.version: m.versions[req.name][m.candidates[req.name]]}
			m.candidates[req.name] = tc.version
			for _, candidates := range []bool{true, false} {
				_, err := m.check(t.Context(), req, installed{tc.version, "installed ok"}, candidates)
				wantError(t, err, tc.want)
			}
			if tc.want == "" {
				delete(m.versions[req.name], tc.version)
				_, err := m.check(t.Context(), req, installed{tc.version, "installed ok"}, false)
				wantError(t, err, "no enabled APT index")
			}
		})
	}
}

func TestInstalledVersions(t *testing.T) {
	f := newFixture(t)
	req := requirement{"incus", "", "7.5.1"}
	m, err := f.metadata(t.Context(), []requirement{req}, false)
	wantError(t, err, "")
	ok := installed{"1:7.5.1-1", "installed ok"}
	for _, tc := range []struct {
		pkg  installed
		want string
	}{
		{installed{}, "package not installed"},
		{installed{"7.6", "unpacked ok"}, "incomplete dpkg installation"},
		{installed{"2:6.0.0-4", "installed ok"}, "need >= 7.5.1"},
	} {
		_, err := m.check(t.Context(), req, tc.pkg, false)
		wantError(t, err, tc.want)
	}
	m.candidates["incus"] = "2:6.0.0-4"
	_, err = m.check(t.Context(), req, ok, true)
	wantError(t, err, "candidate 2:6.0.0-4; need >= 7.5.1")
	m.candidates["incus"] = ok.version
	files := m.versions["incus"][ok.version]
	m.versions["incus"]["1:7.6"] = files
	_, err = m.check(t.Context(), req, ok, false)
	wantError(t, err, "repository offers 1:7.6")
	m.versions["incus"]["1:7.6"] = []string{"/other"}
	m.versions["incus"]["1:7.4"] = files
	_, err = m.check(t.Context(), req, ok, false)
	wantError(t, err, "")
	m.output = func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "dpkg" {
			return "", errors.New("comparison failed")
		}
		return f.process(ctx, name, args...)
	}
	_, err = m.check(t.Context(), req, ok, false)
	wantError(t, err, "comparison failed")
	req.minimum = ""
	_, err = m.check(t.Context(), req, ok, false)
	wantError(t, err, "comparison failed")
	m.versions["incus"][ok.version] = nil
	_, err = m.check(t.Context(), req, ok, false)
	wantError(t, err, "no enabled APT index")
	m.versions["incus"][ok.version] = append(files, "/unknown")
	_, err = m.check(t.Context(), req, ok, false)
	wantError(t, err, "not from an enabled APT source")
}

func TestBinaryOwnership(t *testing.T) {
	f := newFixture(t)
	wantError(t, verifyChecksum(filepath.Join(f.dir, "absent"), ""), "no such file")
	check := func(want string) {
		t.Helper()
		err := f.run(t.Context(), false, io.Discard, io.Discard)
		wantError(t, err, want)
	}
	bin := filepath.Join(f.dir, "incus")
	marker := filepath.Join(f.dir, "called")
	write(t, bin, "#!/bin/sh\n: > "+marker+"\n")
	check("differs from the packaged binary")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("unverified command ran")
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	check("incus not on PATH")
	other := filepath.Join(f.dir, "other")
	write(t, other, "packaged")
	if err := os.Symlink(other, bin); err != nil {
		t.Fatal(err)
	}
	check("not the binary from incus-client")
	f.fail = "dpkg-query"
	wantError(t, f.checkBinary(t.Context(), "incus-client", "incus"), "failed dpkg-query")
	f.output = func(context.Context, string, ...string) (string, error) {
		return "bad  nowhere/incus\nbad  " + strings.TrimPrefix(other, "/") + "\n", nil
	}
	wantError(t, f.checkBinary(t.Context(), "incus-client", "incus"), "differs")
	f.output = func(context.Context, string, ...string) (string, error) {
		if err := os.Remove(other); err != nil {
			t.Fatal(err)
		}
		return "", nil
	}
	wantError(t, f.checkBinary(t.Context(), "incus-client", "incus"), "no such file")
}

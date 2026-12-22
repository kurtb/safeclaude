package guestdoctor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuestDoctor(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	fixtures := map[string]string{
		"su": `
[ "$1 $2 $3 $4 $5" = '- dev -s /bin/bash -c' ] || exit 23
[ "$#" = 9 ] && [ "$6" = 'command -v "$1" >/dev/null' ] &&
    [ "$7 $8" = '-- devvm-doctor' ] || exit 23
[ "${TEST_TOOLS_MISSING:-}" != yes ] || [ "$9" != docker ]
`,
		"getent": `
[ "$1" = ahostsv4 ] && [ "$#" = 2 ] || exit 23
case "$2" in
    dns-failure.test) exit 2 ;;
    example.com) test "${TEST_DENIED_DNS:-}" = yes ;;
    *) exit 0 ;;
esac
`,
		"curl": `
[ "$#" = 10 ] || exit 23
[ "$1 $2 $3 $4 $5 $6 $8 $9" = '-q --ipv4 --noproxy * -sI --max-time --output /dev/null' ] || exit 23
case "${10}" in
    https://example.com/) test "$7" = 8 || exit 23; test "${TEST_DENIED_HTTPS:-}" = yes && exit 0; exit 6 ;;
    https://tls-failure.test/) test "$7" = 12 || exit 23; exit 35 ;;
    https://reachable.test/) test "$7" = 12 ;;
    *) exit 23 ;;
esac
`,
	}
	for file, fixture := range fixtures {
		if err := os.WriteFile(filepath.Join(bin, file), []byte("#!/bin/sh\n"+fixture), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const (
		tools     = "OK    base guest tools for dev\n"
		blocked   = "OK    denied name blocked: example.com\n"
		reachable = "OK    HTTPS response from all 1 allowlisted domains\n"
	)
	for _, tc := range []struct {
		name                                 string
		domains                              []string
		missingTools, deniedDNS, deniedHTTPS string
		stdout, stderr                       string
		wantFail                             bool
	}{
		{name: "reachable", domains: []string{"reachable.test"}, stdout: tools + blocked + reachable},
		{name: "DNS and HTTPS failures", domains: []string{"reachable.test", "dns-failure.test", "tls-failure.test"},
			wantFail: true, stdout: tools + blocked, stderr: strings.Join([]string{
				"FAIL  DNS: dns-failure.test (no IPv4 answer)",
				"FAIL  HTTPS: tls-failure.test (resolved, curl exit 35)",
			}, "\n") + "\n"},
		{name: "denied name answers DNS", domains: []string{"reachable.test"}, deniedDNS: "yes",
			wantFail: true, stdout: tools + reachable, stderr: "FAIL  denied name resolved or returned a response: example.com\n"},
		{name: "denied name returns HTTPS", domains: []string{"reachable.test"}, deniedHTTPS: "yes",
			wantFail: true, stdout: tools + reachable, stderr: "FAIL  denied name resolved or returned a response: example.com\n"},
		{name: "base tool missing", domains: []string{"reachable.test"}, missingTools: "yes",
			wantFail: true, stdout: blocked + reachable, stderr: "FAIL  missing guest tool: docker\nFAIL  base guest setup for dev (run devvm upgrade)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_DENIED_DNS", tc.deniedDNS)
			t.Setenv("TEST_DENIED_HTTPS", tc.deniedHTTPS)
			t.Setenv("TEST_TOOLS_MISSING", tc.missingTools)
			var wantErr error
			if tc.wantFail {
				wantErr = ErrChecksFailed
			}
			var out, stderr bytes.Buffer
			// Run uses the staged fallback because this test binary is not GuestBin.
			err := Run(t.Context(), tc.domains, &out, &stderr)
			if !errors.Is(err, wantErr) {
				t.Errorf("Run error = %v; want %v", err, wantErr)
			}
			if out.String() != tc.stdout || stderr.String() != tc.stderr {
				t.Errorf("stdout = %q; want %q; stderr = %q; want %q", &out, tc.stdout, &stderr, tc.stderr)
			}
		})
	}
}

func TestInstalledLoginTools(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(bin, "su"), []byte(`#!/bin/sh
[ "$#" = 10 ] && [ "$*" = '- dev -s /bin/bash -c exec "$@" -- devvm-login /usr/local/bin/devvm-guest check-login-tools' ]
`), 0755); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if !checkLoginTools(t.Context(), &stderr, "/usr/local/bin/devvm-guest") {
		t.Fatalf("login: %s", &stderr)
	}
	if err := os.WriteFile(filepath.Join(bin, "su"), []byte("#!/bin/sh\nexit 126\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if checkLoginTools(t.Context(), &stderr, "/usr/local/bin/devvm-guest") || !strings.Contains(stderr.String(), "exit status 126") {
		t.Fatalf("missing login diagnostics: %s", &stderr)
	}
	stderr.Reset()
	for _, tool := range []string{"git", "gh", "curl", "jq", "docker", "claude"} {
		if err := os.WriteFile(filepath.Join(bin, tool), nil, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := CheckTools(&stderr); err != nil {
		t.Fatalf("visible tools: %v, %s", err, &stderr)
	}
	if err := os.Chmod(filepath.Join(bin, "claude"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := CheckTools(&stderr); !errors.Is(err, ErrChecksFailed) || stderr.String() != "FAIL  missing guest tool: claude\n" {
		t.Fatalf("non-executable: %v, %s", err, &stderr)
	}
}

func TestRunArguments(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, tc := range []struct {
		name    string
		domains []string
		want    string
	}{
		{"no domains", nil, "requires at least one allowlisted domain"},
		{"wildcard", []string{"test.invalid", "*.test.invalid"}, "requires an exact hostname"},
		{"missing executable", []string{"test.invalid"}, "locate guest doctor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := run(t.Context(), tc.domains, io.Discard, io.Discard, func() (string, error) { return "", os.ErrNotExist })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("run = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDoctorProbeFailures(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	stub := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	stub("su", "exit 23")
	stub("getent", "exit 0")
	var out, stderr bytes.Buffer
	err := Run(t.Context(), []string{"reachable.test"}, &out, &stderr)
	if !errors.Is(err, ErrChecksFailed) || stderr.String() != "exit status 23\nFAIL  base guest setup for dev (run devvm upgrade)\nFAIL  guest check needs curl\n" {
		t.Fatalf("missing tools = %v, %q", err, &stderr)
	}
	stderr.Reset()
	if probe(t.Context(), &stderr, "reachable.test") || !strings.Contains(stderr.String(), "FAIL  HTTPS: reachable.test (resolved, exec:") {
		t.Errorf("missing curl after resolution: %q", &stderr)
	}
	stub("su", "exit 0")
	stub("curl", "exit 0")
	stderr.Reset()
	all := []string{"example.com", "example.org", "example.net", "iana.org"}
	err = Run(t.Context(), all, &out, &stderr)
	if !errors.Is(err, ErrChecksFailed) || !strings.Contains(stderr.String(), "cannot verify denial") || !strings.Contains(out.String(), "all 4 allowlisted domains") {
		t.Errorf("no denied candidate = %v, stdout=%q, stderr=%q", err, &out, &stderr)
	}
	for _, tc := range []struct {
		name    string
		domains []string
	}{
		{"during denial check", []string{"reachable.test"}},
		{"during allowed probes", all},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var stdout bytes.Buffer
			err := Run(ctx, tc.domains, &stdout, io.Discard)
			if !errors.Is(err, context.Canceled) || strings.Contains(stdout.String(), "OK") {
				t.Errorf("canceled doctor = %v, stdout=%q", err, &stdout)
			}
		})
	}
}

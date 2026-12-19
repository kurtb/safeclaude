package guestdoctor

import (
	"bytes"
	"errors"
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

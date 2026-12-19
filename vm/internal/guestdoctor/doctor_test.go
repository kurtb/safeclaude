package guestdoctor

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGuestDoctorParity(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	fixtures := map[string]string{
		"su": `
[ "$1 $2 $3 $4 $5" = '- dev -s /bin/bash -c' ] || exit 23
if [ "$#" = 6 ]; then
  if [ "${TEST_TOOLS_MISSING:-}" = yes ]; then
    echo 'FAIL  missing guest tool: docker' >&2
    exit 1
  fi
  exit 0
fi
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
    https://example.com/) test "$7" = 8 || exit 23; exit 6 ;;
    https://tls-failure.test/) test "$7" = 12 || exit 23; exit 35 ;;
    https://reachable.test/) test "$7" = 12 ;;
    *) exit 23 ;;
esac
`,
	}
	// A stub replaces each network-facing probe. Keep flags checked above, and
	// run the legacy script with the identical fixtures for parity.
	for file, fixture := range fixtures {
		if err := os.WriteFile(filepath.Join(bin, file), []byte("#!/bin/sh\n"+fixture), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name                              string
		domains                           []string
		missingTools, deniedDNS, wantFail bool
	}{
		{name: "reachable", domains: []string{"reachable.test"}},
		{name: "DNS and HTTPS failures", domains: []string{"reachable.test", "dns-failure.test", "tls-failure.test"}, wantFail: true},
		{name: "denied name answers DNS", domains: []string{"reachable.test"}, deniedDNS: true, wantFail: true},
		{name: "base tool missing", domains: []string{"reachable.test"}, missingTools: true, wantFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.deniedDNS {
				t.Setenv("TEST_DENIED_DNS", "yes")
			}
			if tc.missingTools {
				t.Setenv("TEST_TOOLS_MISSING", "yes")
			}
			legacy := exec.CommandContext(t.Context(), "bash", append([]string{"../../lib/guest-doctor.sh"}, tc.domains...)...)
			var wantOut, wantErr bytes.Buffer
			legacy.Stdout, legacy.Stderr = &wantOut, &wantErr
			if err := legacy.Run(); (err != nil) != tc.wantFail {
				t.Fatalf("bad legacy fixture: err=%v, stderr=%q", err, &wantErr)
			}
			var out, stderr bytes.Buffer
			// Run uses the staged fallback because this test binary is not GuestBin.
			err := Run(t.Context(), tc.domains, &out, &stderr)
			if tc.wantFail && !errors.Is(err, ErrChecksFailed) || !tc.wantFail && err != nil {
				t.Fatalf("Run error = %v; want failed = %v", err, tc.wantFail)
			}
			if out.String() != wantOut.String() {
				t.Errorf("stdout = %q; want %q", &out, &wantOut)
			}
			got, want := strings.Split(stderr.String(), "\n"), strings.Split(wantErr.String(), "\n")
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("stderr lines = %q; want %q", got, want)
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

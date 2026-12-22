package preflight

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// Trimmed apt-config shell, apt-cache policy/showpkg and apt-get indextargets
// output for the same installed package from the three supported releases.
// APT 3 omits TRUSTED, and Debian uses suite names distinct from codenames.
func TestDistributionIndexes(t *testing.T) {
	for _, tc := range []struct {
		name, version, config, policy, versions, targets string
	}{
		{
			name:    "ubuntu:24.04 apt 2.8.4 (amd64)",
			version: "1.7.1-3ubuntu0.24.04.3",
			config: `STATUS='/var/lib/dpkg/status'
TRUSTED='/etc/apt/trusted.gpg'
PARTS='/etc/apt/trusted.gpg.d/'`,
			policy: `jq:
  Installed: 1.7.1-3ubuntu0.24.04.3
  Candidate: 1.7.1-3ubuntu0.24.04.3
  Version table:
 *** 1.7.1-3ubuntu0.24.04.3 500
        500 https://archive.ubuntu.com/ubuntu noble-updates/main amd64 Packages
        500 https://security.ubuntu.com/ubuntu noble-security/main amd64 Packages
        100 /var/lib/dpkg/status
     1.7.1-3build1 500
        500 https://archive.ubuntu.com/ubuntu noble/main amd64 Packages`,
			versions: `Package: jq
Versions:
1.7.1-3ubuntu0.24.04.3 (/var/lib/apt/lists/archive.ubuntu.com_ubuntu_dists_noble-updates_main_binary-amd64_Packages.lz4) (/var/lib/apt/lists/security.ubuntu.com_ubuntu_dists_noble-security_main_binary-amd64_Packages.lz4) (/var/lib/dpkg/status)
 Description Language:
                 File: /var/lib/apt/lists/archive.ubuntu.com_ubuntu_dists_noble_main_binary-amd64_Packages.lz4
                  MD5: fd8d7d97b13012ce68c52772c1ce56aa`,
			targets: `/var/lib/apt/lists/archive.ubuntu.com_ubuntu_dists_noble-updates_main_binary-amd64_Packages.lz4	main/binary-amd64/Packages	/etc/apt/sources.list.d/ubuntu.sources:1	https://archive.ubuntu.com/ubuntu/	https://archive.ubuntu.com/ubuntu/dists/noble-updates/	yes	Ubuntu	Ubuntu	noble-updates
/var/lib/apt/lists/security.ubuntu.com_ubuntu_dists_noble-security_main_binary-amd64_Packages.lz4	main/binary-amd64/Packages	/etc/apt/sources.list.d/ubuntu.sources:2	https://security.ubuntu.com/ubuntu/	https://security.ubuntu.com/ubuntu/dists/noble-security/	yes	Ubuntu	Ubuntu	noble-security`,
		},
		{
			name:    "ubuntu:26.04 apt 3.2.1 (amd64)",
			version: "1.8.1-4ubuntu2.2",
			config: `STATUS='/var/lib/dpkg/status'
PARTS='/etc/apt/trusted.gpg.d/'`,
			policy: `jq:
  Installed: 1.8.1-4ubuntu2.2
  Candidate: 1.8.1-4ubuntu2.2
  Version table:
 *** 1.8.1-4ubuntu2.2 500
        500 https://archive.ubuntu.com/ubuntu resolute-updates/main amd64 Packages
        500 https://security.ubuntu.com/ubuntu resolute-security/main amd64 Packages
        100 /var/lib/dpkg/status
     1.8.1-4ubuntu1 500
        500 https://archive.ubuntu.com/ubuntu resolute/main amd64 Packages`,
			versions: `Package: jq
Versions:
1.8.1-4ubuntu2.2 (/var/lib/apt/lists/archive.ubuntu.com_ubuntu_dists_resolute-updates_main_binary-amd64_Packages.lz4) (/var/lib/apt/lists/security.ubuntu.com_ubuntu_dists_resolute-security_main_binary-amd64_Packages.lz4) (/var/lib/dpkg/status)
 Description Language:
                 File: /var/lib/apt/lists/archive.ubuntu.com_ubuntu_dists_resolute_main_binary-amd64_Packages.lz4
                 File: /var/lib/apt/lists/archive.ubuntu.com_ubuntu_dists_resolute-updates_main_binary-amd64_Packages.lz4`,
			targets: `/var/lib/apt/lists/archive.ubuntu.com_ubuntu_dists_resolute-updates_main_binary-amd64_Packages.lz4	main/binary-amd64/Packages	/etc/apt/sources.list.d/ubuntu.sources:1	https://archive.ubuntu.com/ubuntu/	https://archive.ubuntu.com/ubuntu/dists/resolute-updates/	yes	Ubuntu	Ubuntu	resolute-updates
/var/lib/apt/lists/security.ubuntu.com_ubuntu_dists_resolute-security_main_binary-amd64_Packages.lz4	main/binary-amd64/Packages	/etc/apt/sources.list.d/ubuntu.sources:2	https://security.ubuntu.com/ubuntu/	https://security.ubuntu.com/ubuntu/dists/resolute-security/	yes	Ubuntu	Ubuntu	resolute-security`,
		},
		{
			name:    "debian:13 apt 3.0.4 (amd64)",
			version: "1.7.1-6+deb13u4",
			config: `STATUS='/var/lib/dpkg/status'
PARTS='/etc/apt/trusted.gpg.d/'`,
			policy: `jq:
  Installed: 1.7.1-6+deb13u4
  Candidate: 1.7.1-6+deb13u4
  Version table:
 *** 1.7.1-6+deb13u4 500
        500 https://deb.debian.org/debian trixie/main amd64 Packages
        500 https://deb.debian.org/debian-security trixie-security/main amd64 Packages
        100 /var/lib/dpkg/status`,
			versions: `Package: jq
Versions:
1.7.1-6+deb13u4 (/var/lib/apt/lists/deb.debian.org_debian_dists_trixie_main_binary-amd64_Packages.lz4) (/var/lib/apt/lists/deb.debian.org_debian-security_dists_trixie-security_main_binary-amd64_Packages.lz4) (/var/lib/dpkg/status)
 Description Language:
                 File: /var/lib/apt/lists/deb.debian.org_debian_dists_trixie_main_binary-amd64_Packages.lz4
                  MD5: fd8d7d97b13012ce68c52772c1ce56aa`,
			targets: `/var/lib/apt/lists/deb.debian.org_debian_dists_trixie_main_binary-amd64_Packages.lz4	main/binary-amd64/Packages	/etc/apt/sources.list.d/debian.sources:1	https://deb.debian.org/debian/	https://deb.debian.org/debian/dists/trixie/	yes	Debian	Debian	stable
/var/lib/apt/lists/deb.debian.org_debian-security_dists_trixie-security_main_binary-amd64_Packages.lz4	main/binary-amd64/Packages	/etc/apt/sources.list.d/debian.sources:2	https://deb.debian.org/debian-security/	https://deb.debian.org/debian-security/dists/trixie-security/	yes	Debian	Debian-Security	stable-security`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			paths := strings.NewReplacer("/etc/apt/sources.list.d/", f.dir+"/", "/var/lib/apt/lists/", f.dir+"/")
			f.policy, f.versions = tc.policy, paths.Replace(tc.versions)
			f.targets = paths.Replace(tc.targets)
			for line := range strings.Lines(f.targets) {
				prefix, _, _ := strings.Cut(line, "main_binary-amd64_Packages")
				write(t, prefix+"InRelease", "release")
			}
			for _, distro := range []string{"ubuntu", "debian"} {
				write(t, filepath.Join(f.dir, distro+".sources"), "Types: deb\n\nTypes: deb\n")
				write(t, filepath.Join(f.dir, distro+"-archive-keyring.gpg"), "archive")
			}
			f.output = func(ctx context.Context, name string, args ...string) (string, error) {
				if name == "apt-config" {
					return tc.config, nil
				}
				return f.process(ctx, name, args...)
			}
			req := requirement{name: "jq"}
			check := func(want string) {
				t.Helper()
				cache, err := f.metadata(t.Context(), []requirement{req}, false)
				wantError(t, err, "")
				if len(cache.versions["jq"][tc.version]) != 2 {
					t.Fatalf("expected both indexes for jq %s, got %v", tc.version, cache.versions)
				}
				_, err = cache.check(t.Context(), req, installed{tc.version, "installed ok"}, false)
				wantError(t, err, want)
			}
			check("")
			// A trusted first index cannot compensate for an untrusted second index.
			first, second, _ := strings.Cut(f.targets, "\n")
			f.targets = first + "\n" + strings.Replace(second, "\tyes\t", "\tno\t", 1)
			check("index is not signed")
		})
	}
}

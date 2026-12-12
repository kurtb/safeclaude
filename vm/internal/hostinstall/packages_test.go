package hostinstall

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestInstallPackages(t *testing.T) {
	for _, tt := range []struct {
		name, distro, indexes, key string
		wantError                  string
		wantUpdates                int
		existingSource, dpkgFails  bool
	}{
		{
			name: "existing signed source reused", distro: "ID=ubuntu\nVERSION_CODENAME=noble\n",
			indexes: zabblyURL + "/dists/noble/main/binary-amd64/Packages\n", wantUpdates: 1,
		},
		{
			name: "configure pinned source", distro: "ID='debian'\nVERSION_CODENAME=\"trixie\"\n",
			key: "pub:::::::::\nfpr:::::::::" + zabblyKey + ":\nsub:::::::::\nfpr:::::::::SUBKEY:\n", wantUpdates: 2,
		},
		{
			name: "unexpected publisher key", distro: "ID=ubuntu\nVERSION_CODENAME=resolute\n",
			key: "pub:::::::::\nfpr:::::::::OTHER:\n", wantError: "unexpected Zabbly signing key", wantUpdates: 1,
		},
		{
			name: "unsupported release writes nothing", distro: "ID=ubuntu\nVERSION_CODENAME=jammy\n",
			wantError: "automatic package setup supports",
		},
		{
			name: "conflicting source kept", distro: "ID=ubuntu\nVERSION_CODENAME=noble\n",
			existingSource: true, wantError: "check existing APT source", wantUpdates: 1,
		},
		{
			name: "architecture lookup fails", distro: "ID=ubuntu\nVERSION_CODENAME=noble\n",
			dpkgFails: true, wantError: "cannot determine the release architecture",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.create(f.path("/etc/os-release"), tt.distro, 0o644)
			if err := os.MkdirAll(f.path("/etc/apt/sources.list.d"), 0o755); err != nil {
				t.Fatal(err)
			}
			const priorSource = "existing administrator-managed source\n"
			sourcePath := f.path("/etc/apt/sources.list.d/zabbly-incus-stable.sources")
			if tt.existingSource {
				f.create(sourcePath, priorSource, 0o644)
			}
			updateCount := 0
			verifiedCandidates, installing := false, false
			f.hasCommand = func(name string) bool { return name != "git" }
			f.run = func(out io.Writer, env []string, name string, args ...string) error {
				switch name {
				case "apt-get":
					switch args[0] {
					case "-o":
						updateCount++
						if !slices.Equal(args, []string{"-o", "APT::Update::Error-Mode=any", "update"}) {
							t.Fatalf("unexpected APT update args: %v", args)
						}
					case "indextargets":
						_, err := io.WriteString(out, tt.indexes)
						return err
					case "--no-remove":
						switch args[3] {
						case "ca-certificates":
							if !slices.Equal(args[1:], []string{"install", "-y", "ca-certificates", "curl", "gpg", "gpgv", "python3-apt"}) {
								t.Fatalf("unexpected prerequisite install args: %v", args)
							}
						case "incus":
							if !verifiedCandidates || !slices.Equal(args[1:], []string{"install", "-y", "incus", "incus-client", "haproxy", "nftables", "dnsmasq-base", "jq", "bind9-dnsutils", "git"}) {
								t.Fatalf("unexpected package install args or preflight order: %v, verified=%v", args, verifiedCandidates)
							}
							installing = true
						default:
							t.Fatalf("unexpected install args: %v", args)
						}
					default:
						t.Fatalf("unexpected APT args: %v", args)
					}
					if !slices.Contains(env, "DEBIAN_FRONTEND=noninteractive") {
						t.Fatal("APT did not run non-interactively")
					}
					return nil
				case "dpkg":
					if tt.dpkgFails {
						return errors.New("dpkg fixture failure")
					}
					return f.commandStub(out, env, name, args...)
				case "curl":
					if !slices.Equal(args[:6], []string{"--disable", "--proto", "=https", "--proto-redir", "=https", "-fsSL"}) ||
						args[6] != "https://pkgs.zabbly.com/key.asc" || args[7] != "-o" {
						t.Fatalf("unexpected key fetch args: %v", args)
					}
					f.create(args[8], "key fixture", 0o600)
					return nil
				case "gpg":
					_, err := io.WriteString(out, tt.key)
					return err
				case "/usr/bin/python3":
					if len(args) != 3 || args[0] != "-IB" || args[2] != "--candidates" {
						t.Fatalf("unexpected verifier invocation: %v", args)
					}
					verifiedCandidates = true
					return nil
				default:
					return f.commandStub(out, env, name, args...)
				}
			}
			err := f.installPackages()
			if tt.wantError == "" {
				if err != nil || !verifiedCandidates || !installing {
					t.Fatalf("installPackages: %v, verified=%v, installed=%v", err, verifiedCandidates, installing)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantError) || installing {
				t.Fatalf("installPackages: %v, installed=%v; want %q and no Incus install", err, installing, tt.wantError)
			}
			if updateCount != tt.wantUpdates {
				t.Errorf("APT update count = %d, want %d", updateCount, tt.wantUpdates)
			}
			source, err := os.ReadFile(sourcePath)
			if tt.wantUpdates == 2 {
				if err != nil || !strings.Contains(string(source), "Signed-By: /etc/apt/keyrings/zabbly-incus-stable.asc\n") {
					t.Errorf("source does not use the scoped key: %s, %v", source, err)
				}
			} else if tt.existingSource {
				if err != nil || string(source) != priorSource {
					t.Errorf("existing APT source changed: %s, %v", source, err)
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("unexpected APT source change: %s, %v", source, err)
			}
		})
	}
}

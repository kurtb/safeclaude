package hostinstall

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kurtb/safeclaude/internal/preflight"
)

func TestInstallPackages(t *testing.T) {
	for _, tt := range []struct {
		name, distro, indexes, key string
		architecture               string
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
			name: "Jammy uses the signed stable channel", distro: "ID=ubuntu\nVERSION_CODENAME=jammy\n",
			key: "pub:::::::::\nfpr:::::::::" + zabblyKey + ":\n", wantUpdates: 2,
		},
		{
			name: "unsupported release writes nothing", distro: "ID=ubuntu\nVERSION_CODENAME=focal\n",
			wantError: "automatic package setup supports",
		},
		{
			name: "unsupported architecture writes nothing", distro: "ID=ubuntu\nVERSION_CODENAME=noble\n",
			architecture: "riscv64", wantError: "automatic package setup supports",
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
			f.check = func(_ context.Context, candidates bool, _, _ io.Writer) error {
				verifiedCandidates = candidates
				return nil
			}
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
							if !slices.Equal(args[1:], []string{"install", "-y", "ca-certificates", "curl", "gpg", "gpgv"}) {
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
					if tt.architecture != "" {
						_, err := io.WriteString(out, tt.architecture+"\n")
						return err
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
				_, codename := preflight.Distro([]byte(tt.distro))
				if !strings.Contains(string(source), "Suites: "+codename+"\n") {
					t.Errorf("wrong suite for %s: %s", codename, source)
				}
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

func TestPinnedPrimaryKey(t *testing.T) {
	const pinned = "fpr:::::::::" + zabblyKey + ":\n"
	for _, tt := range []struct{ name, records string }{
		{"missing primary fingerprint", "pub:\npub:\n" + pinned},
		{"subkey before fingerprint", "pub:\nsub:\n" + pinned},
		{"truncated fingerprint", "pub:\nfpr::\n" + pinned},
		{"additional primary", "pub:\n" + pinned + "pub:\nfpr:::::::::OTHER:\n"},
		{"only a subkey matches", "pub:\nfpr:::::::::OTHER:\nsub:\n" + pinned},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if hasPinnedPrimaryKey(tt.records) {
				t.Error("accepted ambiguous or incomplete primary key records")
			}
		})
	}
}

func TestPackageSetupStopsOnFailure(t *testing.T) {
	for _, step := range []string{"first update", "prerequisites", "indexes", "source update", "candidate check"} {
		t.Run(step, func(t *testing.T) {
			f := newFixture(t)
			f.create(f.path("/etc/os-release"), "ID=debian\nVERSION_CODENAME=trixie\n", 0o644)
			if err := os.MkdirAll(f.path("/etc/apt/sources.list.d"), 0o755); err != nil {
				t.Fatal(err)
			}
			failure := errors.New("failed " + step)
			updated, failed := false, false
			f.check = func(_ context.Context, candidates bool, _, _ io.Writer) error {
				if step != "candidate check" || !candidates {
					t.Fatal("unexpected candidate check")
				}
				failed = true
				return failure
			}
			f.run = func(out io.Writer, env []string, name string, args ...string) error {
				if failed {
					t.Fatalf("command after %s failure: %s %v", step, name, args)
				}
				var operation string
				switch name {
				case "apt-get":
					switch args[0] {
					case "-o":
						operation = "first update"
						if updated {
							operation = "source update"
						}
						updated = true
					case "--no-remove":
						if args[3] != "ca-certificates" {
							t.Fatalf("unexpected package installation: %v", args)
						}
						operation = "prerequisites"
					case "indextargets":
						operation = "indexes"
					}
				case "curl":
					f.create(args[8], "fixture", 0o600)
					return nil
				case "gpg":
					_, err := io.WriteString(out, "pub:\nfpr:::::::::"+zabblyKey+":\n")
					return err
				default:
					return f.commandStub(out, env, name, args...)
				}
				if operation == step {
					failed = true
					return failure
				}
				return nil
			}
			want := failure
			if step == "candidate check" {
				want = errPreflight
			}
			if err := f.installPackages(); !errors.Is(err, want) {
				t.Fatalf("installPackages error = %v, want %v", err, failure)
			}
		})
	}
}

func TestZabblySetupFailures(t *testing.T) {
	const source = "/etc/apt/sources.list.d/zabbly-incus-stable.sources"
	const key = "/etc/apt/keyrings/zabbly-incus-stable.asc"
	for _, tt := range []struct{ name, want string }{
		{"missing temp directory", "create temporary APT directory"},
		{"unreadable source", "read existing APT source"},
		{"curl", "failed curl"},
		{"gpg", "failed gpg"},
		{"write source", "write Zabbly source"},
		{"install -d", "failed install -d"},
		{"install -T", "failed install -T"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			work := t.TempDir()
			t.Setenv("TMPDIR", work)
			f.create(f.path(key), "previous key", 0o644)
			switch tt.name {
			case "missing temp directory":
				t.Setenv("TMPDIR", filepath.Join(work, "missing"))
			case "unreadable source":
				f.create(f.path(source+"/child"), "existing", 0o644)
			}
			f.run = func(out io.Writer, env []string, name string, args ...string) error {
				step := name
				if name == "install" {
					step += " " + args[0]
				}
				if step == tt.name {
					return errors.New("failed " + step)
				}
				switch name {
				case "curl":
					f.create(args[8], "new key", 0o600)
					return nil
				case "gpg":
					if tt.name == "write source" {
						if err := os.Mkdir(filepath.Join(args[2], "repo"), 0o700); err != nil {
							t.Fatal(err)
						}
					}
					_, err := io.WriteString(out, "pub:\nfpr:::::::::"+zabblyKey+":\n")
					return err
				default:
					return f.commandStub(out, env, name, args...)
				}
			}
			if err := f.configureZabbly("noble", "arm64"); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("configureZabbly error = %v, want %q", err, tt.want)
			}
			if got, err := os.ReadFile(f.path(key)); err != nil || string(got) != "previous key" {
				t.Errorf("existing key changed: %q, %v", got, err)
			}
			if entries, err := os.ReadDir(work); err != nil || len(entries) != 0 {
				t.Errorf("left temporary files: %v, %v", entries, err)
			}
		})
	}
}

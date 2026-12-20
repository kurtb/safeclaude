package preflight

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestWrappedKeyPadding(t *testing.T) {
	for _, checksum := range []string{"", "=abcd\n"} {
		block := "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nYWI\n=\n" + checksum + "-----END PGP PUBLIC KEY BLOCK-----"
		got, err := dearmor([]byte(block))
		if err != nil || string(got) != "ab" {
			t.Errorf("wrapped padding with checksum %q: got %q, %v", checksum, got, err)
		}
	}
}

func TestInstallerPins(t *testing.T) {
	src, err := os.ReadFile("../hostinstall/packages.go")
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"zabblyKey": zabblyKey, "zabblyURL": strings.TrimSuffix(zabblyURL, "/")} {
		if !regexp.MustCompile(name + "\\s*=\\s*\"" + regexp.QuoteMeta(value) + "\"").Match(src) {
			t.Fatalf("%s differs from installer", name)
		}
	}
}

func TestTargets(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct{ listing, problem string }{
		{"bad\n", "cannot read"},
		{strings.Replace(f.targets, "http://mirror.example", "http://%", 1), "invalid APT repository"},
		{strings.Replace(f.targets, "_Packages", "_NotPackages", 1), "cannot identify Release"},
		{f.targets + strings.Replace(f.targets, "Ubuntu", "other", 1), "conflicting APT sources"},
	} {
		_, err := parseTargets(tc.listing)
		wantError(t, err, tc.problem)
	}
	for _, suffix := range []string{".gz", ".xz", ".bz2", ".lzma", ".lz4", ".zst"} {
		listing := strings.Replace(f.targets, "_Packages\t", "_Packages"+suffix+"\t", 1)
		files, err := parseTargets(listing)
		wantError(t, err, "")
		for _, index := range files {
			if index.release != f.dir+"/mirror_Release" || index.site != "mirror.example" {
				t.Fatal(index)
			}
		}
	}
}

func TestSources(t *testing.T) {
	f := newFixture(t)
	cache := metadata{checker: f.checker}
	source := f.dir + "/mirror.list"
	index := target{
		origin: origin{"mirror.example", "Ubuntu", "noble"}, publisher: "Ubuntu",
		entry: source + ":1", trusted: true, release: f.dir + "/mirror_Release",
	}
	check := func(index target, want string) {
		t.Helper()
		wantError(t, cache.verify(t.Context(), index, true), want)
	}
	for _, entry := range []string{"invalid", source + ":0", source + ":9", f.dir + "/absent:1"} {
		bad := index
		bad.entry = entry
		check(bad, "cannot check its APT source")
	}
	for _, override := range []string{"trusted=yes", "TRUSTED+=yes", "trusted-=true", "trusted=\"yes\""} {
		write(t, source, "deb [arch=arm64 "+override+"] http://mirror.example noble main\n")
		check(index, "trusted=yes")
	}
	write(t, source, "deb [trusted=no] http://mirror.example noble main\n")
	check(index, "")
	paragraphs := "# comment\n\nTypes: deb\nEnabled: no\n\n# ignored\n\nTypes: deb\n# comment\nURIs: http://mirror.example/\nSuites: noble\n"
	write(t, source+".sources", paragraphs+"Trusted: yes\n")
	index.entry = source + ".sources:2"
	check(index, "trusted=yes")
	write(t, source+".sources", paragraphs)
	check(index, "")
	bad := index
	bad.entry = source + ".sources:3"
	check(bad, "missing APT source entry")
	bad = index
	bad.trusted = false
	check(bad, "index is not signed")
	bad = index
	bad.publisher = "Vendor"
	check(bad, "not a supported repository")
	bad = index
	bad.release = f.dir + "/unfetched_Release"
	check(bad, "no Release file")
	cache.keyrings = f.dir + "/missing"
	check(index, "sudo apt install ubuntu-keyring")
}

func TestKeyringErrors(t *testing.T) {
	root := t.TempDir()
	m := metadata{checker: host()}
	const invalid = "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\n!!!!!\n-----END PGP PUBLIC KEY BLOCK-----"
	write(t, root+"/invalid.asc", invalid)
	wantError(t, m.verifyZabbly(t.Context(), target{}, invalid), "illegal base64")
	wantError(t, m.writeKeyring(root+"/out", root+"/invalid.asc"), "illegal base64")
	wantError(t, m.writeKeyring(root+"/out", root), "is a directory")
	wantError(t, m.writeKeyring(root+"/out", "-----BEGIN PGP PUBLIC KEY BLOCK-----"), "invalid armored")
	m.parts = root + "/invalid.asc"
	wantError(t, m.writeKeyring(root+"/out", ""), "not a directory")
	t.Setenv("TMPDIR", root+"/missing")
	wantError(t, m.verifyZabbly(t.Context(), target{}, ""), "no such file")
}

func TestSignatureStatus(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   bool
	}{
		{"unrelated\n" + goodStatus, true},
		{goodStatus + "[GNUPG:] BADSIG 123\n", false},
		{strings.Replace(goodStatus, "[GNUPG:] VALIDSIG", "[GNUPG:] NEWSIG\n[GNUPG:] VALIDSIG", 1), false},
		{strings.Replace(goodStatus, zabblyKey, "OTHER", 1), false},
		{"[GNUPG:] GOODSIG 123\n[GNUPG:] VALIDSIG " + zabblyKey + "\n", false},
	} {
		if signedBy(tc.status, zabblyKey) != tc.want {
			t.Errorf("unexpected decision for %q", tc.status)
		}
	}
}

func TestReleaseSigners(t *testing.T) {
	if _, err := exec.LookPath("gpg"); err != nil {
		t.Skip("gpg needed to create throwaway test keys")
	}
	root := t.TempDir()
	home := filepath.Join(root, "gnupg")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := exec.Command("gpgconf", "--homedir", home, "--kill", "gpg-agent").Run(); err != nil {
			t.Error(err)
		}
	})
	gpg := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "gpg", append([]string{"--batch", "--quiet", "--homedir", home}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		var diagnostics bytes.Buffer
		cmd.Stderr = &diagnostics
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("gpg: %v %s", err, diagnostics.String())
		}
		return string(out)
	}
	fingerprints := map[string]string{}
	for _, id := range []string{"archive", "other"} {
		email := id + "@example.invalid"
		gpg("", "--passphrase", "", "--quick-gen-key", id+" <"+email+">", "ed25519", "sign", "never")
		list := gpg("", "--with-colons", "--list-keys", email)
		for line := range strings.Lines(list) {
			if strings.HasPrefix(line, "fpr:") {
				fingerprints[id] = strings.Split(line, ":")[9]
				break
			}
		}
		if fingerprints[id] == "" {
			t.Fatal("missing fixture fingerprint")
		}
	}
	const release = "Origin: fixture\nSuite: noble\nLabel: fixture\n"
	archive := gpg("", "--export", fingerprints["archive"])
	armored := gpg("", "--armor", "--export", fingerprints["archive"])
	other := gpg("", "--export", fingerprints["other"])
	signed := gpg(release, "--local-user", "archive@example.invalid", "--clearsign")
	resigned := gpg(release, "--local-user", "other@example.invalid", "--clearsign")
	detached := gpg(release, "--local-user", "archive@example.invalid", "--detach-sign")
	m := metadata{checker: host(), trusted: root + "/trusted.gpg", parts: root + "/trusted.gpg.d"}
	m.keyrings = root
	m.zabblyKey = fingerprints["archive"]
	write(t, root+"/ubuntu-archive-keyring.gpg", archive)
	write(t, root+"/debian-archive-keyring.gpg", archive)
	write(t, root+"/archive.asc", armored)
	write(t, root+"/mirror.list", "deb http://mirror.example noble main\n")
	index := target{
		origin: origin{"mirror.example", "Ubuntu", "noble"}, publisher: "Ubuntu", entry: root + "/mirror.list:1",
		trusted: true, release: root + "/fixture_Release",
	}
	verify := func(want string) {
		t.Helper()
		wantError(t, m.verify(t.Context(), index, true), want)
	}
	inline := root + "/fixture_InRelease"
	write(t, inline, signed)
	verify("")
	write(t, inline, resigned)
	verify("not signed by the Ubuntu archive key")
	write(t, inline, strings.Replace(signed, "noble", "other", 1))
	verify("not signed by the Ubuntu archive key")
	if err := os.Remove(inline); err != nil {
		t.Fatal(err)
	}
	index.origin = origin{"deb.example", "Debian-Security", "trixie-security"}
	index.publisher = "Debian"
	write(t, index.release, release)
	write(t, index.release+".gpg", detached)
	verify("")
	write(t, index.release, release+"changed\n")
	verify("not signed by the Debian archive key")

	index.origin = origin{"pkgs.zabbly.com", "incus-stable", "noble"}
	index.publisher = index.site
	index.repository = strings.Replace(zabblyURL, "https:", "http:", 1)
	wantError(t, m.verify(t.Context(), index, false), "not a supported repository")
	verify("is not " + zabblyURL)
	index.repository = zabblyURL
	write(t, inline, signed)
	for _, path := range []string{root + "/archive.asc", root + "/ubuntu-archive-keyring.gpg", "\"" + root + "/archive.asc\""} {
		write(t, root+"/mirror.list", "# Stable\ndeb [ arch=amd64 signed-by="+path+" ] "+zabblyURL+" noble main\n")
		index.entry = root + "/mirror.list:2"
		verify("")
	}
	var stanza strings.Builder
	stanza.WriteString("Types: deb\nURIs: " + zabblyURL + "\nSigned-By:\n")
	for line := range strings.Lines(armored) {
		if line == "\n" {
			line = ".\n"
		}
		stanza.WriteString(" " + line)
	}
	write(t, root+"/zabbly.sources", stanza.String())
	index.entry = root + "/zabbly.sources:1"
	verify("")
	if err := os.Mkdir(m.parts, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, m.parts+"/other.gpg", other)
	write(t, inline, resigned)
	verify("not signed by the Zabbly archive key")
	write(t, root+"/mirror.list", "deb [signed-by="+fingerprints["other"]+","+m.parts+"/other.gpg] "+zabblyURL+" noble main\n")
	index.entry = root + "/mirror.list:1"
	verify("not signed by the Zabbly archive key")
}

func TestBinaryChangedDuringQuery(t *testing.T) {
	f := newFixture(t)
	binary := filepath.Join(f.dir, "incus")
	f.output = func(context.Context, string, ...string) (string, error) {
		if err := os.Remove(binary); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(binary, 0700); err != nil {
			t.Fatal(err)
		}
		return "bad  missing/incus\nbad  " + strings.TrimPrefix(binary, "/") + "\n", nil
	}
	wantError(t, f.checkBinary(t.Context(), "incus-client", "incus"), "is a directory")
}

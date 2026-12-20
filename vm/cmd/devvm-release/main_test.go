package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
)

const (
	testTag     = "v1.2.3"
	testCommit  = "0123456789abcdef0123456789abcdef01234567"
	archiveData = "release archive\n"
)

// Well-formed digests for arguments whose value is never checked.
var (
	testDigest    = strings.Repeat("a", 64)
	archiveDigest = strings.Repeat("b", 64)
)

func TestInstallerMain(t *testing.T) {
	// Exercise the process exit boundary with invalid input only.
	if os.Getenv("TEST_RELEASE_MAIN") == "1" {
		os.Args = []string{"devvm-release"}
		main()
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInstallerMain$")
	cmd.Env = append(os.Environ(), "TEST_RELEASE_MAIN=1")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || string(out) != "invalid SafeClaude release installer arguments\n" {
		t.Fatalf("invalid invocation: %v, output %q", err, out)
	}
}

func TestRunRejectsInvalidArguments(t *testing.T) {
	r := newReleaseRig(t)
	i := r.installer(t)
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"none", nil},
		{"tag only", []string{testTag}},
		{"missing verifier digest", []string{testTag, testCommit}},
		{"extra argument", []string{testTag, testCommit, testDigest, "extra"}},
		{"tag without a prefix", []string{"1.2.3", testCommit, testDigest}},
		{"prerelease tag", []string{"v1.2.3-rc1", testCommit, testDigest}},
		{"two-part tag", []string{"v1.2", testCommit, testDigest}},
		{"tag with a path", []string{"v1.2.3/../v1.0.0", testCommit, testDigest}},
		{"tag with a trailing newline", []string{"v1.2.3\n", testCommit, testDigest}},
		{"tag with a leading line", []string{"x\nv1.2.3", testCommit, testDigest}},
		{"short commit", []string{testTag, testCommit[:39], testDigest}},
		{"abbreviated commit", []string{testTag, "0123456", testDigest}},
		{"upper-case commit", []string{testTag, strings.ToUpper(testCommit), testDigest}},
		{"branch for a commit", []string{testTag, "main", testDigest}},
		{"SHA-256 commit", []string{testTag, testDigest, testDigest}},
		{"short verifier digest", []string{testTag, testCommit, testDigest[:63]}},
		{"upper-case verifier digest", []string{testTag, testCommit, strings.ToUpper(testDigest)}},
		{"verifier digest with a file name", []string{testTag, testCommit, testDigest + "  verifier"}},
		{"apply alone", []string{"__apply"}},
		{"apply without a digest", []string{"__apply", testTag}},
		{"apply with an extra argument", []string{"__apply", testTag, testDigest, "extra"}},
		{"apply with an invalid tag", []string{"__apply", "latest", testDigest}},
		{"apply with an invalid digest", []string{"__apply", testTag, testCommit}},
		{"apply after the release", []string{testTag, testDigest, "__apply"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := i.install(tt.args)
			if err == nil || err.Error() != "invalid SafeClaude release installer arguments" {
				t.Errorf("install(%q) = %v, want the argument error", tt.args, err)
			}
		})
	}
}

func TestChecksum(t *testing.T) {
	for _, tt := range []struct{ name, data, want string }{
		{"empty", "", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{"text", "abc", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := checksum(strings.NewReader(tt.data))
			if err != nil || got != tt.want {
				t.Errorf("checksum(%q) = (%q, %v), want (%q, nil)", tt.data, got, err, tt.want)
			}
		})
	}
	t.Run("read failure", func(t *testing.T) {
		want := errors.New("disk error")
		got, err := checksum(io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(want)))
		if !errors.Is(err, want) || got != "" {
			t.Errorf("checksum = (%q, %v), want (%q, %v)", got, err, "", want)
		}
	})
}

func TestMatchesManifest(t *testing.T) {
	const want = "0123abcd  devvm.tar.gz\n"
	for _, tt := range []struct {
		name string
		data *string // nil leaves the manifest absent
		ok   bool
	}{
		{name: "exact", data: ptr(want), ok: true},
		{name: "missing", data: nil},
		{name: "empty", data: ptr("")},
		{name: "wrong digest", data: ptr("0123abce  devvm.tar.gz\n")},
		{name: "other file name", data: ptr("0123abcd  other.tar.gz\n")},
		{name: "no final newline", data: ptr("0123abcd  devvm.tar.gz")},
		{name: "trailing byte", data: ptr(want + "x")},
		{name: "second record", data: ptr(want + "ffff  devvm.tar.gz\n")},
		{name: "leading record", data: ptr("ffff  other\n" + want)},
		{name: "binary mode marker", data: ptr("0123abcd *devvm.tar.gz\n")},
		{name: "CRLF line ending", data: ptr("0123abcd  devvm.tar.gz\r\n")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "manifest")
			if tt.data != nil {
				if err := os.WriteFile(path, []byte(*tt.data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := matchesManifest(path, want); got != tt.ok {
				t.Errorf("matchesManifest = %t, want %t", got, tt.ok)
			}
		})
	}
	t.Run("directory", func(t *testing.T) {
		if matchesManifest(t.TempDir(), want) {
			t.Error("matchesManifest(directory) = true, want false")
		}
	})
}

func ptr(s string) *string { return &s }

// curlStub serves release assets from $STUB_ASSETS and fails like
// curl --fail for an asset that is not there.
const curlStub = `#!/bin/sh
PATH=/usr/bin:/bin
{
	pwd
	printf '%s\n' "$@"
	echo --
} >>"$STUB_LOG"
while [ $# -gt 1 ]; do
	[ "$1" != --output ] || output=$2
	shift
done
name=${1##*/}
if [ ! -f "$STUB_ASSETS/$name" ]; then
	echo "curl: (22) The requested URL returned error: 404" >&2
	exit 22
fi
cp "$STUB_ASSETS/$name" "$output"
`

// ghStub records how the verifier was run, then reports $STUB_GH_STATUS.
const ghStub = `#!/bin/sh
PATH=/usr/bin:/bin
{
	pwd
	printf '%s\n' "$@"
} >"$STUB_GH_CALL"
env >"$STUB_GH_ENV"
ls >"$STUB_GH_FILES"
if [ "$STUB_GH_STATUS" != 0 ]; then echo "gh: attestation rejected" >&2; fi
exit "$STUB_GH_STATUS"
`

// releaseRig is a stub curl and gh, and the assets a release publishes.
type releaseRig struct {
	bin, assets, log, ghCall, ghEnv, ghFiles string
}

func newReleaseRig(t *testing.T) *releaseRig {
	t.Helper()
	root := t.TempDir()
	r := &releaseRig{
		bin:     filepath.Join(root, "bin"),
		assets:  filepath.Join(root, "assets"),
		log:     filepath.Join(root, "curl.log"),
		ghCall:  filepath.Join(root, "gh.call"),
		ghEnv:   filepath.Join(root, "gh.env"),
		ghFiles: filepath.Join(root, "gh.files"),
	}
	for _, dir := range []string{r.bin, r.assets} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, script := range map[string]string{"curl": curlStub, "gh": ghStub} {
		if err := os.WriteFile(filepath.Join(r.bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Only the stubs are on PATH: no real curl, gh or sudo can run.
	t.Setenv("PATH", r.bin)
	t.Setenv("STUB_ASSETS", r.assets)
	t.Setenv("STUB_LOG", r.log)
	t.Setenv("STUB_GH_CALL", r.ghCall)
	t.Setenv("STUB_GH_ENV", r.ghEnv)
	t.Setenv("STUB_GH_FILES", r.ghFiles)
	// Only tests using private install paths opt into successful verification.
	t.Setenv("STUB_GH_STATUS", "1")
	return r
}

func (r *releaseRig) installer(t *testing.T) installer {
	t.Helper()
	i := hostInstaller()
	i.rootUID = os.Geteuid()
	i.path = r.bin
	i.lockPath = filepath.Join(t.TempDir(), "install.lock")
	i.stageDir = t.TempDir()
	i.downloadDir = t.TempDir()
	return i
}

func (r *releaseRig) publishRelease(t *testing.T) string {
	t.Helper()
	digest, err := checksum(strings.NewReader(archiveData))
	if err != nil {
		t.Fatal(err)
	}
	r.publish(t, archive, archiveData)
	r.publish(t, archive+".sha256", digest+"  "+archive+"\n")
	r.publish(t, provenance, "{}")
	return digest
}

func (r *releaseRig) stub(t *testing.T, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.bin, name), []byte("#!/bin/sh\nset -eu\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func assertEmpty(t *testing.T, dir string) {
	t.Helper()
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Errorf("expected empty directory %s, got %v, %v", dir, files, err)
	}
}

// publish adds a release asset.
func (r *releaseRig) publish(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.assets, name), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// lines returns the lines of a file a stub wrote, or nil if it never ran.
func lines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func TestFetch(t *testing.T) {
	t.Run("downloads into the work directory", func(t *testing.T) {
		r := newReleaseRig(t)
		r.publish(t, archive, archiveData)
		work := t.TempDir()
		if err := fetch(work, testTag, archive); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(work, archive))
		if err != nil || string(got) != archiveData {
			t.Errorf("downloaded archive = (%q, %v), want %q", got, err, archiveData)
		}
		call := lines(t, r.log)
		if len(call) < 2 || call[0] != work {
			t.Fatalf("curl call = %q, want it to run in %s", call, work)
		}
		args := call[1 : len(call)-1]
		if got, want := args[len(args)-1], "https://github.com/kurtb/safeclaude/releases/download/v1.2.3/devvm.tar.gz"; got != want {
			t.Errorf("URL = %q, want %q", got, want)
		}
		// The download must ignore curlrc, fail on HTTP errors and never
		// leave HTTPS, including across redirects.
		for _, want := range [][]string{
			{"--disable"}, {"--fail"}, {"--location"},
			{"--proto", "=https"}, {"--proto-redir", "=https"}, {"--output", archive},
		} {
			if !containsRun(args, want) {
				t.Errorf("curl arguments %q lack %q", args, want)
			}
		}
		if args[0] != "--disable" {
			t.Errorf("first curl argument = %q; --disable only takes effect first", args[0])
		}
	})
	t.Run("missing asset", func(t *testing.T) {
		newReleaseRig(t)
		work := t.TempDir()
		err := fetch(work, testTag, provenance)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 22 || !strings.HasPrefix(err.Error(), "download release-provenance.json: ") {
			t.Errorf("fetch error = %v, want curl's exit status 22 with the asset named", err)
		}
	})
	t.Run("curl not installed", func(t *testing.T) {
		newReleaseRig(t)
		t.Setenv("PATH", t.TempDir())
		if err := fetch(t.TempDir(), testTag, archive); !errors.Is(err, exec.ErrNotFound) {
			t.Errorf("fetch error = %v, want exec.ErrNotFound", err)
		}
	})
}

// containsRun reports whether want appears in args as consecutive elements.
func containsRun(args, want []string) bool {
	for i := 0; i+len(want) <= len(args); i++ {
		if slices.Equal(args[i:i+len(want)], want) {
			return true
		}
	}
	return false
}

func TestSudoCommand(t *testing.T) {
	const verifier = "verifier binary"
	cmd := sudoCommand(strings.NewReader(verifier+"trailing bytes"), int64(len(verifier)),
		strings.NewReader(archiveData), testDigest, testTag, archiveDigest)
	want := []string{
		"sudo", "--", "/bin/bash", "-c", rootBridge, "devvm-install",
		strconv.Itoa(len(verifier)), testDigest + "  verifier", "__apply", testTag, archiveDigest,
	}
	if !slices.Equal(cmd.Args, want) {
		t.Errorf("sudo arguments = %q, want %q", cmd.Args, want)
	}
	// Root reads exactly the verifier, then the archive, from one stream.
	stream, err := io.ReadAll(cmd.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(stream), verifier+archiveData; got != want {
		t.Errorf("stream to root = %q, want %q", got, want)
	}
	if cmd.Env != nil {
		t.Errorf("sudo environment = %q, want the caller's", cmd.Env)
	}
}

func TestRootBridgeUsesSystemPath(t *testing.T) {
	i := hostInstaller()
	if i.rootUID != 0 || i.path != systemPath || i.lockPath != "/run/devvm-release-install.lock" ||
		i.stageDir != "/var/lib" || i.downloadDir != "/tmp" {
		t.Fatal("unexpected release installer privileges or paths")
	}
	// Root must not resolve mktemp, head or sha256sum through the caller's PATH.
	if !strings.Contains(rootBridge, "\nexport PATH="+systemPath+"\n") {
		t.Error("the root bridge does not set the system PATH")
	}
	for _, dir := range strings.Split(systemPath, ":") {
		if !filepath.IsAbs(dir) {
			t.Errorf("system PATH entry %q is not absolute", dir)
		}
	}
}

func TestInstallReleaseStopsBeforeApplying(t *testing.T) {
	digest, err := checksum(strings.NewReader(archiveData))
	if err != nil {
		t.Fatal(err)
	}
	manifest := digest + "  " + archive + "\n"
	for _, tt := range []struct {
		name     string
		assets   map[string]string
		wantErr  string
		wantExit int  // exit status of the failed child the error wraps
		verified bool // the provenance verifier ran
	}{
		{
			name: "missing archive", wantExit: 22,
			wantErr: "download devvm.tar.gz: exit status 22",
		},
		{
			name: "missing checksum", assets: map[string]string{archive: archiveData}, wantExit: 22,
			wantErr: "download devvm.tar.gz.sha256: exit status 22",
		},
		{
			name:    "checksum of another archive",
			assets:  map[string]string{archive: "tampered archive\n", archive + ".sha256": manifest, provenance: "{}"},
			wantErr: "SafeClaude v1.2.3 archive checksum verification failed",
		},
		{
			name:    "checksum for another file name",
			assets:  map[string]string{archive: archiveData, archive + ".sha256": digest + "  other.tar.gz\n", provenance: "{}"},
			wantErr: "SafeClaude v1.2.3 archive checksum verification failed",
		},
		{
			name:    "checksum with trailing data",
			assets:  map[string]string{archive: archiveData, archive + ".sha256": manifest + manifest, provenance: "{}"},
			wantErr: "SafeClaude v1.2.3 archive checksum verification failed",
		},
		{
			name:    "empty checksum",
			assets:  map[string]string{archive: archiveData, archive + ".sha256": "", provenance: "{}"},
			wantErr: "SafeClaude v1.2.3 archive checksum verification failed",
		},
		{
			name:   "missing provenance",
			assets: map[string]string{archive: archiveData, archive + ".sha256": manifest}, wantExit: 22,
			wantErr: "could not download SafeClaude v1.2.3 release provenance (unsigned releases cannot be installed with this script): download release-provenance.json: exit status 22",
		},
		{
			name:   "provenance rejected",
			assets: map[string]string{archive: archiveData, archive + ".sha256": manifest, provenance: "{}"}, wantExit: 1,
			wantErr:  "SafeClaude v1.2.3 archive provenance verification failed (no host changes were made): exit status 1",
			verified: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newReleaseRig(t)
			for name, data := range tt.assets {
				r.publish(t, name, data)
			}
			i := r.installer(t)
			err := i.installRelease(testTag, testCommit, testDigest)
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("installRelease error = %v, want %q", err, tt.wantErr)
			}
			var exit *exec.ExitError
			if got := errors.As(err, &exit); got != (tt.wantExit != 0) || got && exit.ExitCode() != tt.wantExit {
				t.Errorf("installRelease error %v wraps exit status %v, want %d", err, exit, tt.wantExit)
			}
			if got := lines(t, r.ghCall) != nil; got != tt.verified {
				t.Errorf("provenance verifier ran = %t, want %t", got, tt.verified)
			}
			assertEmpty(t, i.downloadDir)
			assertEmpty(t, filepath.Dir(i.lockPath))
		})
	}
}

func TestInstallReleaseVerifiesProvenance(t *testing.T) {
	r := newReleaseRig(t)
	r.publishRelease(t)
	// A token would let gh trust an attacker-chosen host or account.
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		t.Setenv(key, "dummy-token")
	}
	t.Setenv("GH_CONFIG_DIR", "/caller/gh")
	t.Setenv("GH_PROMPT_DISABLED", "")
	t.Setenv("DEVVM_TEST_KEPT", "kept")

	i := r.installer(t)
	if err := i.installRelease(testTag, testCommit, testDigest); err == nil {
		t.Fatal("installRelease = nil with a failing verifier")
	}
	call := lines(t, r.ghCall)
	if len(call) == 0 {
		t.Fatal("the provenance verifier did not run")
	}
	work, args := call[0], call[1:]
	want := []string{
		"attestation", "verify", "devvm.tar.gz", "--hostname", "github.com",
		"--bundle", "release-provenance.json", "--repo", "kurtb/safeclaude", "--source-ref", "refs/heads/main",
		"--source-digest", testCommit, "--signer-workflow", "kurtb/safeclaude/.github/workflows/release.yml",
		"--deny-self-hosted-runners",
	}
	if !slices.Equal(args, want) {
		t.Errorf("verifier arguments = %q, want %q", args, want)
	}
	// The relative archive and bundle names resolve in the download directory.
	if !strings.HasPrefix(work, filepath.Join(i.downloadDir, "devvm-release-")) {
		t.Errorf("verifier ran in %q, want the download directory", work)
	}
	if got, want := lines(t, r.ghFiles), []string{archive, archive + ".sha256", provenance}; !slices.Equal(got, want) {
		t.Errorf("download directory held %q, want %q", got, want)
	}

	env := lines(t, r.ghEnv)
	value := func(key string) []string {
		var values []string
		for _, entry := range env {
			if v, ok := strings.CutPrefix(entry, key+"="); ok {
				values = append(values, v)
			}
		}
		return values
	}
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if got := value(key); len(got) != 0 {
			t.Errorf("verifier environment holds %s", key)
		}
	}
	if strings.Contains(strings.Join(env, "\n"), "dummy-token") {
		t.Error("verifier environment holds a token value")
	}
	// exec passes the last duplicate, so the caller's GH_CONFIG_DIR loses.
	if got, want := value("GH_CONFIG_DIR"), []string{filepath.Join(work, "gh")}; !slices.Equal(got, want) {
		t.Errorf("verifier GH_CONFIG_DIR = %q, want %q", got, want)
	}
	if got, want := value("GH_PROMPT_DISABLED"), []string{"1"}; !slices.Equal(got, want) {
		t.Errorf("verifier GH_PROMPT_DISABLED = %q, want %q", got, want)
	}
	if got, want := value("DEVVM_TEST_KEPT"), []string{"kept"}; !slices.Equal(got, want) {
		t.Errorf("verifier DEVVM_TEST_KEPT = %q, want %q: unrelated variables must pass through", got, want)
	}
}

func TestDownloadFileFailures(t *testing.T) {
	for _, tt := range []struct {
		name, failure string
	}{
		{"work directory", "create release download directory"},
		{"missing archive", "open release archive"},
		{"unreadable archive", "hash release archive"},
		{"non-seekable archive", "rewind release archive"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newReleaseRig(t)
			i := r.installer(t)
			r.publishRelease(t)
			t.Setenv("STUB_GH_STATUS", "0")
			downloadDir := i.downloadDir
			if tt.name == "work directory" {
				i.downloadDir = filepath.Join(downloadDir, "missing")
			}
			i.openFile = func(path string, flags int, mode os.FileMode) (*os.File, error) {
				if filepath.Base(path) != archive {
					t.Fatalf("unexpected open: %s", path)
				}
				switch tt.name {
				case "missing archive":
					return nil, os.ErrNotExist
				case "unreadable archive":
					return os.Open(filepath.Dir(path))
				default:
					reader, writer, err := os.Pipe()
					if err != nil {
						t.Fatal(err)
					}
					if _, err := writer.WriteString(archiveData); err != nil {
						t.Fatal(err)
					}
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
					return reader, nil
				}
			}
			err := i.installRelease(testTag, testCommit, testDigest)
			if err == nil || !strings.Contains(err.Error(), tt.failure) {
				t.Fatalf("installRelease = %v, want %q", err, tt.failure)
			}
			if verified := lines(t, r.ghCall) != nil; verified != (tt.name == "non-seekable archive") {
				t.Errorf("provenance verifier ran = %t", verified)
			}
			assertEmpty(t, downloadDir)
		})
	}
}

func TestRunRelease(t *testing.T) {
	for _, tt := range []struct {
		name, ghStatus, sudoStatus string
		wantCode                   int
		wantStderr                 string
	}{
		{"verified", "0", "0", 0, ""},
		{"wrapped verifier status", "7", "0", 7, "gh: attestation rejected\nSafeClaude v1.2.3 archive provenance verification failed (no host changes were made): exit status 7\n"},
		{"bare sudo status", "0", "21", 21, "sudo: refused\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newReleaseRig(t)
			i := r.installer(t)
			i.rootUID = os.Geteuid() + 1
			digest := r.publishRelease(t)
			t.Setenv("STUB_GH_STATUS", tt.ghStatus)
			t.Setenv("STUB_SUDO_STATUS", tt.sudoStatus)
			t.Setenv("STUB_DIGEST", digest)
			r.stub(t, "sudo", `
test "$8" = __apply
test "$9" = v1.2.3
test "${10}" = "$STUB_DIGEST"
/usr/bin/head -c "$6" > "$STUB_ASSETS/verifier"
/usr/bin/cat > "$STUB_ASSETS/stream"
if [ "$STUB_SUDO_STATUS" != 0 ]; then echo "sudo: refused" >&2; fi
exit "$STUB_SUDO_STATUS"
`)
			stderr, err := os.CreateTemp(t.TempDir(), "stderr")
			if err != nil {
				t.Fatal(err)
			}
			old := os.Stderr
			os.Stderr = stderr
			code := i.run([]string{testTag, testCommit, testDigest})
			os.Stderr = old
			if err := stderr.Close(); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(stderr.Name())
			if err != nil || code != tt.wantCode || string(got) != tt.wantStderr {
				t.Fatalf("run = %d, stderr = %q (%v), want %d and %q", code, got, err, tt.wantCode, tt.wantStderr)
			}
			assertEmpty(t, i.downloadDir)
			stream, err := os.ReadFile(filepath.Join(r.assets, "stream"))
			if tt.ghStatus != "0" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("sudo received unverified archive")
				}
				return
			}
			if err != nil || string(stream) != archiveData {
				t.Fatalf("archive after verifier prefix = %q (%v)", stream, err)
			}
			prefix, err := os.ReadFile(filepath.Join(r.assets, "verifier"))
			if err != nil {
				t.Fatal(err)
			}
			self, err := os.ReadFile("/proc/self/exe")
			if err != nil || !bytes.Equal(prefix, self) {
				t.Fatalf("verifier prefix differs from running executable: %v", err)
			}
		})
	}
}

func TestClean(t *testing.T) {
	t.Run("cleanup failure preserves the install error", func(t *testing.T) {
		want := errors.New("install failed")
		err := want
		clean(&err, filepath.Join(t.TempDir(), "invalid\x00path"))
		var pathErr *os.PathError
		if !errors.Is(err, want) || !errors.As(err, &pathErr) {
			t.Fatalf("clean = %v, want install and cleanup errors", err)
		}
	})
	t.Run("removes the directory and keeps the error", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "work")
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		want := errors.New("install failed")
		err := want
		clean(&err, dir)
		if err != want {
			t.Errorf("error after clean = %v, want it unchanged", err)
		}
		if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("stat %s = %v, want it removed", dir, statErr)
		}
	})
	t.Run("missing directory is not an error", func(t *testing.T) {
		var err error
		clean(&err, filepath.Join(t.TempDir(), "absent"))
		if err != nil {
			t.Errorf("clean(absent) set %v", err)
		}
	})
}

func TestCloseFileReportsFailure(t *testing.T) {
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	want := errors.New("install failed")
	got := want
	closeFile(&got, file)
	if !errors.Is(got, want) || !errors.Is(got, os.ErrClosed) {
		t.Errorf("error after a failed close = %v, want both %v and %v", got, want, os.ErrClosed)
	}
}

package guest

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifySHA256(t *testing.T) {
	const payload = "release payload"
	for _, tc := range []struct {
		name, digest string
		wantErr      string
	}{
		{name: "match", digest: sha(payload)},
		{name: "upper-case digest", digest: strings.ToUpper(sha(payload))},
		{name: "other payload", digest: sha("other"), wantErr: "SHA-256 mismatch for artifact"},
		{name: "truncated digest", digest: sha(payload)[:32], wantErr: "SHA-256 mismatch for artifact"},
		{name: "padded digest", digest: sha(payload) + " ", wantErr: "SHA-256 mismatch for artifact"},
		{name: "empty digest", wantErr: "SHA-256 mismatch for artifact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "artifact")
			put(t, path, payload, 0600)
			err := verifySHA256(path, tc.digest)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Errorf("verifySHA256 = %v; want %q", err, tc.wantErr)
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		err := verifySHA256(filepath.Join(t.TempDir(), "absent"), sha(payload))
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("verifySHA256 = %v; want a not-exist error", err)
		}
	})
	t.Run("directory", func(t *testing.T) {
		if err := verifySHA256(t.TempDir(), sha("")); err == nil {
			t.Error("verifySHA256 accepted a directory")
		}
	})
}

func TestVerifyManifestSelectsOneDigest(t *testing.T) {
	const payload = "tool payload"
	good := sha(payload)
	for _, tc := range []struct {
		name, manifest string
		wantErr        string
	}{
		{name: "among other artifacts", manifest: sha("a") + "  tool-arm64\n" + good + "  tool\n" + sha("b") + "  tool.sig\n"},
		{name: "no trailing newline", manifest: good + "  tool"},
		{name: "CRLF line endings", manifest: good + "  tool\r\n"},
		{name: "comments and blank lines", manifest: "# SHA-256 sums\n\n" + good + " *tool\n\nsigned by release\n"},
		{name: "upper-case digest", manifest: strings.ToUpper(good) + "  tool\n"},
		{name: "empty manifest", wantErr: "no matching digest in manifest"},
		{name: "digest only", manifest: good + "\n", wantErr: "no matching digest in manifest"},
		{name: "name is a prefix", manifest: good + "  tool.tar.gz\n", wantErr: "no matching digest in manifest"},
		{name: "name in a directory", manifest: good + "  dist/tool\n", wantErr: "no matching digest in manifest"},
		{name: "extra field", manifest: good + "  tool  extra\n", wantErr: "no matching digest in manifest"},
		{name: "listed twice", manifest: good + "  tool\n" + good + "  ./tool\n", wantErr: "more than one digest in manifest"},
		{name: "conflicting digests", manifest: sha("evil") + "  tool\n" + good + "  tool\n", wantErr: "more than one digest in manifest"},
		{name: "wrong digest", manifest: sha("evil") + "  tool\n", wantErr: "SHA-256 mismatch for tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			artifact, manifest := filepath.Join(dir, "tool"), filepath.Join(dir, "sums")
			put(t, artifact, payload, 0600)
			put(t, manifest, tc.manifest, 0600)
			err := verifyManifest(artifact, manifest)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Errorf("verifyManifest = %v; want %q", err, tc.wantErr)
			}
		})
	}

	t.Run("missing manifest", func(t *testing.T) {
		dir := t.TempDir()
		put(t, filepath.Join(dir, "tool"), payload, 0600)
		if err := verifyManifest(filepath.Join(dir, "tool"), filepath.Join(dir, "sums")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("verifyManifest = %v; want a not-exist error", err)
		}
	})
	t.Run("missing artifact", func(t *testing.T) {
		dir := t.TempDir()
		put(t, filepath.Join(dir, "sums"), good+"  tool\n", 0600)
		if err := verifyManifest(filepath.Join(dir, "tool"), filepath.Join(dir, "sums")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("verifyManifest = %v; want a not-exist error", err)
		}
	})
}

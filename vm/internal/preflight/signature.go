package preflight

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The optional CRC24 is a final line with four encoded characters.
// Base64 padding can also start a line in a wrapped key.
var armorChecksum = regexp.MustCompile(`\n=[A-Za-z0-9+/]{4}\s*$`)

// gpgv 2.2 requires a binary keyring. APT accepts multiple armored blocks,
// including an inline Signed-By key with deb822 dot-encoded blank lines.
func dearmor(data []byte) ([]byte, error) {
	if !bytes.Contains(data, []byte("-----BEGIN PGP")) {
		return data, nil
	}
	const begin = "-----BEGIN PGP PUBLIC KEY BLOCK-----"
	const end = "-----END PGP PUBLIC KEY BLOCK-----"
	var result []byte
	blocks := strings.Split(strings.ReplaceAll(string(data), "\r", ""), begin)
	for _, block := range blocks[1:] {
		body, _, ok := strings.Cut(block, end)
		_, encoded, header := strings.Cut(body, "\n\n")
		if !ok || !header {
			return nil, errors.New("invalid armored APT key")
		}
		encoded = armorChecksum.ReplaceAllString(encoded, "")
		key, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(encoded), ""))
		if err != nil {
			return nil, err
		}
		result = append(result, key...)
	}
	return result, nil
}

func (m *metadata) writeKeyring(keyring, signedBy string) error {
	var keys []byte
	var files []string
	if strings.Contains(signedBy, "BEGIN PGP") {
		inline, err := dearmor([]byte(signedBy))
		if err != nil {
			return err
		}
		keys = inline
	} else {
		files = strings.Fields(strings.ReplaceAll(signedBy, ",", " "))
	}
	global := []string{m.trusted}
	if m.parts != "" {
		entries, err := os.ReadDir(m.parts)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, entry := range entries {
			global = append(global, filepath.Join(m.parts, entry.Name()))
		}
	}
	for _, path := range global {
		if ext := filepath.Ext(path); ext == ".gpg" || ext == ".asc" {
			files = append(files, path)
		}
	}
	for _, path := range files {
		if !filepath.IsAbs(path) {
			continue // Signed-By may list fingerprints as well as paths.
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		key, err := dearmor(data)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		keys = append(keys, key...)
	}
	return os.WriteFile(keyring, keys, 0600)
}

func (m *metadata) verifyZabbly(ctx context.Context, t target, signedBy string) (err error) {
	home, err := os.MkdirTemp("", "devvm-apt-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(home)) }()
	keyring := filepath.Join(home, "keyring.gpg")
	if err := m.writeKeyring(keyring, signedBy); err != nil {
		return err
	}
	return m.verifyRelease(ctx, t, keyring, "Zabbly", m.zabblyKey)
}

func (m *metadata) verifyRelease(ctx context.Context, t target, keyring, publisher, wanted string) error {
	inline := strings.TrimSuffix(t.release, "Release") + "InRelease"
	args := []string{"--homedir", filepath.Dir(keyring), "--status-fd", "1", "--keyring", keyring}
	if _, err := os.Stat(inline); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(t.release); err != nil {
			return fmt.Errorf("no Release file for %s in the APT lists; run sudo apt update: %w", t.base, err)
		}
		args = append(args, t.release+".gpg", t.release)
	} else {
		args = append(args, inline)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	status, err := m.output(ctx, "gpgv", args...)
	// A Release may carry additional signatures from unavailable keys.
	// gpgv reports a nonzero status in this case even with a valid signer.
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 2 && strings.Contains(status, "[GNUPG:] NO_PUBKEY ")) {
		return fmt.Errorf("%s is not signed by the %s archive key: %w", t.base, publisher, err)
	}
	if !signedBy(status, wanted) {
		return fmt.Errorf("%s is not signed by the %s archive key", t.base, publisher)
	}
	return nil
}

func signedBy(status, wanted string) bool {
	good, matched := false, false
	for line := range strings.Lines(status) {
		words := strings.Fields(line)
		if len(words) < 2 || words[0] != "[GNUPG:]" {
			continue
		}
		switch words[1] {
		case "BADSIG":
			return false
		case "NEWSIG":
			good = false
		case "GOODSIG":
			good = true
		case "VALIDSIG":
			// The last field is the primary fingerprint even for a signing subkey.
			if good && len(words) >= 12 && (wanted == "" || words[len(words)-1] == wanted) {
				matched = true
			}
		}
	}
	return matched
}

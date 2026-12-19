package main

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestRootBridge(t *testing.T) {
	const verifier = `#!/bin/bash
set -eu
[[ $(stat -c %a .) == 700 && $(stat -c %a "$0") == 700 ]]
printf '%s\n' "$@"
cat
`
	digest, err := checksum(strings.NewReader(verifier))
	if err != nil {
		t.Fatal(err)
	}
	const tag = "v1.2.3"
	archiveDigest := strings.Repeat("a", 64)
	archiveBytes := bytes.Repeat([]byte{0x1f, 0x8b, 0, '\n', 0xff}, 20000)
	for _, tt := range []struct {
		name        string
		size        int64
		digest      string
		wantFailure bool
	}{
		{"exact prefix", int64(len(verifier)), digest, false},
		{"changed verifier", int64(len(verifier)), strings.Repeat("0", 64), true},
		{"short prefix", int64(len(verifier) - 1), digest, true},
		{"archive byte in prefix", int64(len(verifier) + 1), digest, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stage := t.TempDir()
			cmd := sudoCommand(strings.NewReader(verifier), tt.size, bytes.NewReader(archiveBytes), tt.digest, tag, archiveDigest)
			// Run the fixed bridge unprivileged with a private staging parent.
			// The native installer matrix exercises real sudo on both architectures.
			args := cmd.Args[3:]
			args[1] = strings.Replace(rootBridge, "mktemp -d /var/lib/", `mktemp -d "$TEST_STAGE"/`, 1)
			if args[1] == rootBridge {
				t.Fatal("could not redirect verifier staging to the test directory")
			}
			bridge := exec.Command("/bin/bash", args...)
			bridge.Env = append(os.Environ(), "TEST_STAGE="+stage)
			bridge.Stdin = cmd.Stdin
			out, err := bridge.CombinedOutput()
			if tt.wantFailure {
				if err == nil || len(out) != 0 {
					t.Fatalf("expected silent checksum rejection, got %v, %d output bytes", err, len(out))
				}
			} else {
				if err != nil {
					t.Fatalf("bridge: %v: %.256s", err, out)
				}
				want := append([]byte("__apply\n"+tag+"\n"+archiveDigest+"\n"), archiveBytes...)
				if !bytes.Equal(out, want) {
					t.Fatal("apply arguments or archive stream changed")
				}
			}
			if entries, err := os.ReadDir(stage); err != nil || len(entries) != 0 {
				t.Fatalf("stage after bridge exit: %v, %v", entries, err)
			}
		})
	}
}

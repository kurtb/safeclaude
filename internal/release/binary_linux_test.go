package release

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallBinary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"success", 0}, {"installer failure", 23}, {"missing image", 1}, {"unprivileged", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := newReleaseRig(t).installer(t)
			switch tc.name {
			case "missing image":
				i.executable = filepath.Join(t.TempDir(), "missing")
			case "unprivileged":
				i.rootUID++
			}
			called := false
			got := i.installBinary(testTag, func(dir string, args []string, out, stderr io.Writer) int {
				called = true
				if len(args) != 2 || args[0] != dir || args[1] != "devvm install" {
					t.Fatalf("host invocation = %q", args)
				}
				for _, file := range []string{"devvm", "proxy/haproxy.cfg", "allowlist.conf", "guest-tools.sh"} {
					source := filepath.Join("../../vm", file)
					if file == "devvm" {
						source = "/proc/self/exe"
					}
					want, err := os.ReadFile(source)
					if err != nil {
						t.Fatal(err)
					}
					data, err := os.ReadFile(filepath.Join(dir, file))
					if err != nil || !bytes.Equal(data, want) {
						t.Fatalf("incorrect staged %s: %v", file, err)
					}
				}
				return tc.status
			})
			if got != tc.status || called != (tc.status != 1) {
				t.Fatalf("status = %d, host called = %v", got, called)
			}
			assertEmpty(t, i.stageDir)
			version, err := os.ReadFile(i.lockPath)
			if tc.name == "unprivileged" {
				if !os.IsNotExist(err) {
					t.Fatal("unprivileged install touched the lock")
				}
				return
			}
			want := ""
			if tc.status == 0 {
				want = testTag + "\n"
			}
			if err != nil || string(version) != want {
				t.Fatalf("remembered version = %q, %v", version, err)
			}
		})
	}
}

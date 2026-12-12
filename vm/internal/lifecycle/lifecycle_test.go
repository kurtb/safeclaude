package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const testVM = "devvm-lifecycle-0123abcd"

func TestImageSignalExitCode(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			parent, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			ctx, stop := imageBuildContext(parent)
			defer stop()
			if err := syscall.Kill(os.Getpid(), sig); err != nil {
				t.Fatal(err)
			}
			<-ctx.Done()
			var err interface{ ExitCode() int }
			if got := context.Cause(ctx); !errors.As(got, &err) || err.ExitCode() != 128+int(sig) {
				t.Fatalf("cancel cause = %v, want exit %d", got, 128+int(sig))
			}
		})
	}
}

func stubIncus(t *testing.T, script string) (string, func() string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "incus")
	log := filepath.Join(dir, "calls")
	writeFile(t, path, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$INCUS_TEST_LOG\"\n"+script, 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("INCUS_TEST_LOG", log)
	return path, func() string {
		t.Helper()
		out, err := os.ReadFile(log)
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
}

func writeFile(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

func TestRunLifecycle(t *testing.T) {
	for _, tt := range []struct {
		name, verb, script   string
		args                 []string
		calls, stdout, error string
		exit                 int
	}{
		{
			name: "stop exit status", verb: "stop",
			script: "echo stopped; exit 17",
			calls:  "stop " + testVM + "\n", stdout: "stopped\n", exit: 17,
		},
		{
			name: "snapshot with label", verb: "snapshot", args: []string{"day-1.v2"},
			script: `test -z "$(cat)"`,
			calls:  "snapshot create " + testVM + " day-1.v2\n",
		},
		{
			name: "snapshot without label", verb: "snapshot",
			error: "missing or invalid snapshot label",
		},
		{
			name: "shell as dev", verb: "shell", script: "exit 0",
			calls: "exec " + testVM + " -- id -u dev\nexec " + testVM + " -- su - dev\n",
		},
		{
			name: "remove VM and owned bridge", verb: "rm",
			script: "if [ \"$2\" = get ]; then echo " + testVM + "; fi",
			calls: "info " + testVM + "\ndelete -f " + testVM + "\n" +
				"network show dvmp-0123abcd\nnetwork get dvmp-0123abcd user.devvm.owner\nnetwork delete dvmp-0123abcd\n",
		},
		{
			name: "remove leaves unrelated bridge", verb: "rm",
			script: "if [ \"$2\" = get ]; then echo other-project; fi",
			calls: "info " + testVM + "\ndelete -f " + testVM + "\n" +
				"network show dvmp-0123abcd\nnetwork get dvmp-0123abcd user.devvm.owner\n",
			error: "leaving bridge dvmp-0123abcd owned by another project",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, log := stubIncus(t, tt.script)
			var stdout, stderr bytes.Buffer
			args := append([]string{tt.verb, testVM, "", t.TempDir()}, tt.args...)
			err := Run(t.Context(), args, strings.NewReader("caller stdin"), &stdout, &stderr)
			switch {
			case tt.exit != 0:
				var sub *exec.ExitError
				if !errors.As(err, &sub) || sub.ExitCode() != tt.exit {
					t.Fatalf("error = %v, want exit %d", err, tt.exit)
				}
			case tt.error != "":
				if err == nil || !strings.Contains(err.Error(), tt.error) {
					t.Fatalf("error = %v, want %q", err, tt.error)
				}
			case err != nil:
				t.Fatalf("Run: %v (%s)", err, &stderr)
			}
			if got := log(); got != tt.calls {
				t.Errorf("Incus calls:\n%s\nwant:\n%s", got, tt.calls)
			}
			if got := stdout.String(); got != tt.stdout {
				t.Errorf("stdout = %q, want %q", got, tt.stdout)
			}
		})
	}
}

func TestCreateUsesCompatibleLocalPrivateBase(t *testing.T) {
	fingerprint := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, disk, remote, public string
		useBase                    bool
	}{
		{"default", "", "local", "false", true},
		{"minimum", "10240MiB", "local", "false", true},
		{"too small", "9GiB", "local", "false", false},
		{"SI units", "10GB", "local", "false", false},
		{"public image", "", "local", "true", false},
		{"different remote", "", "other", "false", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DEVVM_DISK", tt.disk)
			data := fmt.Sprintf(`[{"type":"virtual-machine","fingerprint":"%s","public":%s,"aliases":[{"name":"%s"}],"properties":{"devvm.base":"%s"}}]`,
				fingerprint, tt.public, baseAlias, baseAlias)
			path, log := stubIncus(t, fmt.Sprintf(`
case "$1" in
  info) exit 1 ;;
  remote) echo %s ;;
  image) echo '%s' ;;
  init) exit 0 ;;
  *) exit 2 ;;
esac
`, tt.remote, data))
			d := driver{ctx: t.Context(), incusPath: path, name: testVM, stdout: io.Discard, stderr: io.Discard}
			if err := d.createIfAbsent("dvmp-0123abcd"); err != nil {
				t.Fatal(err)
			}
			wantImage := ubuntuImage
			if tt.useBase {
				wantImage = "local:" + fingerprint
			}
			want := "init " + wantImage + " " + testVM + " --vm "
			if got := log(); !strings.Contains(got, want) || !strings.Contains(got, "boot.autostart=false --network dvmp-0123abcd") {
				t.Errorf("Incus calls = %q, want %q with stopped project-network init", got, want)
			}
		})
	}
}

func TestPublishReplacesAliasInPlace(t *testing.T) {
	fingerprint := strings.Repeat("b", 64)
	path, log := stubIncus(t, fmt.Sprintf(`
case "$1" in
  publish) echo 'Instance published with fingerprint: %s' ;;
  project) echo 'a+b' ;;
  query) exit 0 ;;
  *) exit 2 ;;
esac
`, fingerprint))
	var stdout bytes.Buffer
	d := driver{ctx: t.Context(), incusPath: path, name: testVM, stdout: &stdout, stderr: io.Discard}
	old := strings.Repeat("a", 64)
	if err := d.publishBaseImage(old); err != nil {
		t.Fatal(err)
	}
	want := "query -X PATCH -d {\"target\":\"" + fingerprint + "\"} local:/1.0/images/aliases/" + baseAlias + "?project=a%2Bb"
	if calls := log(); !strings.Contains(calls, want) || strings.Contains(calls, "alias delete") {
		t.Errorf("Incus calls = %q, want %q", calls, want)
	}
	if !strings.Contains(stdout.String(), "Previous image retained at "+old) {
		t.Errorf("unexpected stdout: %s", &stdout)
	}
}

func TestGuestInstallStreamsOnlyGuestExecutable(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "devvm-guest"), "guest distribution asset", 0o755)
	writeFile(t, filepath.Join(dir, "other-file"), "not a guest distribution asset", 0o600)
	payload, err := openGuestBinary(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { payload.Close() })
	path, log := stubIncus(t, "cat")
	var stdout bytes.Buffer
	d := driver{ctx: t.Context(), incusPath: path, name: testVM, stdout: &stdout, stderr: io.Discard,
		stdin: strings.NewReader("caller stdin")}
	if err := d.installGuestBase(payload); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); got != "guest distribution asset" {
		t.Errorf("guest payload = %q", got)
	}
	if got := log(); !strings.Contains(got, "exec "+testVM+" -T -- bash -ceu ") ||
		!strings.Contains(got, `"$stage/devvm-guest" setup`) {
		t.Errorf("unexpected Incus calls: %s", got)
	}
}

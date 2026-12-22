package guest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditorSetupPreconditions(t *testing.T) {
	valid := "ssh-ed25519 " + strings.Repeat("A", 68)
	for _, tc := range []struct {
		name, key string
		euid      int
		noDev     bool
		want      string
	}{
		{name: "not root", key: valid, euid: 1000, want: "run editor setup as root in the VM"},
		{name: "dev user missing", key: valid, noDev: true, want: "missing dev user"},
		{name: "empty key", want: "invalid editor public key"},
		{name: "key with comment", key: valid + " dev@host", want: "invalid editor public key"},
		{name: "key with options", key: `command="/bin/sh" ` + valid, want: "invalid editor public key"},
		{name: "second key on a new line", key: valid + "\n" + valid, want: "invalid editor public key"},
		{name: "RSA key", key: "ssh-rsa " + strings.Repeat("A", 68), want: "invalid editor public key"},
		{name: "short key", key: "ssh-ed25519 " + strings.Repeat("A", 67), want: "invalid editor public key"},
		{name: "long key", key: "ssh-ed25519 " + strings.Repeat("A", 69), want: "invalid editor public key"},
		{name: "not base64", key: "ssh-ed25519 " + strings.Repeat("A", 67) + "=", want: "invalid editor public key"},
		{name: "tab separator", key: "ssh-ed25519\t" + strings.Repeat("A", 68), want: "invalid editor public key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, _ := sampleGuest(t)
			g.euid = tc.euid
			if tc.noDev {
				stub(t, g, "id", `echo "id: 'dev': no such user" >&2; exit 1`)
			} else {
				stub(t, g, "id", `test "$*" = dev`)
			}
			stub(t, g, "systemctl", `echo "$*" >>"$HOME/systemctl"; exit 0`)
			if err := g.dispatch(t.Context(), []string{"editor-setup", tc.key}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("editorSetup = %v; want %q", err, tc.want)
			}
			if calls := lines(t, filepath.Join(g.home, "systemctl")); calls != nil {
				t.Errorf("systemctl ran before the refusal: %q", calls)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q; it is reserved for the host key", stdout.String())
			}
		})
	}
}

func TestEditorRejectsActiveSSHService(t *testing.T) {
	g, stdout, stderr := sampleGuest(t)
	g.euid = 0
	stub(t, g, "id", `test "$*" = dev`)
	stub(t, g, "systemctl", `echo "$*" >>"$HOME/systemctl"; test "$*" = "is-active --quiet ssh.service"`)
	err := g.editorSetup(t.Context(), "ssh-ed25519 "+strings.Repeat("A", 68))
	if err == nil || !strings.Contains(err.Error(), "guest ssh.service already active") {
		t.Fatalf("editorSetup = %v; want the active service rejected", err)
	}
	// Nothing may be masked or installed once a network listener is found.
	if got, want := read(t, filepath.Join(g.home, "systemctl")), "is-active --quiet ssh.socket\nis-active --quiet ssh.service\n"; got != want {
		t.Errorf("systemctl calls = %q; want %q", got, want)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Errorf("output before the refusal: stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}

func TestConfigureEditor(t *testing.T) {
	const authorized = "etc/ssh/devvm_authorized_keys"
	const tmpfiles = "etc/tmpfiles.d/devvm-sshd.conf"
	key := "ssh-ed25519 " + strings.Repeat("A", 68)
	for _, tc := range []struct {
		name, fail, block, want string
		existing                bool
	}{
		{name: "first setup"},
		{name: "existing installation", existing: true},
		{name: "mask", fail: "systemctl mask"},
		{name: "package index", fail: "apt-get update"},
		{name: "package install", fail: "apt-get install"},
		{name: "generate host key", fail: "ssh-keygen -q"},
		{name: "inspect key", block: editorHostKey, want: editorHostKey},
		{name: "write tmpfiles", block: tmpfiles, want: tmpfiles},
		{name: "apply tmpfiles", fail: "systemd-tmpfiles"},
		{name: "write authorized keys", block: authorized, want: authorized},
		{name: "write config", block: editorConfig, want: editorConfig},
		{name: "check config", fail: "sshd -t"},
		{name: "extract host key", fail: "ssh-keygen -y"},
		{name: "empty host key", want: "ssh-keygen did not return a public key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, out, stderr := sampleGuest(t)
			root := t.TempDir()
			makeDir(t, filepath.Join(root, "etc/ssh"))
			makeDir(t, filepath.Join(root, "etc/tmpfiles.d"))
			g.euid = 0
			g = hostTools(t, g).withEnv("ROOT="+root, "FAIL_AT="+tc.fail)
			stub(t, g, "id", "test \"$1\" = dev")
			stub(t, g, "systemctl", logProvision+`
test "$*" = "mask ssh.socket ssh.service"
echo masked > "$HOME/masked"`)
			stub(t, g, "systemd-tmpfiles", logProvision+`test "$*" = "--create $ROOT/etc/tmpfiles.d/devvm-sshd.conf"`)
			sshd := filepath.Join(root, "usr/sbin/sshd")
			script := "#!/bin/sh\nset -eu\n" + logProvision + `test "$*" = "-t -f $ROOT/etc/ssh/devvm_sshd_config"`
			if tc.existing {
				put(t, sshd, script, 0755)
				put(t, filepath.Join(root, editorHostKey), "fixture", 0600)
			} else {
				put(t, filepath.Join(g.home, "sshd"), script, 0755)
				makeDir(t, filepath.Dir(sshd))
			}
			stub(t, g, "apt-get", logProvision+`
test -f "$HOME/masked"
test "$DEBIAN_FRONTEND" = noninteractive
if [ "$1" = install ]; then
    test "$*" = "install -y --no-install-recommends openssh-server"
    cp "$HOME/sshd" "$ROOT/usr/sbin/sshd"
    chmod 755 "$ROOT/usr/sbin/sshd"
    echo installing
fi`)
			stub(t, g, "ssh-keygen", logProvision+`
if [ "$1" = -q ]; then
    test "$7" = "$ROOT/etc/ssh/ssh_host_ed25519_key"
    echo fixture > "$7"
else
    test "$*" = "-y -f $ROOT/etc/ssh/ssh_host_ed25519_key"
    test -f "$3"
    echo "$PUBLIC"
fi`)
			public := "ssh-ed25519 fixture comment"
			if tc.want == "ssh-keygen did not return a public key" {
				public = ""
			}
			g = g.withEnv("PUBLIC=" + public)
			if tc.block == editorHostKey {
				path := filepath.Join(root, tc.block)
				if err := os.Symlink(path, path); err != nil {
					t.Fatal(err)
				}
			} else if tc.block != "" {
				makeDir(t, filepath.Join(root, tc.block))
			}
			err := g.editorSetupAt(t.Context(), root, key)
			if tc.fail != "" || tc.want != "" {
				if out.Len() != 0 {
					t.Errorf("unexpected host key on failure: %q", out)
				}
				if tc.fail != "" {
					var exit *exec.ExitError
					if !errors.As(err, &exit) || exit.ExitCode() != 42 {
						t.Errorf("error = %v, want status 42 from %s", err, tc.fail)
					}
				} else if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("error = %v, want %q", err, tc.want)
				}
				return
			}
			if err != nil || out.String() != "ssh-ed25519 fixture\n" {
				t.Fatalf("stdout = %q, stderr = %q, error = %v", out, stderr, err)
			}
			calls := read(t, filepath.Join(g.home, "calls"))
			if strings.Contains(calls, "apt-get install") == tc.existing || strings.Contains(calls, "ssh-keygen -q") == tc.existing || strings.Contains(stderr.String(), "installing") == tc.existing {
				t.Errorf("unexpected provisioning: %s, stderr=%q", calls, stderr)
			}
			for file, want := range map[string]string{authorized: key + "\n", tmpfiles: "d /run/sshd 0755 root root -\n", editorConfig: string(sshdConfig)} {
				if got := read(t, filepath.Join(root, file)); got != want {
					t.Errorf("%s = %q, want %q", file, got, want)
				}
			}
		})
	}
}

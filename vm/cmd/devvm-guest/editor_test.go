package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// These tests stop before configureEditor reaches its fixed paths under /etc.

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
			if err := g.editorSetup(t.Context(), tc.key); err == nil || !strings.Contains(err.Error(), tc.want) {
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

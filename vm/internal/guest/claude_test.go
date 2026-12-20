package guest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestClaudeInstall(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		download, installer, wantExit int
		missing                       bool
	}{
		{name: "success and rerun"},
		{name: "partial download", download: 22, wantExit: 22},
		{name: "installer failure", installer: 42, wantExit: 42},
		{name: "installer left no binary", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, out, _ := sampleGuest(t)
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			stub(t, g, "curl", `
test "$1 $2 $3 $4 $5 $6 $7 $8 ${10} ${11}" = '--proto =https --proto-redir =https -fsSL --retry 3 -o -- https://claude.ai/install.sh'
echo download >>"$HOME/calls"
cat >"$9" <<'INSTALL'
set -eu
echo install >>"$HOME/calls"
test "$PATH" = "$HOME/bin:/usr/bin:/bin"
if [ "$INSTALL" = skip ]; then exit 0; fi
if [ "$INSTALL" != 0 ]; then exit "$INSTALL"; fi
mkdir -p "$HOME/.local/bin"
printf '#!/bin/sh\necho "$1" >>"$HOME/calls"\n' > "$HOME/.local/bin/claude"
chmod +x "$HOME/.local/bin/claude"
INSTALL
exit "$DOWNLOAD"`)
			install := strconv.Itoa(tc.installer)
			if tc.missing {
				install = "skip"
			}
			g = g.withEnv("DOWNLOAD="+strconv.Itoa(tc.download), "INSTALL="+install)
			err := g.dispatch(t.Context(), []string{"install-claude"})
			want := "download\n"
			if tc.download == 0 {
				want += "install\n"
			}
			switch {
			case tc.wantExit != 0:
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != tc.wantExit {
					t.Fatalf("got %v, want exit %d", err, tc.wantExit)
				}
			case tc.missing:
				if err == nil || !strings.Contains(err.Error(), "did not install") {
					t.Fatalf("missing binary: %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if err := g.installClaude(t.Context()); err != nil || out.String() != "already installed\n" {
					t.Fatalf("rerun: %v, %q", err, out)
				}
				stub(t, g, "claude", "exit 99")
				if err := g.dispatch(t.Context(), []string{"update-claude"}); err != nil {
					t.Fatal(err)
				}
				want += "update\n"
			}
			if got := read(t, filepath.Join(g.home, "calls")); got != want {
				t.Fatalf("calls %q, want %q", got, want)
			}
			if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
				t.Fatalf("installer cleanup: %v, %v", files, err)
			}
		})
	}
}

func TestClaudeRejectsRoot(t *testing.T) {
	g, _, _ := sampleGuest(t)
	g.euid = 0
	for _, action := range []string{"install-claude", "update-claude"} {
		if err := g.dispatch(t.Context(), []string{action}); err == nil || !strings.Contains(err.Error(), "unprivileged") {
			t.Fatalf("%s: %v", action, err)
		}
	}
}

package operator

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVSCodeProfiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	config := filepath.Join(home, ".config")
	external := t.TempDir()
	const all = `{"remote.autoForwardPorts": false, "git.terminalAuthentication": false,
		"github.gitAuthentication": false, "git.useIntegratedAskPass": false}`
	const registry = `{"userDataProfiles": [null, 7, {"location": 1},
		{"location": "z", "name": "old"}, {"location": "z", "name": "custom"},
		{"location": "missing", "name": ""}, {"location": %q, "name": "external"},
	]}`
	put(t, filepath.Join(external, "settings.json"), all, 0o600)
	for file, data := range map[string]string{
		"Code/User/globalStorage/storage.json": fmt.Sprintf(registry, external),
		"Code/User/settings.json":              all,
		"Code/User/profiles/a/settings.json": `{"remote.autoForwardPorts": false,
			"git.terminalAuthentication": 0, "github.gitAuthentication": null, "git.useIntegratedAskPass": "false"}`,
		"Code/User/profiles/z/settings.json":               all,
		"Code - Insiders/User/globalStorage/storage.json":  "{",
		"Code - Insiders/User/profiles/disk/settings.json": "// no settings",
	} {
		path := filepath.Join(config, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		put(t, path, data, 0o600)
	}
	var out strings.Builder
	c := commands{stdout: &out}
	c.checkVSCode()
	const lastThree = `"git.terminalAuthentication": false, "github.gitAuthentication": false, "git.useIntegratedAskPass": false`
	const allFour = `"remote.autoForwardPorts": false, ` + lastThree
	want := strings.Join([]string{
		"INFO  host VS Code Remote-SSH defaults (advisory): a host profile sets them; guest settings can override them",
		"      Code profile 'a' needs: " + lastThree,
		"      Code profile 'missing' needs: " + allFour,
		"      Code - Insiders profile 'Default' needs: " + allFour,
		"      Code - Insiders profile 'disk' needs: " + allFour,
		"      Code profile 'Default' sets all recommended defaults",
		"      Code profile 'external' sets all recommended defaults",
		"      Code profile 'custom' sets all recommended defaults",
		"      Applies only to Remote-SSH.",
	}, "\n")
	if !strings.HasPrefix(out.String(), want) {
		t.Errorf("got:\n%s\nwant prefix:\n%s", out.String(), want)
	}
}

func TestVSCodeReadErrors(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Code", "User")
	if err := os.MkdirAll(filepath.Join(dir, "settings.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("profiles", filepath.Join(dir, "profiles")); err != nil {
		t.Fatal(err)
	}
	report, ok := vscodeReport([]string{dir})
	if ok || !strings.Contains(report, "profile 'Default': cannot parse "+dir+"/settings.json") || !strings.Contains(report, "Code: cannot list profiles") {
		t.Errorf("report = %q, ok = %t", report, ok)
	}
}

func TestReadSettings(t *testing.T) {
	for _, tc := range []struct {
		name, data, want, wantErr string
	}{
		{name: "BOM and comments", data: "\ufeff// note\r" + `{"array":[1, /* note */ ], "text":"ok",} // end`, want: "ok"},
		{name: "escapes", data: `{"text":"\"///* ,] */\\"}`, want: `"///* ,] */\`},
		{name: "last value wins", data: `{"text":"one", "text":"two"} /* open`, want: "two"},
		{name: "non-object", data: "null", wantErr: "settings is not a JSON object"},
		{name: "invalid encoding", data: "// \xff", wantErr: "invalid UTF-8"},
		{name: "unfinished escape", data: `{"text":"x\`, wantErr: "string escape"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			put(t, path, tc.data, 0o600)
			settings, err := readSettings(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("readSettings() error = %v, want %q", err, tc.wantErr)
				}
			} else if err != nil || settings["text"] != tc.want {
				t.Errorf("readSettings() = %#v, %v, want text %q", settings, err, tc.want)
			}
		})
	}
}

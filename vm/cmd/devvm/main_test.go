package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestListRejectsMissingOrRelativeIncus(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("incus", []byte("#!/bin/sh\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		path string
		want int
	}{
		{"missing", filepath.Join(dir, "absent"), 1},
		{"current directory", ".", 126},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PATH", tt.path)
			t.Setenv("GODEBUG", "execerrdot=1")
			if got := listInstances(); got != tt.want {
				t.Errorf("listInstances() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestParse(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    []string
		verb    string
		project string
		extra   []string
		wantErr string
	}{
		{name: "default", verb: "up"},
		{name: "name before command", args: []string{"--name", "With Spaces", "shell"}, verb: "shell", project: "With Spaces"},
		{name: "name after command", args: []string{"snapshot", "v.1", "--name", "a"}, verb: "snapshot", project: "a", extra: []string{"v.1"}},
		{name: "allow has separate parser", args: []string{"allow", "--refresh", "--name"}, verb: "allow", extra: []string{"--refresh", "--name"}},
		{name: "copy preserves argument boundaries", args: []string{"cp", "push", "- file", "/in guest"}, verb: "cp", extra: []string{"push", "- file", "/in guest"}},
		{name: "clean confirmation", args: []string{"clean", "--yes"}, verb: "clean", extra: []string{"--yes"}},
		{name: "duplicate name", args: []string{"--name", "a", "--name", "b"}, wantErr: "devvm: expected one --name PROJECT"},
		{name: "missing name", args: []string{"--name"}, wantErr: "devvm: expected one --name PROJECT"},
		{name: "unexpected argument", args: []string{"list", "extra"}, wantErr: "devvm list: unexpected argument: extra"},
		{name: "unknown", args: []string{"unknown"}, wantErr: "devvm: unknown command: unknown (see devvm help)"},
		{name: "label must start with alphanumeric", args: []string{"restore", "-latest"}, wantErr: "usage: devvm restore LABEL [--name PROJECT] (letters, digits, dots, underscores, hyphens)"},
		{name: "global clean rejects name", args: []string{"clean", "--name", "a"}, wantErr: "usage: devvm clean [--yes]"},
		{name: "rebuild image accepts no option", args: []string{"rebuild-image", "--help"}, wantErr: "usage: devvm rebuild-image"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parse(tt.args)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("parse(%q) error = %v, want %q", tt.args, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.verb != tt.verb || got.project != tt.project || !slices.Equal(got.args, tt.extra) {
				t.Errorf("parse(%q) = %+v, want verb %q, project %q, args %q", tt.args, got, tt.verb, tt.project, tt.extra)
			}
		})
	}
}

func TestProjectName(t *testing.T) {
	for _, tt := range []struct {
		name     string
		dir      string
		override string
		want     string
	}{
		{"directory", "/a/web", "", "devvm-web-4414e102"},
		{"matching basename", "/b/web", "", "devvm-web-81902932"},
		{"named", "/a/web", "My App", "devvm-my-app-237e5613"},
		{"numeric name", "/a/web", "123", "devvm-vm-123-910eb400"},
		{"empty slug", "/a/web", "...", "devvm-vm-51f145a0"},
		{"long name", "/a/web", "abcdef-abcdefghijklmnopqrstuvwxyz-abcdefghijklmn-longer", "devvm-abcdef-abcdefghijklmnopqrstuvwxyz-abcdefghijklmn-721fb1f3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := projectName(tt.dir, tt.override); got != tt.want {
				t.Errorf("projectName(%q, %q) = %q, want %q", tt.dir, tt.override, got, tt.want)
			}
		})
	}
}

func TestScrubOrigin(t *testing.T) {
	for _, tt := range []struct {
		input, want string
		scrubbed    bool
	}{
		{"https://alice:dummy-secret@example.invalid", "https://example.invalid", true},
		{"https://alice:dummy-secret@example.invalid?x=1", "https://example.invalid?x=1", true},
		{"https://alice:dummy-secret@example.invalid?q=@other.invalid/app.git", "https://example.invalid?q=@other.invalid/app.git", true},
		{"https://dummy-secret@example.invalid/acme/app.git", "https://example.invalid/acme/app.git", true},
		{"https://example.invalid/acme/app.git", "https://example.invalid/acme/app.git", false},
		{"https://user:dummy@example.invalid/owner/repo", "https://example.invalid/owner/repo", true},
		{"HTTP://dummy@example.invalid?x=@other.invalid", "HTTP://example.invalid?x=@other.invalid", true},
		{"https://a:b@c@example.invalid:8443/path", "https://example.invalid:8443/path", true},
		{"ssh://user:dummy@example.invalid/path", "ssh://example.invalid/path", true},
		{"ssh://git@example.invalid/path", "ssh://git@example.invalid/path", false},
		{"git@example.invalid:owner/repo", "git@example.invalid:owner/repo", false},
		{"https://example.invalid/owner/app@v1", "https://example.invalid/owner/app@v1", false},
		{"", "", false},
	} {
		t.Run(tt.input, func(t *testing.T) {
			if got, scrubbed := scrubOrigin(tt.input); got != tt.want || scrubbed != tt.scrubbed {
				t.Errorf("scrubOrigin(%q) = (%q, %t), want (%q, %t)", tt.input, got, scrubbed, tt.want, tt.scrubbed)
			}
		})
	}
}

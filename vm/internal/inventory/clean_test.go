package inventory

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kurtb/safeclaude/vm/internal/incus"
)

func stub(t *testing.T, script string) incus.Client {
	t.Helper()
	path := filepath.Join(t.TempDir(), "incus")
	data := "#!/bin/sh\nset -eu\nIFS='|'\necho \"$*\" >>\"$0.log\"\n" + script
	if err := os.WriteFile(path, []byte(data), 0o700); err != nil {
		t.Fatal(err)
	}
	return incus.New(path)
}

func checkCalls(t *testing.T, cli incus.Client, want string) {
	t.Helper()
	got, err := os.ReadFile(cli.Path() + ".log")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("Incus calls:\n%s\nwant:\n%s", got, want)
	}
}

const (
	currentVM = `{"name":"devvm-test-aabb1234","type":"virtual-machine","created_at":"today",
		"config":{"volatile.uuid":"first"},"devices":{"eth0":{"type":"nic","network":"dvmp-aabb1234"}}}`
	oldVM = `{"name":"devvm-old-deadbeef","type":"virtual-machine","created_at":"yesterday",
		"config":{},"devices":{"eth0":{"type":"nic","network":"devvmbr0"}}}`
	dedicated = `{"name":"dvmp-aabb1234","type":"bridge","managed":true,"project":"default",
		"config":{"user.devvm.owner":"devvm-test-aabb1234"},"used_by":[]}`
	legacy = `{"name":"devvmbr0","type":"bridge","managed":true,"project":"default",
		"config":{"ipv4.address":"10.63.0.1/24"},"used_by":[]}`
	orphan = `{"name":"dvmp-abad1dea","type":"bridge","managed":true,"project":"default",
		"config":{"user.devvm.owner":"devvm-orphan-abad1dea"},"used_by":null}`
	listCalls = `project|get-current|local:
query|local:/1.0/networks?project=default&recursion=1
query|local:/1.0/instances?project=default&recursion=1
`
	recheckVM = `query|local:/1.0/instances/devvm-test-aabb1234?project=default
query|local:/1.0/networks/dvmp-aabb1234?project=default
`
	deleteVM      = "delete|--force|local:devvm-test-aabb1234|--project|default\n"
	recheckBridge = "query|local:/1.0/networks/dvmp-aabb1234?project=default\n"
	deleteBridge  = "network|delete|local:dvmp-aabb1234|--project|default\n"
)

func TestClean(t *testing.T) {
	otherNets := strings.Join([]string{
		legacy,
		strings.Replace(dedicated, "default", "elsewhere", 1),
		strings.Replace(dedicated, "dvmp-aabb1234", "dvmp-00000000", 1),
		`{"name":"dvmp-feedface","type":"bridge","managed":true,"project":"default",
		"config":{"user.devvm.owner":"devvm-other-feedface"},"used_by":["/1.0/instances/devvm-wrong-feedface"]}`,
	}, ",")
	otherVMs := strings.Join([]string{
		strings.Replace(oldVM, "virtual-machine", "container", 1),
		strings.Replace(oldVM, "devvm-old-deadbeef", "work", 1),
		strings.Replace(oldVM, "devvmbr0", "incusbr0", 1),
		strings.Replace(oldVM, "nic", "none", 1),
		strings.Replace(oldVM, `"config":{}`, `"project":"foreign"`, 1),
		strings.NewReplacer("test-aabb1234", "wrong-feedface", "dvmp-aabb1234", "dvmp-feedface").Replace(currentVM),
	}, ",")
	otherNets = strings.ReplaceAll(otherNets, "aabb1234", "bbbb1111")
	used := strings.Replace(dedicated, "[]", `["/1.0/instances/devvm-test-aabb1234","/1.0/instances/devvm-test-aabb1234?project=default"]`, 1)
	cli := stub(t, `
case "$*" in
  project*) echo default ;;
  query*/networks\?*)
    if [ -f "$0.done" ]; then echo '[`+otherNets+`]'; else echo '[`+otherNets+","+orphan+","+used+`]'; fi ;;
  query*/instances\?*)
    if [ -f "$0.done" ]; then echo '[`+otherVMs+`]'; else echo '[`+otherVMs+","+currentVM+","+oldVM+`]'; fi ;;
  query*/instances/devvm-test-*) echo '`+currentVM+`' ;;
  query*/instances/devvm-old-*) echo '`+oldVM+`' ;;
  query*/networks/devvmbr0*) echo '`+legacy+`' ;;
  query*/networks/dvmp-aabb1234*) echo '`+dedicated+`' ;;
  query*/networks/dvmp-abad1dea*) echo '`+orphan+`' ;;
  delete*) echo deleted ;;
  network*dvmp-abad1dea*) touch "$0.done" ;;
  network*) ;;
  *) exit 2 ;;
esac`)
	const preview = `SafeClaude cleanup in local:default
  VM devvm-old-deadbeef (including all snapshots)
  VM devvm-test-aabb1234 (including all snapshots)
  bridge dvmp-aabb1234
  bridge dvmp-abad1dea
`
	var out bytes.Buffer
	run := func(apply bool, want string) {
		t.Helper()
		out.Reset()
		if err := Clean(t.Context(), cli, apply, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Fatalf("clean = %q, want %q", out.String(), want)
		}
	}
	run(false, preview+"Preview only. Run devvm clean --yes to permanently delete these resources.\n")
	checkCalls(t, cli, listCalls)
	run(true, preview+"deleted\ndeleted\n")
	run(true, "SafeClaude cleanup in local:default\nNo SafeClaude resources to remove.\n")
	checkCalls(t, cli, listCalls+listCalls+`query|local:/1.0/instances/devvm-old-deadbeef?project=default
query|local:/1.0/networks/devvmbr0?project=default
delete|--force|local:devvm-old-deadbeef|--project|default
`+recheckVM+deleteVM+recheckBridge+deleteBridge+`query|local:/1.0/networks/dvmp-abad1dea?project=default
network|delete|local:dvmp-abad1dea|--project|default
`+listCalls)
}

func TestInheritedBridge(t *testing.T) {
	const project = "sandbox +"
	const encoded = "sandbox+%2B"
	for _, tt := range []struct {
		name, ref    string
		removeBridge bool
	}{
		{"owner in this project", "?project=" + encoded, true},
		{"default project user", "", false},
		{"different project user", "?project=elsewhere", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			used := strings.Replace(dedicated, "[]", `["/1.0/instances/devvm-test-aabb1234`+tt.ref+`"]`, 1)
			cli := stub(t, `
case "$*" in
  project*) echo '`+project+`' ;;
  query*/networks\?*) echo '[`+used+","+orphan+`]' ;;
  query*/instances\?*) echo '[`+currentVM+`]' ;;
  query*/instances/*) echo '`+currentVM+`' ;;
  query*/networks/*) echo '`+dedicated+`' ;;
  delete*|network*) ;;
  *) exit 2 ;;
esac`)
			if err := Clean(t.Context(), cli, true, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			want := strings.ReplaceAll(listCalls+recheckVM, "default", encoded) + strings.Replace(deleteVM, "default", project, 1)
			if tt.removeBridge {
				want += recheckBridge + deleteBridge
			}
			checkCalls(t, cli, want)
		})
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestCleanStopsOnFailure(t *testing.T) {
	const normal = `
  project*) echo default ;;
  query*/networks\?*) echo '[` + dedicated + `]' ;;
  query*/instances\?*) echo '[` + currentVM + `]' ;;
  query*/instances/*) echo '` + currentVM + `' ;;
  query*/networks/*) echo '` + dedicated + `' ;;
  delete*|network*) ;;
  *) exit 2 ;;
esac`
	const (
		project   = "project*"
		networks  = `query*/networks\?*`
		instances = `query*/instances\?*`
		vm        = "query*/instances/*"
		bridge    = "query*/networks/*"
	)
	for _, tt := range []struct{ name, command, response, want, calls string }{
		{"missing project", project, "echo ' '", "empty project", "project|get-current|local:\n"},
		{"bad networks", networks, "echo bad", "read Incus", "project|get-current|local:\nquery|local:/1.0/networks?project=default&recursion=1\n"},
		{"missing instances", instances, "echo null", "unexpected null", listCalls},
		{"missing used_by", networks, "echo '[" + strings.Replace(dedicated, "used_by", "unknown", 1) + "]'", "read bridge", listCalls},
		{"missing bridge project", networks, "echo '[" + strings.Replace(dedicated, "project", "unknown", 1) + "]'", "missing Incus project", listCalls},
		{"VM query fails", vm, "exit 3", "exit status 3", listCalls + strings.TrimSuffix(recheckVM, recheckBridge)},
		{"network query fails", bridge, "exit 4", "exit status 4", listCalls + recheckVM},
		{"new UUID", vm, "echo '" + strings.Replace(currentVM, "first", "new", 1) + "'", "changed", listCalls + recheckVM},
		{"changed project", vm, "echo '" + strings.Replace(currentVM, "{", `{"project":"other",`, 1) + "'", "changed", listCalls + recheckVM},
		{"recreated", vm, "echo '" + strings.Replace(currentVM, "today", "later", 1) + "'", "changed", listCalls + recheckVM},
		{"moved NIC", vm, "echo '" + strings.Replace(currentVM, "dvmp-aabb1234", "devvmbr0", 1) + "'", "changed", listCalls + recheckVM},
		{"owner changed", bridge, "echo '" + strings.Replace(dedicated, "test", "other", 1) + "'", "changed", listCalls + recheckVM},
		{"VM delete fails", "delete*", "exit 5", "exit status 5", listCalls + recheckVM + deleteVM},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cli := stub(t, `case "$*" in `+tt.command+") "+tt.response+" ;;"+normal)
			err := Clean(t.Context(), cli, true, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Clean error = %v, want %q", err, tt.want)
			}
			checkCalls(t, cli, tt.calls)
		})
	}
	t.Run("failed preview prevents deletion", func(t *testing.T) {
		cli := stub(t, `case "$*" in`+normal)
		if err := Clean(t.Context(), cli, true, brokenWriter{}, io.Discard); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("Clean error = %v", err)
		}
		checkCalls(t, cli, listCalls)
	})
}

func TestRecheckOrphanBridge(t *testing.T) {
	for _, tt := range []struct{ name, query, want string }{
		{"gone", "exit 7", "exit status 7"},
		{"missing users", "echo '{}'", "read bridge"},
		{"new user", "echo '" + strings.Replace(dedicated, "[]", `["foreign"]`, 1) + "'", "still in use"},
		{"new project", "echo '" + strings.Replace(dedicated, "default", "other", 1) + "'", "changed"},
		{"new owner", "echo '" + strings.Replace(dedicated, "test", "other", 1) + "'", "changed"},
		{"delete fails", "echo '" + dedicated + "'", "exit status 9"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cli := stub(t, `
case "$*" in
  project*) echo default ;;
  query*/networks\?*) echo '[`+dedicated+`]' ;;
  query*/instances\?*) echo '[]' ;;
  query*/networks/*) `+tt.query+` ;;
  network*) exit 9 ;;
  *) exit 2 ;;
esac`)
			err := Clean(t.Context(), cli, true, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Clean error = %v, want %q", err, tt.want)
			}
			want := listCalls + recheckBridge
			if tt.name == "delete fails" {
				want += deleteBridge
			}
			checkCalls(t, cli, want)
		})
	}
}

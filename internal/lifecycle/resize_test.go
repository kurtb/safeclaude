package lifecycle

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestInvalidSizing(t *testing.T) {
	_, log := stubIncus(t, "exit 1")
	for _, tt := range []struct{ args, want string }{
		{"", "specify --cpus"},
		{"--cores 2", "unknown sizing option"},
		{"--cpus 2 --cpus=3", "only once"},
		{"--cpus -1", "positive integer"},
		{"--cpus 0", "positive integer"},
		{"--cpus 4294967296", "positive integer"},
		{"--memory", "positive size"},
		{"--cpus 6 --disk=0GiB", "positive size"},
		{"--memory 25%", "positive size"},
		{"--disk 10", "positive size"},
		{"--disk 20GiB --memory 10EiB", "positive size"},
	} {
		t.Run(tt.args, func(t *testing.T) {
			args := append([]string{"resize", testVM, "", "."}, strings.Fields(tt.args)...)
			err := Run(t.Context(), args, nil, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.want) || log() != "" {
				t.Fatalf("got %v, calls %s", err, log())
			}
		})
	}
}

func TestCreationSizing(t *testing.T) {
	t.Setenv("DEVVM_CPUS", "3")
	t.Setenv("DEVVM_MEMORY", "6GiB")
	t.Setenv("DEVVM_DISK", "20GiB")
	for _, tt := range []struct{ args, want string }{
		{"--cpus=2", "limits.cpu=2 -c limits.memory=6GiB -d root,size=20GiB"},
		{"--cpus 6 --memory=12GiB --disk 80GiB", "limits.cpu=6 -c limits.memory=12GiB -d root,size=80GiB"},
	} {
		t.Run(tt.args, func(t *testing.T) {
			d, _, calls, _ := testHost(t)
			if err := runOnHost(t, d, "ensure", strings.Fields(tt.args)...); err != nil || !strings.Contains(calls(), tt.want) {
				t.Fatalf("ensure: %v, calls %s", err, calls())
			}
			before := calls()
			err := runOnHost(t, d, "up", "--memory", "4GiB")
			if err == nil || !strings.Contains(err.Error(), "devvm resize") || calls() != before+"info "+testVM+"\n" {
				t.Fatalf("existing VM: %v, calls %s", err, calls())
			}
		})
	}
}

const stoppedVM = `{"name":"` + testVM + `","type":"virtual-machine","status":"Stopped",
	"expanded_config":{},"expanded_devices":{"eth0":{"type":"nic","network":"` + testNet + `"},
	"root":{"type":"disk","path":"/","pool":"default"}},
	"devices":{"root":{"type":"disk","path":"/","pool":"default","size":"40GiB","io.cache":"none"}}}`

func TestResize(t *testing.T) {
	const path = "local:/1.0/instances/" + testVM + "?project=a%2Bb"
	const root = `"devices":{"root":{"io.cache":"none","path":"/","pool":"default","size":"80GiB","type":"disk"}}`
	t.Setenv("DEVVM_CPUS", "9")
	t.Setenv("DEVVM_DISK", "100GiB")
	for _, tt := range []struct{ args, patch string }{
		{"--memory 8GiB", `{"config":{"limits.memory":"8GiB"}}`},
		{"--cpus=2", `{"config":{"limits.cpu":"2"}}`},
		{"--disk 80GiB", "{" + root + "}"},
		{"--cpus 22 --memory 104GiB --disk=80GiB", `{"config":{"limits.cpu":"22","limits.memory":"104GiB"},` + root + "}"},
		{"--disk 40GiB", "{" + strings.Replace(root, "80GiB", "42949672960", 1) + "}"},
		{"--disk 40960MiB", "{" + strings.Replace(root, "80GiB", "40960MiB", 1) + "}"},
	} {
		t.Run(tt.args, func(t *testing.T) {
			d, _, log, _ := testHostWithIncus(t, `case "$1 $2" in
  "remote get-default") echo local ;;
  "project get-current") echo a+b ;;
  "query local:"*) echo '`+stoppedVM+`' ;;
  "query --wait") cat >> "$INCUS_TEST_LOG" ;;
  *) exit 9 ;;
esac
exit 0`)
			var out bytes.Buffer
			d.stdout = &out
			err := runOnHost(t, d, "resize", strings.Fields(tt.args)...)
			want := "remote get-default\nproject get-current local:\nquery " + path + "\n"
			want += "query --wait -X PATCH --data-file - " + path + "\n" + tt.patch
			if err != nil || log() != want || !strings.Contains(out.String(), testVM) {
				t.Fatalf("resize: %v, output %q, calls %s, want %s", err, out.String(), log(), want)
			}
		})
	}
}

func TestResizeFailures(t *testing.T) {
	for _, tt := range []struct{ name, fail, replace, with, want string }{
		{"remote lookup", "remote", "", "", "exit status 7"},
		{"remote server", "", "echo local", "echo other", "local Incus remote"},
		{"project lookup", "project", "", "", "exit status 7"},
		{"missing project", "", "echo default", "echo", "empty project"},
		{"missing VM", "query", "", "", "exit status 7"},
		{"bad JSON", "", "echo '{", "echo 'bad{", "read Incus VM"},
		{"wrong type", "", "virtual-machine", "container", "expected project VM"},
		{"running", "", "Stopped", "Running", "devvm stop"},
		{"unknown state", "", "Stopped", "Unknown", "devvm stop"},
		{"wrong NIC", "", testNet, "other", "project NIC"},
		{"unknown disk", "", "40GiB", "?", "cannot determine"},
		{"shrink across units", "", "40GiB", "43GiB", "cannot shrink"},
		{"update failed", "patch", testNet, legacyNet, "exit status 7"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			script := `test "$1" != "` + tt.fail + `" || exit 7
case "$1 $2" in
  "remote get-default") echo local ;;
  "project get-current") echo default ;;
  "query local:"*) echo '` + stoppedVM + `' ;;
  "query --wait") cat >/dev/null; exit 7 ;;
esac`
			d, _, log, _ := testHostWithIncus(t, strings.Replace(script, tt.replace, tt.with, 1)+"\nexit 0")
			err := runOnHost(t, d, "resize", "--cpus", "3", "--disk", "43GB")
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(log(), "PATCH") != (tt.fail == "patch") {
				t.Fatalf("resize: %v, calls %s", err, log())
			}
		})
	}
}

func TestSizingLock(t *testing.T) {
	d, _, calls, _ := testHost(t)
	if err := d.applySize(t.Context(), "", resizeTarget{}); err == nil {
		t.Fatal("accepted invalid target")
	}
	bad := d
	bad.name = "bad"
	if err := bad.applySize(t.Context(), "", resizeTarget{}); err == nil || !strings.Contains(err.Error(), "invalid project") {
		t.Fatalf("bad project: %v", err)
	}
	bad.host.Dir = filepath.Join(d.host.Dir, "missing")
	if _, err := bad.sizingLock(syscall.LOCK_EX); err == nil {
		t.Fatal("locked missing directory")
	}
	lock, err := d.sizingLock(syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := runOnHost(t, d, "ensure"); err == nil || !strings.Contains(err.Error(), "cannot lock") || strings.Contains(calls(), "start "+testVM) {
		t.Fatalf("start during resize: %v, calls %s", err, calls())
	}
	_, log := stubIncus(t, `if [ "$1" = remote ]; then echo local; else echo default; fi`)
	if err := runOnHost(t, d, "resize", "--cpus", "2"); err == nil || !strings.Contains(err.Error(), "cannot lock") || strings.Contains(log(), "query") {
		t.Fatalf("concurrent resize: %v, calls %s", err, log())
	}
}

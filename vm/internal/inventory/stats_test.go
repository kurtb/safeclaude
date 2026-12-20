package inventory

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/kurtb/safeclaude/vm/internal/incus"
)

const (
	clustered  = `{"environment":{"server_clustered":true,"server_name":"here"}}`
	standalone = `{"environment":{"server_clustered":false,"server_name":"ignored"}}`
	running    = `{"project":"work","location":"here","status":"Running","name":"devvm-test-aabb1234",
		"type":"virtual-machine","config":{"volatile.uuid":"first"},"devices":{"eth0":{"type":"nic","network":"dvmp-aabb1234"}},
		"expanded_config":{"limits.cpu":"2","limits.memory":"3GiB"}}`
	stopped = `{"project":"work","location":"here","status":"Stopped","name":"devvm-old-deadbeef",
		"type":"virtual-machine","devices":{"eth0":{"type":"nic","network":"devvmbr0"}},"expanded_config":{}}`
	statsCalls = `project|get-current|local:
query|local:/1.0
query|local:/1.0/networks?project=work&recursion=1
query|local:/1.0/instances?project=work&recursion=1&filter=name+eq+%5Edevvm-.%2A
`
)

func statsStub(t *testing.T, environment, instances string) incus.Client {
	t.Helper()
	return stub(t, `
case "$*" in
  project*) echo work ;;
  query\|local:/1.0) echo '`+environment+`' ;;
  query*/networks\?*) echo '[`+dedicated+","+legacy+`]' ;;
  query*/instances\?*) echo '[`+instances+`]' ;;
  query*/state*) echo 'state failed' >&2; exit 7 ;;
  *) exit 2 ;;
esac`)
}

func TestStats(t *testing.T) {
	instances := strings.Join([]string{
		running, stopped,
		strings.Replace(running, "virtual-machine", "container", 1),
		strings.Replace(running, "here", "elsewhere", 1),
		strings.Replace(running, "work", "other", 1),
		strings.Replace(running, "test-aabb1234", "unowned-aabb1234", 1),
		strings.Replace(running, "dvmp-aabb1234", "incusbr0", 1),
		strings.Replace(stopped, "devvm-old-deadbeef", "manual", 1),
		strings.Replace(stopped, `"devices"`, `"expanded_devices"`, 1),
	}, ",")
	cli := statsStub(t, clustered, instances)
	var out, diag bytes.Buffer
	if err := Stats(t.Context(), cli, &out, &diag); err != nil {
		t.Fatal(err)
	}
	checkCalls(t, cli, statsCalls+"query|local:/1.0/instances/devvm-test-aabb1234/state?project=work\n")
	if diag.String() != "devvm stats: could not read Incus state for devvm-test-aabb1234\n" {
		t.Errorf("diagnostics: %q", diag.String())
	}
	const want = `SafeClaude VM usage: local:work (this host: here)
VM                   STATE        vCPUs  RAM (MiB)  CPU (cores)  RSS (MiB)
devvm-old-deadbeef   Stopped          1     1024.0            -          -
devvm-test-aabb1234  Running          2     3072.0          n/a        n/a
TOTAL                                 3     4096.0          n/a        n/a
Configured allocations | Host usage (0/1 non-stopped VMs sampled)
- = stopped; n/a = unavailable (not counted as zero).
No QEMU processes could be sampled. Check Incus state and /proc read permissions.
Usage covers only VM QEMU processes, not shared services or helper processes. RSS may count shared pages more than once.
`
	if got := out.String(); got != want {
		t.Errorf("Stats:\n%s\nwant:\n%s", got, want)
	}
}

func TestStatsNoActiveVMs(t *testing.T) {
	for _, tt := range []struct{ name, instances, total string }{
		{"empty", "", "TOTAL 0 0.0 0.00 0.0"},
		{"stopped", stopped, "TOTAL 1 1024.0 0.00 0.0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cli := statsStub(t, standalone, tt.instances)
			var out bytes.Buffer
			if err := Stats(t.Context(), cli, &out, io.Discard); err != nil {
				t.Fatal(err)
			}
			checkCalls(t, cli, statsCalls)
			got := strings.Join(strings.Fields(out.String()), " ")
			for _, want := range []string{"local:work (this host)", tt.total, "(0/0 non-stopped VMs sampled)"} {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in %s", want, got)
				}
			}
		})
	}
}

func TestStatsErrors(t *testing.T) {
	for _, tt := range []struct{ name, env, instances, want string }{
		{"invalid environment", "bad", "", "read Incus"},
		{"missing cluster status", "{}", "", "missing Incus server_clustered"},
		{"unknown member", `{"environment":{"server_clustered":true}}`, "", "could not identify"},
		{"bad instance list", standalone, "bad", "read Incus"},
		{"missing project", standalone, strings.Replace(running, `"project":"work",`, "", 1), "missing Incus project"},
		{"missing member", clustered, strings.Replace(running, `"location":"here",`, "", 1), "cluster location"},
		{"missing status", standalone, strings.Replace(running, `"status":"Running",`, "", 1), "missing Incus status"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := Stats(t.Context(), statsStub(t, tt.env, tt.instances), &out, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.want) || out.Len() != 0 {
				t.Errorf("Stats = %q, %v, want %q", out.String(), err, tt.want)
			}
		})
	}
	t.Run("project command failed", func(t *testing.T) {
		var diag bytes.Buffer
		err := Stats(t.Context(), stub(t, "echo unavailable >&2; exit 4"), io.Discard, &diag)
		if err == nil || !strings.Contains(err.Error(), "exit status 4") || diag.String() != "unavailable\n" {
			t.Errorf("Stats error = %v, stderr %q", err, diag.String())
		}
	})
	t.Run("diagnostic write failed", func(t *testing.T) {
		if err := Stats(t.Context(), statsStub(t, standalone, running), io.Discard, brokenWriter{}); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("Stats error = %v", err)
		}
	})
}

func TestReport(t *testing.T) {
	vm := func(name string) instance {
		return instance{Name: name, Status: "Running", ExpandedConfig: map[string]string{"limits.cpu": "2", "limits.memory": "3GiB"}}
	}
	first, second := vm("first"), vm("second")
	off := instance{Name: "off", Status: "Stopped", ExpandedConfig: map[string]string{}}
	partial := instance{Name: "missing", Status: "Frozen", ExpandedConfig: map[string]string{"limits.cpu": "0-3,2-4,8", "limits.memory": "bad"}}
	for _, tt := range []struct {
		name     string
		vms      []instance
		measured map[string]usage
		want     []string
	}{
		{"separate allocation and usage totals", []instance{first, second, off},
			map[string]usage{"first": {0.75, 10 * mib}, "second": {1.5, 20 * mib}},
			[]string{"first Running 2 3072.0 0.75 10.0", "off Stopped 1 1024.0 - -", "TOTAL 5 7168.0 2.25 30.0", "2/2 non-stopped VMs sampled"}},
		{"incomplete usage and memory", []instance{first, partial},
			map[string]usage{"first": {0, 10 * mib}},
			[]string{"first Running 2 3072.0 0.00 10.0", "missing Frozen 6 n/a n/a n/a", "TOTAL 8 n/a n/a n/a", "1/2 non-stopped VMs sampled"}},
		{"unavailable expanded config", []instance{{Name: "unset", Status: "Stopped"}, off}, nil,
			[]string{"unset Stopped n/a n/a - -", "TOTAL n/a n/a 0.00 0.0"}},
		{"bad CPUs only", []instance{{Name: "bad", Status: "Stopped", ExpandedConfig: map[string]string{"limits.cpu": "1-0", "limits.memory": "3GB"}}}, nil,
			[]string{"bad Stopped n/a 2861.0 - -", "TOTAL n/a 2861.0 0.00 0.0"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := strings.Join(strings.Fields(report(t.TempDir(), "work", "here", tt.vms, tt.measured)), " ")
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in %s", want, got)
				}
			}
		})
	}
}

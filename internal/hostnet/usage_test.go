package hostnet

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const usageHeader = "# table: devvm_per_project, type: ip, size:4096, used:2"

func appliedUsageConfig(t *testing.T, limit string) string {
	t.Helper()
	config, err := os.ReadFile("../../vm/proxy/haproxy.cfg")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	applied := strings.ReplaceAll(string(config), "sc0_conn_cur gt 256", "sc0_conn_cur gt "+limit)
	if err := os.WriteFile(filepath.Join(dir, "haproxy.cfg"), []byte(applied), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func usageListener(t *testing.T, dir string) *net.UnixListener {
	t.Helper()
	addr := &net.UnixAddr{Name: filepath.Join(dir, "usage.sock"), Net: "unix"}
	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	return listener
}

func serveUsage(t *testing.T, dir, key, reply string) {
	t.Helper()
	listener := usageListener(t, dir)
	done := make(chan struct{})
	t.Cleanup(func() {
		listener.Close()
		<-done
	})
	go func() {
		defer close(done)
		conn, err := listener.AcceptUnix()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Error(err)
			return
		}
		// Wait for EOF before replying to verify the client's write shutdown.
		query, err := io.ReadAll(conn)
		if err != nil {
			t.Error(err)
			return
		}
		want := "show table;show table devvm_per_project key " + key + "\n"
		if string(query) != want {
			t.Errorf("query = %q, want %q", query, want)
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			t.Error(err)
		}
	}()
}

func TestProxyUsage(t *testing.T) {
	const warning = " (quota full at sample time; new connections may be rejected)"
	const entry = usageHeader + "\n\n" + usageHeader + "\n0x1: key=10.63.0.0 use=1 exp=3590000 conn_cur="
	for _, tt := range []struct {
		name, cidr, key, cap, reply, want string
	}{
		{"idle", "10.12.34.1/24", "10.12.34.0", "256", usageHeader + "\n\n\n",
			"INFO  proxy connections in accepting worker: 0/256 active on 10.12.34.0/24"},
		{"below cap", "10.63.0.1/24", "10.63.0.0", "256", entry + "42\n\n",
			"INFO  proxy connections in accepting worker: 42/256 active on 10.63.0.0/24"},
		{"tracked in full table", "10.63.0.1/024", "10.63.0.0", "256", strings.ReplaceAll(entry, "used:2", "used:4096") + "8\n",
			"INFO  proxy connections in accepting worker: 8/256 active on 10.63.0.0/24"},
		{"at cap", "10.63.0.0/24", "10.63.0.0", "256", entry + "256",
			"WARN  proxy connections in accepting worker: 256/256 active on 10.63.0.0/24" + warning},
		{"above cap", "10.63.0.254/24", "10.63.0.0", "256", entry + "257 other=1\r\n",
			"WARN  proxy connections in accepting worker: 257/256 active on 10.63.0.0/24" + warning},
		{"changed cap", "10.63.0.1/255.255.255.0", "10.63.0.0", "128", entry + "128\n",
			"WARN  proxy connections in accepting worker: 128/128 active on 10.63.0.0/24" + warning},
		{"reply limit", "10.12.34.1/0.0.0.255", "10.12.34.0", "256", usageHeader + strings.Repeat("\n", 4096-len(usageHeader)),
			"INFO  proxy connections in accepting worker: 0/256 active on 10.12.34.0/24"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := appliedUsageConfig(t, tt.cap)
			serveUsage(t, dir, tt.key, tt.reply)
			got, err := proxyUsage(dir, tt.cidr)
			if err != nil || got != tt.want {
				t.Fatalf("proxyUsage = %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}

func TestProxyUsageUnavailable(t *testing.T) {
	const (
		badTable = "could not read the proxy stick table"
		badEntry = "could not read the connection count for this subnet"
		badReply = "unexpected reply from the proxy stats socket"
		entry    = "\n0x1: key=10.12.34.0 conn_cur=1"
	)
	for _, tt := range []struct{ name, reply, want string }{
		{"empty", "", badTable},
		{"denied", "Permission denied\n", badTable},
		{"wrong table", strings.ReplaceAll(usageHeader, "devvm_per_project", "other"), badTable},
		{"invalid size", strings.ReplaceAll(usageHeader, "4096", strings.Repeat("9", 30)), badTable},
		{"full", strings.ReplaceAll(usageHeader, "used:2", "used:4096") + "\n", "proxy stick table full; this subnet has no tracked entry"},
		{"entry denied", usageHeader + "\n\nPermission denied\n", badEntry},
		{"missing count", usageHeader + "\n0x1: key=10.12.34.0 use=1\n", badEntry},
		{"wrong key", usageHeader + "\n0x1: key=10.12.33.0 conn_cur=1\n", badEntry},
		{"partial key", usageHeader + "\n0x1: otherkey=10.12.34.0 conn_cur=1", badEntry},
		{"partial count", usageHeader + entry + "x", badEntry},
		{"multiple entries", usageHeader + entry + entry, badEntry},
		{"non ASCII", usageHeader + entry + " \xff", badReply},
		{"too long", usageHeader + strings.Repeat("\n", 4097-len(usageHeader)), badReply},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := appliedUsageConfig(t, "256")
			serveUsage(t, dir, "10.12.34.0", tt.reply)
			got, err := proxyUsage(dir, "10.12.34.1/24")
			if got != "" || err == nil || err.Error() != tt.want {
				t.Fatalf("proxyUsage = %q, %v, want error %q", got, err, tt.want)
			}
		})
	}
}

func TestProxyUsageInputs(t *testing.T) {
	dir := t.TempDir()
	for _, cidr := range []string{"10.12.34.65/27", "10.12.34.1", "bad/24", "::1/24"} {
		t.Run(cidr, func(t *testing.T) {
			if _, err := proxyUsage(dir, cidr); err == nil || err.Error() != "this check only supports /24 bridges" {
				t.Fatalf("unexpected subnet error: %v", err)
			}
		})
	}
	const cidr = "10.12.34.1/24"
	if _, err := proxyUsage(dir, cidr); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing config: %v", err)
	}
	if _, err := proxyUsage(appliedUsageConfig(t, "256"), cidr); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing socket: %v", err)
	}
	const rule = "    tcp-request connection reject if { sc0_conn_cur gt 256 }\n"
	for _, tt := range []struct{ name, config string }{
		{"no caps", ""},
		{"one cap", rule},
		{"extra cap", strings.Repeat(rule, 3)},
		{"different caps", rule + strings.ReplaceAll(rule, "256", "128")},
		{"commented cap", rule + "#" + rule},
		{"invalid encoding", rule + rule + "# \xff"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "haproxy.cfg"), []byte(tt.config), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := proxyUsage(dir, cidr); err == nil || err.Error() != "no common HTTP and HTTPS cap in the applied proxy config" {
				t.Fatalf("unexpected cap error: %v", err)
			}
		})
	}
}

func TestQueryUsageSocketErrors(t *testing.T) {
	listener := usageListener(t, t.TempDir())
	defer listener.Close()
	conn, err := net.DialUnix("unix", nil, listener.Addr().(*net.UnixAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	peer, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	const key = "10.12.34.0"
	if _, err := queryUsage(conn, key); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("unresponsive peer: %v", err)
	}
	// The first query has already closed the write side.
	if _, err := queryUsage(conn, key); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("write after shutdown: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := queryUsage(conn, key); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("closed socket: %v", err)
	}
}

func TestUsageDispatch(t *testing.T) {
	r := newRig(t)
	applied := filepath.Join(r.runDir, "devvm-proxy-applied")
	mkdir(t, applied, 0o755)
	if status := r.run([]string{"usage", "10.63.0.1/24"}); status != 1 || !strings.Contains(r.stderr.String(), filepath.Join(r.runDir, "devvm-proxy-applied", "haproxy.cfg")) {
		t.Errorf("status %d, error %q", status, r.stderr)
	}
	r.stderr.Reset()
	chmod(t, applied, 0o775)
	if status := r.run([]string{"usage", "10.63.0.1/24"}); status != 1 || !strings.Contains(r.stderr.String(), "group/world-writable") {
		t.Errorf("status %d, error %q", status, r.stderr)
	}
}

package inventory

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestVCPUs(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  int64
	}{
		{"2", 2}, {"0", unknown}, {"+2", unknown}, {" 2", unknown},
		{"sockets=2, cores=4, threads=2", 16}, {"cores=4", 4}, {" cores = +3 , sockets=2", 6},
		{"cores=4,cores=3", unknown}, {"cores=0,threads=2", unknown}, {"sockets=2,nodes=4", unknown},
		{"cores=-1", unknown}, {"threads=2,", unknown}, {"cores=2,sockets=9223372036854775807", unknown},
		{"0-3,2-4,8", 6}, {"8,2-4,0-3,2-3,8", 6}, {"0,0", 1}, {"4-4", 1},
		{"0-1000000000", 1000000001}, {"1-0", unknown}, {"1-", unknown}, {"1,-", unknown},
		{"1, 2", unknown}, {"0-9223372036854775807", unknown},
	} {
		t.Run(tt.value, func(t *testing.T) {
			if got := vcpus(tt.value); got != tt.want {
				t.Errorf("vcpus(%q) = %d, want %d", tt.value, got, tt.want)
			}
		})
	}
}

func TestByteSize(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  int64
	}{
		{"1", 1}, {"2B", 2}, {"3 bytes", 3}, {"4kB", 4000}, {"8KiB", 8192}, {"3GB", 3_000_000_000},
		{"3GiB", 3 << 30}, {"2EiB", 2 << 60}, {"1EB", 1e18}, {"0B", unknown}, {"bad", unknown},
		{"1KB", unknown}, {"1.5GiB", unknown}, {"100EB", unknown},
	} {
		t.Run(tt.value, func(t *testing.T) {
			if got := byteSize(tt.value); got != tt.want {
				t.Errorf("byteSize(%q) = %d, want %d", tt.value, got, tt.want)
			}
		})
	}
	if got := addLimit(math.MaxInt64, 1); got != unknown {
		t.Errorf("overflowed limit = %d", got)
	}
}

func TestMemoryPercent(t *testing.T) {
	for _, tt := range []struct {
		name, meminfo, value string
		want                 int64
	}{
		{"missing file", "", "25%", unknown},
		{"missing total", "MemFree: 11000 kB", "25%", unknown},
		{"invalid total", "MemTotal: n/a", "25%", unknown},
		{"decimal kB", "MemTotal:   33000123 kB\nMemFree: 11000000 kB\n", "25%", 8_250_030_750},
		{"divide before multiplying", "MemFree: 10 B\nMemTotal: 999 B", "+25%", 225},
		{"bad percentage", "MemTotal: 1000 B", "2.5%", unknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proc := t.TempDir()
			if tt.meminfo != "" {
				if err := os.WriteFile(filepath.Join(proc, "meminfo"), []byte(tt.meminfo), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := memoryBytes(proc, tt.value); got != tt.want {
				t.Errorf("memoryBytes(%q) = %d, want %d", tt.value, got, tt.want)
			}
		})
	}
}

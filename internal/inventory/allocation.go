package inventory

import (
	"cmp"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Unknown limits propagate to the corresponding total. Zero is a valid total
// when the project has no VMs.
const unknown = -1

func addLimit(a, b int64) int64 {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return unknown
	}
	return a + b
}

func scaledLimit(value string, unit int64) int64 {
	n, err := strconv.ParseUint(value, 10, 63)
	if err != nil || n == 0 || unit <= 0 || int64(n) > math.MaxInt64/unit {
		return unknown
	}
	return int64(n) * unit
}

func vcpus(value string) int64 {
	switch {
	case strings.Contains(value, "="):
		remaining := map[string]bool{"sockets": true, "cores": true, "threads": true}
		count := int64(1)
		for entry := range strings.SplitSeq(value, ",") {
			key, size, _ := strings.Cut(entry, "=")
			key = strings.TrimSpace(key)
			if !remaining[key] {
				return unknown
			}
			delete(remaining, key)
			count = scaledLimit(strings.TrimPrefix(strings.TrimSpace(size), "+"), count)
		}
		return count
	case strings.ContainsAny(value, "-,"):
		return pinnedCPUs(value)
	default:
		return scaledLimit(value, 1)
	}
}

// Count the union of pinned ranges without expanding large CPU sets.
func pinnedCPUs(value string) int64 {
	type span struct{ first, last uint64 }
	var spans []span
	for part := range strings.SplitSeq(value, ",") {
		start, end, isRange := strings.Cut(part, "-")
		if !isRange {
			end = start
		}
		first, err1 := strconv.ParseUint(start, 10, 63)
		last, err2 := strconv.ParseUint(end, 10, 63)
		if err1 != nil || err2 != nil || last < first {
			return unknown
		}
		spans = append(spans, span{first, last})
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.first, b.first) })
	var count, next uint64
	for _, span := range spans {
		if span.last >= next {
			count += span.last + 1 - max(next, span.first)
			next = span.last + 1
		}
	}
	if count > math.MaxInt64 {
		return unknown
	}
	return int64(count)
}

const mib = 1024 * 1024

var byteUnits = map[string]int64{
	"": 1, "B": 1, " bytes": 1,
	"kB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12, "PB": 1e15, "EB": 1e18,
	"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40, "PiB": 1 << 50, "EiB": 1 << 60,
}

// ByteSize returns a positive Incus byte count, or -1 for invalid sizes.
func ByteSize(value string) int64 {
	unit := strings.TrimLeft(value, "0123456789")
	return scaledLimit(strings.TrimSuffix(value, unit), byteUnits[unit])
}

func memoryBytes(proc, value string) int64 {
	percent, ok := strings.CutSuffix(value, "%")
	if !ok {
		return ByteSize(value)
	}
	info, err := os.ReadFile(filepath.Join(proc, "meminfo"))
	if err != nil {
		return unknown
	}
	for line := range strings.SplitSeq(string(info), "\n") {
		if size, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			// Incus reads kB as decimal and divides before multiplying.
			total := ByteSize(strings.Join(strings.Fields(size), ""))
			return scaledLimit(strings.TrimPrefix(percent, "+"), total/100)
		}
	}
	return unknown
}

func allocation(proc string, vm instance) (cpus, ram int64) {
	config := vm.ExpandedConfig
	if config == nil {
		return unknown, unknown
	}
	// Incus QEMU defaults when neither the instance nor its profiles set limits.
	return vcpus(cmp.Or(config["limits.cpu"], "1")), memoryBytes(proc, cmp.Or(config["limits.memory"], "1GiB"))
}

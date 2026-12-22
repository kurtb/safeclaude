package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type process struct {
	name string
	pid  int
	uuid string
}

type sample struct {
	started, ticks, rss int64
	at                  time.Time
}

type usage struct {
	cores float64
	rss   int64
}

func (s server) hostUsage(ctx context.Context, proc, project string, active []instance) (map[string]usage, error) {
	processes := make([]process, len(active))
	failed := make([]bool, len(active))
	// Bound concurrent Incus calls. Keep diagnostics in VM order and avoid
	// concurrent writes to the caller's stderr.
	quiet := s
	quiet.stderr = io.Discard
	workers := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, vm := range active {
		workers <- struct{}{}
		wg.Go(func() {
			defer func() { <-workers }()
			path := "/instances/" + vm.Name + "/state" + projectParam(project)
			var state map[string]json.RawMessage
			if err := quiet.query(ctx, path, &state); err != nil {
				failed[i] = true
				return
			}
			// A missing or non-integer PID is unavailable, not a state query failure.
			pid, err := strconv.Atoi(string(state["pid"]))
			if err == nil && pid > 0 {
				processes[i] = process{vm.Name, pid, vm.Config["volatile.uuid"]}
			}
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	for i, bad := range failed {
		if bad {
			if _, err := fmt.Fprintf(s.stderr, "devvm stats: could not read Incus state for %s\n", active[i].Name); err != nil {
				return nil, err
			}
		}
	}
	return measure(ctx, proc, processes)
}

func (p process) sample(proc string) *sample {
	if p.pid <= 0 || p.uuid == "" {
		return nil
	}
	// Pin the directory across both reads so PID reuse cannot substitute
	// another process after its command line has been checked.
	dir, err := os.OpenRoot(filepath.Join(proc, strconv.Itoa(p.pid)))
	if err != nil {
		return nil
	}
	defer dir.Close()
	cmdline, err := dir.ReadFile("cmdline")
	if err != nil {
		return nil
	}
	argv := strings.Split(string(cmdline), "\x00")
	idx := slices.Index(argv, "-uuid")
	if !strings.HasPrefix(filepath.Base(argv[0]), "qemu-system-") ||
		idx < 0 || idx+1 >= len(argv) || argv[idx+1] != p.uuid {
		return nil
	}
	stat, err := dir.ReadFile("stat")
	if err != nil {
		return nil
	}
	// The command name may contain spaces and parentheses. Field 3 (state)
	// is the first field after the last closing parenthesis.
	line := string(stat)
	end := strings.LastIndex(line, ") ")
	if end < 0 {
		return nil
	}
	fields := strings.Fields(line[end+2:])
	if len(fields) < 22 || fields[0] == "Z" || fields[0] == "X" {
		return nil
	}
	var values [4]int64
	for i, field := range []int{11, 12, 19, 21} { // utime, stime, starttime, rss
		n, err := strconv.ParseUint(fields[field], 10, 63)
		if err != nil {
			return nil
		}
		values[i] = int64(n)
	}
	user, system, started, pages := values[0], values[1], values[2], values[3]
	pageSize := int64(os.Getpagesize())
	if user > math.MaxInt64-system || pages > math.MaxInt64/pageSize {
		return nil
	}
	return &sample{started, user + system, pages * pageSize, time.Now()}
}

func (first *sample) delta(second *sample) (usage, bool) {
	if second == nil || second.started != first.started || second.ticks < first.ticks || !second.at.After(first.at) {
		return usage{}, false
	}
	// /proc uses USER_HZ (100 ticks/second on Linux amd64 and arm64).
	const ticksPerSecond = 100
	elapsed := second.at.Sub(first.at).Seconds()
	return usage{float64(second.ticks-first.ticks) / (ticksPerSecond * elapsed), second.rss}, true
}

func measure(ctx context.Context, proc string, processes []process) (map[string]usage, error) {
	before := make([]*sample, len(processes))
	anySample := false
	for i, p := range processes {
		before[i] = p.sample(proc)
		anySample = anySample || before[i] != nil
	}
	if !anySample {
		return nil, nil
	}
	select {
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case <-time.After(time.Second):
	}
	result := make(map[string]usage)
	for i, first := range before {
		if first != nil {
			if u, ok := first.delta(processes[i].sample(proc)); ok {
				result[processes[i].name] = u
			}
		}
	}
	return result, nil
}

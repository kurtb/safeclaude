package inventory

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/kurtb/safeclaude/vm/internal/incus"
)

// Stats reports configured resources and host QEMU usage in the local project.
func Stats(ctx context.Context, cli incus.Client, stdout, stderr io.Writer) error {
	s := server{cli: cli, stderr: stderr, timeout: 15 * time.Second}
	project, err := s.project(ctx)
	if err != nil {
		return err
	}
	member, err := s.localMember(ctx)
	if err != nil {
		return err
	}
	instances, _, err := s.list(ctx, project, "name eq ^devvm-.*")
	if err != nil {
		return err
	}
	var vms, active []instance
	for _, vm := range instances {
		if vm.Project == "" || (vm.Project == project && member != "" && vm.Location == "") {
			return fmt.Errorf("missing Incus project or cluster location for %s", vm.Name)
		}
		if vm.Project != project || (member != "" && vm.Location != member) {
			continue
		}
		if vm.Status == "" {
			return fmt.Errorf("missing Incus status for %s", vm.Name)
		}
		vms = append(vms, vm)
		if vm.Status != "Stopped" {
			active = append(active, vm)
		}
	}
	const proc = "/proc"
	measured, err := s.hostUsage(ctx, proc, project, active)
	if err != nil {
		return err
	}
	_, err = io.WriteString(stdout, report(proc, project, member, vms, measured))
	return err
}

func (s server) localMember(ctx context.Context) (string, error) {
	var info struct {
		Environment struct {
			Clustered *bool  `json:"server_clustered"`
			Name      string `json:"server_name"`
		}
	}
	if err := s.query(ctx, "", &info); err != nil {
		return "", err
	}
	env := info.Environment
	if env.Clustered == nil {
		return "", errors.New("missing Incus server_clustered")
	}
	if !*env.Clustered {
		return "", nil
	}
	if env.Name == "" {
		return "", errors.New("could not identify the local Incus cluster member")
	}
	return env.Name, nil
}

func cpuCount(n int64) string {
	if n < 0 {
		return "n/a"
	}
	return strconv.FormatInt(n, 10)
}

func memoryMiB(n int64) string {
	if n < 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f", float64(n)/mib)
}

func report(proc, project, member string, vms []instance, measured map[string]usage) string {
	var out strings.Builder
	location := "this host"
	if member != "" {
		location += ": " + member
	}
	fmt.Fprintf(&out, "SafeClaude VM usage: local:%s (%s)\n", project, location)
	width := len("TOTAL")
	for _, vm := range vms {
		width = max(width, len(vm.Name))
	}
	row := func(name, state, cpus, ram, cpu, rss string) {
		fmt.Fprintf(&out, "%-*s  %-10s  %6s  %9s  %11s  %9s\n", width, name, state, cpus, ram, cpu, rss)
	}
	row("VM", "STATE", "vCPUs", "RAM (MiB)", "CPU (cores)", "RSS (MiB)")
	var totalCPUs, totalRAM int64
	var total usage
	var active int
	for _, vm := range vms {
		cpus, ram := allocation(proc, vm)
		totalCPUs = addLimit(totalCPUs, cpus)
		totalRAM = addLimit(totalRAM, ram)
		cpu, rss := "-", "-"
		if vm.Status != "Stopped" {
			active++
			cpu, rss = "n/a", "n/a"
			if u, ok := measured[vm.Name]; ok {
				cpu, rss = fmt.Sprintf("%.2f", u.cores), memoryMiB(u.rss)
				total.cores += u.cores
				total.rss += u.rss
			}
		}
		row(vm.Name, vm.Status, cpuCount(cpus), memoryMiB(ram), cpu, rss)
	}
	cpu, rss := "n/a", "n/a"
	if len(measured) == active {
		cpu, rss = fmt.Sprintf("%.2f", total.cores), memoryMiB(total.rss)
	}
	row("TOTAL", "", cpuCount(totalCPUs), memoryMiB(totalRAM), cpu, rss)
	fmt.Fprintf(&out, "Configured allocations | Host usage (%d/%d non-stopped VMs sampled)\n", len(measured), active)
	out.WriteString("- = stopped; n/a = unavailable (not counted as zero).\n")
	if active > 0 && len(measured) == 0 {
		out.WriteString("No QEMU processes could be sampled. Check Incus state and /proc read permissions.\n")
	}
	out.WriteString("Usage covers only VM QEMU processes, not shared services or helper processes. RSS may count shared pages more than once.\n")
	return out.String()
}

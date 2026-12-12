"""Report the local host CPU and memory footprint of SafeClaude VMs."""

from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
from urllib.parse import urlencode

sys.path.append(str(Path(__file__).resolve().parent))  # Python -I omits the script directory.
from clean import vm_network

PROC = Path("/proc")
TICKS_PER_SECOND = os.sysconf("SC_CLK_TCK")
PAGE_SIZE = os.sysconf("SC_PAGE_SIZE")
MIB = 1024**2
BYTE_UNITS = {"": 1, "B": 1, " bytes": 1, **{f"{p}B": 1000**i for i, p in enumerate("kMGTPE", 1)},
              **{f"{p}iB": 1024**i for i, p in enumerate("KMGTPE", 1)}}


@dataclass(frozen=True)
class Sample:
    started: int
    ticks: int
    rss: int
    timestamp: float


def incus(*args, quiet=False):
    return subprocess.check_output(["incus", *args], text=True, timeout=15,
                                   stderr=subprocess.PIPE if quiet else None)


def query(path, *, quiet=False, **params):
    suffix = f"?{urlencode(params)}" if params else ""
    return json.loads(incus("query", f"local:/1.0{path}{suffix}", quiet=quiet))


def inventory():
    project = incus("project", "get-current", "local:").strip()
    if not project:
        raise ValueError("Incus returned an empty project")
    environment = query("")["environment"]
    member = None
    if environment["server_clustered"]:
        member = environment["server_name"]
        if not member:
            raise ValueError("could not identify the local Incus cluster member")
    networks = {net["name"]: net for net in query("/networks", project=project, recursion=1)}
    vms = [vm for vm in query("/instances", project=project, recursion=1, filter="name eq ^devvm-.*")
           if vm["project"] == project and (member is None or vm["location"] == member)
           and vm.get("devices") is not None and vm_network(vm, networks)]
    return project, member, sorted(vms, key=lambda vm: vm["name"])


def vcpus(value):
    if re.fullmatch(r"[0-9]+", value):
        return int(value) or None
    # Incus also accepts an explicit topology or a set of pinned CPUs.
    if "=" in value:
        dimensions = {"sockets", "cores", "threads"}
        count = 1
        for entry in value.split(","):
            key, _, size = (part.strip() for part in entry.partition("="))
            if key not in dimensions or not re.fullmatch(r"\+?[0-9]+", size) or int(size) == 0:
                return None
            dimensions.remove(key)
            count *= int(size)
        return count
    if not re.fullmatch(r"[0-9]+(?:-[0-9]+)?(?:,[0-9]+(?:-[0-9]+)?)*", value):
        return None
    ranges = []
    for segment in value.split(","):
        start, _, end = segment.partition("-")
        ranges.append((int(start), int(end or start)))
    count, previous_end = 0, -1
    for start, end in sorted(ranges):
        if end < start:
            return None
        count += max(0, end - max(previous_end + 1, start) + 1)
        previous_end = max(previous_end, end)
    return count


def byte_size(value):
    match = re.fullmatch(r"([0-9]+)(.*)", value)
    if not match or match[2] not in BYTE_UNITS:
        return None
    return int(match[1]) * BYTE_UNITS[match[2]] or None


def memory_bytes(value):
    if not re.fullmatch(r"\+?[0-9]+%", value):
        return byte_size(value)
    try:
        with (PROC / "meminfo").open() as info:
            for line in info:
                key, _, size = line.partition(":")
                if key == "MemTotal":
                    # Match Incus ParseMemoryStr's units and order of operations.
                    total_memory = byte_size("".join(size.split()))
                    return (total_memory // 100 * int(value[:-1]) or None) if total_memory else None
    except OSError:
        return None
    return None


def allocation(vm):
    config = vm.get("expanded_config")
    if config is None:
        return None, None
    # Defaults when neither the instance nor its profiles set a limit (Incus qemudefault).
    return vcpus(config.get("limits.cpu") or "1"), memory_bytes(config.get("limits.memory") or "1GiB")


def process_id(project, vm):
    try:
        state = query(f"/instances/{vm['name']}/state", project=project, quiet=True)
        if isinstance(state, dict):
            return state.get("pid")
    except (OSError, ValueError, subprocess.SubprocessError):
        pass
    print(f"devvm stats: could not read Incus state for {vm['name']}", file=sys.stderr)
    return None


def proc_file(directory, name):
    with os.fdopen(os.open(name, os.O_RDONLY, dir_fd=directory), "rb") as stream:
        return stream.read()


def sample(pid, uuid):
    if type(pid) is not int or pid <= 0 or not uuid:
        return None
    try:
        # Pin the proc directory so a recycled PID cannot swap out the sampled process.
        directory = os.open(PROC / str(pid), os.O_RDONLY | os.O_DIRECTORY)
        try:
            argv = proc_file(directory, "cmdline").split(b"\0")
            if not os.path.basename(argv[0]).startswith(b"qemu-system-"):
                return None
            if argv[argv.index(b"-uuid") + 1] != uuid.encode():
                return None
            fields = proc_file(directory, "stat").rpartition(b") ")[2].split()
            # After the command name, indices start at stat field 3 (state).
            if fields[0] in (b"Z", b"X"):
                return None
            ticks = int(fields[11]) + int(fields[12])  # utime includes guest time
            started, pages = int(fields[19]), int(fields[21])
            if ticks < 0 or pages < 0:
                return None
            return Sample(started, ticks, pages * PAGE_SIZE, time.monotonic())
        finally:
            os.close(directory)
    except (OSError, ValueError, IndexError):
        return None


def measure(project, vms):
    if not vms:
        return {}
    with ThreadPoolExecutor(max_workers=8) as executor:
        pids = list(executor.map(lambda vm: process_id(project, vm), vms))
    processes = {vm["name"]: (pid, (vm.get("config") or {}).get("volatile.uuid"))
                 for vm, pid in zip(vms, pids)}
    before = {name: sample(*process) for name, process in processes.items()}
    if any(before.values()):
        time.sleep(1)
    usage = {}
    for name, first in before.items():
        if first is None:
            continue
        second = sample(*processes[name])
        if second is None or second.started != first.started or second.ticks < first.ticks:
            continue
        elapsed = second.timestamp - first.timestamp
        if elapsed > 0:
            usage[name] = ((second.ticks - first.ticks) / (TICKS_PER_SECOND * elapsed), second.rss)
    return usage


def formatted(value, fmt):
    return "n/a" if value is None else format(value, fmt)


def mib(value):
    return formatted(None if value is None else value / MIB, ".1f")


def total(values):
    return None if None in values else sum(values)


def stats():
    project, member, vms = inventory()
    active = [vm for vm in vms if vm["status"] != "Stopped"]
    usage = measure(project, active)
    location = f" (this host: {member})" if member else " (this host)"
    print(f"SafeClaude VM usage: local:{project}{location}")
    width = max(len("TOTAL"), max((len(vm["name"]) for vm in vms), default=0))

    def row(name, state, configured_cpu, configured_ram, cpu, rss):
        print(f"{name:<{width}}  {state:<10}  {configured_cpu:>6}  {configured_ram:>9}  {cpu:>11}  {rss:>9}")

    row("VM", "STATE", "vCPUs", "RAM (MiB)", "CPU (cores)", "RSS (MiB)")
    allocations = []
    for vm in vms:
        name, status = vm["name"], vm["status"]
        cpus, ram = allocation(vm)
        allocations.append((cpus, ram))
        cpu, rss = usage.get(name, (None, None))
        row(name, status, formatted(cpus, "d"), mib(ram),
            "-" if status == "Stopped" else formatted(cpu, ".2f"), "-" if status == "Stopped" else mib(rss))

    all_sampled = len(usage) == len(active)
    row("TOTAL", "", formatted(total([cpu for cpu, _ in allocations]), "d"),
        mib(total([ram for _, ram in allocations])),
        formatted(sum(cpu for cpu, _ in usage.values()) if all_sampled else None, ".2f"),
        mib(sum(rss for _, rss in usage.values()) if all_sampled else None))
    print(f"Configured allocations | Host usage ({len(usage)}/{len(active)} non-stopped VMs sampled)")
    print("- = stopped; n/a = unavailable (not counted as zero).")
    if active and not usage:
        print("No QEMU processes could be sampled. Check Incus state and /proc read permissions.")
    print("Usage covers only VM QEMU processes, not shared services or helper processes. RSS may count shared pages more than once.")


if __name__ == "__main__":
    try:
        stats()
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as exc:
        sys.exit(f"devvm stats: {exc}")

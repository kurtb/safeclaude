"""Test the read-only SafeClaude VM stats command without an Incus daemon."""

import contextlib
import io
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

VM_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(VM_DIR / "lib"))
import stats


def vm(slug, state="Running", network="devvmbr0", **overrides):
    return {"name": f"devvm-{slug}-1122aabb", "type": "virtual-machine", "project": "work",
            "location": "here", "status": state, "devices": {"eth0": {"type": "nic", "network": network}},
            "expanded_config": {"limits.cpu": "2", "limits.memory": "3GiB"},
            "config": {"volatile.uuid": slug}, **overrides}


class InventoryTests(unittest.TestCase):
    def test_filters_project_member_type_and_bridge_ownership(self):
        existing = vm("current", network="dvmp-1122aabb")
        legacy = vm("legacy", state="Stopped")
        records = [existing, legacy, vm("container", type="container"), vm("other", location="elsewhere"),
                   vm("foreign", project="other"), vm("unowned", network="dvmp-1122aabb"),
                   vm("custom", network="incusbr0"), vm("manual", name="manual")]
        networks = [
            {"name": "devvmbr0", "type": "bridge", "managed": True, "config": {"ipv4.address": "10.63.0.1/24"}},
            {"name": "dvmp-1122aabb", "type": "bridge", "managed": True,
             "config": {"user.devvm.owner": existing["name"]}},
        ]
        with patch.object(stats, "incus", return_value="work\n") as incus, patch.object(
                stats, "query", side_effect=[{"environment": {"server_clustered": True, "server_name": "here"}},
                                             networks, records]) as query:
            self.assertEqual(stats.inventory(), ("work", "here", [existing, legacy]))
        incus.assert_called_once_with("project", "get-current", "local:")
        query.assert_called_with("/instances", project="work", recursion=1, filter="name eq ^devvm-.*")

    def test_help_and_host_only_argument_validation(self):
        help_text = subprocess.check_output([VM_DIR / "devvm.sh", "help"], text=True)
        self.assertIn("stats", help_text)
        for extra in (["--name", "repo"], ["unexpected"]):
            result = subprocess.run([VM_DIR / "devvm.sh", "stats", *extra], capture_output=True, text=True)
            self.assertEqual(result.returncode, 2)
            self.assertIn("usage: devvm stats", result.stderr)


class UsageTests(unittest.TestCase):
    def test_reads_cpu_and_rss_for_matching_process_only(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(stats, "PROC", Path(tmp)):
            process = Path(tmp) / "4312"
            process.mkdir()
            (process / "cmdline").write_bytes(b"/usr/bin/qemu-system-x86_64\0-uuid\0abcd\0")
            fields = [b"0"] * 22
            for index, value in {0: b"R", 11: b"120", 12: b"30", 19: b"123", 21: b"1234"}.items():
                fields[index] = value
            (process / "stat").write_bytes(b"4312 (embedded ) space) " + b" ".join(fields))
            with patch.object(stats.time, "monotonic", return_value=9.5):
                self.assertEqual(stats.sample(4312, "abcd"), stats.Sample(123, 150, 1234 * stats.PAGE_SIZE, 9.5))
            self.assertIsNone(stats.sample(4312, "other"))
            self.assertIsNone(stats.sample(4399, "abcd"))
            (process / "cmdline").write_bytes(b"/usr/bin/qemu-system-x86_64\0")
            self.assertIsNone(stats.sample(4312, "abcd"))
            (process / "cmdline").write_bytes(b"/usr/bin/some-other-process\0-uuid\0abcd\0")
            self.assertIsNone(stats.sample(4312, "abcd"))

    def test_measures_delta_but_drops_restarted_and_missing_processes(self):
        running, restarted, missing = [vm(slug) for slug in ("running", "restarted", "missing")]
        tick = stats.TICKS_PER_SECOND
        samples = {
            (10, "running"): iter([stats.Sample(1, 3 * tick, 100, 10), stats.Sample(1, 4 * tick, 200, 12)]),
            (11, "restarted"): iter([stats.Sample(2, 1, 100, 10), stats.Sample(3, 0, 100, 12)]),
            (None, "missing"): iter([None]),
        }
        with patch.object(stats, "process_id", side_effect=lambda _, record: {
                    running["name"]: 10, restarted["name"]: 11}.get(record["name"])), patch.object(
                stats, "sample", side_effect=lambda pid, uuid: next(samples[pid, uuid])), patch.object(stats.time, "sleep"):
            self.assertEqual(stats.measure("work", [running, restarted, missing]), {running["name"]: (0.5, 200)})

    def test_failed_state_query_is_missing_data(self):
        with patch.object(stats, "query", side_effect=subprocess.TimeoutExpired("incus", 15)), \
                contextlib.redirect_stderr(io.StringIO()) as errors:
            self.assertIsNone(stats.process_id("work", vm("running")))
        self.assertIn("could not read Incus state for devvm-running-1122aabb", errors.getvalue())


class ReportTests(unittest.TestCase):
    def report(self, instances, usage):
        with patch.object(stats, "inventory", return_value=("work", "here", instances)), patch.object(
                stats, "measure", return_value=usage) as measure, contextlib.redirect_stdout(io.StringIO()) as output:
            stats.stats()
        measure.assert_called_once_with("work", [instance for instance in instances if instance["status"] != "Stopped"])
        return output.getvalue()

    def test_allocation_and_usage_totals_are_separate(self):
        running, second, stopped = vm("running"), vm("second"), vm("stopped", state="Stopped", expanded_config={})
        report = self.report([running, second, stopped], {running["name"]: (0.75, 10 * stats.MIB),
                                                         second["name"]: (1.50, 20 * stats.MIB)})
        self.assertIn("local:work (this host: here)", report)
        self.assertRegex(report, r"devvm-stopped-1122aabb +Stopped +1 +1024\.0 +- +-\n")
        self.assertRegex(report, r"TOTAL +5 +7168\.0 +2\.25 +30\.0\n")
        self.assertIn("2/2 non-stopped VMs sampled", report)

    def test_unknown_usage_and_allocation_stay_unavailable(self):
        running = vm("running")
        missing = vm("missing", expanded_config={"limits.cpu": "0-3,2-4,8", "limits.memory": "invalid"})
        report = self.report([running, missing], {running["name"]: (0, 10 * stats.MIB)})
        self.assertRegex(report, r"devvm-running-1122aabb +Running +2 +3072\.0 +0\.00 +10\.0\n")
        self.assertRegex(report, r"devvm-missing-1122aabb +Running +6 +n/a +n/a +n/a\n")
        self.assertRegex(report, r"TOTAL +8 +n/a +n/a +n/a\n")
        self.assertIn("1/2 non-stopped VMs sampled", report)

    def test_all_stopped_is_zero_usage(self):
        self.assertRegex(self.report([vm("stopped", state="Stopped")], {}), r"TOTAL +2 +3072\.0 +0\.00 +0\.0\n")

    def test_no_samples_gives_an_operator_hint(self):
        self.assertIn("Check Incus state and /proc read permissions.", self.report([vm("running")], {}))

    def test_allocation_config_variants(self):
        self.assertEqual(stats.allocation(vm("test", expanded_config={})), (1, 1024**3))
        self.assertEqual(stats.allocation(vm("test", expanded_config={"limits.cpu": "1-0", "limits.memory": "3GB"})),
                         (None, 3 * 1000**3))

    def test_counts_explicit_cpu_topology(self):
        self.assertEqual(stats.vcpus("sockets=2, cores=4, threads=2"), 16)
        self.assertEqual(stats.vcpus("cores=4"), 4)
        self.assertIsNone(stats.vcpus("cores=4,cores=3"))

    def test_percentage_ram_uses_the_same_host_total_as_incus(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(stats, "PROC", Path(tmp)):
            self.assertIsNone(stats.memory_bytes("25%"))
            (Path(tmp) / "meminfo").write_text("MemTotal:   33000123 kB\nMemFree: 11000000 kB\n")
            self.assertEqual(stats.memory_bytes("25%"), 8_250_030_750)


if __name__ == "__main__":
    unittest.main()

"""Exercise bulk deletion with a mixture of managed and unrelated resources."""

import contextlib
import copy
import io
import subprocess
import sys
import unittest
from pathlib import Path
from unittest.mock import patch

vm_dir = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(vm_dir / "lib"))
import clean


def instance(name, net, kind="virtual-machine"):
    return {"name": name, "type": kind, "created_at": "today", "config": {"volatile.uuid": name},
            "devices": {"eth0": {"type": "nic", "network": net}}}


def bridge(name, owner=None, users=(), project="default"):
    config = {"user.devvm.owner": owner} if owner else {"ipv4.address": "10.63.0.1/24"}
    return {"name": name, "type": "bridge", "managed": True, "config": config,
            "used_by": list(users), "project": project}


class CleanupTests(unittest.TestCase):
    def setUp(self):
        self.project = "default"
        self.name = "devvm-test-aabb1234"
        self.net = "dvmp-aabb1234"
        self.legacy = "devvm-old-deadbeef"
        self.orphan = "dvmp-abad1dea"
        instances = [instance(self.name, self.net), instance(self.legacy, "devvmbr0"),
                     instance("devvm-manual-01020304", "incusbr0"),
                     instance("devvm-wrong-feedface", "dvmp-feedface"), instance("work", "devvmbr0"),
                     instance("devvm-ct-00000000", "devvmbr0", "container")]
        nets = [bridge(self.net, self.name, [f"/1.0/instances/{self.name}"]),
                bridge("devvmbr0"), bridge(self.orphan, "devvm-orphan-abad1dea"),
                bridge("dvmp-feedface", "devvm-other-feedface", ["/1.0/instances/devvm-wrong-feedface"]),
                bridge("dvmp-bbbb1111", "devvm-foreign-bbbb1111", project="elsewhere"),
                bridge("dvmp-00000000", self.name)]
        self.instances = {vm["name"]: vm for vm in instances}
        self.nets = {net["name"]: net for net in nets}
        stack = contextlib.ExitStack()
        self.addCleanup(stack.close)
        self.output = stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
        stack.enter_context(patch.object(clean.subprocess, "check_output", side_effect=lambda *a, **kw: self.project))
        stack.enter_context(patch.object(clean, "read_resource", side_effect=self.read))
        self.run_incus = stack.enter_context(patch.object(clean.subprocess, "run", side_effect=self.delete))

    def read(self, project, path):
        self.assertIn(project, {self.project, "default"} if path.startswith("networks/") else {self.project})
        resource, _, name = path.partition("/")
        group = {"networks": self.nets, "instances": self.instances}[resource]
        return copy.deepcopy(group[name] if name else list(group.values()))

    def delete(self, args, *, check):
        self.assertTrue(check)
        verb, option, target = args[1:4]
        self.assertTrue(target.startswith("local:"))
        name = target.removeprefix("local:")
        if verb == "delete":
            self.assertEqual(args[4:], ["--project", self.project])
            self.assertEqual(option, "--force")
            del self.instances[name]
            for net in self.nets.values():
                ref = f"/1.0/instances/{name}"
                if self.project != "default":
                    ref += f"?project={self.project}"
                if ref in net["used_by"]:
                    net["used_by"].remove(ref)
        else:
            self.assertEqual((verb, option), ("network", "delete"))
            self.assertEqual(args[4:], ["--project", self.nets[name]["project"]])
            self.assertFalse(self.nets[name]["used_by"])
            del self.nets[name]

    def test_preview_then_delete_only_owned_resources_and_retry(self):
        clean.clean(False)
        self.run_incus.assert_not_called()
        lines = self.output.getvalue().splitlines()
        self.assertEqual([line.strip() for line in lines if line.startswith("  ")], [
            f"VM {self.legacy} (including all snapshots)", f"VM {self.name} (including all snapshots)",
            f"bridge {self.net}", f"bridge {self.orphan}",
        ])
        before_vms, before_nets = set(self.instances), set(self.nets)
        clean.clean(True)
        self.assertEqual(set(self.instances), before_vms - {self.name, self.legacy})
        self.assertEqual(set(self.nets), before_nets - {self.net, self.orphan})
        self.run_incus.reset_mock()
        clean.clean(True)
        self.run_incus.assert_not_called()

    def test_inherited_bridge_requires_its_owner_in_current_project(self):
        self.project = "sandbox"
        self.nets[self.net]["used_by"] = [f"/1.0/instances/{self.name}?project=sandbox"]
        clean.clean(True)
        self.assertNotIn(self.name, self.instances)
        self.assertNotIn(self.net, self.nets)
        self.assertIn(self.orphan, self.nets)

    def test_replaced_instance_stops_deletion(self):
        def read(project, path):
            obj = self.read(project, path)
            if path.startswith("instances/"):
                obj["config"]["volatile.uuid"] = "replacement"
            return obj
        with patch.object(clean, "read_resource", side_effect=read), self.assertRaisesRegex(ValueError, "changed"):
            clean.clean(True)
        self.run_incus.assert_not_called()


class ArgumentTests(unittest.TestCase):
    def test_cleanup_rejects_ambiguous_arguments(self):
        for args in [("--name", "project"), ("--ye",), ("--yes", "--yes")]:
            result = subprocess.run([str(vm_dir / "devvm.sh"), "clean", *args], capture_output=True)
            self.assertEqual(result.returncode, 2)


if __name__ == "__main__":
    unittest.main()

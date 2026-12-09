"""Preview or remove SafeClaude resources in the current local Incus project."""

import json
import re
import subprocess
import sys
from urllib.parse import urlencode


VM_NAME = re.compile(r"devvm-[a-z][a-z0-9-]{0,47}-([0-9a-f]{8})")


def read_resource(project, resource):
    params = {"project": project}
    if "/" not in resource:
        params["recursion"] = 1
    path = f"local:/1.0/{resource}?{urlencode(params)}"
    return json.loads(subprocess.check_output(["incus", "query", path], text=True))


def bridge_owner(network):
    owner = (network.get("config") or {}).get("user.devvm.owner", "")
    match = VM_NAME.fullmatch(owner)
    if (match and network["managed"] and network["type"] == "bridge"
            and network["name"] == f"dvmp-{match[1]}"):
        return owner
    return None


def vm_network(vm, networks):
    if vm["type"] != "virtual-machine" or not VM_NAME.fullmatch(vm["name"]):
        return None
    nic = vm["devices"].get("eth0", {})
    if nic.get("type") != "nic":
        return None
    net = nic.get("network")
    bridge = networks.get(net)
    if not bridge:
        return None
    if net == "devvmbr0" and bridge["managed"] and bridge["type"] == "bridge":
        if bridge["config"].get("ipv4.address") == "10.63.0.1/24":
            return net
    if bridge_owner(bridge) == vm["name"]:
        return net
    return None


def clean(apply):
    project = subprocess.check_output(["incus", "project", "get-current", "local:"], text=True).strip()
    if not project:
        raise ValueError("Incus returned an empty project")
    networks = {net["name"]: net for net in read_resource(project, "networks")}
    instances = read_resource(project, "instances")
    vms = {vm["name"]: vm for vm in instances if vm_network(vm, networks)}
    vm_urls = {f"/1.0/instances/{name}?{urlencode({'project': project})}" for name in vms}
    if project == "default":
        vm_urls.update(f"/1.0/instances/{name}" for name in vms)
    bridges = {}
    for name, net in networks.items():
        owner = bridge_owner(net)
        if not owner or not vm_urls.issuperset(net["used_by"] or []):
            continue
        # Projects with features.networks=false inherit default's networks.
        # Only claim an inherited bridge while its owning VM proves the link.
        if net["project"] == project or (net["project"] == "default" and owner in vms
                                         and vm_network(vms[owner], networks) == name):
            bridges[name] = net

    print(f"SafeClaude cleanup in local:{project}", flush=True)
    for name in sorted(vms):
        print(f"  VM {name} (including all snapshots)")
    for name in sorted(bridges):
        print(f"  bridge {name}")
    if not vms and not bridges:
        print("No SafeClaude resources to remove.")
        return
    if not apply:
        print("Preview only. Run devvm clean --yes to permanently delete these resources.")
        return

    # Refresh identity and ownership before each deletion. An interrupted run
    # can discover the tagged, unused bridge even after its VM was removed.
    for name, vm in sorted(vms.items()):
        net = vm_network(vm, networks)
        current = read_resource(project, f"instances/{name}")
        current_nets = {net: read_resource(project, f"networks/{net}")}
        if (vm_network(current, current_nets) != net or current["created_at"] != vm["created_at"]
                or current["config"].get("volatile.uuid") != vm["config"].get("volatile.uuid")):
            raise ValueError(f"VM {name} changed during cleanup; rerun devvm clean")
        subprocess.run(["incus", "delete", "--force", f"local:{name}", "--project", project], check=True)
    for name, net in sorted(bridges.items()):
        network_project = net["project"]
        current = read_resource(network_project, f"networks/{name}")
        if (bridge_owner(current) != bridge_owner(net) or current["project"] != network_project
                or current["used_by"]):
            raise ValueError(f"bridge {name} changed or is still in use; rerun devvm clean")
        subprocess.run(["incus", "network", "delete", f"local:{name}", "--project", network_project], check=True)


if __name__ == "__main__":
    if sys.argv[1:] not in ([], ["--yes"]):
        sys.exit("usage: devvm clean [--yes]")
    try:
        clean(bool(sys.argv[1:]))
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        sys.exit(f"devvm clean: {exc}")

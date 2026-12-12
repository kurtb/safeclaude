"""Read a single /24's connection count from the dedicated proxy's socket."""

import ipaddress
import re
import socket
import sys
from pathlib import Path

APPLIED = Path("/run/devvm-proxy-applied")
TABLE = "devvm_per_project"


def connection_cap(config):
    caps = re.findall(
        r"^\s*tcp-request connection reject if \{ sc0_conn_cur gt ([0-9]+) \}\s*$",
        config, re.MULTILINE,
    )
    if len(caps) != 2 or caps[0] != caps[1]:
        raise ValueError("no common HTTP and HTTPS cap in the applied proxy config")
    return int(caps[0])


def connection_count(reply, key):
    lines = reply.splitlines()
    header = rf"# table: {TABLE}, type: ip, size:([0-9]+), used:([0-9]+)"
    table = re.fullmatch(header, lines[0]) if lines else None
    if table is None:
        raise ValueError("could not read the proxy stick table")
    entries = [line for line in lines[1:] if line and not re.fullmatch(header, line)]
    if not entries:
        size, used = map(int, table.groups())
        if used >= size:
            raise ValueError("proxy stick table full; this subnet has no tracked entry")
        return 0
    if len(entries) == 1 and f"key={key}" in entries[0].split():
        count = re.search(r"\bconn_cur=([0-9]+)(?:\s|$)", entries[0])
        if count:
            return int(count[1])
    raise ValueError("could not read the connection count for this subnet")


def usage(cidr, applied=APPLIED):
    subnet = ipaddress.IPv4Network(cidr, strict=False)
    if subnet.prefixlen != 24:
        raise ValueError("this check only supports /24 bridges")
    key = subnet.network_address
    cap = connection_cap((applied / "haproxy.cfg").read_text())
    with socket.socket(socket.AF_UNIX) as client:
        client.settimeout(2)
        client.connect(str(applied / "usage.sock"))
        # HAProxy may return only a blank line for a missing key. Query the
        # table header too, to distinguish an idle subnet from a missing table.
        client.sendall(f"show table;show table {TABLE} key {key}\n".encode("ascii"))
        client.shutdown(socket.SHUT_WR)
        with client.makefile(encoding="ascii") as stream:
            # Read one extra character so an oversized reply is not mistaken for a complete one.
            reply = stream.read(4097)
    if len(reply) > 4096:
        raise ValueError("unexpected reply from the proxy stats socket")
    current = connection_count(reply, key)
    summary = f"proxy connections in accepting worker: {current}/{cap} active on {subnet}"
    if current >= cap:
        return f"WARN  {summary} (quota full at sample time; new connections may be rejected)"
    return f"INFO  {summary}"


if __name__ == "__main__":
    try:
        print(usage(sys.argv[1]))
    except (OSError, ValueError) as exc:
        sys.exit(str(exc))

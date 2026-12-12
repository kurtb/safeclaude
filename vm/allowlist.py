"""Print the exact hostnames shared by Incus DNS and the egress proxy."""

import argparse
import ipaddress
import os
import re
import sys


HOSTNAME = re.compile(rb"([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]")


def read_domains(path, warn_legacy):
    with open(path, "rb") as lines:
        info = os.fstat(lines.fileno())
        if info.st_uid != 0 or info.st_mode & 0o022:
            sys.exit(f"FATAL: {path} must be root-owned and not group/world-writable")
        for number, line in enumerate(lines, 1):
            name = line.strip()
            if not name or name.startswith(b"#"):
                continue
            if name.startswith(b"cidr:"):
                if warn_legacy:
                    print("note: 'cidr:' prefixes in the allowlist are ignored", file=sys.stderr)
                    warn_legacy = False
                name = name[5:]
            name = name.lower()
            if len(name) > 253 or not HOSTNAME.fullmatch(name):
                sys.exit(f"FATAL: {path}:{number}: not a plain host name in the allowlist")
            yield name.decode("ascii")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dns", type=ipaddress.IPv4Address, metavar="UPSTREAM")
    parser.add_argument("files", nargs="+")
    args = parser.parse_args()
    # Validate every file before emitting any names, including on read errors.
    try:
        domains = {name for path in args.files for name in read_domains(path, warn_legacy=not args.dns)}
    except OSError as error:
        sys.exit(f"FATAL: cannot read allowlist: {error}")
    if not domains:
        sys.exit("FATAL: the allowlist is empty; refusing to apply")
    if args.dns:
        print("no-resolv")
    for name in sorted(domains):
        print(f"server=/{name}/{args.dns}" if args.dns else name)


if __name__ == "__main__":
    main()

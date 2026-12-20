"""Read-only Debian/Ubuntu host preflight. Run with the distro's python3."""

import argparse
import base64
import collections
import functools
import hashlib
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

try:
    import apt
    import apt_pkg
except ImportError:
    sys.exit("FAIL python3-apt: install the distro bindings: sudo apt install python3-apt")


ZABBLY_REPOSITORY = "https://pkgs.zabbly.com/incus/stable/"
ZABBLY_KEY = "4EFC590696CB15B87C73A3AD82CC8797C838DCFD"  # As pinned in internal/hostinstall/packages.go.
DISTRO_KEYRINGS = {"Ubuntu": "/usr/share/keyrings/ubuntu-archive-keyring.gpg",
                   "Debian": "/usr/share/keyrings/debian-archive-keyring.gpg"}
KEYRING_PACKAGES = {"Ubuntu": "ubuntu-keyring", "Debian": "debian-archive-keyring"}
DISTRO_LABELS = {("Ubuntu", "Ubuntu"), ("Debian", "Debian"), ("Debian", "Debian-Security")}
APT_FALSE = {"no", "false", "without", "off", "disable", "0"}
Index = collections.namedtuple("Index", "filename site origin label archive trusted")
Target = collections.namedtuple("Target", "entry repository base")


def indexes(version):
    """The APT package indexes offering this exact version, without the dpkg status file."""
    found = []
    for packagefile, _ in version._cand.file_list:
        index = version.package._pcache._list.find_index(packagefile)
        if packagefile.archive != "now":
            found.append(Index(packagefile.filename, packagefile.site, packagefile.origin,
                               packagefile.label, packagefile.archive, bool(index and index.is_trusted)))
    return found


@functools.lru_cache(maxsize=None)
def index_targets():
    """Each configured index file with its source entry, repository and Release directory."""
    listing = subprocess.check_output([
        "/usr/bin/apt-get", "--no-release-info", "--format",
        "$(FILENAME)\t$(SOURCESENTRY)\t$(REPO_URI)\t$(BASE_URI)", "indextargets",
    ], text=True)
    return {filename: Target(*rest) for filename, *rest in
            (line.split("\t") for line in listing.splitlines())}


def source_options(entry):
    """Options of the one-line ("file:line") or deb822 ("file:stanza") source entry."""
    path, number = entry.rsplit(":", 1)
    lines = Path(path).read_text().splitlines()
    if not path.endswith(".sources"):
        match = re.match(r"\s*deb(?:-src)?\s+\[([^]]*)\]", lines[int(number) - 1])
        options = match.group(1).split() if match else []
        # Fold "key+=value" and "key-=value" into the key so trusted+=yes is still seen.
        return {key.lower().rstrip("+-"): value.strip('"') for key, _, value in (o.partition("=") for o in options)}
    # APT counts stanzas with a field, including disabled ones; comment lines are not fields.
    stanzas, fields, key = [], {}, None
    for line in [line for line in lines if not line.startswith("#")] + [""]:
        if not line.strip():
            if fields:
                stanzas.append(fields)
            fields, key = {}, None
        elif line[0] in " \t" and key:
            fields[key] += "\n" + ("" if line.strip() == "." else line.strip())
        else:
            key, _, value = line.partition(":")
            key = key.strip().lower()
            fields[key] = value.strip()
    return stanzas[int(number) - 1]


def dearmor(data):
    """Binary OpenPGP packets from a binary keyring or armored public key blocks; gpgv 2.2 reads only binary."""
    if b"-----BEGIN PGP" not in data:
        return data
    blocks = re.findall(rb"-----BEGIN PGP PUBLIC KEY BLOCK-----(.*?)-----END PGP PUBLIC KEY BLOCK-----",
                        data.replace(b"\r", b""), re.S)
    return b"".join(base64.b64decode(b"".join(
        line for line in block.partition(b"\n\n")[2].split() if not line.startswith(b"="))) for block in blocks)


def apt_keyrings(signed_by):
    """Keys APT may use for a source: its Signed-By files or inline key, and the global keyrings."""
    keys = [signed_by.encode()] if "BEGIN PGP" in signed_by else [
        Path(path).read_bytes() for path in signed_by.replace(",", " ").split()
        if path.startswith("/") and Path(path).is_file()]
    parts = Path(apt_pkg.config.find_dir("Dir::Etc::trustedparts"))
    for path in [Path(apt_pkg.config.find_file("Dir::Etc::trusted"))] + sorted(parts.glob("*")):
        if path.suffix in {".gpg", ".asc"} and path.is_file():
            keys.append(path.read_bytes())
    return keys


def release_signers(target, keys):
    """Primary-key fingerprints of good signatures on the Release file APT fetched for target, or None."""
    if not Path("/usr/bin/gpgv").is_file():
        raise ValueError("gpgv is needed to check APT signatures; sudo apt install gpgv")
    lists = Path(apt_pkg.config.find_dir("Dir::State::lists"))
    release = lists / apt_pkg.uri_to_filename(target.base + "InRelease")
    files = [release]
    if not release.exists():
        release = lists / apt_pkg.uri_to_filename(target.base + "Release")
        files = [release.with_name(release.name + ".gpg"), release]
    if not release.exists():
        return None
    with tempfile.TemporaryDirectory() as home:
        keyring = Path(home, "keyring.gpg")
        keyring.write_bytes(b"".join(dearmor(key) for key in keys))
        status = subprocess.run([
            "/usr/bin/gpgv", "--homedir", home, "--status-fd", "1", "--keyring", str(keyring), *map(str, files)
        ], capture_output=True, text=True, timeout=60).stdout
    signers, good = set(), False
    for words in (line.split() for line in status.splitlines() if line.startswith("[GNUPG:] ")):
        if words[1] == "BADSIG":
            return set()
        if words[1] == "NEWSIG":
            good = False
        good = good or words[1] == "GOODSIG"
        if words[1] == "VALIDSIG" and good:
            signers.add(words[-1])
    return signers


def index_problem(index, target, incus):
    """Why APT's trust in an index does not establish a supported publisher, or None."""
    if not index.trusted or not index.site:
        return "the index is not signed"
    if not target:
        return "the index is not from an enabled APT source"
    options = source_options(target.entry)
    if options.get("trusted", "no").lower() not in APT_FALSE:
        return f"{target.entry} skips signature checks (trusted=yes)"
    if (index.origin, index.label) in DISTRO_LABELS:
        keyring = Path(DISTRO_KEYRINGS[index.origin])
        if not keyring.is_file():
            return f"{keyring} is missing; sudo apt install {KEYRING_PACKAGES[index.origin]}"
        keys, wanted, publisher = [keyring.read_bytes()], None, index.origin
    elif incus and (index.site, index.origin, index.label) == ("pkgs.zabbly.com", "pkgs.zabbly.com", "incus-stable"):
        if target.repository != ZABBLY_REPOSITORY:
            return f"{target.repository} is not {ZABBLY_REPOSITORY}"
        keys, wanted, publisher = apt_keyrings(options.get("signed-by", "")), {ZABBLY_KEY}, "Zabbly"
    else:
        return "not a supported repository"
    signers = release_signers(target, keys)
    if signers is None:
        return f"no Release file for {target.base} in the APT lists; run sudo apt update"
    if not signers or (wanted and not signers & wanted):
        return f"{target.base} is not signed by the {publisher} archive key"
    return None


def provenance(version, incus):
    """Indexes offering version; each must be signed by its distro or the pinned Zabbly key."""
    try:
        found = indexes(version)
    except AttributeError as err:  # indexes() reads python3-apt internals.
        raise ValueError(f"cannot read APT index metadata from this python3-apt ({err})") from err
    if not found:
        raise ValueError(f"{version.version} not offered by a supported repository (no enabled APT index); "
                         "restore the supported APT source")
    targets = index_targets()
    for index in found:
        # Acquire::GzipIndexes keeps the index compressed under the target's name.
        stem, _, suffix = index.filename.rpartition(".")
        target = targets.get(index.filename) or (
            targets.get(stem) if suffix in {"gz", "xz", "bz2", "lzma", "lz4", "zst"} else None)
        try:
            problem = index_problem(index, target, incus)
        except (IndexError, OSError, subprocess.SubprocessError) as err:
            problem = f"cannot check its APT source: {err}"
        if problem:
            raise ValueError(f"{version.version} not unambiguously offered by a supported repository "
                             f"({index.site or index.filename}: {problem}); "
                             "restore the supported APT source and remove conflicting sources")
    return found


def check_binary(pkg, command):
    # Check the final target, not just /usr/bin/incus (a symlink on Zabbly).
    # Do not execute possibly unpackaged or locally overwritten binaries.
    found = shutil.which(command)
    if not found:
        raise ValueError(f"{command} not on PATH")
    path = Path(found).resolve(strict=True)
    sums = subprocess.run(
        ["/usr/bin/dpkg-query", "--control-show", pkg.fullname, "md5sums"],
        capture_output=True, text=True, check=True,
    ).stdout
    for line in sums.splitlines():
        checksum, filename = line.split(maxsplit=1)
        listed = Path("/") / filename
        # Debian's merged /usr can make /sbin and /usr/sbin aliases.
        if listed.name != path.name or listed.parent.resolve() / listed.name != path:
            continue
        digest = hashlib.md5(usedforsecurity=False)
        with path.open("rb") as binary:
            for chunk in iter(lambda: binary.read(1024 * 1024), b""):
                digest.update(chunk)
        if digest.hexdigest() != checksum:
            raise ValueError(f"{path} differs from the packaged binary")
        return
    raise ValueError(f"{found} is not the binary from {pkg.name} (remove the snap/local override)")


def check_package(cache, name, command=None, minimum=None):
    if name not in cache or not cache[name].is_installed:
        raise ValueError("package not installed")
    pkg = cache[name]
    installed = pkg.installed
    state = subprocess.check_output([
        "/usr/bin/dpkg-query", "--show", "-f=${db:Status-Status} ${db:Status-Eflag}", pkg.fullname
    ], text=True)
    if state != "installed ok":
        raise ValueError(f"incomplete dpkg installation ({state}); finish configuring the package")
    if pkg.is_now_broken:
        raise ValueError("broken package dependencies")
    if minimum and apt_pkg.version_compare(apt_pkg.upstream_version(installed.version), minimum) < 0:
        raise ValueError(f"installed {installed.version}; need >= {minimum}")
    if not pkg.candidate or pkg.candidate.version != installed.version:
        candidate = pkg.candidate.version if pkg.candidate else "(none)"
        raise ValueError(f"installed {installed.version}; APT candidate {candidate}")
    # dpkg does not store historical download URLs. Require the exact installed
    # version in an enabled, signed index; /var/lib/dpkg/status alone isn't one.
    origins = provenance(installed, name.startswith("incus"))
    # Pinning can hide a newer version in the same repository from candidate.
    sources = {(o.site, o.archive, o.label) for o in origins}
    for version in pkg.versions:
        if apt_pkg.version_compare(version.version, installed.version) > 0 and any(
            (o.site, o.archive, o.label) in sources for o in version.origins
        ):
            raise ValueError(f"installed {installed.version}; repository offers {version.version} (check APT pins)")
    if command:
        check_binary(pkg, command)
    source = origins[0]
    return f"{installed.version} ({source.site}, {source.label}/{source.archive})"


def check_candidate(cache, name, minimum):
    candidate = cache[name].candidate if name in cache else None
    if not candidate:
        raise ValueError("no APT candidate")
    provenance(candidate, name.startswith("incus"))
    if minimum and apt_pkg.version_compare(apt_pkg.upstream_version(candidate.version), minimum) < 0:
        raise ValueError(f"candidate {candidate.version}; need >= {minimum}")
    return candidate.version


def check_dnsmasq_service(cache):
    if "dnsmasq" not in cache or not cache["dnsmasq"].is_installed:
        return "no full service package installed"
    # A disabled unit can start on demand. Recheck on each bridge setup and in doctor.
    state = subprocess.check_output([
        "/usr/bin/systemctl", "show", "--property=LoadState,ActiveState,UnitFileState",
        "dnsmasq.service",
    ], text=True, timeout=10)
    properties = set(state.splitlines())
    if properties == {"LoadState=loaded", "ActiveState=inactive", "UnitFileState=disabled"}:
        return "standalone service inactive and disabled"
    if properties == {"LoadState=masked", "ActiveState=inactive", "UnitFileState=masked"}:
        return "standalone service inactive and persistently masked"
    raise ValueError("standalone dnsmasq.service must be inactive and either disabled or persistently masked. "
                     f"Observed {', '.join(sorted(properties))}. It can conflict with Incus DNS/DHCP. "
                     "Stop running guests with devvm stop in each project. Check systemctl status "
                     "dnsmasq.service and keep any required host service intact.")


def main(*, candidates=False, dnsmasq_only=False):
    cache = apt.Cache(memonly=True)
    failed = False
    try:
        service = check_dnsmasq_service(cache)
        if not dnsmasq_only:
            print(f"OK   dnsmasq: {service}")
    except (ValueError, OSError, subprocess.SubprocessError) as err:
        print(f"FAIL dnsmasq: {err}", file=sys.stderr if dnsmasq_only else sys.stdout)
        failed = True
    if dnsmasq_only:
        return int(failed)
    checks = [
        ("incus", None, "7.5.1"), ("incus-client", "incus", "7.5.1"),
        ("haproxy", "haproxy", "2.8"), ("nftables", "nft", None),
        ("dnsmasq-base", "dnsmasq", None), ("jq", "jq", None),
        ("bind9-dnsutils", "dig", None),
    ]
    if candidates and not shutil.which("git"):
        checks.append(("git", None, None))
    if "incus-base" in cache and cache["incus-base"].is_installed:
        checks.insert(1, ("incus-base", None, "7.5.1"))
    for name, command, minimum in checks:
        try:
            details = (check_candidate(cache, name, minimum) if candidates
                       else check_package(cache, name, command, minimum))
            print(f"OK   {name}: {details}")
        except (ValueError, OSError, subprocess.CalledProcessError) as err:
            fix = f"sudo apt update && sudo apt install --reinstall {name}"
            if name.startswith("incus"):
                fix += " (Zabbly stable recommended: https://github.com/zabbly/incus#stable-repository)"
            print(f"FAIL {name}: {err}; {fix}")
            failed = True
    return int(failed)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--candidates", action="store_true")
    mode.add_argument("--dnsmasq-only", action="store_true")
    args = parser.parse_args()
    sys.exit(main(candidates=args.candidates, dnsmasq_only=args.dnsmasq_only))

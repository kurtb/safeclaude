#!/usr/bin/python3
"""Offline host preflight regression tests: /usr/bin/python3 -B vm/test/host-packages-test.py"""
import contextlib
import importlib.util
import io
import os
import re
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace as Record
from unittest.mock import patch

spec = importlib.util.spec_from_file_location(
    "preflight", Path(__file__).resolve().parents[1] / "host" / "check-packages.py"
)
preflight = importlib.util.module_from_spec(spec)
spec.loader.exec_module(preflight)
preflight.apt_pkg.init_system()

LISTS = "/var/lib/apt/lists/"
ZABBLY = preflight.Index(LISTS + "pkgs.zabbly.com_incus_stable_dists_noble_main_binary-amd64_Packages",
                         "pkgs.zabbly.com", "pkgs.zabbly.com", "incus-stable", "noble", True)
UBUNTU = preflight.Index(LISTS + "mirror.example_ubuntu_dists_noble_main_binary-amd64_Packages",
                         "mirror.example", "Ubuntu", "Ubuntu", "noble", True)
STATUS = Record(trusted=False, site="", origin="", label="", archive="now")


def version(number, *origins):
    return Record(version=number, origins=list(origins))


def package(current, candidate=None, newer=None):
    return Record(is_installed=True, installed=current, name="incus", fullname="incus:amd64",
                  candidate=candidate or current, versions=[newer or current, current],
                  is_now_broken=False)


class PackageTests(unittest.TestCase):
    def test_checkout_preflight_needs_no_go_or_dpkg(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "host").mkdir()
            (root / "bin").mkdir()
            (root / "bin" / "dirname").symlink_to("/usr/bin/dirname")
            script = root / "install-host.sh"
            shutil.copyfile(Path(preflight.__file__).parents[1] / script.name, script)
            (root / "host" / "check-packages.py").write_text("print('checked APT metadata')\nraise SystemExit(7)\n")
            result = subprocess.run(
                ["/bin/bash", script, "--check"], env={"PATH": str(root / "bin")},
                capture_output=True, text=True,
            )
            self.assertEqual(result.returncode, 7, result.stderr)
            self.assertIn("Checking installed packages against local APT indexes", result.stdout)
            self.assertIn("checked APT metadata", result.stdout)

    def check(self, pkg, state="installed ok"):
        with patch.object(preflight.subprocess, "check_output", return_value=state), \
                patch.object(preflight, "indexes", lambda v: [o for o in v.origins if o.archive != "now"]), \
                patch.object(preflight, "index_targets", return_value={UBUNTU.filename: 1, ZABBLY.filename: 1}), \
                patch.object(preflight, "index_problem", side_effect=lambda index, target, incus: None
                             if target and index in [UBUNTU, ZABBLY] else "not a supported repository"):
            return preflight.check_package({"incus": pkg}, "incus", minimum="7.5.1")

    def test_zabbly_source_matches_go_installer(self):
        native = Path(preflight.__file__).parents[1] / "internal" / "hostinstall" / "packages.go"
        installer = native.read_text()
        self.assertRegex(installer, rf'zabblyKey\s*=\s*"{preflight.ZABBLY_KEY}"')
        repository = re.escape(preflight.ZABBLY_REPOSITORY.removesuffix("/"))
        self.assertRegex(installer, rf'zabblyURL\s*=\s*"{repository}"')

    def test_unconfigured_package(self):
        with self.assertRaisesRegex(ValueError, "incomplete dpkg installation"):
            self.check(package(version("7.6", ZABBLY)), state="unpacked ok")

    def test_current_distro_and_zabbly_sources(self):
        for source in [UBUNTU, ZABBLY]:
            with self.subTest(site=source.site):
                self.assertIn(source.site, self.check(package(version("1:7.5.1-1", STATUS, source))))

    def test_old_epoch_version(self):
        with self.assertRaisesRegex(ValueError, "need >= 7.5.1"):
            self.check(package(version("2:6.0.0-4", UBUNTU)))

    def test_new_candidate(self):
        with self.assertRaisesRegex(ValueError, "candidate 7.6"):
            self.check(package(version("7.5.1", ZABBLY), candidate=version("7.6", ZABBLY)))

    def test_pinned_old_version(self):
        with self.assertRaisesRegex(ValueError, "repository offers 7.6"):
            self.check(package(version("7.5.1", ZABBLY), newer=version("7.6", ZABBLY)))

    def test_local_or_ambiguous_version(self):
        for origins in [(STATUS,), (ZABBLY, ZABBLY._replace(label="incus-daily")),
                        (ZABBLY._replace(site="unrelated.example"),),
                        (UBUNTU._replace(filename=LISTS + "unconfigured_Packages"),)]:
            with self.subTest(origins=origins), self.assertRaisesRegex(ValueError, "supported repository"):
                self.check(package(version("7.6", *origins)))

    def test_missing_server(self):
        with self.assertRaisesRegex(ValueError, "not installed"):
            preflight.check_package({"incus-client": package(version("7.6", ZABBLY))}, "incus")

    def test_dnsmasq_base_only_needs_no_service_check(self):
        with patch.object(preflight.subprocess, "check_output") as systemctl:
            preflight.check_dnsmasq_service({})
            preflight.check_dnsmasq_service({"dnsmasq": Record(is_installed=False)})
            systemctl.assert_not_called()

    def test_installed_dnsmasq_requires_inactive_disabled_or_masked(self):
        cache = {"dnsmasq": Record(is_installed=True)}
        for loaded, active, unit, accepted in [
            ("masked", "inactive", "masked", True),
            ("masked", "active", "masked", False),
            ("masked", "failed", "masked", False),
            ("masked", "inactive", "masked-runtime", False),
            ("loaded", "inactive", "disabled", True),
            ("loaded", "inactive", "enabled", False),
            ("loaded", "active", "disabled", False),
            ("loaded", "activating", "disabled", False),
            ("loaded", "failed", "disabled", False),
            ("loaded", "inactive", "masked", False),
            ("loaded", "active", "enabled", False),
            ("not-found", "inactive", "", False),
        ]:
            state = f"LoadState={loaded}\nActiveState={active}\nUnitFileState={unit}\n"
            with self.subTest(state=state), patch.object(preflight.subprocess, "check_output", return_value=state):
                if accepted:
                    expected = "disabled" if unit == "disabled" else "persistently masked"
                    self.assertEqual(preflight.check_dnsmasq_service(cache), f"standalone service inactive and {expected}")
                else:
                    with self.assertRaisesRegex(ValueError, "must be inactive"):
                        preflight.check_dnsmasq_service(cache)

    def test_unavailable_systemctl_fails_preflight(self):
        cache = {"dnsmasq": Record(is_installed=True)}
        for error in [preflight.subprocess.TimeoutExpired("systemctl", 10),
                      preflight.subprocess.CalledProcessError(1, "systemctl")]:
            with self.subTest(error=error), patch.object(preflight.apt, "Cache", return_value=cache), \
                    patch.object(preflight, "check_package", return_value="available"), \
                    patch.object(preflight.subprocess, "check_output", side_effect=error), \
                    contextlib.redirect_stdout(io.StringIO()) as output, \
                    contextlib.redirect_stderr(io.StringIO()) as errors:
                self.assertEqual(preflight.main(), 1)
                self.assertIn("FAIL dnsmasq:", output.getvalue())
                self.assertEqual(preflight.main(dnsmasq_only=True), 1)
                self.assertIn("FAIL dnsmasq:", errors.getvalue())

    def test_unowned_or_modified_command_not_executed(self):
        pkg = Record(name="incus-client", fullname="incus-client:amd64")
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            binary = root / "incus"
            marker = root / "called"
            binary.write_text(f"#!/bin/sh\n: > {marker}\n")
            binary.chmod(0o755)
            for recorded, reason in [("opt/incus/bin/incus", "not the binary"),
                                     (str(binary).lstrip("/"), "differs")]:
                sums = Record(stdout=f"{'0' * 32}  {recorded}\n")
                with self.subTest(recorded=recorded), patch.dict(os.environ, PATH=temp), \
                        patch.object(preflight.subprocess, "run", return_value=sums), \
                        self.assertRaisesRegex(ValueError, reason):
                    preflight.check_binary(pkg, "incus")
            self.assertFalse(marker.exists())


def gpg(home, *args, data=None):
    return subprocess.run(["gpg", "--batch", "--quiet", "--homedir", home, *args],
                          input=data, capture_output=True, check=True).stdout


@unittest.skipUnless(shutil.which("gpg"), "needs gpg to create throwaway fixture keys")
class IndexTrustTests(unittest.TestCase):
    """Benign fixtures: local throwaway keys stand in for the archive and Zabbly keys."""

    @classmethod
    def setUpClass(cls):
        cls.temp = tempfile.TemporaryDirectory(prefix="apt-trust.")
        cls.root = root = Path(cls.temp.name)
        cls.home = str(root / "gnupg")
        os.mkdir(cls.home, 0o700)
        cls.keys = {}
        for name in ["archive", "other"]:
            gpg(cls.home, "--passphrase", "", "--quick-gen-key", f"{name} <{name}@example.invalid>",
                "ed25519", "sign", "never")
            listing = gpg(cls.home, "--with-colons", "--list-keys", f"{name}@example.invalid").decode()
            cls.keys[name] = next(line.split(":")[9] for line in listing.splitlines() if line.startswith("fpr:"))
            (root / f"{name}.gpg").write_bytes(gpg(cls.home, "--export", cls.keys[name]))
            (root / f"{name}.asc").write_bytes(gpg(cls.home, "--armor", "--export", cls.keys[name]))
        (root / "lists").mkdir()
        (root / "trusted.gpg.d").mkdir()
        cls.config = {key: preflight.apt_pkg.config.find(key) for key in
                      ["Dir::State::lists", "Dir::Etc::trusted", "Dir::Etc::trustedparts"]}
        preflight.apt_pkg.config.set("Dir::State::lists", str(root / "lists"))
        preflight.apt_pkg.config.set("Dir::Etc::trusted", str(root / "trusted.gpg"))
        preflight.apt_pkg.config.set("Dir::Etc::trustedparts", str(root / "trusted.gpg.d"))
        cls.patches = [patch.object(preflight, "DISTRO_KEYRINGS", {"Ubuntu": str(root / "archive.gpg"),
                                                                    "Debian": str(root / "archive.gpg")}),
                       patch.object(preflight, "ZABBLY_KEY", cls.keys["archive"])]
        for patcher in cls.patches:
            patcher.start()

    @classmethod
    def tearDownClass(cls):
        for patcher in cls.patches:
            patcher.stop()
        for key, value in cls.config.items():
            preflight.apt_pkg.config.set(key, value)
        subprocess.run(["gpgconf", "--homedir", cls.home, "--kill", "gpg-agent"], check=False)
        cls.temp.cleanup()

    def source(self, name, text, number, repository, suite="noble"):
        (self.root / name).write_text(text)
        return preflight.Target(f"{self.root / name}:{number}", repository, f"{repository}dists/{suite}/")

    def release(self, base, signer, detached=False, tamper=False):
        lists = self.root / "lists"
        text = f"Origin: fixture\nLabel: fixture\nSuite: noble\nDate: {base}\n".encode()
        if detached:
            release = lists / preflight.apt_pkg.uri_to_filename(base + "Release")
            release.write_bytes(text + (b"Tampered: yes\n" if tamper else b""))
            signature = gpg(self.home, "--local-user", self.keys[signer], "--detach-sign", data=text)
            release.with_name(release.name + ".gpg").write_bytes(signature)
        else:
            signed = gpg(self.home, "--local-user", self.keys[signer], "--clearsign", data=text)
            if tamper:
                signed = signed.replace(b"Suite: noble", b"Suite: other")
            (lists / preflight.apt_pkg.uri_to_filename(base + "InRelease")).write_bytes(signed)

    def ubuntu_mirror(self):
        # APT numbers deb822 stanzas with a field, disabled ones included; comment paragraphs are skipped.
        return self.source("ubuntu.sources", "# Mirror\n\nTypes: deb\nURIs: http://old.example/ubuntu\n"
                           "Suites: noble\nComponents: main\nEnabled: no\n\n# Comment only\n\n\n"
                           "Types: deb\n# inline comment\nURIs: http://mirror.example/ubuntu\nSuites: noble\n"
                           "Components: main\nSigned-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n",
                           2, "http://mirror.example/ubuntu/")

    def zabbly(self, options="", repository="https://pkgs.zabbly.com/incus/stable/"):
        return self.source("zabbly.list", f"# Zabbly stable\ndeb {options} {repository} noble main\n", 2, repository)

    def test_signed_distro_mirror_and_zabbly_sources(self):
        mirror = self.ubuntu_mirror()
        self.release(mirror.base, "archive")
        self.assertIsNone(preflight.index_problem(UBUNTU, mirror, False))
        security = self.source("debian.list", "deb http://deb.example/debian-security trixie-security main\n",
                               1, "http://deb.example/debian-security/", "trixie-security")
        self.release(security.base, "archive", detached=True)
        debian = UBUNTU._replace(site="deb.example", origin="Debian", label="Debian-Security")
        self.assertIsNone(preflight.index_problem(debian, security, False))
        for signed_by in [self.root / "archive.asc", self.root / "archive.gpg", f'"{self.root / "archive.asc"}"']:
            with self.subTest(signed_by=signed_by):
                zabbly = self.zabbly(f"[ arch=amd64 signed-by={signed_by} ]")
                self.release(zabbly.base, "archive")
                self.assertIsNone(preflight.index_problem(ZABBLY, zabbly, True))
        key = "".join(f" {line or '.'}\n" for line in (self.root / "archive.asc").read_text().splitlines())
        inline = self.source("zabbly.sources", "Types: deb\nURIs: https://pkgs.zabbly.com/incus/stable\n"
                             f"Suites: noble\nComponents: main\nSigned-By:\n{key}",
                             1, "https://pkgs.zabbly.com/incus/stable/")
        self.assertIsNone(preflight.index_problem(ZABBLY, inline, True))

    def test_index_trust_overrides_and_other_signers_fail(self):
        mirror = self.ubuntu_mirror()
        trusted_list = self.source("trusted.list", "deb [trusted=yes] http://mirror.example/ubuntu noble main\n",
                                   1, "http://mirror.example/ubuntu/")
        trusted_sources = self.source("trusted.sources", "Types: deb\nURIs: http://mirror.example/ubuntu\n"
                                      "Suites: noble\nComponents: main\nTrusted: yes\n",
                                      1, "http://mirror.example/ubuntu/")
        self.release(mirror.base, "archive")
        third_party = self.source("vendor.list", "deb [signed-by=/etc/apt/keyrings/vendor.gpg] "
                                  "https://vendor.example/ubuntu noble main\n", 1, "https://vendor.example/ubuntu/")
        self.release(third_party.base, "other")
        tampered = mirror._replace(base="http://tampered.example/ubuntu/dists/noble/")
        self.release(tampered.base, "archive", tamper=True)
        tampered_detached = mirror._replace(base="http://detached.example/ubuntu/dists/noble/")
        self.release(tampered_detached.base, "archive", detached=True, tamper=True)
        trusted_plus = self.source("plus.list", "deb [trusted+=yes] http://mirror.example/ubuntu noble main\n",
                                   1, "http://mirror.example/ubuntu/")
        http_zabbly = self.zabbly(f"[signed-by={self.root / 'archive.asc'}]", "http://pkgs.zabbly.com/incus/stable/")
        self.release(http_zabbly.base, "archive")
        for index, target, incus, reason in [
            (UBUNTU, trusted_list, False, "trusted=yes"),
            (UBUNTU, trusted_sources, False, "trusted=yes"),
            (UBUNTU, trusted_plus, False, "trusted=yes"),
            (UBUNTU._replace(site="vendor.example"), third_party, False, "not signed by the Ubuntu archive key"),
            (UBUNTU, tampered, False, "not signed by the Ubuntu archive key"),
            (UBUNTU, tampered_detached, False, "not signed by the Ubuntu archive key"),
            (UBUNTU, mirror._replace(base="http://unfetched.example/ubuntu/dists/noble/"), False, "no Release file"),
            (UBUNTU._replace(trusted=False), mirror, False, "not signed"),
            (UBUNTU, None, False, "not from an enabled APT source"),
            (UBUNTU._replace(origin="Vendor"), mirror, False, "not a supported repository"),
            (ZABBLY, http_zabbly, False, "not a supported repository"),
            (ZABBLY, http_zabbly, True, "is not https://pkgs.zabbly.com/incus/stable/"),
        ]:
            with self.subTest(target=target, reason=reason):
                self.assertRegex(preflight.index_problem(index, target, incus) or "", reason)
        zabbly = self.zabbly(f"[signed-by={self.root / 'other.asc'}]")
        self.release(zabbly.base, "other")
        self.assertRegex(preflight.index_problem(ZABBLY, zabbly, True), "not signed by the Zabbly archive key")
        (self.root / "trusted.gpg.d" / "other.gpg").write_bytes((self.root / "other.gpg").read_bytes())
        try:
            self.assertRegex(preflight.index_problem(ZABBLY, self.zabbly(), True), "not signed by the Zabbly")
        finally:
            (self.root / "trusted.gpg.d" / "other.gpg").unlink()

    def test_unreadable_trust_inputs_fail_cleanly(self):
        mirror = self.ubuntu_mirror()
        self.release(mirror.base, "archive")
        with patch.dict(preflight.DISTRO_KEYRINGS, Ubuntu=str(self.root / "absent.gpg")):
            self.assertRegex(preflight.index_problem(UBUNTU, mirror, False), "absent.gpg is missing; .*-keyring")
        with patch.object(preflight, "indexes", return_value=[UBUNTU]), \
                patch.object(preflight, "index_targets", return_value={UBUNTU.filename: mirror._replace(
                    entry=mirror.entry.rpartition(":")[0] + ":9")}), \
                self.assertRaisesRegex(ValueError, "cannot check its APT source"):
            preflight.provenance(Record(version="1.0"), False)
        with patch.object(preflight, "indexes", side_effect=AttributeError("_cand")), \
                self.assertRaisesRegex(ValueError, "cannot read APT index metadata"):
            preflight.provenance(Record(version="1.0"), False)

    def test_compressed_index_uses_its_target(self):
        mirror = self.ubuntu_mirror()
        self.release(mirror.base, "archive")
        index = UBUNTU._replace(filename=UBUNTU.filename + ".lz4")
        with patch.object(preflight, "indexes", return_value=[index]), \
                patch.object(preflight, "index_targets", return_value={UBUNTU.filename: mirror}):
            self.assertEqual(preflight.provenance(Record(version="1.0"), False), [index])
        with patch.object(preflight, "indexes", return_value=[]), \
                self.assertRaisesRegex(ValueError, "not offered by a supported repository"):
            preflight.provenance(Record(version="1.0"), False)


if __name__ == "__main__":
    unittest.main()

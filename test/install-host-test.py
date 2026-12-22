"""Offline bootstrap tests. The release matrix also runs these as root."""
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path


class BootstrapTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="host install ")
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name) / "vm"
        self.root.mkdir()
        self.script = self.root / "install-host.sh"
        shutil.copyfile(Path(__file__).resolve().parents[1] / "vm" / self.script.name, self.script)
        self.tools = self.root / "tools"
        self.tools.mkdir()
        for name in ("dirname", "mktemp", "rm", "chmod"):
            (self.tools / name).symlink_to("/usr/bin/" + name)
        self.work = self.root / "build"
        self.work.mkdir()
        self.stub("dpkg", 'echo "$ARCH"')

    def stub(self, name, body):
        path = self.tools / name
        path.write_text("#!/bin/bash\nset -eu\n" + body + "\n")
        path.chmod(0o755)

    def invoke(self, *args, arch="amd64", code=1):
        result = subprocess.run(
            ["/bin/bash", self.script, *args], capture_output=True, text=True,
            env={"ARCH": arch, "PATH": str(self.tools), "TMPDIR": str(self.work),
                 "GOFLAGS": "-race", "GOWORK": "unused", "GOTOOLCHAIN": "auto"},
        )
        self.assertEqual(result.returncode, code, result.stderr)
        self.assertEqual(list(self.work.iterdir()), [])
        return result.stderr

    def test_checkout_usage(self):
        for args in [("--invalid",), ("",), ("--check", "--skip-packages")]:
            self.assertIn("usage:", self.invoke(*args, code=2))

    @unittest.skipIf(os.geteuid() == 0, "needs a normal operator")
    def test_checkout_requires_root_before_build(self):
        for args in [(), ("--skip-packages",)]:
            self.assertIn("run as root:", self.invoke(*args))

    def test_checkout_check_builds_as_operator(self):
        self.assertIn("Checkout installs require", self.invoke("--check"))
        self.stub("go", "exit 23")
        self.invoke("--check", code=23)

    def test_release_never_builds(self):
        self.stub("go", "exit 99")
        (self.root / ".release-bundle").touch()
        for arch in ("amd64", "arm64"):
            self.assertIn(f"missing release binary: {self.root}/bin/linux-{arch}/devvm",
                          self.invoke("--check", arch=arch))
        self.assertIn("only amd64 and arm64", self.invoke("--check", arch="i386"))
        self.stub("dpkg", "exit 3")
        self.assertIn("dpkg --print-architecture failed", self.invoke("--check"))

    def test_missing_marker_does_not_turn_release_into_checkout(self):
        self.stub("go", "exit 99")
        (self.root / "bin/linux-arm64").mkdir(parents=True)
        self.assertIn("invalid release marker", self.invoke())

    @unittest.skipUnless(os.geteuid() == 0, "checkout build requires root")
    def test_checkout_build_and_cleanup(self):
        self.assertIn("Checkout installs require", self.invoke())
        self.stub("go", "exit 23")
        self.invoke(code=23)
        self.stub("go", r"""
[[ $GOTOOLCHAIN == local && $GOWORK == off && -z $GOFLAGS ]]
[[ $CGO_ENABLED == 0 && $GOOS == linux && $GOARCH == "$ARCH" ]]
[[ $1 == build && $2 == -C && $3 -ef "${TMPDIR%/vm/build}" ]]
[[ $4 == -trimpath && $5 == -buildvcs=false && $6 == -mod=readonly && $7 == -o && $9 == ./cmd/devvm ]]
printf '%s\n' '#!/bin/bash' '[[ $1 == __install-host && $2/install-host.sh == "$3" && $4 == --skip-packages ]] || exit 98' 'exit 17' > "$8/devvm"
chmod +x "$8/devvm"
""")
        self.invoke("--skip-packages", arch="arm64", code=17)


if __name__ == "__main__":
    unittest.main()

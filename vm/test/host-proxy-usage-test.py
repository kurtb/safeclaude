"""Exercise doctor reporting with local HAProxy stats replies."""

import io
import runpy
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

VM = Path(__file__).resolve().parents[1]
usage = runpy.run_path(str(VM / "lib" / "host-proxy-usage.py"))["usage"]
CONFIG = (VM / "proxy" / "haproxy.cfg").read_text()
HEADER = "# table: devvm_per_project, type: ip, size:4096, used:2"


class ProxyUsageTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.applied = Path(directory.name)
        (self.applied / "haproxy.cfg").write_text(CONFIG)

    def report(self, reply, cidr="10.12.34.1/24"):
        with patch("socket.socket") as factory:
            client = factory.return_value.__enter__.return_value
            client.makefile.return_value = io.StringIO(reply)
            report = usage(cidr, self.applied)
            client.connect.assert_called_once_with(str(self.applied / "usage.sock"))
            key = cidr.rsplit(".", 1)[0] + ".0"
            client.sendall.assert_called_once_with(
                f"show table;show table devvm_per_project key {key}\n".encode("ascii")
            )
            return report

    def test_idle_project(self):
        self.assertEqual(self.report(f"{HEADER}\n\n\n"),
                         "INFO  proxy connections in accepting worker: 0/256 active on 10.12.34.0/24")

    def test_usage_at_and_below_cap(self):
        for count, status in [(42, "INFO"), (256, "WARN"), (257, "WARN")]:
            with self.subTest(count=count):
                report = self.report(f"{HEADER}\n\n{HEADER}\n"
                                     f"0x1: key=10.63.0.0 use={count} exp=3590000 conn_cur={count}\n\n",
                                     "10.63.0.1/24")
                self.assertTrue(report.startswith(
                    f"{status}  proxy connections in accepting worker: {count}/256 active on 10.63.0.0/24"
                ))
                self.assertEqual("new connections may be rejected" in report, status == "WARN")

    def test_unavailable_is_not_idle(self):
        for reply in ("", "Permission denied\n", HEADER.replace("used:2", "used:4096") + "\n",
                      f"{HEADER}\n\nPermission denied\n", f"{HEADER}\n\n0x1: key=10.12.34.0 use=1\n",
                      f"{HEADER}\n\n0x1: key=10.12.33.0 conn_cur=1\n"):
            with self.subTest(reply=reply), self.assertRaises(ValueError):
                self.report(reply)

    def test_cap_is_read_from_the_applied_config(self):
        path = self.applied / "haproxy.cfg"
        path.write_text(CONFIG.replace("sc0_conn_cur gt 256", "sc0_conn_cur gt 128"))
        self.assertIn("0/128 active", self.report(f"{HEADER}\n\n\n"))
        path.write_text(CONFIG.replace("sc0_conn_cur gt 256", "sc0_conn_cur gt 128", 1))
        with self.assertRaisesRegex(ValueError, "no common HTTP and HTTPS cap"):
            self.report(f"{HEADER}\n\n\n")

    def test_nonstandard_subnet_is_not_misreported(self):
        with self.assertRaisesRegex(ValueError, "only supports /24"):
            self.report("", "10.12.34.65/27")


if __name__ == "__main__":
    unittest.main()

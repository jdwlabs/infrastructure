"""Tests for nvme-wear-textfile.py.

Run: python3 -m unittest discover -s scenarios/files -p 'test_*.py'
"""

import json
import pathlib
import re
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).parent
SCRIPT = HERE / "nvme-wear-textfile.py"
FIXTURES = HERE / "fixtures"


def fixture(name):
    return (FIXTURES / f"smartctl-{name}.json").read_text()


class CollectorTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dir = pathlib.Path(directory.name)
        self.output = self.dir / "out" / "nvme.prom"
        self.output.parent.mkdir()

    def run_collector(self, drives, scan=None):
        """drives maps a device name to (smartctl output, exit status)."""
        if scan is None:
            scan = json.dumps(
                {"devices": [{"name": n, "protocol": "NVMe"} for n in drives]}
            )
        fake = self.dir / "smartctl"
        fake.write_text(
            f"#!{sys.executable}\n"
            "import sys\n"
            f"drives = {dict(drives)!r}\n"
            f"out, code = ({scan!r}, 0) if '--scan' in sys.argv else drives[sys.argv[-1]]\n"
            "sys.stdout.write(out)\n"
            "sys.exit(code)\n"
        )
        fake.chmod(0o755)
        return subprocess.run(
            [sys.executable, "-I", str(SCRIPT), str(self.output)],
            env={"SMARTCTL": str(fake)},
            capture_output=True,
            text=True,
            check=False,
        )

    def values(self):
        return {
            (name, device): int(value)
            for name, device, value in re.findall(
                r'^(nvme_smart_\w+)\{device="(\w+)"\} (\d+)$',
                self.output.read_text(),
                re.MULTILINE,
            )
        }

    def value(self, name, device="nvme0"):
        return self.values()[(f"nvme_smart_{name}", device)]

    def test_healthy_drive(self):
        result = self.run_collector({"/dev/nvme0": (fixture("healthy"), 0)})
        self.assertEqual((result.returncode, result.stderr), (0, ""))
        self.assertEqual(self.value("percentage_used"), 3)
        self.assertEqual(self.value("health_passed"), 1)
        self.assertEqual(self.value("critical_warning"), 0)
        self.assertEqual(self.value("media_errors_total"), 0)
        self.assertEqual(self.value("available_spare_percent"), 100)
        self.assertEqual(self.value("data_written_bytes_total"), 73201482 * 512000)
        self.assertEqual(self.value("power_on_seconds_total"), 1423 * 3600)
        self.assertGreater(self.value("last_success_timestamp_seconds"), 1_700_000_000)
        self.assertEqual(len(self.values()), 8)
        self.assertEqual(self.output.stat().st_mode & 0o777, 0o644)
        self.assertEqual(list(self.output.parent.iterdir()), [self.output])

    def test_failing_drive_is_written_despite_the_exit_status(self):
        result = self.run_collector({"/dev/nvme0": (fixture("failed"), 8)})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.value("percentage_used"), 108)
        self.assertEqual(self.value("health_passed"), 0)
        self.assertEqual(self.value("critical_warning"), 4)

    def test_two_drives(self):
        self.run_collector(
            {
                "/dev/nvme0": (fixture("healthy"), 0),
                "/dev/nvme1": (fixture("failed"), 8),
            }
        )
        self.assertEqual(self.value("percentage_used", "nvme0"), 3)
        self.assertEqual(self.value("percentage_used", "nvme1"), 108)
        self.assertEqual(self.output.read_text().count("# TYPE"), 8)

    def assert_fails_and_keeps_previous(self, drives, scan=None):
        previous = "previous\n"
        self.output.write_text(previous)
        result = self.run_collector(drives, scan)
        self.assertEqual(result.returncode, 1)
        self.assertTrue(result.stderr.startswith("nvme-wear: "), result.stderr)
        self.assertNotIn("Traceback", result.stderr)
        self.assertEqual(self.output.read_text(), previous)
        self.assertEqual(list(self.output.parent.iterdir()), [self.output])

    def test_missing_drive(self):
        self.assert_fails_and_keeps_previous(
            {"/dev/nvme0": (fixture("missing-drive"), 2)}
        )

    def test_one_of_two_drives_unreadable(self):
        self.assert_fails_and_keeps_previous(
            {
                "/dev/nvme0": (fixture("healthy"), 0),
                "/dev/nvme1": (fixture("missing-drive"), 2),
            }
        )

    def test_no_drive_found(self):
        self.assert_fails_and_keeps_previous({})

    def test_garbage(self):
        for output in ("", "not json", "[]", "{}", '{"smart_status": null}'):
            with self.subTest(output=output):
                self.assert_fails_and_keeps_previous({"/dev/nvme0": (output, 1)})
        for scan in ("", "{}", '{"devices": [null]}'):
            with self.subTest(scan=scan):
                self.assert_fails_and_keeps_previous({}, scan)

    def test_wrong_value_type(self):
        report = json.loads(fixture("healthy"))
        report["nvme_smart_health_information_log"]["percentage_used"] = "3"
        self.assert_fails_and_keeps_previous({"/dev/nvme0": (json.dumps(report), 0)})


if __name__ == "__main__":
    unittest.main()

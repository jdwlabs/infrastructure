"""Tests for pve-pool-textfile.py.

Run: python3 -m unittest discover -s scenarios/files -p 'test_pve_pool_textfile.py'
"""

import pathlib
import re
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).parent
SCRIPT = HERE / "pve-pool-textfile.py"
FIXTURES = HERE / "fixtures"


def fixture(name):
    return (FIXTURES / f"lvs-{name}.json").read_text()


class CollectorTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dir = pathlib.Path(directory.name)
        self.output = self.dir / "out" / "pool.prom"
        self.output.parent.mkdir()

    def run_collector(self, output, code=0, stderr=""):
        fake = self.dir / "lvs"
        fake.write_text(
            f"#!{sys.executable}\n"
            "import sys\n"
            f"sys.stdout.write({output!r})\n"
            f"sys.stderr.write({stderr!r})\n"
            f"sys.exit({code})\n"
        )
        fake.chmod(0o755)
        return subprocess.run(
            [sys.executable, "-I", str(SCRIPT), str(self.output)],
            env={"LVS": str(fake)},
            capture_output=True,
            text=True,
            check=False,
        )

    def values(self):
        found = {}
        for name, vg, pool, value in re.findall(
            r'^(pve_pool_\w+)\{vg="([^"]+)",pool="([^"]+)"\} (\S+)$',
            self.output.read_text(),
            re.MULTILINE,
        ):
            found[(name, vg, pool)] = float(value)
        return found

    def value(self, name, vg="pve", pool="data"):
        return self.values()[(f"pve_pool_{name}", vg, pool)]

    def test_normal_pool(self):
        result = self.run_collector(fixture("normal"))
        self.assertEqual((result.returncode, result.stderr), (0, ""))
        self.assertAlmostEqual(self.value("data_ratio"), 0.51)
        self.assertAlmostEqual(self.value("metadata_ratio"), 0.125)
        self.assertEqual(self.value("size_bytes"), 800000000000)
        self.assertEqual(self.value("promised_bytes"), 34359738368 + 68719476736)
        self.assertGreater(self.value("last_success_timestamp_seconds"), 1_700_000_000)
        self.assertEqual(len(self.values()), 5)
        self.assertEqual(self.output.stat().st_mode & 0o777, 0o644)
        self.assertEqual(list(self.output.parent.iterdir()), [self.output])

    def test_two_pools(self):
        result = self.run_collector(fixture("two-pools"))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertAlmostEqual(self.value("data_ratio"), 0.51)
        self.assertEqual(self.value("promised_bytes"), 34359738368)
        self.assertAlmostEqual(self.value("data_ratio", "fast", "scratch"), 0.7125)
        self.assertAlmostEqual(self.value("metadata_ratio", "fast", "scratch"), 0.08)
        self.assertEqual(self.value("size_bytes", "fast", "scratch"), 200000000000)
        self.assertEqual(self.value("promised_bytes", "fast", "scratch"), 107374182400)
        self.assertEqual(self.output.read_text().count("# TYPE"), 5)
        self.assertEqual(len(self.values()), 10)

    def assert_fails_and_keeps_previous(self, output, code=0):
        previous = "previous\n"
        self.output.write_text(previous)
        result = self.run_collector(output, code)
        self.assertEqual(result.returncode, 1)
        self.assertTrue(result.stderr.startswith("pve-pool: "), result.stderr)
        self.assertNotIn("Traceback", result.stderr)
        self.assertEqual(self.output.read_text(), previous)
        self.assertEqual(list(self.output.parent.iterdir()), [self.output])

    def test_no_pool(self):
        self.assert_fails_and_keeps_previous(fixture("no-pool"))

    def test_broken_json(self):
        for output in ("", "not json", "[]", "{}", '{"report": []}'):
            with self.subTest(output=output):
                self.assert_fails_and_keeps_previous(output)

    def test_empty_metadata_field(self):
        self.assert_fails_and_keeps_previous(fixture("empty-metadata"))

    def test_exit_zero_failure_includes_lvs_stderr(self):
        reason = "Failed to get status of mapper device"
        for name in ("no-pool", "empty-metadata"):
            with self.subTest(fixture=name):
                previous = "previous\n"
                self.output.write_text(previous)
                result = self.run_collector(fixture(name), stderr=f"  {reason}\n")
                self.assertEqual(result.returncode, 1)
                self.assertTrue(result.stderr.startswith("pve-pool: "), result.stderr)
                self.assertIn(reason, result.stderr)
                self.assertNotIn("Traceback", result.stderr)
                self.assertEqual(self.output.read_text(), previous)

    def test_lvs_fails(self):
        self.assert_fails_and_keeps_previous(fixture("normal"), code=5)


if __name__ == "__main__":
    unittest.main()

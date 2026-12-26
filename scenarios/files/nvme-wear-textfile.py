#!/usr/bin/env python3
"""Write NVMe wear and health as a node-exporter textfile.

A run that cannot read every drive writes nothing, so the last good values and
their timestamp stay and age. Publishing a partial file would drop the series
of a worn drive on one failed read and make its alert resolve and fire again.
"""

import json
import os
import pathlib
import subprocess
import sys
import time

DEFAULT_OUTPUT = "/run/nvme-wear/nvme.prom"
# NVMe reports data units in thousands of 512-byte blocks.
DATA_UNIT_BYTES = 512_000

METRICS = (
    ("nvme_smart_percentage_used", "gauge", "Rated endurance used, in percent; can exceed 100."),
    ("nvme_smart_health_passed", "gauge", "1 if the drive passes its own health check."),
    ("nvme_smart_critical_warning", "gauge", "NVMe critical warning bit field."),
    ("nvme_smart_media_errors_total", "counter", "Unrecovered data integrity errors."),
    ("nvme_smart_available_spare_percent", "gauge", "Remaining spare capacity, in percent."),
    ("nvme_smart_data_written_bytes_total", "counter", "Bytes written by the host."),
    ("nvme_smart_power_on_seconds_total", "counter", "Time powered on, to the hour."),
    ("nvme_smart_last_success_timestamp_seconds", "gauge", "When these values were read."),
)


class ReadError(Exception):
    pass


def smartctl(*args):
    """Return smartctl's JSON whatever its exit status.

    The exit status is a bit field that is non-zero for a failing drive, which
    is exactly when the values matter. Missing fields are what mean failure.
    """
    command = [os.environ.get("SMARTCTL", "smartctl"), "-j", *args]
    try:
        result = subprocess.run(command, capture_output=True, timeout=60, check=False)
        report = json.loads(result.stdout)
    except (OSError, subprocess.TimeoutExpired, ValueError) as error:
        raise ReadError(f"{' '.join(args)}: {error}") from error
    if not isinstance(report, dict):
        raise ReadError(f"{' '.join(args)}: unexpected output")
    return report


def nvme_devices():
    try:
        names = [
            device["name"]
            for device in smartctl("--scan")["devices"]
            if device["protocol"] == "NVMe"
        ]
    except (KeyError, TypeError) as error:
        raise ReadError(f"--scan: unexpected output ({error!r})") from error
    if not names:
        raise ReadError("no NVMe drive found")
    return names


def read_drive(name):
    report = smartctl("-A", "-H", name)
    try:
        log = report["nvme_smart_health_information_log"]
        passed = report["smart_status"]["passed"]
        values = [
            log["percentage_used"],
            passed,
            log["critical_warning"],
            log["media_errors"],
            log["available_spare"],
            log["data_units_written"] * DATA_UNIT_BYTES,
            log["power_on_hours"] * 3600,
        ]
    except (KeyError, TypeError) as error:
        raise ReadError(f"{name}: no health data ({error!r})") from error
    if not isinstance(passed, bool) or not all(isinstance(v, int) for v in values):
        raise ReadError(f"{name}: unexpected value types")
    return [int(v) for v in values]


def render(drives, now):
    lines = []
    for index, (metric, kind, text) in enumerate(METRICS):
        lines += [f"# HELP {metric} {text}", f"# TYPE {metric} {kind}"]
        for name, values in drives:
            value = [*values, now][index]
            lines.append(f'{metric}{{device="{os.path.basename(name)}"}} {value}')
    return "\n".join(lines) + "\n"


def write_atomic(path, content):
    # The suffix keeps the collector from reading a half-written file.
    temporary = path.with_name(path.name + ".tmp")
    temporary.write_text(content)
    temporary.chmod(0o644)
    os.replace(temporary, path)


def main(argv):
    output = pathlib.Path(argv[1] if len(argv) > 1 else DEFAULT_OUTPUT)
    try:
        drives = [(name, read_drive(name)) for name in nvme_devices()]
        write_atomic(output, render(drives, int(time.time())))
    except (ReadError, OSError) as error:
        print(f"nvme-wear: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))

#!/usr/bin/env python3
"""Write thin-pool space as a node-exporter textfile.

A run that cannot read every pool writes nothing, so the last good values and
their timestamp stay and age. Publishing a partial file would drop a pool on
one failed read and make its alert resolve and fire again.
"""

import json
import os
import pathlib
import subprocess
import sys
import time

DEFAULT_OUTPUT = "/run/pve-pool/pool.prom"

METRICS = (
    ("pve_pool_data_ratio", "gauge", "Thin-pool data used, as a ratio from 0 to 1."),
    ("pve_pool_metadata_ratio", "gauge", "Thin-pool metadata used, as a ratio from 0 to 1."),
    ("pve_pool_size_bytes", "gauge", "Thin-pool size in bytes."),
    ("pve_pool_promised_bytes", "gauge", "Sum of the sizes promised to volumes in the pool, including snapshots and templates, in bytes."),
    ("pve_pool_last_success_timestamp_seconds", "gauge", "When these values were read."),
)

# Read-only report. Changing LVM would need a different verb than lvs.
LVS_ARGS = (
    "--reportformat",
    "json",
    "--units",
    "b",
    "--nosuffix",
    "-o",
    "vg_name,lv_name,lv_attr,lv_size,pool_lv,data_percent,metadata_percent,segtype",
)


class ReadError(Exception):
    pass


def with_lvs_stderr(message, stderr):
    # lvs can exit 0 and still fail to read the pools; the reason is only on stderr.
    if stderr:
        return f"{message}: {stderr}"
    return message


def lvs_report():
    command = [os.environ.get("LVS", "lvs"), *LVS_ARGS]
    try:
        result = subprocess.run(command, capture_output=True, timeout=60, check=False)
    except (OSError, subprocess.TimeoutExpired) as error:
        raise ReadError(f"lvs: {error}") from error
    stderr = result.stderr.decode("utf-8", "replace").strip()
    if result.returncode != 0:
        err = stderr or f"exit {result.returncode}"
        raise ReadError(f"lvs: {err}")
    try:
        report = json.loads(result.stdout)
    except ValueError as error:
        raise ReadError(with_lvs_stderr(f"lvs: {error}", stderr)) from error
    if not isinstance(report, dict):
        raise ReadError(with_lvs_stderr("lvs: unexpected output", stderr))
    return report, stderr


def as_number(value, field, pool):
    if value is None or value == "":
        raise ReadError(f"{pool}: empty {field}")
    try:
        return float(value)
    except (TypeError, ValueError) as error:
        raise ReadError(f"{pool}: unexpected {field}") from error


def is_thin_pool(lv):
    attr = lv.get("lv_attr") or ""
    return (isinstance(attr, str) and attr.startswith("t")) or lv.get("segtype") == "thin-pool"


def read_pools(report):
    try:
        rows = report["report"][0]["lv"]
    except (KeyError, IndexError, TypeError) as error:
        raise ReadError(f"lvs: unexpected output ({error!r})") from error
    if not isinstance(rows, list):
        raise ReadError("lvs: unexpected output")

    pools = []
    volumes = []
    for lv in rows:
        if not isinstance(lv, dict):
            raise ReadError("lvs: unexpected output")
        if is_thin_pool(lv):
            pools.append(lv)
        elif lv.get("pool_lv"):
            volumes.append(lv)

    if not pools:
        raise ReadError("no thin pool found")

    readings = []
    for pool in pools:
        vg = pool.get("vg_name")
        name = pool.get("lv_name")
        if not vg or not name:
            raise ReadError("thin pool missing vg or name")
        label = f"{vg}/{name}"
        data = as_number(pool.get("data_percent"), "data_percent", label) / 100.0
        metadata = as_number(pool.get("metadata_percent"), "metadata_percent", label) / 100.0
        size = as_number(pool.get("lv_size"), "lv_size", label)
        promised = 0.0
        for volume in volumes:
            if volume.get("vg_name") == vg and volume.get("pool_lv") == name:
                promised += as_number(volume.get("lv_size"), "lv_size", label)
        readings.append((vg, name, data, metadata, size, promised))
    return readings


def escape_label(value):
    return str(value).replace("\\", "\\\\").replace("\n", "\\n").replace('"', '\\"')


def render(readings, now):
    lines = []
    for index, (metric, kind, text) in enumerate(METRICS):
        lines += [f"# HELP {metric} {text}", f"# TYPE {metric} {kind}"]
        for vg, pool, data, metadata, size, promised in readings:
            value = (data, metadata, size, promised, now)[index]
            labels = f'vg="{escape_label(vg)}",pool="{escape_label(pool)}"'
            lines.append(f"{metric}{{{labels}}} {value}")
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
        report, stderr = lvs_report()
        try:
            readings = read_pools(report)
        except ReadError as error:
            raise ReadError(with_lvs_stderr(str(error), stderr)) from error
        write_atomic(output, render(readings, int(time.time())))
    except (ReadError, OSError) as error:
        print(f"pve-pool: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))

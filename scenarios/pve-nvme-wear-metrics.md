# Runbook: NVMe wear and health metrics from the Proxmox hosts

Status: **NOT YET EXECUTED.** The collector is tested against captured
`smartctl` output on a workstation. Nothing below has run on a host, the unit's
sandbox included. Human-approved: it changes every hypervisor.

## Why

Each of pve1-5 has one NVMe drive and none of them reports wear to Prometheus,
so a drive can pass its rated endurance, or fail its own health check, with
nothing saying so.

## What it adds to a host

| Path | What |
| --- | --- |
| `/usr/local/sbin/nvme-wear-textfile` | reads `smartctl -j` for each NVMe drive |
| `/etc/systemd/system/nvme-wear.{service,timer}` | runs it every 15 minutes |
| `/run/nvme-wear/nvme.prom` | the values, on tmpfs |
| `/var/lib/prometheus/node-exporter/nvme_wear.prom` | symlink to the file above |

No package, no restart of node-exporter and no reboot. node-exporter already
reads `*.prom` in its textfile folder and follows a symlink, so the file that
is rewritten every 15 minutes lives in memory and the drive gets one symlink
and the installed files, once. A second textfile folder was not used because it
needs a new flag and an exporter restart.

A run that cannot read every drive leaves the previous file in place and fails.
The values then age, and `jdwlabs/platform` alerts on their timestamp. After a
reboot the symlink dangles until the first run, about a minute in, during which
`node_textfile_scrape_error` reads `1`.

## Install

One host at a time, finishing the verify before the next. From a checkout of
this repository:

| Host | Address |
| --- | --- |
| pve1 | 192.168.1.200 |
| pve2 | 192.168.1.201 |
| pve3 | 192.168.1.202 |
| pve4 | 192.168.1.203 |
| pve5 | 192.168.1.204 |

Start with pve5: its drive is the least worn.

```bash
s=scenarios/files/nvme-wear-install.sh
bash $s 192.168.1.204 check    # read-only
bash $s 192.168.1.204 apply    # installs, runs once, links, starts the timer, verifies
```

`apply` links the file into node-exporter's folder only after a first run has
succeeded. If that run fails it prints the service log; look there for a denied
device or capability, then `undo`.

## Verify

`apply` ends with this; run it again after the second timer run, about 20
minutes later, to see the timestamp move:

```bash
bash $s 192.168.1.204 verify
ssh root@192.168.1.204 'systemctl list-timers nvme-wear.timer --no-pager; journalctl -u nvme-wear -n 5 --no-pager'
```

Expect `ok:`, eight `nvme_smart_*` series and an empty log. In Prometheus,
`nvme_smart_percentage_used{job="pve-node"}` then has one series per host
installed.

## Undo

Per host, at any time:

```bash
bash $s 192.168.1.204 undo
```

If the alert rules in `jdwlabs/platform` are live, they report a removed host's
numbers as missing. Revert them first, or silence that host.

## Order of work

1. Merge this runbook.
2. Run it on all five hosts.
3. Merge the `jdwlabs/platform` alert rules. Merged before step 2, they report
   every host without the collector as missing.

## Changing the collector

```bash
python3 -m unittest discover -s scenarios/files -p 'test_*.py'
```

No CI job runs these tests. After a change, run `apply` again on each host.

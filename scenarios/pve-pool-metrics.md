# Runbook: thin-pool space metrics from the Proxmox hosts

Status: **NOT YET EXECUTED.** The collector is tested against saved `lvs`
output on a workstation. Nothing below has run on a host, the unit's sandbox
included. Human-approved: it changes every hypervisor.

## Why

Every virtual machine of a host lives in one shared thin pool. If that pool
runs full, all machines on that host can stop or lose data. Nothing measures
it today.

## What it adds to a host

| Path | What |
| --- | --- |
| `/usr/local/sbin/pve-pool-textfile` | reads `lvs` JSON for every thin pool |
| `/etc/systemd/system/pve-pool.{service,timer}` | runs it every 5 minutes |
| `/run/pve-pool/pool.prom` | the values, on tmpfs |
| `/var/lib/prometheus/node-exporter/pve_pool.prom` | symlink to the file above |

No package, no restart of node-exporter and no reboot. node-exporter already
reads `*.prom` in its textfile folder and follows a symlink, so the file that
is rewritten every 5 minutes lives in memory and the drive gets one symlink
and the installed files, once.

The script only reports. It runs `lvs` and never a command that changes LVM.
A run that cannot read every pool leaves the previous file in place and fails.
The values then age, and `jdwlabs/platform` alerts on their timestamp. After a
reboot the symlink dangles until the first run, about a minute in, during which
`node_textfile_scrape_error` reads `1`.

## Install

One host at a time, finishing the verify before the next. From a checkout of
this repository, using that host's LAN address:

```bash
s=scenarios/files/pve-pool-install.sh
bash $s <host-address> check    # read-only
bash $s <host-address> apply    # installs, runs once, links, starts the timer, verifies
```

`apply` links the file into node-exporter's folder only after a first run has
succeeded. If that run fails it prints the service log; look there for a denied
lock or capability, then `undo`.

## Verify

`apply` ends with this; run it again after the second timer run, about 6
minutes later, to see the timestamp move:

```bash
bash $s <host-address> verify
ssh root@<host-address> 'systemctl list-timers pve-pool.timer --no-pager; journalctl -u pve-pool -n 5 --no-pager'
```

Expect `ok:`, five `pve_pool_*` series per pool and an empty log. In Prometheus,
`pve_pool_data_ratio{job="pve-node"}` then has one series per pool on each
installed host.

## Undo

Per host, at any time:

```bash
bash $s <host-address> undo
```

If the alert rules in `jdwlabs/platform` are live, they report a removed host's
numbers as missing. Revert them first, or silence that host.

## Order of work

1. Merge this runbook.
2. Run it on all five hosts.
3. Merge the `jdwlabs/platform` alert rules only after warnings without a
   tenant go to a person directly, and only after this query returns 5:
   `count(count by (host) (pve_pool_data_ratio{job="pve-node"}))`.
   Merged before step 2, they report every host without the collector as
   missing.

## Changing the collector

```bash
python3 -m unittest discover -s scenarios/files -p 'test_pve_pool_textfile.py'
```

No CI job runs these tests. After a change, run `apply` again on each host.

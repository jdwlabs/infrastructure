# Runbook: corosync alerts to Discord from the Proxmox hosts

Status: **NOT YET EXECUTED.** Nothing below has run on a Proxmox host. The
script is tested against a fake journal and a fake webhook on a workstation,
so the live checks in "Test" are still open. Human-executed.

## What it does

A small service on each of pve1-5 follows the corosync journal and posts to a
Discord webhook. Every message names the reporting host, so "pve5 lost
everyone" and "everyone lost pve5" look different.

| Alert | Trigger | At most one per |
| --- | --- | --- |
| node N JOINED / LEFT | `[TOTEM ] A new membership ... joined:/left:` | node and direction, 10 min |
| THIS HOST LOST QUORUM / has quorum | `within the (non-)primary component` | 10 min |
| node N link down | down for 30 s, or 3 downs within 30 min | node, 30 min |

`node N` is the corosync node ID; `corosync-cfgtool -s` and
`/etc/pve/corosync.conf` map it to a host. Events inside a window are counted
and posted when it closes, as `N events, N-1 suppressed`. A quorum or
membership event discards an unposted opposite one, noted as `also N unposted
...`, so the last message always shows the current state. A single link blip
that recovers within 30 s is not posted. A link that flaps all day costs at
most 48 messages per node per reporting host.

The service saves its journal position, counters and unsent messages in
`/var/lib/private/corosync-discord-alert/state.json`. After a restart or
reboot it reads on from that position and reports the gap as one summary.
Failed posts are retried for 24 hours with at most 100 queued; what is dropped
is counted in the next message that gets through. If the state file cannot be
written (a full disk), the service logs `cannot save state` and keeps alerting
from memory; a restart before it can save again may repeat or miss messages.

There is no link recovery post: `(still down)` is not followed up when the link
comes back. Check `corosync-cfgtool -s` for the current state.

What it cannot do: a host that is off or cut off says nothing until it is
back, so rely on its peers' messages for that. If all hosts or the site's
internet are down, messages arrive late or not at all.

## Who acts on it

Informational, not a page. A LEFT or LOST QUORUM that nobody planned:
`scenarios/proxmox-host-dark.md`. Repeated link-downs: check the named node's
cable, switch port and NIC, then `journalctl -u corosync` on both ends.

## The webhook URL

It is a secret. It lives in one root-only file per host,
`/etc/corosync-discord-alert/webhook-url`, which systemd passes to the
unprivileged service with `LoadCredential`. It is never an argument, an
environment variable or a log line.

Recommended delivery: create a webhook used by nothing else, keep it in Vault
at `kv/pve-hosts/discord-webhook`, and type or paste it into each host by hand.
A relay inside the cluster would keep it off the hosts, but this alert has to
work when the cluster or its load balancer is down.

## Install

One host at a time. From a checkout of this repository:

| Host | Address |
| --- | --- |
| pve1 | 192.168.1.200 |
| pve2 | 192.168.1.201 |
| pve3 | 192.168.1.202 |
| pve4 | 192.168.1.203 |
| pve5 | 192.168.1.204 |

```bash
ip=192.168.1.200
scp scenarios/files/corosync-discord-alert.{py,service} root@$ip:/root/
ssh -t root@$ip
```

On the host, check the assumptions first. The journal directory must exist
(a volatile journal loses the lines from before a reboot), and the second
command should show lines shaped like the table above:

```bash
ls -d /var/log/journal && python3 --version && systemctl --version | head -1
journalctl -u corosync -o cat --since -30d | grep -E 'is down|is up|new membership|primary component' | tail -20
```

Place the URL. `read` and `printf` are shell built-ins, so it stays out of the
process list and shell history:

```bash
install -d -m 0700 /etc/corosync-discord-alert
(umask 077; read -rsp 'Webhook URL: ' url && printf '%s\n' "$url" > /etc/corosync-discord-alert/webhook-url)
stat -c '%a %U %n' /etc/corosync-discord-alert/webhook-url    # 600 root
```

Install and start:

```bash
install -m 0755 /root/corosync-discord-alert.py /usr/local/sbin/corosync-discord-alert
install -m 0644 /root/corosync-discord-alert.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now corosync-discord-alert
sleep 15
systemctl is-active corosync-discord-alert
journalctl -u corosync-discord-alert -n 20 --no-pager
```

Expect `active`, an empty error log and `<host> watching corosync` in Discord.
`delivery failed` or `alert dropped` in the log means the post did not arrive.

## Test

### Rate limit, without touching the cluster

Run the installed script as root against 40 made-up flaps, with a throwaway
state directory:

```bash
t=$(mktemp -d)
cat > "$t/fake.py" <<'PY'
import json, time

for i in range(40):
    for text in ("link: host: 9 link: 0 is down", "rx: host: 9 link: 0 is up"):
        print(json.dumps({"__CURSOR": str(i), "MESSAGE": "  [KNET  ] " + text,
                          "__REALTIME_TIMESTAMP": str(int(time.time() * 1e6))}))
print(end="", flush=True)
time.sleep(60)
PY
CREDENTIALS_DIRECTORY=/etc/corosync-discord-alert STATE_DIRECTORY="$t" \
  CAD_JOURNALCTL="python3 -I $t/fake.py" \
  timeout 20 python3 -I /usr/local/sbin/corosync-discord-alert
rm -rf "$t"
```

Expect two Discord messages: `watching corosync`, then one
`node 9 link down: 40 events, 39 suppressed`.

### Left and joined

Pick one host, with the other four healthy (`pvecm status`). Restarting
corosync can get a host fenced if it runs HA resources, so first confirm
`ha-manager status` lists none on it.

```bash
date -u
systemctl restart corosync
sleep 60
pvecm status    # Quorate: Yes, 5 nodes
```

Expect every other host to post `node N LEFT` and then `node N JOINED` for the
restarted node within a minute. A very fast restart may post only `JOINED`,
noting the unposted `LEFT`. Attach the message text and times as evidence.

## Silence and tune

- Planned work: `systemctl stop corosync-discord-alert`. On start it posts one
  summary of what it missed. To discard that instead, run
  `rm /var/lib/private/corosync-discord-alert/state.json` before starting.
- Off: `systemctl disable --now corosync-discord-alert`.
- Thresholds, in seconds except the burst count: `systemctl edit
  corosync-discord-alert`, add under `[Service]` any of
  `Environment=CAD_WINDOW=600`, `CAD_LINK_WINDOW=1800`, `CAD_LINK_SUSTAIN=30`,
  `CAD_LINK_BURST=3`, then restart.
- New webhook URL: rewrite the file as above, then restart. Deleting the
  webhook in Discord silences all five hosts at once.

## Uninstall

```bash
systemctl disable --now corosync-discord-alert
rm /etc/systemd/system/corosync-discord-alert.service /usr/local/sbin/corosync-discord-alert
rm -rf /etc/systemd/system/corosync-discord-alert.service.d    # `systemctl edit` drop-ins
rm -f /root/corosync-discord-alert.{py,service}
rm -rf /etc/corosync-discord-alert /var/lib/private/corosync-discord-alert /var/lib/corosync-discord-alert
systemctl daemon-reload
```

This removes the host's copy of the URL, but the webhook itself stays live. After
the last host, also delete the webhook in Discord and
`kv/pve-hosts/discord-webhook` in Vault.

## Changing the script

```bash
python3 -m unittest discover -s scenarios/files -p 'test_*.py'
```

No CI job runs these tests.

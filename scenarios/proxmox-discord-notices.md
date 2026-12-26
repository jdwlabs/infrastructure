# Runbook: notices from all five Proxmox hosts to Discord

Status: **applied on 2026-12-26**, test notice received. A real warning has not
been seen arriving yet. Do not run `apply` again: it is for a rebuilt cluster or a
replaced webhook. Human-approved: it changes live cluster configuration.

## Why

Outgoing port 25 is blocked on this network, so the built-in `mail-to-root`
target cannot deliver and its notices expire in the postfix queue. This adds a
webhook target that needs only HTTPS.

## What it adds

| Object | Name | Effect |
| --- | --- | --- |
| webhook target | `discord-webhook` | posts to Discord, notice text attached as a file |
| matcher | `discord-problems` | severity `warning`, `error` or `unknown` |

`unknown` is the severity of all mail to root. `/root/.forward` hands that mail
to the notification system, so SMART warnings from `smartd` and `cron` output
reach Discord too. Events of severity `info`, successful backups and available
updates among them, are not matched.

## Returned mail, and turning the mail target off

While `mail-to-root` stays enabled, every mail it cannot deliver comes back to
root after 5 days (`Undelivered Mail Returned to Sender`). That is root mail, so
`discord-problems` posts it, even when the original reported a successful
backup: about two a day from the host that runs the backed-up guests.

| Option | Effect |
| --- | --- |
| Disable the mail route (recommended) | returned mail stops once the queues drain |
| Keep it | the daily returned mail stays in Discord; useful only if a relay is coming |
| Drop `unknown` from the matcher | also loses `smartd` warnings and `cron` output, so no |

After the test notice has arrived:

```bash
bash scenarios/files/pve-discord-notices.sh mail-off   # disables default-matcher
```

Mail already queued still returns once, so expect those posts for up to 5 days.
`mail-on` enables the route again. With it off, Discord is the only destination:
`info` notices (successful backups, available updates) then go nowhere, and a
revoked webhook or a Discord outage loses every notice.

`/etc/pve/notifications.cfg` is shared by the cluster: run once, not per host.
The token is kept in `/etc/pve/priv/notifications.cfg`.

## Before

Create a webhook in the Discord channel that should receive the notices
(channel settings, Integrations, Webhooks). Use one for these hosts only, so it
can be revoked alone. The URL is a secret: never paste it into a chat, a
command line or a file in this repository.

## Run

From a checkout on a workstation with root SSH to a cluster host:

```bash
s=scenarios/files/pve-discord-notices.sh
bash $s check    # version, outbound HTTPS, current targets and matchers
bash $s apply    # prompts for the URL without echoing it
bash $s test     # one test notice
```

`apply --url-file FILE` reads the URL from a mode 600 file instead. Remove the
file even if the run is interrupted:

```bash
f=/path/to/the/url-file
( trap 'rm -f "$f"' EXIT; trap 'exit 130' INT; trap 'exit 143' TERM
  bash $s apply --url-file "$f" )
```

Check: the test notice is in the channel with a `notice.txt` attachment, and
`check` lists both new objects beside the two built-in ones. If the test fails,
look for the reason on the host that sent the notice (the one the script
connects to), without copying the URL anywhere:

```bash
journalctl --since -10min | grep 'could not notify via target'
```

## Undo

```bash
bash scenarios/files/pve-discord-notices.sh undo
```

It enables the mail route again, then removes both objects. If the mail route
cannot be enabled it stops and leaves Discord in place. It exits 1 if any step
fails. Then delete the webhook in Discord if it will not be reused.

## Not covered

- A host that is off or cut off, or a site without internet, sends nothing.
- Do not expect a failed post to be retried.
- Discord refuses a notice whose subject is longer than about 1,970 characters.
- `corosync` membership and quorum events only reach the journal. See
  `corosync-discord-alert.md`.
- A service that fails without sending mail or raising a Proxmox event.
- Mail that a daemon sends straight to an outside address still goes by port 25.

# Runbook: append-only session archive on the NAS

Status: NOT YET EXECUTED. Owner-run on the NAS; no agent changes anything there.

This sets up a place where each machine can add encrypted backups of its AI
sessions and can never change or delete them. It is step 1 of the design in
`jdwillmsen/dotfiles`,
`docs/superpowers/specs/2026-12-24-session-archive-design.md`.

**It adds:** one dataset with two children, one no-login user, one container on
one new port, one snapshot task.
**It never touches:** any existing dataset, share, app, snapshot task or volume.
Step 9 compares before and after to prove it.

This repository is public. The names, numbers, address and login needed here are
on ticket JDW-459, and so is everything you find.

## Who does what

| Step | Who | Minutes |
|---|---|---|
| 0 Pre-checks | Owner | 10 |
| 1 List the routes to NAS admin | Owner | 15 |
| 2 User and datasets | Owner | 5 |
| 3 Certificate | Owner | 10 |
| 4 Logins: create on each machine | An agent, after approval | 0 |
| 4 Logins: paste on the NAS | Owner | 5 |
| 5 Container | Owner | 10 |
| 6 Prove append-only | An agent, after approval; the owner removes the test data | 2 |
| 7 Snapshots | Owner | 5 |
| 8 Close routes | Owner | 15 |
| 9 Compare | Owner | 3 |
| 10 Recovery keys, after the first backup | **Owner only** | 15 for each machine, plus the copying |

About 80 minutes for steps 0 to 9, and step 10 on a later day. These are
estimates; nobody has run this yet. Stopping after any step is safe.

Work from your own computer, not from a machine that runs agents, and not
inside an agent session or a shared terminal.

---

## 0. Pre-checks

Log in to the NAS as its admin, then open one root shell and keep it for the
whole runbook:

```bash
sudo bash
```

Fill in the five values from the ticket before you paste this. It saves them,
so a new root shell only needs `. /root/sa-check/vars`.

```bash
umask 077; mkdir -p /root/sa-check
cat > /root/sa-check/vars <<'VARS'
POOL=          # the existing pool
DS=            # name of the new dataset, directly under the pool
SVC=           # name of the new no-login user
NAS_IP=        # address of the NAS
PORT=          # a free port

umask 077
T=$POOL/$DS; D=/mnt/$T; W=/root/sa-check
SUID=$(id -u "$SVC" 2>/dev/null); SGID=$(id -g "$SVC" 2>/dev/null)
show() {   # show <query> <field>...
  midclt call "$1" | python3 -c '
import json, sys
rows = json.load(sys.stdin); rows = rows if isinstance(rows, list) else [rows]
print("==", sys.argv[1], len(rows))
for r in rows: print("  ", *(f"{k}={r.get(k)}" for k in sys.argv[2:]))' "$@"
}
snap() {   # record what exists, for step 9
  zfs list -H -o name -t filesystem,volume | sort > "$1.datasets"
  for q in sharing.nfs.query sharing.smb.query pool.snapshottask.query iscsi.extent.query cronjob.query user.query app.query; do
    midclt call $q | python3 -c '
import json, sys
for r in sorted(json.load(sys.stdin), key=lambda r: str(r["id"])):
    print(r["id"], *(r.get(k) for k in ("name", "username", "path", "dataset", "enabled", "locked", "networks", "hosts") if k in r))' > "$1.$q"
  done
}
VARS
. /root/sa-check/vars
for v in POOL DS SVC NAS_IP PORT; do [ -n "${!v}" ] && echo "$v ok" || echo "$v MISSING"; done
```

**Check:** five times `ok`. Then:

```bash
midclt call system.version                   # expect 25.10.x
zpool list -o name,cap,free,health "$POOL"   # expect ONLINE, cap under 70%, free above 3T
zfs list -H -o name "$T" 2>/dev/null && echo "STOP: this dataset exists" || echo "dataset name free"
id "$SVC" 2>/dev/null && echo "STOP: this user exists" || echo "user name free"
show app.query name state                    # expect no app named session-archive
ss -ltn | grep ":$PORT " && echo "STOP: port in use" || echo "port free"
[ -e $W/before.datasets ] && echo "keeping the first record" || snap $W/before
wc -l $W/before.*                            # expect eight files plus a total line
```

**Stop** if any line differs or Python prints an error. Only when you repeat this
step after step 2 or 5 do the dataset, user and port already exist.

**Undo.** This refuses while the undo of step 2 still needs the record:

```bash
[ -e /root/sa-check/created ] && echo "STOP: undo step 2 first" || rm -r /root/sa-check
```

---

## 1. List every route to NAS admin

Append-only stops a machine that has only its own backup login. It does not
stop anyone with admin rights on the NAS. Such a person can delete the archive
**and** its snapshots. They cannot read it without a restic password.

These commands only read. Fill in the table on the **ticket**, not here, and
leave out any password that appears in a command.

```bash
# Who has NAS roles or sudo, directly or through a group, or an SSH key
python3 - <(midclt call user.query) <(midclt call group.query) <(midclt call privilege.query) <<'PY'
import json, sys
users, groups, privileges = (json.load(open(p)) for p in sys.argv[1:])
by_id = {g["id"]: g for g in groups}
for u in users:
    mine = [by_id[i] for i in {u["group"].get("id"), *u["groups"]} if i in by_id]
    sudo = [c for x in [u, *mine] for c in x.get("sudo_commands", [])]
    free = [c for x in [u, *mine] for c in x.get("sudo_commands_nopasswd", [])]
    if u["roles"] or sudo or free or u.get("sshpubkey") or u["username"] == "root":
        print(u["username"], "| roles", u["roles"], "| sudo", sudo, "| sudo without password", free,
              "| ssh key", bool(u.get("sshpubkey")), "| password login", not u.get("password_disabled"),
              "| groups", [g["group"] for g in mine])
for p in privileges:
    for g in p["ds_groups"]:
        print("directory group", g.get("group") or g.get("sid"), "| roles", p["roles"])
PY
show directoryservices.config enable service_type
show api_key.query name username expires_at revoked
show ssh.config passwordauth password_login_groups bindiface
show auth.twofactor.config enabled
show tn_connect.config enabled status
# What is shared, and with whom
show sharing.nfs.query path networks hosts ro maproot_user mapall_user enabled
show sharing.smb.query name path readonly enabled options
# What runs by itself, and what would pick up a new dataset
show pool.snapshottask.query dataset recursive exclude enabled
show replication.query name direction source_datasets recursive target_dataset enabled
show cronjob.query user command enabled
show initshutdownscript.query when type command script enabled
show rsynctask.query user path direction enabled
show cloudsync.query description direction path enabled
show cloud_backup.query description path enabled
# What runs in containers and virtual machines
for c in $(docker ps -aq); do docker inspect -f '{{.Name}} privileged={{.HostConfig.Privileged}} {{range .Mounts}}{{.Source}} {{end}}' $c; done
show virt.instance.query name type status
show vm.query name autostart
```

If one of these prints an error, write that on the ticket too: that route is
then not checked.

| Route | What it can do to the archive | What to do |
|---|---|---|
| Web UI login | Delete everything | Long unique password, stored offline; turn on 2FA if it is off |
| SSH key of an admin user | Treat it as full admin | Rotate it in step 8 |
| SSH or `sudo` with a password | Delete everything | Same password rule as the web UI |
| API key | Depends on its user's role | Read-only role: keep. If live storage depends on it: leave it and record a decision. Otherwise close it in step 8 |
| A share on the pool root, or on a parent of the new dataset | Could expose the files | **Stop** and report it |
| A container that is privileged, or mounts the Docker socket or a parent of the new dataset | Delete everything | **Stop** and report it |
| Scheduled jobs, rsync, cloud tasks | Whatever the job does | Read each one. **Stop** at any that deletes from the whole pool |
| Recursive snapshot task on a parent | Adds its own snapshots of the archive | Harmless. Record it, so step 7 is not a surprise |
| Recursive replication task on a parent | Copies the archive and can fill the target | **Stop** and decide with the lead thread whether to exclude the new dataset |
| TrueNAS Connect (cloud account) | Whoever holds that account may manage the NAS | Turn it off if you do not use it; otherwise record whose account it is |
| Directory service (AD, LDAP) with NAS roles | Whoever runs the directory is NAS admin | Record who that is |
| LXC containers and virtual machines | Depends on their disks and mounts | **Stop** if one mounts the pool or a parent of the new dataset |
| Saved NAS configuration files | Hold password hashes and possibly the secret seed | List where copies are, on the ticket |
| Physical access | Take or wipe the disks | Contents stay encrypted by restic |

For each route that can delete the dataset and stays open, record the owner's
decision on the ticket before step 2 of the design starts.

**Undo:** nothing to undo.

---

## 2. User and datasets

**2.1 User.** UI: **Credentials > Users > Add**. Username: the value of `SVC`.
Create a new primary group. Disable the password. No SMB, no SSH, no TrueNAS
access, shell `nologin`, home `/var/empty`.

```bash
. /root/sa-check/vars; echo "$SUID $SGID"
getent passwd "$SVC" | cut -d: -f7        # expect a nologin shell
```

**2.2 Datasets.** The quota counts snapshots too. This stops if the name is
taken, and records the identity of what it creates, so that the undo can only
delete that.

```bash
make_ds() {
  [ -n "$POOL" ] && [ -n "$DS" ] && [ -n "$SUID" ] && [ -n "$SGID" ] || { echo "STOP: a variable is empty"; return 1; }
  case $DS in */*) echo "STOP: DS must be a plain name"; return 1;; esac
  zfs list -H -o name "$POOL" >/dev/null || { echo "STOP: cannot read the pool"; return 1; }
  if zfs list -H -o name "$T" >/dev/null 2>&1 || [ -e "$D" ]; then echo "STOP: $T already exists"; return 1; fi
  midclt call pool.dataset.create "{\"name\":\"$T\",\"quota\":2199023255552,\"atime\":\"OFF\"}" >/dev/null &&
  zfs get -H -o value guid "$T" > $W/created &&
  midclt call pool.dataset.create "{\"name\":\"$T/data\"}" >/dev/null &&
  midclt call pool.dataset.create "{\"name\":\"$T/config\"}" >/dev/null &&
  chown "$SUID:$SGID" "$D/data" "$D/config" && chmod 700 "$D/data" "$D/config" && echo "created"
}
make_ds
```

**Check:** it printed `created`. If not, stop; do not create anything by hand.

```bash
zfs list -r -o name,quota,mountpoint "$T"             # three rows, 2T on the first
stat -c '%U %a %n' "$D/data" "$D/config"              # the new user, 700, twice
```

They must be real datasets. TrueNAS silently drops an app's mount when the path
is only a directory.

**Undo.** Undo the later steps first. This refuses unless the dataset is the one
created above and holds nothing: no file, no snapshot, no other dataset.

```bash
undo_ds() {
  [ -s $W/created ] && [ "$(zfs get -H -o value guid "$T")" = "$(cat $W/created)" ] || { echo "STOP: not created by this runbook"; return 1; }
  local all other d
  all=$(zfs list -H -o name -r -t all "$T") || return 1
  other=$(grep -vxF -e "$T" -e "$T/data" -e "$T/config" <<<"$all"); [ -z "$other" ] || { echo "STOP: also there: $other"; return 1; }
  for d in $all; do [ "$(zfs get -H -o value mounted "$d")" = yes ] || { echo "STOP: $d is not mounted, so it cannot be checked"; return 1; }; done
  other=$(find "$D" -mindepth 1 ! -path "$D/data" ! -path "$D/config") || return 1
  [ -z "$other" ] || { echo "STOP: files there: $other"; return 1; }
  for d in $(sort -r <<<"$all"); do midclt call pool.dataset.delete "$d" >/dev/null || return 1; done
  rm $W/created; echo "deleted"
}
undo_ds
```

Then delete the user in the UI. Never add `recursive` to these commands.

---

## 3. Certificate

The archive gets its own certificate from the existing internal CA. Its private
key is made on the NAS and never leaves it.

**3.1 On the NAS:** make the key and print the signing request.

```bash
( cd "$D/config" && openssl ecparam -name prime256v1 -genkey -noout -out private.key &&
  openssl req -new -key private.key -subj "/CN=session-archive" )
```

**3.2 On your own computer**, in a checkout of this repository that can open the
vault. Paste the request, press Enter, then Ctrl-D. Only the certificate is
printed, and it is not secret. On Linux the CA key is only held in memory; on
macOS and in Git Bash it is a temporary file, deleted at the end. Git Bash is
untested here, so prefer Linux or WSL.

```bash
NAS_IP=
( export MSYS_NO_PATHCONV=1; tmp=$(mktemp -d -p /dev/shm 2>/dev/null || mktemp -d); trap 'rm -rf "$tmp"' EXIT
  cat > "$tmp/csr"
  sops decrypt --extract '["ca_private_key"]' terraform/backend-tls.enc.yaml > "$tmp/ca.key"
  printf 'basicConstraints=CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=serverAuth\nsubjectAltName=IP:%s\n' "$NAS_IP" > "$tmp/ext"
  openssl x509 -req -in "$tmp/csr" -CA terraform/minio-ca.crt -CAkey "$tmp/ca.key" \
    -set_serial "0x$(openssl rand -hex 16)" -days 1095 -sha256 -extfile "$tmp/ext" )
```

**3.3 On the NAS:** run this line alone, paste the certificate, press Enter, then
Ctrl-D.

```bash
cat > "$D/config/public.crt"
```

Then:

```bash
chown "$SUID:$SGID" "$D/config/public.crt" "$D/config/private.key" && chmod 400 "$D/config/public.crt" "$D/config/private.key"
```

**Check:**

```bash
ls -ln "$D/config"      # two files, -r--------, owned by the new user
openssl x509 -in "$D/config/public.crt" -noout -enddate -ext subjectAltName      # three years ahead, the NAS address
[ "$(openssl x509 -in "$D/config/public.crt" -noout -pubkey | sha256sum)" = "$(openssl pkey -in "$D/config/private.key" -pubout | sha256sum)" ] && echo "pair ok"
```

An expired certificate stops all backups. Put the end date in your calendar. To
renew, delete both files, repeat this step and restart the app.

**Undo:** `rm "${D:?}/config/public.crt" "${D:?}/config/private.key"`.

---

## 4. One login per machine

Each machine makes its own password and shows only a bcrypt hash. The password
never leaves that machine. Start with the two always-on machines, a login named
`metrics` for later alerts, and a temporary `probe`. The server lets only a user
with the name `metrics` read its counters, but it would also let that user
create an archive of its own and fill the quota. Step 4.2 blocks that. The PCs and the laptop come later with their own
instructions, because this script does not run on Windows or Python 3.13.

**4.1 On each machine** (an agent can do this after approval):

```bash
newlogin() { python3 -W ignore - "$1" <<'PY'
import crypt, os, secrets, sys
name = sys.argv[1]
d = os.path.expanduser("~/.config/session-archive")
os.makedirs(d, mode=0o700, exist_ok=True)
pw = secrets.token_urlsafe(32)
fd = os.open(f"{d}/{name}.login", os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
os.write(fd, pw.encode()); os.close(fd)
print(name + ":" + crypt.crypt(pw, crypt.mksalt(crypt.METHOD_BLOWFISH, rounds=1024)))
PY
}
newlogin "$(hostname -s)"
newlogin metrics           # on one machine only
newlogin probe             # on that machine too
```

**Check:** each call prints one line, `name:$2b$10$...`. Running it again for the
same name fails instead of replacing the password.

**4.2 On the NAS** (owner): run this line alone, paste the four lines, press
Enter, then Ctrl-D.

```bash
cat > "$D/config/htpasswd"
```

Then:

```bash
chown "$SUID:$SGID" "$D/config/htpasswd" && chmod 400 "$D/config/htpasswd"
( set -C; : > "$D/data/metrics" ) && chmod 000 "$D/data/metrics"      # a file where that user's archive would go
```

If you repeat this step, the last line prints `cannot overwrite existing file`.
That is harmless: the file is already there.

**Check:**

```bash
cut -d: -f1 "$D/config/htpasswd"                      # the four names, nothing else
grep -c '' "$D/config/htpasswd"                       # 4
grep -c '^[a-z0-9-]*:\$2b\$10\$.\{53\}$' "$D/config/htpasswd"   # 4
```

To add a machine later, append its line with `cat >>`. The server picks it up
within about 30 seconds. To cut one off, delete its line; its backups stay.

**Undo:** `rm -f "${D:?}/config/htpasswd" "${D:?}/data/metrics"`; on each machine remove its `.login` file.

---

## 5. Container

Print the finished text, so nothing is typed by hand:

```bash
cat <<YAML
services:
  rest-server:
    image: restic/rest-server:0.15.0@sha256:5922067eb6f1ed8a632bc56101677ab4968a3b88a28806423e95ebb5eeecdebb
    restart: unless-stopped
    user: "$SUID:$SGID"
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    mem_limit: 512m
    cpus: 1
    pids_limit: 200
    environment:
      PASSWORD_FILE: /config/htpasswd
      OPTIONS: >-
        --append-only --private-repos --prometheus
        --tls --tls-cert /config/public.crt --tls-key /config/private.key
    ports:
      - "$NAS_IP:$PORT:8000"
    volumes:
      - $D/data:/data
      - $D/config:/config:ro
YAML
```

UI: **Apps > Discover Apps > Custom App > Install via YAML**. Name it
`session-archive` and replace the whole text with the output.

**Check:**

```bash
C=$(docker ps -q --filter name=session-archive); echo "$C"       # exactly one id
docker inspect -f '{{range .Mounts}}{{.Type}} {{.Source}} -> {{.Destination}} rw={{.RW}}{{println}}{{end}}' $C
docker inspect -f '{{.HostConfig.Memory}} {{.HostConfig.NanoCpus}} {{.HostConfig.PidsLimit}}' $C
docker logs $C 2>&1 | grep -E 'Append only|Private repos|Authentication|TLS'
```

- Two `bind` lines, with `/config` as `rw=false`. A `volume` line means the
  mounts were dropped: undo and go back to step 2.
- Limits `536870912 1000000000 200`: live volumes share this machine.
- `Authentication enabled`, `Append only mode enabled`,
  `Private repositories enabled` and `TLS enabled`. **If any is missing, stop
  the app now.**

TLS and the login protect this port. Do not rely on the network for it.

**Undo:** **Apps > session-archive > Delete**, without deleting any dataset.

---

## 6. Prove that it is append-only

On the machine that made the `probe` login (an agent can do this after
approval). `CA` is `terraform/minio-ca.crt` in this repository.

```bash
NAS_IP=; PORT=; CA=terraform/minio-ca.crt; U=https://$NAS_IP:$PORT
L=~/.config/session-archive; umask 077; T=$(mktemp -d)
printf 'user = "probe:%s"\n' "$(cat $L/probe.login)" > $T/k
printf hello > $T/b; H=$(sha256sum $T/b | cut -d' ' -f1)
c() { curl -s -o /dev/null -w "%{http_code}" --cacert "$CA" "$@"; }
echo "no login    401 $(c $U/probe/config)"
echo "create      200 $(c -K $T/k -X POST "$U/probe/?create=true")"
echo "write       200 $(c -K $T/k --data-binary @$T/b $U/probe/data/$H)"
echo "read        200 $(c -K $T/k $U/probe/data/$H)"
echo "overwrite   403 $(c -K $T/k --data-binary @$T/b $U/probe/data/$H)"
echo "delete      403 $(c -K $T/k -X DELETE $U/probe/data/$H)"
echo "other repo  401 $(c -K $T/k $U/$(hostname -s)/config)"
printf 'user = "metrics:%s"\n' "$(cat $L/metrics.login)" > $T/m
echo "metrics     200 $(c -K $T/m $U/metrics)"
echo "its archive 500 $(c -K $T/m -X POST "$U/metrics/?create=true")"
echo "plain http  400 $(curl -s -o /dev/null -w '%{http_code}' http://$NAS_IP:$PORT/)"
```

**Check:** on every line the two numbers match. **If `overwrite` or `delete` is
200, stop the app:** the archive is not protected. The 500 is the server failing
to create an archive for `metrics`, as intended.

Then restart the app in the UI and run the `read` line again. It must still be
200, which proves the data is on the dataset and survives a restart.

**Clean up.** On that machine: `rm -r "$T"; rm $L/probe.login`. On the NAS:

```bash
sed -i '/^probe:/d' "$D/config/htpasswd"; ls -ln "$D/config/htpasswd"; ls "$D/data"      # still 400 and the new user; metrics and probe
rm -r "${D:?}/data/probe"
```

---

## 7. Snapshots

These cover mistakes made on the NAS itself. Nothing in the archive is ever
deleted, so they take almost no space.

UI: **Data Protection > Periodic Snapshot Tasks > Add**. Dataset: the new one.
Recursive: yes. Lifetime: 30 days. Naming schema:
`session-archive-daily-%Y-%m-%d_%H-%M`. Schedule: daily at 12:20. Keep the name
unique: tasks that share one can delete each other's snapshots.

**Check:** start this task once. The first line finds it by its dataset and stops
if there is not exactly one.

```bash
TASK_ID=$(midclt call pool.snapshottask.query "[[\"dataset\",\"=\",\"$T\"]]" | python3 -c 'import json,sys; r=json.load(sys.stdin); print(r[0]["id"]) if len(r)==1 else sys.exit("STOP: expected one task")')
[ -n "$TASK_ID" ] && midclt call pool.snapshottask.run "$TASK_ID"; sleep 20
zfs list -t snapshot -r -o name "$T" | grep session-archive-daily      # three rows
```

**Undo:** delete the task in the UI. Its snapshots stay until you remove them.

---

## 8. Close the routes found in step 1

Close only what the table marks. Do **not** close a route that live storage
depends on.

**8.1 Rotate the admin SSH keys.** For each admin user with a key:

1. Ask what uses the old key, and write it on the ticket. Anything that must
   keep working needs its own answer before you go on.
2. On your own computer, create a key with a passphrase:
   `ssh-keygen -t ed25519 -f ~/.ssh/nas_admin`.
3. UI: **Credentials > Users**, edit the user, and **add** the new public key on
   its own line. Save the old line on the ticket; it is a public key.
4. **Check** in a second window that `ssh -i ~/.ssh/nas_admin -o IdentitiesOnly=yes`
   to the NAS works, and that `sudo -k id` there asks for the password and
   prints `uid=0`. Do not continue until both do.
5. Remove the old line and save. Leave the root shell from step 0 open.
6. **Check** in the UI that the old line is gone, then that the old key is
   refused: `ssh -o IdentitiesOnly=yes -o PreferredAuthentications=publickey -i`
   with the old key, from where it is stored. Enter its passphrase if asked.

**Undo:** add the old public key line again.

**8.2 Other API keys that are not read-only.** Ask what uses each one first. UI:
**Credentials > Users**, select the user, **View API Keys**. A deleted key cannot
be restored, only replaced, so delete only a key that nothing uses.

**8.3 Password and 2FA.** Store the admin password offline, where the recovery
keys will go in step 10. If you turn on 2FA, store its recovery secret there too,
and test a new login before closing the current one.

**Undo:** turn 2FA off in the still-open session.

---

## 9. Compare

```bash
snap $W/after; diff <(cat $W/before.*) <(cat $W/after.*)
```

**Check:** only `>` lines, and only these: three datasets, one snapshot task,
one user, one app. A volume that another system creates while you work shows as
an extra dataset or extent. **Any `<` line means something existing
changed:** find out what before you go on.

Then `rm $W/before.* $W/after.*` and `exit` the root shell. Keep the rest of
`/root/sa-check` until step 10 is done: the undo of step 2 needs it.

Tell the lead thread that steps 0 to 9 are done and that the decisions from
step 1 are on the ticket. The backup client is a separate change with its own
approval.

---

## 10. Recovery keys (owner only, after the first backup)

**This step needs the `session-archive` client**, which is a separate change with
its own approval. Until it is installed and has made a first backup, stop here.

Until this step has passed for a machine, nothing may rely on its archive and no
older copy may be removed.

Do this in your own terminal, never through an agent. A recovery password exists
only on paper: not in a password manager, a file, a chat or a ticket. Each
machine gets its own, so that a machine that records what you type gives away
only its own archive.

Where it says **alone**, paste one line and answer it before you paste the next.
Otherwise the terminal can take the next line as your password, and show the
password you type after it.

**10.1 Write the password.** Roll dice against a printed word list for at least
eight words. Write them on paper with the machine's name, and keep the paper with
the NAS admin login.

**10.2 Add it**, on the machine. Write down every ID that this prints:

```bash
session-archive restic key list
```

**Alone.** It asks for the new password twice and shows nothing:

```bash
session-archive restic key add
```

Then list the keys again and write the one new ID on the paper:

```bash
session-archive restic key list
```

**10.3 Pick a file to compare**, on the machine. It is a session that has not
changed for two days. Note both lines.

```bash
F=$(find ~/.claude/projects -name '*.jsonl' -mtime +2 -size +10k | head -1); echo "$F"; sha256sum "$F"
```

**10.4 Prove it on another computer**, with nothing but the paper, the NAS admin
login and restic 0.20 or later. It copies the encrypted files straight from the
dataset, so neither the archive server nor the machine is involved. Run it while
no backup is running.

The computer that holds the admin key from step 8.1 is the right one, except for
its own archive. For that one, use a second computer and let it in for a short
time. Neither may be a computer that runs agents:

1. On the second computer: `ssh-keygen -t ed25519 -f ~/.ssh/nas_temp`.
2. UI: **Credentials > Users**, edit the admin user, and add the new public key
   on its own line.
3. After the test, remove that line and **check** in the UI that it is gone. Then
   delete both `nas_temp` files on the second computer.

The test needs free space for twice the size of the machine's archive. If `/tmp`
is too small, set `TMPDIR` to a folder on a larger disk first.

**Run `bash` first**, and stay in it to the end of 10.4. In zsh the password
prompt below fails, and you would type the password where it can be seen.

```bash
export MSYS_NO_PATHCONV=1      # only matters in Git Bash
ADMIN=; NAS_IP=; DIR=          # login, address, and the dataset's path, from the ticket
KEY=~/.ssh/nas_admin           # or nas_temp
M=; F=                         # the machine's name, and the file from 10.3
WORK=$(mktemp -d) && cd "$WORK" && pwd
```

**Alone.** Type the NAS admin password; nothing is shown:

```bash
read -rsp 'NAS sudo password: ' P; echo
```

**Alone.** It may ask for the passphrase of the SSH key:

```bash
printf '%s\n' "$P" | ssh -o IdentitiesOnly=yes -i "$KEY" "$ADMIN@$NAS_IP" "sudo -k -S -p '' tar -C '$DIR/data' -cf - '$M'" > archive.tar; unset P
```

```bash
tar -xf archive.tar && ls
```

**Alone**, twice. Type the recovery password each time:

```bash
restic -r "./$M" --no-cache check --read-data
```

```bash
restic -r "./$M" --no-cache dump latest "$F" | sha256sum
```

**Check:** `no errors were found`, and the same checksum as in 10.3. Write the
date on the paper. Then delete the copy, which is only in the new folder:

```bash
cd ~ && rm -rf "${WORK:?}"
```

**If every password for a machine is lost, its archive can never be read.**

**Undo.** A wrong extra password is harmless, so the safe fix is to repeat 10.2
and leave the old one. To remove it as well, use a root shell on the NAS. The
first ID in your notes from 10.2 is the machine's own key: removing that stops
its backups.

```bash
. /root/sa-check/vars
M=             # the machine's name
KEY_ID=        # the wrong key's ID from your paper, at least eight characters
```

**Alone.** Type the **new** recovery password. It refuses an ID that is empty or
too short, because restic accepts the start of an ID and could remove another
key:

```bash
[[ $KEY_ID =~ ^[0-9a-f]{8,64}$ ]] && docker run --rm -it --network none --user "$SUID:$SGID" --read-only --tmpfs /tmp -v "$D/data/${M:?}:/repo" restic/restic:0.20.0@sha256:93999df80d4ac6cb148e82d2ef1fe6a81996f17ff535e772723538211b31555a -r /repo --no-cache key remove "$KEY_ID" || echo "nothing removed"
```

---

## Full rollback

1. Delete the app, then the snapshot task. That stops all access. The backups
   stay on the dataset and are readable with step 10.
2. On each machine, delete its `.login` files. They open nothing any more. Turn
   off the `session-archive` client there if it is installed.
3. Undo step 8 only if you want the old logins back. It does not depend on the
   archive.
4. Keep the user: it owns the files. Delete it only together with the dataset.
5. Delete the dataset only if you have decided to destroy the archive. That
   cannot be undone, and the undo in step 2 refuses it on purpose.

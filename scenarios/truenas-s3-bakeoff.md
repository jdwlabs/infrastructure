# Runbook: S3 on the TrueNAS, Versity Gateway against Garage

Status: NOT YET EXECUTED. Owner-run on the NAS and the cluster; no agent applies
any of it. Part of the backup and storage platform (epic `JDWLABS-841`).
Builds on `scenarios/truenas-tenant-backup-datasets.md` (PR #232), also not yet
executed. Its sections 0 and 2 are the first step of this runbook, which writes
into `storage/tenants/platform/s3`.

The owner decided to run a bake-off between two S3 servers, both on the NAS
itself and outside Kubernetes, test them first with the LiteLLM database
backups, and keep the winner:

- **Versity S3 Gateway** (preferred): a bucket is a plain directory, so ZFS
  quotas, snapshots and encryption apply to it and a restore is a file copy.
- **Garage** (fallback): content-addressed blocks plus a metadata database, with
  its own per-bucket quotas.

Sections 0 to 4 install both. Section 5 connects a database, and sections 6 to 7
are the tests with pass and fail criteria. What each result means for production
is in section 8. Every step has a **Check** and an **Undo**. Follow the order in
the next section, not the section numbers.

**NAS:** `192.168.1.205`, TrueNAS SCALE 25.10.x, pool `storage`. Stay on 25.10.x
(platform ADR-0024).
**Shell:** `ssh -t -i ~/.ssh/id_ed25519_pve truenas_admin@192.168.1.205`; `sudo`
needs the tty.

## Order, and what each part needs

Most of the tests need a database that already archives to the server, and that
needs credentials and a platform change of its own. So the work is four parts,
each with its own go-ahead from the owner. A yes to one part does not cover the
next.

| Part | What to run, in this order | Needs first |
|---|---|---|
| A. Storage | `truenas-tenant-backup-datasets.md` sections 0 and 2, including key custody (2.4). Its sections 1, 3, 4 and 5 can wait | A healthy pool |
| B. Servers | Here: 0, 1, 2, then the firewall (3.5), then 3.1 to 3.4, 4, then tests C1 to C5 and B2 | Part A |
| **Stop** | Everything in part B runs from the probe pod and touches no database | |
| C. Backup tests | 5, then tests A, B1, B3, C6 and D | Part B; the database's key in Vault (5.1); the platform change that stages the `ObjectStore`, merged, with 30 days kept for prd; the monitoring gaps below closed; `backups.enabled: true` for LiteLLM |
| D. NAS outages | Test E | Part C passed; a maintenance window; the game servers stopped as Test E describes |

**Monitoring gaps to close before part C.** `platform-litellm-db-cluster` has no
PodMonitor, so Prometheus has no archive metrics for it, and A2, C6 and E3
cannot pass or fail: their alerts never fire. The staged restore test also
leaves a retained volume behind after each run.

**After every step in parts A and B that changes the NAS**, check that what
already lives there still works. The NAS also serves the Terraform state backend
and the volumes of the game servers:

```bash
zpool status -x storage                                   # NAS: healthy
sudo ss -ltn | grep -E ':(3260|2049|9000)\b'              # NAS: iSCSI, NFS and MinIO still listening
curl -s -o /dev/null -w '%{http_code}\n' --cacert terraform/minio-ca.crt https://192.168.1.205:9000/minio/health/live   # workstation, repo root: 200
kubectl --context admin@core -n jdwillmsen-prd get pods   # the *-minecraft-bedrock-0 pods Ready, restart counts unchanged
```

Never edit, stop or update the `minio` app for this: its image can no longer be
pulled (`scenarios/minio-tls-state-backend.md`, step 5).

---

## Versions this was written against

| Thing | Version | Source |
|---|---|---|
| Versity S3 Gateway | v1.11.0, released 2026-11-06; image `versity/versitygw:v1.11.0`, Docker Hub digest `sha256:8319a530d08d537426e2f855bae5280709795dc73a3f0c347973ef915d6343c5` (re-check at pull time) | github.com/versity/versitygw releases and wiki (POSIX-Backend, POSIX-metadata, Global-Options, Multi-Tenant, Bucket-Policies, Incompatibilities, HealthCheck) |
| Garage | v2.6.0; image `dxflrs/garage:v2.6.0` (Docker Hub tag updated 2026-11-24; the release date was not verifiable); the image is `FROM scratch`, so it has no shell | garagehq.deuxfleurs.fr/documentation (quick-start, configuration, reverse-proxy, s3-compatibility, recovering, admin-api) |
| barman-cloud plugin | v0.16.0 (installed, platform PR #552) | cloudnative-pg.io/plugin-barman-cloud |
| TrueNAS apps | 25.10 "Goldeye": Docker-based, custom apps through **Install via YAML** | truenas.com/docs/scale/25.10 (installcustomappscreens) |

Facts that the sources do not state, and that this runbook therefore verifies on
the NAS instead of assuming, are marked **Verify** in the step. The ones that
matter most:

- Versity's exact flag and environment names (checked in 3.1 against `--help`).
- Whether either server accepts the AWS SDK's default checksum headers (the
  plugin documents `AWS_REQUEST_CHECKSUM_CALCULATION=when_required` as the
  workaround; the staged `ObjectStore` already sets it). Test A settles it.
- Garage's quota syntax and how strictly it is enforced (Test C).
- That firewall rules survive an app restart and a reboot (3.5 and Test E).

---

## 0. Pre-checks (read-only)

### 0.1 NAS state

```bash
midclt call system.version                      # expect TrueNAS-25.10.x
midclt call docker.status                       # expect RUNNING
zpool status -x storage                         # expect: healthy
zfs list -o name,used,avail,quota,encryption,keystatus storage/tenants/platform storage/tenants/platform/s3
zfs get -o property,value xattr,acltype storage/tenants/platform/s3
```

Stop if `storage/tenants/platform/s3` does not exist (part A has not been run:
go back to it), the pool is unhealthy, or `keystatus` is not `available`.
Versity stores object metadata in extended attributes, so `xattr` must be `sa`
(the TrueNAS default) or `on`; if it is `off`, stop.

### 0.2 Existing apps and ports

```bash
midclt call app.query | python3 -c 'import sys,json; [print(a["name"], a["state"]) for a in json.load(sys.stdin)]'
sudo ss -ltnp | grep -E ':(7070|3910|3900|3901|3903|9000|9001)\b'
```

Expect the `minio` app and nothing on 7070 or 3910. This runbook uses **7070**
(Versity) and **3910** (Garage's TLS front end). Garage's own 3900/3901/3903
stay inside its Docker network.

### 0.3 Cluster node addresses (the firewall allow-list)

```bash
kubectl --context admin@core get nodes -o wide | awk '{print $1, $6}'
```

On 2026-11-30 this printed eight nodes: `192.168.1.78`, `.87`, `.98`, `.125`,
`.130`, `.163`, `.165`, `.241`. Record the current list. Backups are written by
the database pods, so every worker and control-plane address that can run a
database pod must be allowed, and the list has to be redone whenever a node is
added or its address changes (3.5 says how to notice).

### 0.4 Tools on the workstation

`sops`, `openssl`, `kubectl` with the `admin@core` context, `vault`. Nothing here
needs a credential printed to a terminal; every key goes to a file and is read
from the file.

---

## 1. Test datasets

One dataset per server so that each can be snapshotted, quota-limited and
destroyed on its own, plus one for the certificate. Garage's metadata is a
database that a ZFS snapshot can catch mid-write, so it gets its own dataset
too (section 4 and Test D explain why). All inherit the `storage/tenants`
encryption.

| Dataset | Used by | Quota | recordsize |
|---|---|---|---|
| `storage/tenants/platform/s3/bakeoff-versity` | Versity root: one directory per bucket | 20G | 1M |
| `storage/tenants/platform/s3/bakeoff-versity-iam` | Versity user database and the root login | none | 128K |
| `storage/tenants/platform/s3/bakeoff-garage` | Garage block store | 20G | 1M |
| `storage/tenants/platform/s3/bakeoff-garage-meta` | Garage config, metadata database, its snapshots | none | 128K |
| `storage/tenants/platform/s3/bakeoff-tls` | certificate, key, CA, Caddyfile (read-only mounts) | none | 128K |

TrueNAS silently discards a custom app's host-path mount unless the path is a
real dataset, and the app then starts against an anonymous volume and looks
healthy (`scenarios/minio-tls-state-backend.md`, step 3). That is why every
path here is a dataset, and why 3.2 and 4.2 check the mounts.

Create them in the UI (**Datasets** > the parent > **Add Dataset**, Encryption
**Inherit**) or:

```bash
for d in bakeoff-versity:20G:1M bakeoff-versity-iam::128K bakeoff-garage:20G:1M bakeoff-garage-meta::128K bakeoff-tls::128K; do
  n=${d%%:*}; r=${d##*:}; q=${d#*:}; q=${q%%:*}
  if [ -n "$q" ]; then
    sudo midclt call pool.dataset.create "{\"name\":\"storage/tenants/platform/s3/$n\",\"recordsize\":\"$r\",\"quota\":$(numfmt --from=iec $q)}"
  else
    sudo midclt call pool.dataset.create "{\"name\":\"storage/tenants/platform/s3/$n\",\"recordsize\":\"$r\"}"
  fi
done
```

**Check:**

```bash
zfs list -o name,quota,recordsize,encryptionroot,keystatus -r storage/tenants/platform/s3
zfs get -o name,value xattr -r storage/tenants/platform/s3 | grep bakeoff
```

Expected: five `bakeoff-*` rows, `encryptionroot storage/tenants`, `keystatus
available`, `xattr sa` (or `on`). The 20G quotas count snapshots (the datasets runbook
uses `quota`, not `refquota`), which Test C relies on.

**Undo** (empty datasets only; this destroys their snapshots):

```bash
for n in versity versity-iam garage garage-meta tls; do sudo midclt call pool.dataset.delete storage/tenants/platform/s3/bakeoff-$n; done
```

---

## 2. TLS

Both servers serve `https://192.168.1.205`. The Terraform state backend already
has a certificate for that address, issued by the internal CA, valid until
2029-07-23 (`scenarios/minio-tls-state-backend.md`). The bake-off reuses it, so
the cluster needs no new CA: the one in the platform repo's
`postInstall/s3-ca.yaml` is the same public CA. A dedicated certificate for the
winner is a production follow-up (section 8).

### 2.1 Stage the certificate (workstation, then NAS)

```bash
R=$HOME/projects/jdwlabs/infrastructure          # your checkout of jdwlabs/infrastructure
W=/dev/shm/s3tls
umask 077; mkdir -p "$W"
sops decrypt --extract '["server_certificate"]' "$R/terraform/backend-tls.enc.yaml" > "$W/public.crt"
sops decrypt --extract '["server_private_key"]' "$R/terraform/backend-tls.enc.yaml" > "$W/private.key"
cp "$R/terraform/minio-ca.crt" "$W/ca.crt"
openssl verify -CAfile "$W/ca.crt" "$W/public.crt"
openssl x509 -in "$W/public.crt" -noout -subject -enddate -ext subjectAltName
```

Expected: `public.crt: OK`, SAN containing `IP Address:192.168.1.205`, `127.0.0.1`
and `localhost`, `notAfter` in 2029. Never `cat` the key.

```bash
scp -i ~/.ssh/id_ed25519_pve "$W/public.crt" "$W/private.key" "$W/ca.crt" truenas_admin@192.168.1.205:~/
ssh -t -i ~/.ssh/id_ed25519_pve truenas_admin@192.168.1.205 '
  D=/mnt/storage/tenants/platform/s3/bakeoff-tls
  sudo mv ~/public.crt ~/private.key ~/ca.crt $D/ &&
  sudo chown root:root $D/* && sudo chmod 600 $D/private.key && sudo chmod 644 $D/public.crt $D/ca.crt &&
  sudo ls -l $D'
shred -u "$W"/* && rmdir "$W"
```

**Check (the `ca.crt` copy in `$W` is needed for the later `curl` checks, so re-fetch it from `$R/terraform/minio-ca.crt` when you need it):** `ls -l` shows `private.key` as `-rw------- root root`. On the NAS,
`ls ~/private.key` must fail (the key is moved, not copied).

**Undo:** `sudo rm /mnt/storage/tenants/platform/s3/bakeoff-tls/{public.crt,private.key,ca.crt}`.

### 2.2 Credentials for the two servers' own use (NAS, never printed)

```bash
sudo sh -c '
  umask 077
  I=/mnt/storage/tenants/platform/s3/bakeoff-versity-iam
  printf "ROOT_ACCESS_KEY=%s\nROOT_SECRET_KEY=%s\n" "$(openssl rand -hex 10)" "$(openssl rand -hex 20)" > $I/root.env
  chmod 600 $I/root.env; chown root:root $I/root.env'
```

**Check:** `sudo wc -l /mnt/storage/tenants/platform/s3/bakeoff-versity-iam/root.env`
prints `2`. **Undo:** `sudo rm` that file. The Garage secrets are created inside
its config in 4.1.

---

## 3. Versity S3 Gateway

### 3.1 Confirm the flags before writing the app

The environment names below come from the Versity wiki and were not run against
this image. Check them first:

```bash
sudo docker pull versity/versitygw:v1.11.0
sudo docker image inspect versity/versitygw:v1.11.0 --format '{{index .RepoDigests 0}}'   # record this digest
sudo docker run --rm versity/versitygw:v1.11.0 --help | grep -E 'port|cert|key|iam-dir|health|access-log|quiet'
sudo docker run --rm versity/versitygw:v1.11.0 posix --help | head -30
```

**Verify:** the help shows `--port`, `--cert`, `--key`, `--iam-dir`, `--health`
and the `posix` backend. If the container takes its settings as arguments rather
than `VGW_*` variables, put the same flags in `command:` in 3.2 and drop the
variables. Replace the tag in 3.2 with the digest you recorded
(`versity/versitygw:v1.11.0@sha256:...`).

**Undo:** `sudo docker rmi versity/versitygw:v1.11.0`.

### 3.2 Install the app

Apply the firewall (3.5) first. **Apps** > **Discover Apps** > **Custom App** > **Install via YAML**, name
`versitygw-bakeoff`. Replace the whole document (pasting into existing text
produces duplicate keys):

```yaml
services:
  versitygw:
    image: versity/versitygw:v1.11.0
    restart: unless-stopped
    env_file:
      - /mnt/storage/tenants/platform/s3/bakeoff-versity-iam/root.env
    environment:
      VGW_BACKEND: posix
      VGW_BACKEND_ARG: /data
      VGW_PORT: ":7070"
      VGW_CERT: /tls/public.crt
      VGW_KEY: /tls/private.key
      VGW_IAM_DIR: /iam
      VGW_HEALTH: /health
    ports:
      - "192.168.1.205:7070:7070"
    volumes:
      - /mnt/storage/tenants/platform/s3/bakeoff-versity:/data
      - /mnt/storage/tenants/platform/s3/bakeoff-versity-iam:/iam
      - /mnt/storage/tenants/platform/s3/bakeoff-tls:/tls:ro
```

The port is bound to the NAS address only. The root login comes from a file so
it is not in the TrueNAS app config.

**Check:**

```bash
midclt call app.query '[["name","=","versitygw-bakeoff"]]' | python3 -c 'import sys,json; print(json.load(sys.stdin)[0]["state"])'   # RUNNING
C=$(sudo docker ps -q --filter name=versitygw)
sudo docker inspect -f '{{range .Mounts}}{{.Type}} | {{.Source}} -> {{.Destination}}{{println}}{{end}}' $C
curl -s --cacert /mnt/storage/tenants/platform/s3/bakeoff-tls/ca.crt https://192.168.1.205:7070/health
sudo docker logs $C 2>&1 | tail -5
```

Expected: `RUNNING`; three `bind` mounts whose sources are the three datasets
(an empty list or a `volume` type means the mounts were dropped: stop, see 1);
`OK` from `/health`; no `xattr` error in the log (the gateway refuses to start
on a filesystem without xattr support).

**Undo:** **Apps** > `versitygw-bakeoff` > **Delete**. The datasets and their
contents remain.

### 3.3 Tenant user and bucket

The platform tenant gets one user per bucket, named `<tenant>-<purpose>`, so a
leaked key reaches one bucket. For Versity the access key string is the user.

**What limits the key.** Not a bucket policy. A policy sits on a bucket and
cannot confine its own owner to that bucket, which is the property wanted. The
boundary is the account's role and ownership: role `user` sees only buckets it
owns and cannot create any, and the account owns only `cnpg-litellm`. Test it
as in the Check below, against a bucket the account does not own. (Garage's
equivalent is the per-key grant in 4.3.)

Generate the key pair on the workstation and keep it in files (the same pair
goes into Vault in 5.1):

```bash
umask 077; mkdir -p /dev/shm/s3k
openssl rand -hex 10 | tr -d '\n' > /dev/shm/s3k/ak.versity
openssl rand -hex 20 | tr -d '\n' > /dev/shm/s3k/sk.versity
wc -c /dev/shm/s3k/ak.versity /dev/shm/s3k/sk.versity     # expect 20 and 40: a trailing newline would become part of the key
scp -i ~/.ssh/id_ed25519_pve /dev/shm/s3k/ak.versity /dev/shm/s3k/sk.versity truenas_admin@192.168.1.205:~/
```

On the NAS, as root, with the root login read from its file rather than typed.
The admin calls go to `127.0.0.1` from inside the container (the certificate
has that SAN), so the firewall is not involved:

```bash
sudo sh -c '
  set +x; umask 077
  mv /home/truenas_admin/ak.versity /home/truenas_admin/sk.versity /root/
  . /mnt/storage/tenants/platform/s3/bakeoff-versity-iam/root.env
  C=$(docker ps -q --filter name=versitygw)
  V="docker exec -e SSL_CERT_FILE=/tls/ca.crt $C versitygw admin --access $ROOT_ACCESS_KEY --secret $ROOT_SECRET_KEY --endpoint-url https://127.0.0.1:7070"
  $V create-user --access "$(cat /root/ak.versity)" --secret "$(cat /root/sk.versity)" --role user
  $V create-bucket --bucket cnpg-litellm --owner "$(cat /root/ak.versity)"
  $V create-bucket --bucket cnpg-other --owner "$ROOT_ACCESS_KEY"           # owned by root; the negative test below
  shred -u /root/ak.versity /root/sk.versity'
```

**Accepted exposure:** `--access` and `--secret` are command-line arguments, so
for the second or so that each command runs they are visible in `ps` to anyone
with a shell on the NAS (the root login, and the tenant secret in
`create-user`). That is one administrator on a single-admin box, the commands
are not logged, and nothing is echoed. **Verify** whether `versitygw admin
--help` offers environment variables for these flags; if so, prefer them with
`docker exec -e`.

**Verify:** the wiki lists both `create-bucket --owner` and `aws s3 mb` followed
by `change-bucket-owner`; if `create-bucket` is not in `admin --help`, use the
second form (`change-bucket-owner` resets the bucket's ACL).

Probe with the **tenant key** from inside the cluster (this also proves the
firewall in 3.5):

```bash
kubectl --context admin@core -n ai-sre create secret generic s3-probe \
  --from-file=AWS_ACCESS_KEY_ID=/dev/shm/s3k/ak.versity --from-file=AWS_SECRET_ACCESS_KEY=/dev/shm/s3k/sk.versity
kubectl --context admin@core -n ai-sre run s3-probe --restart=Never \
  --image=alpine/k8s:1.36.5@sha256:094adf64cdc4827377cdbe7ea5747472ce115f9fbc64a4e35970ec66777f9a00 \
  --overrides='{"spec":{"containers":[{"name":"s3-probe","image":"alpine/k8s:1.36.5@sha256:094adf64cdc4827377cdbe7ea5747472ce115f9fbc64a4e35970ec66777f9a00","command":["sleep","7200"],"envFrom":[{"secretRef":{"name":"s3-probe"}}],"env":[{"name":"AWS_CA_BUNDLE","value":"/ca/ca.crt"},{"name":"AWS_DEFAULT_REGION","value":"us-east-1"}],"volumeMounts":[{"name":"ca","mountPath":"/ca"}]}],"volumes":[{"name":"ca","secret":{"secretName":"platform-litellm-db-cluster-s3-ca"}}]}}'
```

The CA volume uses the secret the platform PR stages. If that PR is not merged
yet, create it first with `kubectl -n ai-sre create secret generic
platform-litellm-db-cluster-s3-ca --from-file=ca.crt=<ca.crt>` and delete it in
the undo.

**Check (the tenant key can use its bucket and nothing else):**

```bash
P="kubectl --context admin@core -n ai-sre exec s3-probe --"
E=https://192.168.1.205:7070
$P aws --version                                                # Verify: the AWS CLI is in this image
$P sh -c "echo probe | aws --endpoint-url $E s3 cp - s3://cnpg-litellm/probe.txt"   # succeeds
$P aws --endpoint-url $E s3 ls s3://cnpg-litellm/                # lists probe.txt
$P aws --endpoint-url $E s3 ls                                    # must list only cnpg-litellm, or be denied
$P aws --endpoint-url $E s3 mb s3://another-bucket                # must fail
$P aws --endpoint-url $E s3 ls s3://cnpg-other/                   # must be AccessDenied
$P sh -c "echo x | aws --endpoint-url $E s3 cp - s3://cnpg-other/x"   # must be AccessDenied
$P aws --endpoint-url $E s3 rm s3://cnpg-litellm/probe.txt
```

**Pass:** the tenant key does everything in its own bucket and is denied in
`cnpg-other` and for creating buckets. Any success in `cnpg-other` fails the
step: stop and do not continue the bake-off with that server.

**Undo:** `admin delete-user --access <key>` and remove the bucket directories
`/mnt/storage/tenants/platform/s3/bakeoff-versity/cnpg-litellm` and `.../cnpg-other`
(their xattrs go with them); `kubectl -n ai-sre delete pod/s3-probe secret/s3-probe`
and, if you created it, `secret/platform-litellm-db-cluster-s3-ca`.

### 3.4 Quota

Versity has no bucket quota; the limit is the dataset's. 20G on
`bakeoff-versity` is the bake-off's tenant limit, and the real
`storage/tenants/platform` 2T quota is the same mechanism at production scale.
Nothing to configure. **Check:** `zfs get -o name,value quota storage/tenants/platform/s3/bakeoff-versity`
shows `20G`; Test C exercises it. **Undo:** none.

### 3.5 Firewall: cluster node addresses only

TrueNAS has no firewall of its own in the UI or API, and Docker publishes ports
around the host's INPUT rules, so a rule has to go in Docker's `DOCKER-USER`
chain. The two layers of this runbook are therefore: the port is bound to
`192.168.1.205` (3.2), and `DOCKER-USER` drops everything but the node
addresses and the NAS itself. TLS and the per-bucket key remain the real
access control; this narrows who can try.

**Verify first** (the persistence below is not documented by TrueNAS):

```bash
sudo iptables -V && sudo iptables -S DOCKER-USER
```

Expected: a `DOCKER-USER` chain exists with a `-j RETURN` rule. If `iptables` is
not present or the chain is missing, stop: the alternative is a rule on the
home gateway, which this runbook cannot specify.

Save as `/mnt/storage/tenants/platform/s3/bakeoff-tls/s3-firewall.sh`, mode 755,
editing `NODES` to the list from 0.3:

```bash
#!/bin/sh
# Allow the cluster nodes and the NAS itself to reach the S3 test ports; drop
# everyone else. Idempotent: safe to run at every boot and every app restart.
NODES="192.168.1.78 192.168.1.87 192.168.1.98 192.168.1.125 192.168.1.130 192.168.1.163 192.168.1.165 192.168.1.241 192.168.1.205"
PORTS="7070 3910"
# Docker creates DOCKER-USER when it starts, which can be after Post Init. The
# ports are bound only once their apps start, but fail loudly rather than
# leave a gap if the chain never appears.
n=0
until iptables -S DOCKER-USER >/dev/null 2>&1; do
  n=$((n + 1))
  [ "$n" -gt 150 ] && { echo "DOCKER-USER chain missing after 300s" >&2; exit 1; }
  sleep 2
done
iptables -N S3-ALLOW 2>/dev/null
iptables -F S3-ALLOW
for ip in $NODES; do iptables -A S3-ALLOW -s "$ip" -j RETURN; done
iptables -A S3-ALLOW -j DROP
for p in $PORTS; do
  # --ctorigdstport: DOCKER-USER sees the packet after DNAT, so the published
  # port is only visible as the connection's original destination.
  # --ctdir ORIGINAL: reply packets carry the container's address as source
  # and must not hit the DROP; only the client-to-server direction is judged.
  iptables -C DOCKER-USER -p tcp -m conntrack --ctorigdstport "$p" --ctdir ORIGINAL -j S3-ALLOW 2>/dev/null ||
    iptables -I DOCKER-USER -p tcp -m conntrack --ctorigdstport "$p" --ctdir ORIGINAL -j S3-ALLOW
done
```

Apply it **before** installing either app (3.2, 4.2), so a port is never open to the LAN even briefly. Run it at boot: **System** > **Advanced** > **Init/Shutdown Scripts** > **Add**,
Type `Command`, `sh /mnt/storage/tenants/platform/s3/bakeoff-tls/s3-firewall.sh`,
When `Post Init`, Timeout `330` (the default is 10 seconds, shorter than the
script's own 300-second wait for Docker). Run it once now with `sudo sh <path>`; check that it exits 0.

**Check:**

```bash
sudo iptables -S S3-ALLOW && sudo iptables -S DOCKER-USER | grep S3-ALLOW
```

Once an app is up, from inside the cluster the probe in 3.3 works. From the
devbox (not a node) the same call must time out:

```bash
curl -sk --max-time 5 https://192.168.1.205:7070/health; echo exit=$?
```

Expected `exit=28` (timeout) from any non-listed host. Any other exit code
(`60` and `77` are certificate problems, `7` a refusal) means the test proved
nothing: fix that first. From a node, via the probe pod, the call returns `OK`
and exit 0. A node that changes address stops archiving: `CNPGWALArchiveFailing`
is how that shows up, and this is what to look at first.

**Undo:**

```bash
sudo sh -c 'for p in 7070 3910; do iptables -D DOCKER-USER -p tcp -m conntrack --ctorigdstport $p --ctdir ORIGINAL -j S3-ALLOW; done; iptables -F S3-ALLOW; iptables -X S3-ALLOW'
```

and delete the Init/Shutdown entry.

---

## 4. Garage

### 4.1 Config

Garage's S3 API does not speak TLS (its documentation says to put a reverse
proxy in front), so the app is two containers: Garage on an internal Docker
network, and Caddy publishing `https://192.168.1.205:3910` with the same
certificate.

On the NAS, secrets generated straight into the file, never printed. SQLite is
chosen over LMDB because the Garage documentation warns LMDB is prone to
corruption after an unclean shutdown, and this NAS has unexplained reboots;
Test E checks it. `s3_region` is `us-east-1` because Garage rejects requests
signed for any other region than its own, and that is what the AWS SDKs sign for
when none is set; the staged `ObjectStore` sets none.

```bash
sudo sh -c '
  umask 077
  M=/mnt/storage/tenants/platform/s3/bakeoff-garage-meta
  mkdir -p $M/meta
  cat > $M/garage.toml <<EOF
metadata_dir = "/meta/meta"
data_dir = "/data"
db_engine = "sqlite"
replication_factor = 1
metadata_fsync = true
data_fsync = true
metadata_auto_snapshot_interval = "1h"
rpc_bind_addr = "0.0.0.0:3901"
rpc_public_addr = "127.0.0.1:3901"
rpc_secret = "$(openssl rand -hex 32)"

[s3_api]
s3_region = "us-east-1"
api_bind_addr = "0.0.0.0:3900"

[admin]
api_bind_addr = "0.0.0.0:3903"
admin_token = "$(openssl rand -base64 32)"
metrics_token = "$(openssl rand -base64 32)"
EOF
  cat > $M/Caddyfile <<EOF
{
	auto_https off
}
:3910 {
	tls /tls/public.crt /tls/private.key
	reverse_proxy garage:3900
}
EOF
  chmod 600 $M/garage.toml; chmod 644 $M/Caddyfile'
```

**Verify:** `metadata_auto_snapshot_interval`, `metadata_fsync` and `data_fsync`
are in the v2.6.0 configuration reference (garagehq.deuxfleurs.fr, reference
manual, configuration); if the container rejects a key at start, remove it and
record that in the results.

**Check:** `sudo grep -c '^rpc_secret' /mnt/storage/tenants/platform/s3/bakeoff-garage-meta/garage.toml` prints `1` and
`sudo stat -c %a /mnt/storage/tenants/platform/s3/bakeoff-garage-meta/garage.toml` prints `600`.
**Undo:** `sudo rm -r /mnt/storage/tenants/platform/s3/bakeoff-garage-meta/garage.toml /mnt/storage/tenants/platform/s3/bakeoff-garage-meta/Caddyfile /mnt/storage/tenants/platform/s3/bakeoff-garage-meta/meta`
(spelled out on purpose: the `M` variable above exists only inside that `sh -c`).

### 4.2 Install the app

The firewall (3.5) is already in place. **Apps** > **Discover Apps** > **Custom App** > **Install via YAML**, name
`garage-bakeoff`:

```yaml
services:
  garage:
    image: dxflrs/garage:v2.6.0
    restart: unless-stopped
    volumes:
      - /mnt/storage/tenants/platform/s3/bakeoff-garage-meta/garage.toml:/etc/garage.toml:ro
      - /mnt/storage/tenants/platform/s3/bakeoff-garage-meta:/meta
      - /mnt/storage/tenants/platform/s3/bakeoff-garage:/data
  tls:
    image: caddy:2
    restart: unless-stopped
    depends_on:
      - garage
    ports:
      - "192.168.1.205:3910:3910"
    volumes:
      - /mnt/storage/tenants/platform/s3/bakeoff-garage-meta/Caddyfile:/etc/caddy/Caddyfile:ro
      - /mnt/storage/tenants/platform/s3/bakeoff-tls:/tls:ro
```

Pin both images to the digest you see after the first pull
(`sudo docker image inspect <image> --format '{{index .RepoDigests 0}}'`) and
replace `caddy:2` with the exact version tag; record the digests in the results.
Garage's RPC and admin ports are not published.

**Check:**

```bash
midclt call app.query '[["name","=","garage-bakeoff"]]' | python3 -c 'import sys,json; print(json.load(sys.stdin)[0]["state"])'
for c in garage-bakeoff-garage garage-bakeoff-tls; do sudo docker inspect -f '{{range .Mounts}}{{.Source}} -> {{.Destination}}{{println}}{{end}}' $(sudo docker ps -q --filter name=$c); done
curl -s -o /dev/null -w '%{http_code}\n' --cacert /mnt/storage/tenants/platform/s3/bakeoff-tls/ca.crt https://192.168.1.205:3910/
```

Expected: `RUNNING`, five mounts (three for Garage, two for Caddy) sourced from
the datasets, and an HTTP answer from Garage through Caddy (`403` or `400`; a TLS
error or a refused connection is a failure). The image has no shell, so there is no container healthcheck; the
admin API's `/health` (port 3903) is checked from the Garage side in 4.3.

**Verify:** two of the five mounts, `garage.toml` and `Caddyfile`, are single
files inside a dataset, not datasets. Section 1 says TrueNAS can drop a mount
whose path is not a dataset. If either line is missing, stop and delete the app:
mount only the dataset directories and point each server at its file there
(`/garage -c /meta/garage.toml server`, `caddy run --config <path>`).

**Undo:** **Apps** > `garage-bakeoff` > **Delete**.

### 4.3 Layout, key, bucket, quota

The image has no shell, but the binary is `/garage`:

```bash
G="sudo docker exec $(sudo docker ps -q --filter name=garage-bakeoff-garage) /garage"
$G status                                     # note the node id (a prefix is enough below)
$G layout assign -z dc1 -c 20G <node-id>
$G layout show
$G layout apply --version 1
$G bucket create cnpg-litellm
```

The grant comes after the key exists, below.

**`key create` prints the secret**, so it is run on its own, with the output
going to a root-only file and never to the terminal:

```bash
sudo sh -c 'umask 077
  C=$(docker ps -q --filter name=garage-bakeoff-garage)
  docker exec $C /garage key create platform-cnpg-litellm > /root/garage-key.txt
  cut -s -d: -f1 /root/garage-key.txt'  # -s skips lines without a colon, so this prints only the field labels: confirm "Key ID" and "Secret key" are there
sudo sh -c 'umask 077
  awk "/Key ID/{printf \"%s\", \$NF}" /root/garage-key.txt > /root/ak.garage
  awk "/Secret key/{printf \"%s\", \$NF}" /root/garage-key.txt > /root/sk.garage
  wc -c /root/ak.garage /root/sk.garage'
```

Hand both files to the admin user so `scp` can read them, copy them to the
workstation's `/dev/shm/s3k/`, then shred every copy on the NAS. Do not run
this inside an agent session:

```bash
# NAS
sudo install -m 600 -o truenas_admin /root/ak.garage /root/sk.garage ~/
sudo shred -u /root/garage-key.txt /root/ak.garage /root/sk.garage
# workstation
scp -i ~/.ssh/id_ed25519_pve truenas_admin@192.168.1.205:ak.garage truenas_admin@192.168.1.205:sk.garage /dev/shm/s3k/
wc -c /dev/shm/s3k/ak.garage /dev/shm/s3k/sk.garage   # both non-empty before the NAS copies are shredded
# NAS
shred -u ~/ak.garage ~/sk.garage
```

 Then grant the bucket and read the result:

```bash
$G bucket allow --read --write --key platform-cnpg-litellm cnpg-litellm
$G bucket info cnpg-litellm
$G key info platform-cnpg-litellm
```

Without `--owner`, the key cannot delete the bucket or change its settings. The
bucket quota is set only in Test C5.

Garage has no bucket policies. Access is per key and per bucket, which is the
same effect: `key info` must list `cnpg-litellm` and no other bucket.

**Check:** repeat the probe from 3.3 against `https://192.168.1.205:3910` with
the Garage key (`kubectl ... create secret s3-probe-garage ...`). Create a second bucket with `$G bucket create cnpg-other` (no grant to the
tenant key) and confirm `AccessDenied` for the tenant key on it, with the same
eight probe commands as 3.3. **Pass:** same bar as Versity.

```bash
$G bucket list
sudo sh -c 'T=$(sed -n "s/^metrics_token = \"\(.*\)\"/\1/p" /mnt/storage/tenants/platform/s3/bakeoff-garage-meta/garage.toml)
  printf "Authorization: Bearer %s\n" "$T" > /dev/shm/h && chmod 600 /dev/shm/h
  docker run --rm --user 0 --network container:$(docker ps -q --filter name=garage-bakeoff-garage) -v /dev/shm/h:/h:ro curlimages/curl -s -H @/h http://127.0.0.1:3903/metrics | grep -E "^(cluster_healthy|cluster_available|block_resync_errored_blocks)"
  shred -u /dev/shm/h'
```

The token goes through a header file, not a command line. `--user 0` is needed
because the image runs as an unprivileged user and the file is root-only. **Verify:**
`curlimages/curl` is a convenience image for a one-shot call (pin the tag you
pull); any HTTP client that can join the Garage container's network does. The
Garage image has no shell. Expected `cluster_healthy 1`, `cluster_available 1`,
`block_resync_errored_blocks 0`.

**Undo:** `$G bucket delete --yes cnpg-litellm` (after emptying it),
`$G key delete --yes platform-cnpg-litellm`, `$G bucket delete --yes cnpg-other`;
or delete the app and clear the two Garage datasets. Also
`kubectl -n ai-sre delete pod/s3-probe secret/s3-probe secret/s3-probe-garage`.

### 4.4 Firewall

3.5 already covers port 3910. **Check** from the devbox as in 3.5, against
`:3910`: `curl -sk --max-time 5 https://192.168.1.205:3910/; echo exit=$?`
expects `exit=28`, and the probe pod gets an HTTP answer. **Undo:** 3.5.

---

## 5. Point the LiteLLM cluster at a server

**Part C starts here and needs its own go-ahead.** Do not continue from section 4
or from the part B tests without it.

Both servers use the bucket name `cnpg-litellm`, so switching server is two
changes and no rename: the Vault entry and the endpoint. Run the bake-off with
one server at a time; the cluster archives to one server.

### 5.1 Vault

From the workstation, from files, never typed:

```bash
vault kv put -mount=kv cnpg-litellm-s3 ACCESS_KEY_ID=@/dev/shm/s3k/ak.versity ACCESS_SECRET_KEY=@/dev/shm/s3k/sk.versity
```

(`.garage` files for the second run.) **Check:** `vault kv get -mount=kv
-field=ACCESS_KEY_ID cnpg-litellm-s3 | tr -d '\n' | wc -c` prints `20` and the same for `ACCESS_SECRET_KEY` prints `40` (`26` and `64` for Garage; never print them). Then shred only the pair just stored,
`shred -u /dev/shm/s3k/*.versity`: the `.garage` files are still needed for the second run. The
ExternalSecret refreshes hourly; force it with
`kubectl -n ai-sre annotate externalsecret platform-litellm-db-cluster-barman-s3 force-sync=$(date +%s) --overwrite`.
**Undo:** `vault kv metadata delete -mount=kv cnpg-litellm-s3`.

### 5.2 Endpoint and switch

In `jdwlabs/platform`, `tenants/platform/services/litellm-db/values.yaml`
(needs the platform PR merged, and the monitoring gaps in "Order" closed): set `backups.endpointURL` to
`https://192.168.1.205:7070` (Versity) or `:3910` (Garage), and
`backups.enabled: true`. That is a PR to the platform repo like any other; the
bake-off does not change the cluster directly. Order for one run:

1. Merge the change; ArgoCD adds the sidecar (the single LiteLLM instance
   restarts once).
2. `kubectl -n ai-sre get objectstore,scheduledbackup,backup` and wait for the
   first `Backup` to reach `completed`.
3. Run the tests below.
4. Set `enabled: false` (and, for the second run, the other endpoint) in the
   next PR.

Between runs empty the bucket on the server you finished with (or delete the
app's data) so the next archive starts clean. CNPG refuses to archive into a
non-empty path for the same server name; do not bypass that check.

**Check:** after the sync, `kubectl -n ai-sre get cluster platform-litellm-db-cluster -o
jsonpath='{.spec.plugins[*].name}'` shows `barman-cloud.cloudnative-pg.io`, the
instance pod has a `plugin-barman` container, and `get backup` shows the first
backup reaching `completed`.

**Undo:** `backups.enabled: false`. Disabling stops archiving and drops the
sidecar; it removes nothing from the NAS.

---

## 6. Bake-off procedure

Run Tests A to E against each server in turn, LiteLLM first, with the
`s3-probe` pod for the S3-level checks. Record every result in the table in
section 7 with the date, the versions and the digests in use. A server that
fails a **gate** (A, E) is out. B, C and D are scored.

C1 to C5 and B2 need only the server installed and the probe pod, and run in part
B. Every other test needs 5.2 enabled for that server, and E needs part D's own
go-ahead. Load used for the tests with 5.2 enabled: a marker table in the LiteLLM database, so restores can be
checked against known rows.

```bash
SQL="kubectl --context admin@core -n ai-sre exec platform-litellm-db-cluster-1 -c postgres -- psql -U postgres -d app -Atc"
$SQL "CREATE TABLE IF NOT EXISTS bakeoff_marker(id serial primary key, at timestamptz default now(), note text)"
```

(`bakeoff_marker` is dropped in section 8's cleanup.)

### Test A: barman-cloud compatibility (gate)

Verified by WAL archive, base backup and a restore into a throwaway cluster.

| # | Step | Pass |
|---|---|---|
| A1 | The first `Backup` (immediate with the ScheduledBackup) | `kubectl -n ai-sre get backup` shows `completed`; the sidecar log has no checksum, signature or `SignatureDoesNotMatch` errors |
| A2 | WAL archive: run `SELECT pg_switch_wal()` ten times, 10 s apart, plus normal traffic for 30 minutes | `cnpg_pg_stat_archiver_failed_count` unchanged; `seconds_since_last_archival` stays under 330 (archive_timeout is 5 minutes); `cnpg_collector_pg_wal_archive_status{value="ready"}` returns to 0; `CNPGWALArchiveFailing` and `CNPGWALArchiveBacklog` silent |
| A3 | The object store shows the data: `aws s3 ls --recursive s3://cnpg-litellm/` from the probe | `base/` and `wals/` prefixes under `platform-litellm-db-cluster/` with the expected object counts (one base backup, one WAL object per switch) |
| A4 | Base backup visible to the cluster | `kubectl -n ai-sre get cluster platform-litellm-db-cluster -o jsonpath='{.status.firstRecoverabilityPoint}'` is set; `CNPGNoBaseBackup` has resolved |
| A5 | Restore, full: `kubectl -n ai-sre create job --from=cronjob/litellm-db-restore-test litellm-db-restore-test-a5` (`CNPGRestoreTestSlow` matches on that name; use a new suffix for each rerun) | the job succeeds (throwaway cluster Ready, `app` holds rows) |
| A6 | Restore, point in time: insert `bakeoff_marker` rows at T1 and T2 about 10 minutes apart, `SELECT pg_switch_wal()` after each; recover with `recoveryTarget.targetTime` between them (RESTORE.md, "Point-in-time restore") | the restored cluster has the T1 row and not the T2 row |

**Fail** on any of A1 to A6, after one retry with the two checksum environment
variables confirmed present in the `ObjectStore`
(`kubectl -n ai-sre get objectstore -o yaml | grep -A3 CHECKSUM`). If a server
passes only with a workaround, record the workaround; the platform values then
carry it.

### Test B: restore speed

| Measure | How | Pass |
|---|---|---|
| B1 time to Ready | in A5/A6, the job log line `restore to Ready took Ns`, and the `CNPGRestoreTestSlow` rule | at most 10 minutes for the LiteLLM database |
| B2 raw read throughput | upload then download a 2 GiB random file with `aws s3 cp` from the probe pod (use the pod on a node that is not on the NAS's switch port if you can); record MiB/s each way, then delete the file | record |
| B3 prd projection | Size input: the uncompressed size of prd's databases, `kubectl -n database exec <prd primary> -c postgres -- psql -U postgres -Atc "select pg_size_pretty(sum(pg_database_size(datname))) from pg_database"` (about 5 GB on 2026-11-30; a worst case, since the base backup is gzip-compressed). Projected restore minutes = (size in MiB / B2 download MiB/s) / 60 + 5 for WAL replay | at most 60 minutes passes; record whether it is also within 45, the planning figure inside the 30 to 60 target. Over 60 fails |

The faster server scores higher; both passing is a tie, decided by C to E.

### Test C: per-tenant quota enforcement

The tenant limit is the dataset quota (20G on the bake-off datasets, 2T
for the real platform tenant). Shrink it so the test is quick. ZFS refuses a quota below what the dataset already uses, so if `used`
is over 1 GiB, set the quota to `used` plus 2 GiB instead:

```bash
zfs get -o name,value used storage/tenants/platform/s3/bakeoff-versity
sudo midclt call pool.dataset.update storage/tenants/platform/s3/bakeoff-versity '{"quota":2147483648}'   # 2 GiB; bakeoff-garage for Garage
```

Upload 3 GiB of random 64 MiB objects in a loop from the probe pod, into
`s3://cnpg-litellm/quota-test/`, until the server refuses. Make each object new
random data: Garage stores identical blocks once, so uploading one file many
times never fills the quota.

| # | Check | Pass |
|---|---|---|
| C1 | The refused write fails with a clear error (`QuotaExceeded`/403 or `InsufficientStorage`/507 for Versity; Garage's quota error), not a hang or a 5xx loop | yes |
| C2 | Everything already stored stays readable; `aws s3 ls` lists it and `aws s3 cp` of three objects round-trips byte-identical (`sha256sum`) | yes |
| C3 | No partial objects or orphaned temp files remain after the failed upload (`aws s3api list-multipart-uploads`; `ls` of the dataset) | yes, or cleaned by the server within an hour |
| C4 | Raise the quota back; the next write succeeds with no restart | yes |
| C5 | Garage only, run on its own after C1 to C4 with the dataset quota back at 20G: `$G bucket set-quotas cnpg-litellm --max-size 1G` (check the syntax with `--help`), then upload 2 GiB of 64 MiB objects; the bucket quota, not the dataset, must stop the writes within 10% of 1 GiB | yes (record the overshoot) |
| C6 | With the quota full, the cluster raises the alert: `CNPGWALArchiveFailing` within 20 minutes, with LiteLLM writing, and no WAL is lost once the quota is raised (the backlog drains to 0) | yes |

Garage and Versity pass or fail on their own behaviour here. Restore the 20G
quota and delete `quota-test/` afterwards.

### Test D: ZFS snapshot and bucket restore

Take a snapshot after a clean A-phase (a completed base backup and some WAL):

```bash
sudo midclt call pool.snapshot.create '{"dataset":"storage/tenants/platform/s3/bakeoff-versity","name":"bakeoff-d1"}'      # Versity run
```

Garage run: the app is stopped while BOTH datasets are snapshotted, and
started again after:

```bash
sudo midclt call -j app.stop garage-bakeoff
sudo midclt call pool.snapshot.create '{"dataset":"storage/tenants/platform/s3/bakeoff-garage","name":"bakeoff-d1"}'
sudo midclt call pool.snapshot.create '{"dataset":"storage/tenants/platform/s3/bakeoff-garage-meta","name":"bakeoff-d1"}'
sudo midclt call -j app.start garage-bakeoff
```

**Stop unless the snapshot is there** (one row for Versity, two for Garage); the
next step deletes the live copy of these backups:

```bash
zfs list -t snapshot -o name,used,creation -r storage/tenants/platform/s3 | grep bakeoff-d1
```

Then simulate the loss: delete everything under the bucket's server prefix with
`aws s3 rm --recursive s3://cnpg-litellm/platform-litellm-db-cluster/` from the
probe. `CNPGWALArchiveFailing` is not expected (new segments upload fine); the
check is that the restore test now fails, proving the loss.

**Versity (the file copy):**

```bash
C=$(sudo docker ps -q --filter name=versitygw)      # capture before stopping: a stopped container is not listed by `ps`
sudo docker stop $C
S=/mnt/storage/tenants/platform/s3/bakeoff-versity
sudo rsync -aX --delete $S/.zfs/snapshot/bakeoff-d1/cnpg-litellm/ $S/cnpg-litellm/
sudo docker start $C
```

`-X` keeps the extended attributes in which the gateway keeps each object's
metadata and checksums; if the objects list but `head-object` errors, the
xattrs were lost (the wiki does not say whether the gateway can serve a file it
has no metadata for, so this is checked here, not assumed).

**Garage (a whole-instance rollback):** objects are blocks plus a database, so
one bucket cannot be copied back. Both datasets were snapshotted together with
the app stopped, which is what makes the metadata database consistent. Stop the
app, roll **both** datasets back, then start it. `-r` also destroys every newer
snapshot of these two datasets, including the scheduled `tenants-*` ones; no
other dataset is touched. List them first, and roll back only if losing
everything created after `bakeoff-d1` is acceptable:

```bash
zfs list -t snapshot -o name,creation -s creation storage/tenants/platform/s3/bakeoff-garage storage/tenants/platform/s3/bakeoff-garage-meta
sudo midclt call -j app.stop garage-bakeoff
sudo zfs rollback -r storage/tenants/platform/s3/bakeoff-garage@bakeoff-d1
sudo zfs rollback -r storage/tenants/platform/s3/bakeoff-garage-meta@bakeoff-d1
sudo midclt call -j app.start garage-bakeoff
```

(A ZFS snapshot of the metadata database taken while Garage runs can be
corrupt, per Garage's documentation, hence the stopped-app snapshot above. The
alternative is Garage's own copy in `meta/snapshots` inside the metadata
dataset, made by `metadata_auto_snapshot_interval`, restored with its documented
procedure followed by `garage repair -a --yes tables`.)

| # | Check | Pass |
|---|---|---|
| D1 | After the restore, `aws s3 ls --recursive` shows the same objects as before the loss | same count and sizes |
| D2 | The restore test passes again (a full A5 run) | yes |
| D3 | Time from stop to first successful `s3 cp` | at most 15 minutes at this size; record |
| D4 | The restored archive is older than the database, so there is a WAL gap. Take a new base backup (`kubectl -n ai-sre create -f` a `Backup` with `method: plugin`, or `kubectl cnpg backup`) and rerun A5 | the new base backup completes and A5 passes; until then point-in-time restore across the gap is not possible, which is the cost of any restore from an older snapshot |
| D5 | Granularity: only `cnpg-litellm` was touched; another bucket (create `cnpg-other` with a file first) is unchanged | Versity yes. Garage no, by design: record it, it scores against Garage but is not a gate |

### Test E: NAS shutdown and power loss (gate)

The NAS has a history of unexplained reboots, so two outages: a clean shutdown
and an unclean power-off. Both take down **the whole NAS**, not just the
bake-off apps.

> **This test cuts the disk out from under the FWB world.** Never run it with the
> game servers up. FWB has lost world data before, after an unclean power loss
> and after its volume moved between nodes straight after a clean stop. Do the
> steps in "Stop the game servers first" before **each** of the two outages.

**Blast radius, and the owner's sign-off before starting.** For at least 25
minutes, twice, these are unavailable: the MinIO Terraform state backend
(`terraform plan` and `apply` fail), the Minecraft servers FWB, FWB seed, crew
lab and proving grounds, the FWB map and FWB's own backups, Loki (so no cluster
logs during the outage), and every other NFS and iSCSI volume under
`storage/k8s` (every PVC served by democratic-csi or truenas-csi hangs or goes
read-only until the NAS returns), `storage/proxmox`, `storage/backup`, and the
`platform-backup` NFS share if #232 is applied. Check which workloads use them:
`kubectl --context admin@core get pv -o custom-columns=N:.metadata.name,C:.spec.claimRef.name,SC:.spec.storageClassName | grep -i -E 'truenas|nfs|iscsi'`.
The pass criteria below assume the LiteLLM database's own volumes are not on
the NAS (on 2026-12-04 `platform-litellm-db-cluster-1` is on `longhorn`).
Confirm it first:
`kubectl --context admin@core -n ai-sre get pvc -o custom-columns=N:.metadata.name,SC:.spec.storageClassName | grep litellm-db`.
If it shows a `truenas-*` class, the database stalls with the NAS and E2, E3
and E5 cannot pass: stop and record that instead of running the test.
Record, on the ticket: the maintenance window, the workloads that will see the
outage, that the game servers are stopped, and the owner's go-ahead for this test
by name. Do not start without it. Someone has to be next to the NAS to power it
back on. The unclean outage (E7) is power-off without syncing, and loses writes
in flight on every dataset, not only the bake-off ones.

**Stop the game servers first.** Not run as a sequence yet; the commands come from
`jdwillmsen/jdw-deployments` (`charts/*/README.md`,
`docs/minecraft-fwb-restore-runbook.md`, `docs/world-guard.md`), which is
authoritative for them.

1. Tell players, and wait until nobody is online.
2. Take a fresh FWB backup and check it is complete. The archives are on the NAS
   too and the off-site copy is off by default, so copy the archive **off the
   NAS** and compare its checksum. Without that copy, stop here. Proving grounds,
   FWB seed and the crew lab have no backups at all: copy those worlds too, or
   accept on the ticket that they may be lost.
3. In a second terminal, follow the FWB log:
   `kubectl --context admin@core -n jdwillmsen-prd logs -f jdwillmsen-minecraft-fwb-prd-minecraft-bedrock-0 -c jdwillmsen-minecraft-fwb-prd-minecraft-bedrock`.
4. Scale the four servers to 0:

   ```bash
   for s in minecraft-fwb fwb-seed crew-lab proving-grounds; do
     kubectl --context admin@core -n jdwillmsen-prd scale statefulset jdwillmsen-$s-prd-minecraft-bedrock --replicas=0
   done
   ```

   The FWB log must end with `Quit correctly`. If it does not, stop: the world was
   not closed cleanly, so do not cut power.
5. Scale the FWB map to 0 as well (`deployment/jdwillmsen-minecraft-fwb-prd-map`),
   then stop anything else the PV listing above shows on the NAS that can be
   stopped.
6. Wait until the volumes are detached. No `*-minecraft-bedrock-0` pod may be left,
   and `kubectl --context admin@core get volumeattachment` must show none of the
   volumes behind their claims. Check again that ArgoCD has not scaled anything
   back up.

**Start them again** only when the pool is healthy, `keystatus` is `available` on
the encrypted datasets, and E4 has passed. Start FWB first, on its own. Its
`world-guard` init container must log `"event": "clean"`, and the server log must
show no `Corruption` or `Trying repair` line. If the guard holds the pod or
reports damage, leave it held and follow `docs/world-guard.md`; do not delete the
pod. Bring the others up once FWB is confirmed good.

Keep LiteLLM writing throughout both outages (a loop inserting a `bakeoff_marker`
row every 10 seconds).

```bash
while true; do $SQL "INSERT INTO bakeoff_marker(note) VALUES ('reboot-test')"; sleep 10; done
```

| # | Step | Pass |
|---|---|---|
| E1 | Note `date -u`, the marker count, and `cnpg_collector_pg_wal_archive_status{value="ready"}` | baseline |
| E2 | Clean outage: **System** > **Shutdown**, power the NAS back on after 25 minutes | the database keeps running and accepting writes while the NAS is away |
| E3 | During the outage | `CNPGWALArchiveFailing` fires once the failures have lasted 15 minutes (so the outage has to last at least 20 minutes, which is why E2 is a shutdown and not a reboot); `ready` climbs; nothing else in the cluster degrades |
| E4 | After the NAS is back, without touching anything | the app returns to `RUNNING` by itself; the pool and the encrypted datasets are unlocked (`keystatus available`); the firewall is back: `sudo iptables -S DOCKER-USER | grep S3-ALLOW` prints both jump rules and the devbox block test of 3.5 still gives `exit=28`; the archiver drains `ready` to 0 within 10 minutes of the app being up |
| E5 | No WAL lost: recover a throwaway cluster to a `targetTime` in the middle of the outage window | it reaches Ready and holds the marker rows from before and during the outage up to that time; no `could not find WAL` in the recovery log |
| E6 | The data is intact: `aws s3 ls --recursive` listing before and after is a superset with no errors; every object readable with `head-object`; Garage: `garage status` healthy and `block_resync_errored_blocks 0`; Versity: no xattr or iam error in its log | yes |
| E7 | With the game servers still stopped, or stopped again as above, repeat E2 to E6 with an unclean stop: `echo o | sudo tee /proc/sysrq-trigger` (immediate power-off with no sync, like losing power), then power on after another 25 minutes. It does not drop the pool, but in-flight writes are lost | same, with the allowance that objects being written at the instant of the stop may be absent, never corrupt, and the archiver re-sends them (a WAL segment is only deleted from `pg_wal` after a successful archive) |

**Fail** if any WAL segment is lost (E5 or E7), if the app needs a manual start,
if Garage's database needs `garage repair` after the unclean stop, or if the
alerts do not fire in E3. Record the time from NAS power-on to the first
successful archive.

---

## 7. Results and the decision

Fill in one column per server. Copy this table into the ticket.

| | Versity v1.11.0 | Garage v2.6.0 |
|---|---|---|
| A barman-cloud compatibility (gate): A1 to A6 | | |
| Workaround needed (checksum env, other) | | |
| B1 restore time to Ready (LiteLLM) | | |
| B2 read / write MiB/s | | |
| B3 projected prd restore minutes | | |
| C quota: C1 to C6, overshoot | | |
| D bucket restore from ZFS: D1 to D5, minutes | | |
| E reboot (gate): clean, unclean, alerts, WAL loss | | |
| Operational notes (log noise, memory, surprises) | | |

**Decision rule.** A server that fails a gate (A, E) is out. If both pass,
Versity wins unless it fails a scored test that Garage passes (B3, C1 to C4,
D1 to D4). D5 (restoring one bucket without touching others) can only
favour Versity and is never a reason to choose Garage. The owner's stated
reason for Versity (quota, snapshots and encryption through ZFS, restore as a
file copy) is tested by C and D, so a Versity pass there confirms it. If only
Garage passes the gates, Garage is kept and the ZFS-level restore stays a
whole-instance operation. If neither passes, do not enable archiving anywhere;
file the failing criterion and keep the logical dumps.

---

## 8. After the bake-off

Not part of this runbook's changes; each is its own PR and run.

1. Remove the loser: **Apps** > delete the app, `zfs destroy` its datasets
   (empty them first), and drop its entry from the firewall script.
2. Drop `bakeoff_marker`, the `s3-probe` pod and its secrets, and the
   `cnpg-litellm-s3` Vault entry if the winner will use a fresh key.
3. Move the winner from the `bakeoff-*` datasets to the permanent layout under
   `storage/tenants/platform/s3` with a dedicated certificate (the shared MinIO
   one expires 2029-07-23), a pinned image digest, and per-cluster users and
   buckets (`cnpg-non`, `cnpg-prd`: a leaked LiteLLM key must not reach prd).
4. Add the snapshot task for the winner's dataset (`scenarios/truenas-tenant-backup-datasets.md`, section 3).
5. Set the winner's endpoint in the three `values.yaml` files and enable
   `backups.enabled` in the order LiteLLM, non-prod, prd, a week apart
   (platform `docs/OPERATIONS.md`, section 3.3).
6. File follow-ups for what the bake-off showed: the S3 server's own metrics
   (Versity pushes StatsD only; Garage exposes Prometheus on its admin port),
   and an alert on the NAS S3 endpoint being unreachable.

## Rollback of everything

In order: set `backups.enabled: false` in the platform repo and let ArgoCD
sync; remove the Init/Shutdown firewall entry and run the 3.5 undo; delete both
apps; delete the `s3-probe` pod and its secrets; delete the Vault entry; destroy the
five `bakeoff-*` datasets (1 Undo). The tenant datasets from part A are not
touched; they have their own rollback, for as long as they are empty
(`truenas-tenant-backup-datasets.md`, 2.6).

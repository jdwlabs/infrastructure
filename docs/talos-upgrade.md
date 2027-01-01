# Runbook: Talos node upgrade

Status: PLANNED — every `talosctl upgrade` and `talops upgrade` in this
runbook is executed by a human. The agent contract forbids autonomous cluster
mutation; agents may run the read-only inspection commands here
(`talosctl get`, `talosctl version`, `talosctl etcd status`, `kubectl get`,
`talops upgrade --plan`) but never the upgrade itself.

Scope: upgrading the **Talos OS** on existing nodes in place. Upgrading
Kubernetes is a separate operation (`talosctl upgrade-k8s`) and is out of
scope — see [Out of scope](#out-of-scope). For system design see
[ARCHITECTURE.md](ARCHITECTURE.md); for the VXLAN offload rollout that this
runbook depends on see [OPERATIONS.md](OPERATIONS.md).

## Why

Talos upgrades replace the node's system partition and reboot it. On this
cluster that means: a control plane leaves the etcd mesh for the duration of
the reboot, a worker's Longhorn replicas go stale until it returns, and every
in-place machine-config workaround has to re-land on the freshly booted
system. Three of those workarounds have already caused outages here, so the
sequencing and the gates below are not ceremony — each one maps to a specific
recorded failure.

The cluster is small enough that a rolling upgrade is entirely serial: one
node at a time, full health between nodes, abort on the first failure.

## Fleet

Derived from [scenarios/cp-static-ips.md](../scenarios/cp-static-ips.md)
(mapping verified 2026-07-23) and
[scenarios/cp-memory-resize.md](../scenarios/cp-memory-resize.md) (layout
verified 2026-07-03, with the resize applied since). **Re-derive this table
live before every upgrade** — `kubectl get nodes -o wide`,
`talosctl -n <ip> version` — and stop if anything disagrees.

| VM (vmid) | Proxmox host | K8s node | IP | Role |
|-----------|--------------|----------|----|------|
| cp-01 (200)     | pve2 | talos-oam-s4g | 192.168.1.241 | control plane |
| cp-02 (201)     | pve3 | talos-6iz-oey | 192.168.1.98  | control plane |
| cp-03 (202)     | pve4 | talos-fow-vbk | 192.168.1.125 | control plane |
| worker-01 (300) | pve1 | talos-4h8-zy6 | 192.168.1.87  | worker |
| worker-02 (301) | pve2 | talos-k3y-y3e | 192.168.1.165 | worker |
| worker-03 (302) | pve3 | talos-2qd-v0u | 192.168.1.78  | worker |
| worker-04 (303) | pve4 | talos-g1i-e3h | 192.168.1.130 | worker |
| worker-05 (304) | pve5 | talos-lx0-6a4 | 192.168.1.163 | worker |

Cluster endpoint is HAProxy at `cluster.jdwlabs.com` (.199); the LAN gateway
and DNS are `192.168.1.254` — **not** `.1`.

## Where the target version comes from

These pins move together and must agree before any node is touched:

- `talos_version` and `installer_image` in `terraform/terraform.tfvars`
  (untracked; the tracked example is `terraform/terraform.tfvars.example`).
- `TALOS_VERSION` in `.github/workflows/bootstrap.yml`, which is the
  talosctl version CI installs.
- `TALOS_VERSION` and `INSTALLER_TAG` in `.github/workflows/extension-image.yml`,
  plus the image digests that must match it (each `STOCK_EXTENSION_IMAGES` entry
  and the `FROM` line of `extensions/iscsi-tools/Dockerfile`; the workflow
  fails the build when they disagree with the Image Factory list and prints the
  expected value).

Renovate moves every version pin above (tfvars, the example, `TALOS_VERSION` in both workflows, and `INSTALLER_TAG`, which keeps
its `-iscsi.<n>` suffix) in a single PR so the target moves atomically. It
cannot re-derive the values that travel with the version;
[add them by hand](#values-renovate-cannot-update).
`renovate.json` states the intent explicitly:

> All Talos pins (tfvars, tfvars.example, CI talosctl
> install, extension workflow) are grouped into one PR so the cluster target
> version moves atomically. Talos upgrades are applied by a human runbook — the
> PR is a prompt, not an auto-rollout.

**A merged Renovate PR does not upgrade anything.** It only moves the pins.
As of this writing `terraform/terraform.tfvars.example` pins `v1.15.0`
while the live nodes run `v1.13.4` — that gap is normal and expected between
the pin bump and the human rollout. Read the *live*
value from the hydrated `terraform/terraform.tfvars`, not the example.

The live nodes run an Image Factory installer, a reference carrying a schematic
ID, which the tracked example also uses:
`factory.talos.dev/nocloud-installer/b553b4a25d76e938fd7a9aaa7f887c06ea4ef75275e64f4630e6f8f739cf07df:v1.15.0`.
Across a patch upgrade **only the tag moves** — the schematic ID stays the
same, as recorded in the v1.12.13 → v1.13.4 bump (commit `576baff`):

> Cluster nodes upgrade v1.12.3 -> v1.13.4 (1.12 community support ended at
> 1.13.0). Image Factory schematic ID is unchanged; only tags move.

If a proposed upgrade also changes the schematic ID (new system extension,
new kernel args), that is a different, larger change — treat it as a
schematic migration, not a version bump, and diff the schematic first.

### Values Renovate cannot update

Edit these on the Renovate branch before merging, with `V` set to the new
version (for example `v1.15.0`). CI fails while the first two are stale, but
not when the third is missed:

1. The talosctl sha256 in the install step of `.github/workflows/bootstrap.yml`:

   ```bash
   curl -fsSL "https://github.com/siderolabs/talos/releases/download/$V/sha256sum.txt" |
     grep 'talosctl-linux-amd64$'
   ```

2. The four extension images. This prints the reference and digest each must carry:

   ```bash
   curl -fsSL "https://factory.talos.dev/version/$V/extensions/official" |
     jq -r '.[] | select(.name | IN("siderolabs/iscsi-tools", "siderolabs/qemu-guest-agent", "siderolabs/util-linux-tools", "siderolabs/zfs")) | "\(.ref) \(.digest)"'
   ```

   `iscsi-tools` goes into the `FROM` line of
   `extensions/iscsi-tools/Dockerfile`, the other three (tag and digest) into
   `STOCK_EXTENSION_IMAGES` in `.github/workflows/extension-image.yml`.
3. If the `iscsi-tools` digest changed, also bump the extension version: in
   `EXTENSION_TAG`, in the workflow step that greps for it, and in
   `extensions/iscsi-tools/manifest.yaml`. The publish job never
   overwrites a tag, so without the bump the new installer is assembled from the
   previously published extension.

### Config schema follows `talos_version`

talops renders role patches for the schema of the version in `talos_version`,
the same contract `talosctl gen config --talos-version` uses. Below 1.14 the
config is v1alpha1 only (`machine.install`, `machine.kubelet`,
`cluster.apiServer`, ...). From 1.14 the same settings are emitted as
multi-document kinds (`UnattendedInstallConfig`, `KubeletConfig`,
`KubeAPIServerConfig`, `KubeAuthenticationConfig`, `KubeNodeConfig`, ...),
which a node below 1.14 cannot decode.

DNS in the per-node patches follows the same rule: `nameservers` becomes a
`ResolverConfig` document. Your checkout's `clusters/core/patches/` must do this
before you regenerate control-plane configs at 1.14 or later, or they fail
validation.

So the order matters: upgrade every node to 1.14 first, and only then regenerate
and apply configs with `talos_version` at 1.14 — applying a 1.14-schema config
to a 1.13 node is rejected. talops also refuses to generate when
`talos_version` is newer than the `talosctl` on `PATH`, since that talosctl
would silently emit the older schema. The worker `kubelet.extraMounts` entry for
`/var/local` has no 1.14 counterpart and is not carried over.

From 1.15 etcd follows the same rule: `cluster.etcd` becomes `EtcdMemberConfig`.
A worker config generated at 1.15 also turns on
`machine.features.trustdCheckExtKeyUsage`, and such a worker cannot refresh its
Talos API certificate from an older trustd, so every control plane must run 1.15
before any worker is given a 1.15 config.

## Path from 1.13 to 1.15

Upstream tests upgrades only between adjacent minor releases and recommends the
latest patch of each one in between, so the live `v1.13.4` nodes do not go
straight to the pinned 1.15 target. Each step keeps the schematic the nodes run
today and moves only the tag. Finish every node and the post-checks before
starting the next step:

1. `v1.13.14`
2. `v1.14.9`
3. `v1.15.0`

Name the installer on every node at every step, with that step's tag:

```bash
talosctl -n <ip> upgrade --image factory.talos.dev/nocloud-installer/b553b4a25d76e938fd7a9aaa7f887c06ea4ef75275e64f4630e6f8f739cf07df:<step-version>
```

The tracked example's `installer_image` names 1.15, so check what the live
tfvars holds before letting anything take the image from it, and do not let
talosctl pick one: its default is not guaranteed to carry the extensions.

**Do not use the forked `ghcr.io/jdwlabs/talos-installer` for the first two
steps.** Its tags below `v1.15.0-iscsi.1`, including `v1.14.9-iscsi.1`, carry
only `iscsi-tools` and `qemu-guest-agent`. The nodes also run
`util-linux-tools`, which Longhorn needs, and `zfs`, which both role patches
load, and an upgrade to those tags would remove them. `v1.15.0-iscsi.1` carries
all four, but no node has booted it yet, so its first use needs a canary worker,
by hand: it has no installer marker, so `talops upgrade` refuses it (see
[Forked installer tags](#forked-installer-tags)).
Whichever installer a step uses, compare the extension list
before and after each node:

```bash
talosctl -n <ip> get extensions
```

## Preconditions — hard gates, all must pass

1. **Version skew is legal.** `talosctl version` client tag must be >= the
   target node version, and the current node version must be within Talos's
   supported upgrade range for the target. Talos 1.12 lost community support
   at 1.13.0 (commit `576baff`), so a multi-minor jump may need an
   intermediate hop — confirm against the upstream release notes for the
   specific pair of versions. Do not assume N→N+2 works.
2. **CP IP stability.** DHCP reservations (or the static-IP patches at
   `clusters/core/patches/node-{200,201,202}.yaml`) are in place and each CP's
   configured address equals the address it currently holds. See
   [DHCP lease flips](#dhcp-lease-flips-on-control-plane-reboot). Verify with
   `talosctl -n <cp-ip> get addresses`. Do not proceed on hope.
3. **etcd healthy 3/3**:
   `talosctl -n 192.168.1.241,192.168.1.98,192.168.1.125 etcd status` — three
   members, single leader, no learners, no alarms.
4. **etcd snapshot taken**:
   `talosctl -n 192.168.1.241 etcd snapshot ./etcd-$(date +%F).db`.
   This is the only true rollback for a control-plane disaster.
5. **Control-plane memory headroom.** CPs must be at 6G and sitting well
   under 70% (`kubectl top nodes`). See
   [Control-plane memory pressure](#control-plane-memory-pressure).
6. **Longhorn healthy with rebuild headroom.**
   `kubectl -n longhorn-system get volumes.longhorn.io` all Healthy, no
   degraded replicas. With 3 replicas across 5 workers there are always
   exactly 2 candidate nodes for an evicted replica, so re-check this gate
   live before **every** worker, not once — the same caveat
   [scenarios/longhorn-dedicated-disk.md](../scenarios/longhorn-dedicated-disk.md)
   records for its own per-node loop.
7. **Cluster quiet**: ArgoCD apps Healthy/Synced; no in-flight infra changes;
   Vault unsealed with the auto-unseal CronJob green (a rescheduled Vault pod
   must re-unseal itself) — carried from
   [scenarios/cp-memory-resize.md](../scenarios/cp-memory-resize.md).
8. **Baseline captured.** Record, per node, what "healthy" looks like now so
   the post-checks have something to compare against. Record it again before
   each version step; compare only with the baseline from the current step:

   ```bash
   kubectl get nodes -o wide
   talosctl -n <ip> version
   talosctl -n <ip> get ethernetstatus flannel.1 -o yaml
   talosctl -n <ip> get extensions
   ```

## Sequence — control planes first, one node at a time

Order: **control planes ascending by VMID (200 → 201 → 202), then workers, the
ones with the fewest [drain blockers](#find-what-a-drain-will-hit) first and the
one running the Minecraft server last**.

[`talops upgrade`](#automating-the-sequence-with-talops-upgrade) orders workers
by VMID instead and does not drain them safely, so use it for control planes
only. Control planes go first so the control plane is running the new version
before any worker kubelet is; a worker that comes back on a newer Talos than its
control plane is the skew direction Talos does not support.

> Note the contrast with the VXLAN `EthernetConfig` rollout in
> [OPERATIONS.md](OPERATIONS.md), which goes **workers first**. That is a
> dynamic network-config apply with no reboot, so blast radius dominates. An
> upgrade reboots the node, so version skew dominates instead.

Never touch two nodes in the same pass. Quorum must stay >= 2/3 throughout.

### Per control plane C (IP X)

1. Re-verify gates 3 (etcd 3/3) and 5 (CP memory).
2. **HUMAN**:

   ```bash
   talosctl -n X upgrade --image <installer-image>:<target-tag>
   ```

   `--wait` defaults to true, so the command tracks progress and blocks until
   the node returns. `--drain` also defaults to true (cordon + evict, 5m
   timeout), so talosctl drains the node for you — no separate
   `kubectl drain` step is needed. Verify these defaults against your local
   client with `talosctl upgrade --help`; they were read from client v1.13.4.
3. Watch, in order:
   - the VM comes back on the **same IP** — if it changed, STOP and go to
     [DHCP lease flips](#dhcp-lease-flips-on-control-plane-reboot);
   - Talos API answers: `talosctl -n X version` reports the new tag;
   - etcd member rejoined: `talosctl -n X etcd status` and
     `talosctl -n <other-cp-ip> etcd members` — 3/3, one leader, same member
     ID as before;
   - `kubectl get nodes` shows the node Ready on the new version;
   - kube-apiserver answering through the cluster endpoint (haproxy .199).
4. Re-check the VXLAN offloads on this node before moving on:

   ```bash
   talosctl -n X get ethernetstatus flannel.1 -o yaml | grep -E 'tx-checksum-ip-generic|tx-generic-segmentation|tx-tcp-segmentation|tx-tcp6-segmentation|rx-gro'
   talosctl -n X get ethernetstatus eth0 -o yaml | grep -E 'tx-checksum-ip-generic|tx-generic-segmentation|tx-tcp-segmentation|tx-tcp6-segmentation|rx-gro'
   ```

   All five features must report `false`/off on **both** links. See
   [VXLAN tx-checksum offload](#vxlan-tx-checksum-offload-on-a-recreated-flannel1).
5. Soak 10–15 minutes. CP memory back under 70%. Then the next control plane.

### Per worker W (node N, IP X)

**This procedure has not been tested.** It was written from Talos, Longhorn and
CloudNativePG source and from read-only checks of the cluster. No drain, replica
change or upgrade has been run with it. Try the first drain on a worker with no
blockers, without upgrading, then `kubectl uncordon` it.

Drain with `kubectl` yourself and upgrade only after the drain exits 0.
`talosctl upgrade` installs the new image **before** its own drain (read in
client v1.13.8), so a blocked drain there leaves the image installed and the node
cordoned.

#### Find what a drain will hit

Run these again before every worker. Pods and replicas move.

```bash
N=<node>

# Volumes whose every healthy replica is on this node. Each one blocks the drain.
kubectl -n longhorn-system get replicas.longhorn.io -o json | jq -r --arg n "$N" '
  [.items[] | select(.spec.healthyAt != "" and .spec.failedAt == "")]
  | group_by(.spec.volumeName)[] | select(all(.[]; .spec.nodeID == $n))
  | .[0].spec.volumeName'

# Databases: size of each cluster, then where every primary and replica runs.
kubectl get clusters.postgresql.cnpg.io -A \
  -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,INSTANCES:.spec.instances'
kubectl get pods -A -l cnpg.io/cluster -L cnpg.io/instanceRole -o wide

# Game servers. Some are pinned to their node and stay down until it returns.
kubectl get pods -A --field-selector spec.nodeName="$N" | grep bedrock
```

#### Memory check

Run it before the drain, again after it, and while volumes rebuild. After the
drain, wait 5 minutes and put `5m` in place of `15m` in the query, so that older
samples do not hide what changed. The workers that would receive the pods are all
the others.

```bash
kubectl top nodes
kubectl get --raw "/api/v1/namespaces/monitoring/services/platform-kube-prometheus-s-prometheus:9090/proxy/api/v1/query?query=rate(node_vmstat_pgmajfault%5B15m%5D)" |
  jq -r '.data.result[] | "\(.metric.instance) \(.value[1])"'
```

Stop if a receiving worker reads **90% memory or more**, or **more than 20 major
page faults per second**. The scheduler places pods by their requests, not by
what is in use, so a node with free requests can still be out of memory. The
percentage is measured against allocatable and includes the operating system, so
it reads high; the 4G workers have been seen at 90–100% in normal running. Page
faults show real pressure: the small workers are mostly under 10, one of them can
briefly pass 20, and one that stalled read over 200. If only the fault rate trips
the check, run it again after 15 minutes before asking the owner. If Prometheus is down because its pod is moving, read
`talosctl -n <ip> read /proc/vmstat | grep pgmajfault` twice, a minute apart,
and divide the difference by 60.

Before the drain, do not go around a stop: free memory first, or ask the owner.
After it, stop before the next step or worker and ask.

#### Steps

1. Re-verify gates 3 (etcd 3/3) and 6 (Longhorn healthy, rebuild headroom
   live), that no node is cordoned, every Vault pod is unsealed and every
   database cluster has all instances ready. If not, fix that first.
2. Run the memory check.
3. Check that the pods fit by request and pod count
   (`kubectl describe node <other-worker>`, under "Allocated resources"). A pod
   that fits nowhere does not block the drain; it stays `Pending` until the node
   is back. Get the owner's agreement to that outage before draining.
4. If N runs the **primary** of a database cluster with several instances,
   cordoning N switches the primary to a replica, with a short write pause. Any
   ready replica on another node may be picked. If one of them is on a worker
   that fails the memory check, stop and ask the owner. If a replica also runs on
   N, the switchover waits until it is ready elsewhere. If all instances are on
   N, first ask the owner to spread them.
5. For each volume the first command listed, add a second replica:

   ```bash
   kubectl -n longhorn-system patch volumes.longhorn.io <volume> \
     --type=merge -p '{"spec":{"numberOfReplicas":2}}'
   kubectl -n longhorn-system get replicas.longhorn.io -l longhornvolume=<volume> \
     -o custom-columns='NODE:.spec.nodeID,HEALTHY:.spec.healthyAt,FAILED:.spec.failedAt'
   ```

   Continue only when both are healthy **on different nodes**. Soft
   anti-affinity is on, so Longhorn may put them together; if it does, set the
   count back to 1, wait for one replica, and ask the owner.
6. **HUMAN**: if N runs the Minecraft server, players are cut off. At the time
   the owner agreed, stop the server, take a backup and wait for it to complete:

   ```bash
   kubectl -n jdwillmsen-prd scale statefulset \
     jdwillmsen-minecraft-fwb-prd-minecraft-bedrock --replicas=0
   kubectl -n jdwillmsen-prd wait --for=delete --timeout=5m \
     pod/jdwillmsen-minecraft-fwb-prd-minecraft-bedrock-0
   B=pre-drain-$(date -u +%m%d-%H%M)
   kubectl -n jdwillmsen-prd create job "$B" \
     --from=cronjob/jdwillmsen-minecraft-fwb-prd-backup
   kubectl -n jdwillmsen-prd wait --for=condition=complete --timeout=20m "job/$B"
   ```

   If the backup does not complete, [give up](#giving-up). Other game servers
   pinned to N stay down until it returns.
7. **HUMAN**:

   ```bash
   kubectl drain N --ignore-daemonsets --delete-emptydir-data --timeout=300s
   ```

   - A single-instance database pod blocks this. After the first attempt, delete
     each one that runs on N and whose cluster has 1 instance, with
     `kubectl delete pod -n <namespace> <pod>`, **without** `--grace-period` (a
     short one can kill Postgres mid-shutdown), then drain again.
   - If a multi-instance primary is still on N while its replicas move or the
     switchover runs, wait until all instances are ready and drain again. Never
     delete it. If an instance stays `Pending`, or is not ready after 30 minutes,
     [give up](#giving-up).
   - 300s can be too short for a healthy drain: some pods have 10 to 30 minutes
     to shut down. If it times out with pods still `Terminating`, wait and run it
     again. For anything else, [give up](#giving-up).

   Do not upgrade until the drain exits 0. Never delete a Longhorn disruption
   budget or instance-manager; a budget showing 0 allowed disruptions before the
   cordon is normal. Then run the memory check, and confirm with
   `kubectl get clusters.postgresql.cnpg.io -A` where each primary is now.
8. **HUMAN**: `talosctl -n X upgrade --image <installer-image>:<target-tag>`.
9. Wait for the node to return: `talosctl -n X version` on the new tag,
   `kubectl get nodes` Ready, extensions unchanged
   (`talosctl -n X get extensions`). If any of these is still wrong after 10
   minutes, [give up](#giving-up).
10. `kubectl uncordon N` if it is still cordoned. Re-check the VXLAN offloads
    exactly as in CP step 4, and run the cross-node TCP verification from
    [OPERATIONS.md](OPERATIONS.md) — **both directions**, since the fault is
    sender-side. Then start a server stopped in step 6 (`--replicas=1`).
11. **Wait for Longhorn to fully heal**:
    `kubectl -n longhorn-system get volumes.longhorn.io` all Healthy, no
    rebuilding replicas, every Vault pod unsealed and every database cluster
    ready. A volume raised in step 5 must read `healthy` with **both** replicas
    `running`: the copy on the rebooted node can be stale until it has rebuilt.
    Run the memory check while you wait. If this is not so after 30 minutes, stop
    and ask.

    ```bash
    kubectl -n longhorn-system get volumes.longhorn.io <volume>
    kubectl -n longhorn-system get replicas.longhorn.io -l longhornvolume=<volume> \
      -o custom-columns='NODE:.spec.nodeID,STATE:.status.currentState,HEALTHY:.spec.healthyAt,FAILED:.spec.failedAt'
    ```

12. Only then set each raised replica count back to 1:

    ```bash
    kubectl -n longhorn-system patch volumes.longhorn.io <volume> \
      --type=merge -p '{"spec":{"numberOfReplicas":1}}'
    ```

    Longhorn removes the extra replica itself. Wait until one remains, `running`,
    with its volume `healthy`, before the next worker. If two remain after 10
    minutes, stop and ask; do not delete one by hand.

#### Giving up

In each case do not start another worker.

- **Before step 8**, or step 8 was refused before installing the image:
  `kubectl uncordon N`, start a server stopped in step 6, then do steps 11 and
  12. If the backup in step 6 failed, tell the owner and ask before trying again.
- **Step 8 failed later, or the node is wrong or not Ready after it**, which
  includes any failure of step 8 where nobody can tell whether the image was
  installed: first check what the node runs, with `talosctl -n X version` and
  `talosctl -n X get extensions` (the `schematic` or `jdwlabs-installer` entry), against the baseline
  from gate 8.
  - **Both were read and either one changed**: `talosctl -n X rollback`, then
    steps 10 to 12. If the node is not Ready 10 minutes after the rollback, stop
    and ask.
  - **Neither changed, or either cannot be read**: do not roll back. Leave the
    node cordoned, stop and ask, saying that it is cordoned and that the image
    may be installed and boot at the next restart. If the owner confirms the
    node is healthy on what it ran before, `kubectl uncordon N`, start a server
    stopped in step 6, then do steps 11 and 12.

  See [Rollback and recovery](#rollback-and-recovery).

## Automating the sequence with `talops upgrade`

`talops upgrade` runs the per-node loop above through the Talos and
Kubernetes APIs. It changes live nodes, so the same rule applies as for
`talosctl upgrade`: a human runs it; an agent runs only `--plan`.

**Do not run it against a worker that is not already drained.** It only cordons.
The node then drains itself for up to 5 minutes and **reboots even if evictions
were refused** (read in Talos v1.13.4 source, untested).

```bash
talops upgrade --plan                       # per-node action list, changes nothing
talops upgrade --nodes 192.168.1.241        # one node (comma-separated list)
talops upgrade --image <installer>:<tag>    # override installer_image from tfvars
talops upgrade                              # every node, after a y/N prompt
```

It refuses to run before bootstrap has completed and takes the target from
`installer_image` in tfvars unless `--image` is given. It accepts two kinds of
tagged image, each optionally with `@sha256:` and 64 hex characters:

- the Image Factory nocloud installer,
  `factory.talos.dev/nocloud-installer/<schematic>:<talos version>`;
- our own, `ghcr.io/jdwlabs/talos-installer:<talos version>-iscsi.<n>` with
  `<n>` 2 or higher.

Any other image, including another platform and secure boot, is refused before
any node is contacted, because the run could not tell whether a node had booted
it. `--plan` (or the global `--dry-run`) reads each node's Talos version and
extensions and logs the action it would take. Without
`--auto-approve` it asks before the first node. For each node, control planes
then workers, each by VMID, it:

1. Reads the node's Talos version and its extensions
   (`talosctl get extensions`). If either cannot be read, the run stops with the
   node untouched. It also stops when the node runs the target version but
   reports neither a `schematic` nor a `jdwlabs-installer` extension. The node is
   skipped only when the version and the installer both match the target, so a
   different schematic or `-iscsi.<n>` at the same Talos version upgrades and
   reboots it; check `--plan` first.
2. Resolves the Kubernetes node name. Failure aborts with the node untouched.
3. Cordons workers.
4. Triggers the upgrade over the Talos machine API (no `--stage`, no
   `--force`).
5. Waits up to 10 minutes for the node to report the target version and
   installer. The upgrade call returns before the reboot, so this is what proves
   the node rebooted into the new image. A control plane that comes back on a
   different IP fails here, because the old IP never answers.
6. Control planes: waits up to 10 minutes for the upgraded node's own etcd
   member list to show every control plane.
7. Waits up to 10 minutes for the node to be Ready.
8. Workers: uncordons, then runs the Longhorn gate (worker step 11). The gate
   fails closed: it passes only when no volume is `degraded` or `faulted`
   (a detached volume reports `unknown` and does not count) or the Longhorn
   CRD does not exist, and kubectl errors that persist until the timeout
   abort the run as "could not be verified".

Any failure aborts the whole run, names the node and says what the run changed
on it. It suggests `talosctl rollback` only when an upgrade was requested. The
audit log records `UPGRADE-START`, one `UPGRADE-NODE` per node, and
`UPGRADE-END` with `status=success` or `status=failed`.

It does **not** run the CP memory gate, the VXLAN offload re-check, the
cross-node TCP verification or the soak. Run it one node at a time with
`--nodes` and do those checks by hand between nodes; a run without
`--nodes` goes straight from one node to the next.

### Forked installer tags

A forked tag is `<talos version>-iscsi.<n>`. The node reports the plain Talos
version, so `talops upgrade` compares that with the part before `-iscsi.`, and
reads the rest from the `jdwlabs-installer` extension, whose version must be the
whole tag.

`<n>` is the build of our image for one Talos version. `talops` never picks
one: the target is exactly the tag in `installer_image` or `--image`. A node on
any other `<n>`, higher or lower, is upgraded to the named one, so naming an
older tag moves nodes back to it.

`-iscsi.1` images carry no marker and are refused as a target. A node already
running one, at the target Talos version, reports nothing to identify it and
stops the run: move it by hand with `talosctl upgrade`. The marker has to be
built into the image: **no image with it is published yet**, and an image
without it upgrades one node, fails the 10 minute wait and stops the run.

## Failure modes carried forward

These are not hypotheticals. Each has repo evidence and, in three cases, a
recorded outage.

### DHCP lease flips on control-plane reboot

**Evidence** — `clusters/core/patches/node-200.yaml`:

> DHCP lease flips on control-plane reboots have twice moved a CP to a new
> address and broken the etcd peer mesh (peer URLs pin the old IP), taking
> the API down.

and [scenarios/cp-static-ips.md](../scenarios/cp-static-ips.md):

> 2026-06-28: a CP moved .240 → .98; later recurrence: cp-03/fow-vbk moved
> .244 → .125. A reboot does **not** heal a stale peer URL; only a surgical
> `etcdctl member update` through the surviving quorum does.

An upgrade reboots every control plane, which is exactly the trigger. The
static-IP patches exist to remove the failure mode; confirm they are actually
applied (gate 2) rather than assuming.

**Repair, if a CP comes back on a different address** — rebooting it again
does *not* help. From `scenarios/cp-static-ips.md`:

1. From a healthy CP, list members: `talosctl -n <healthy-ip> etcd members`.
2. Update the stale member's peer URL against a **healthy** member endpoint.
   talosctl has no `member update`, so use `etcdctl` with the etcd client
   certs from the hydrated secrets bundle:

   ```bash
   etcdctl --endpoints=https://<healthy-ip>:2379 \
     member update <member-id> --peer-urls=https://<current-ip>:2380
   ```

3. The member rejoins without data loss. Verify `etcd status` 3/3, then fix
   the address problem (lease / reservation / static config) before
   continuing the upgrade.

The runbook calls this "the zero-downtime procedure that resolved both prior
outages".

### VXLAN tx-checksum offload on a recreated flannel.1

**Evidence** — `bootstrap/internal/talos/patches/control-plane.yaml`, above
the `EthernetConfig` documents:

> virtio_net leaves tx-checksum-ip-generic enabled on flannel's VXLAN link,
> so inner TCP checksums are never filled in after encapsulation; the
> receiving node's conntrack marks those packets INVALID and kube-proxy's
> nftables rules drop them, silently blackholing cross-node pod TCP while
> ICMP still passes. […] Talos re-applies this whenever the EthernetSpec
> reconciles, which covers boot-time creation of flannel.1; after flannel
> upgrades that recreate the link mid-life, re-check with
> `talosctl get ethernetstatus flannel.1`.

[OPERATIONS.md](OPERATIONS.md) states the residual gap plainly:

> the controller re-applies on spec changes and on its own restart/boot, but
> does not watch link recreation. […] After any flannel or Talos upgrade,
> re-check `talosctl get ethernetstatus flannel.1` per node.

The settings are in the machine config, so a normal reboot re-lands them.
The exposure is a **flannel/CNI version change** that recreates `flannel.1`
mid-life without a reboot — which a Talos upgrade can carry along. That is
why the per-node steps re-check both links every time rather than only after
the first node.

Symptom to watch for afterwards: cross-node pod TCP timing out while ICMP
between the same pods succeeds.

### Control-plane memory pressure

**Evidence** — [scenarios/cp-memory-resize.md](../scenarios/cp-memory-resize.md):

> All three control-plane VMs run 4G (3.98Gi visible, ~2.7Gi allocatable
> after etcd/kubelet/OS reserve) and sit chronically at 90–110% memory. etcd
> runs as a Talos host service, so pressure lands on the host, not a pod: one
> CP has already OOM-thrashed and needed a hard reboot, and quorum regularly
> rides on 2/3.

The resize to 6G was applied — commit `d385e68` "chore(terraform): CP resize
applied - CP 4G->6G, workers 6G->4G on pve2-4". Gate 5 exists to confirm the
CPs are still at 6G and still have headroom **before** an upgrade adds
rejoin/compaction load on top. A CP that is already at 90%+ will not
reliably survive rejoining the mesh.

Note the corollary from the same commit: workers on pve2/3/4 were cut 6G →
4G to fund it. Those three workers have the least headroom for rescheduled
pods, so the drain during their upgrade is the one most likely to leave pods
Pending.

### extraManifests, orphans, and the manifest sync

Removing an entry does not delete what it created, so orphans survive an
upgrade untouched — that much has held on this cluster, and it is why
[remove-talos-metrics-server.md](../scenarios/remove-talos-metrics-server.md)
and [remove-talos-cert-approver.md](../scenarios/remove-talos-cert-approver.md)
exist.

Do not generalise that into "Talos never garbage-collects", which is what an
earlier draft of this section said. Talos 1.13 records every applied bootstrap
manifest in `kube-system/talos-bootstrap-manifests-inventory` and prunes
entries missing from the desired set by default. The reason orphans have
survived here is narrower: the manifest sync runs on `talosctl upgrade-k8s`,
which had not run on this cluster after either removal when this was written.
The inventory was correspondingly stale — 46 days old, still listing the `kube-system`
metrics-server objects deleted by hand after `ace8290`.

Whether that prune would in fact delete a removed entry's objects is
**unverified**. The cost of being wrong is asymmetric: the inventory lists
Namespaces, and pruning a Namespace cascades to every object inside it,
including ones a GitOps release owns. Run Kubernetes upgrades through
`talops upgrade-k8s`, which injects `--manifests-no-prune` unless pruning is
explicitly opted into twice, so the first `upgrade-k8s` after an
`extraManifests` removal cannot silently prune. Then check the inventory before
trusting prune again:

```bash
kubectl -n kube-system get cm talos-bootstrap-manifests-inventory \
  -o jsonpath='{.data}' | tr ',' '\n'
```

Keys are `<namespace>_<name>_<group>_<Kind>`, cluster-scoped objects leading
with `_`. Removed entries have caught up once their keys are gone.

Consequence for upgrades in both directions:

- An OS upgrade will **not** clean up anything a previous `extraManifests`
  entry created. If the template changed since the cluster was built, expect
  orphans to survive it untouched.
- Conversely, a **newly added** `extraManifests` entry does apply on the
  control planes. If an upgrade is bundled with a template change, apply and
  review that config change on its own first — do not discover a manifest
  change mid-upgrade.
- `upgrade-k8s` re-applies every entry as its final stage. An entry whose
  objects a GitOps release has since taken over can fail that stage on an
  immutable field and abort the command *after* the control-plane and kubelet
  updates have already landed. Preview before every Kubernetes upgrade —
  `talops upgrade-k8s --to <version> --node <cp-ip>` is a preview by default and
  needs `--apply` to do anything.

The current template carries **no** `extraManifests` entries. Both former
entries now ship as GitOps releases that pin an image tag, because each raw
upstream URL served a rolling tag: `metrics-server` was removed in commit
`ace8290`, and `kubelet-serving-cert-approver` afterwards. Their orphans are
cleaned up by hand per
[remove-talos-metrics-server.md](../scenarios/remove-talos-metrics-server.md)
and
[remove-talos-cert-approver.md](../scenarios/remove-talos-cert-approver.md).

So an upgrade on this cluster has no manifest fetch bundled into it at all —
which is the point. Adding an entry back reintroduces that coupling.

## Rollback and recovery

Ordered cheapest to most invasive.

- **Single node, new version misbehaving**: `talosctl -n X rollback` reverts
  that node to the previous installation (it is a real talosctl subcommand;
  `talosctl rollback --help` confirms "Rollback a node to the previous
  installation"). Roll back only once both the node's version and schematic
  were read and either one is confirmed changed from the baseline (gate 8). If
  neither changed, or either cannot be read, do not roll back: stop and ask. On
  a control plane, first confirm both other etcd members are healthy; if not,
  stop and ask. For a worker, follow [Giving up](#giving-up), which says what to
  do about the cordon. `talops upgrade` names in its error what the node ran
  before, when it has not confirmed the target. Stop the run — do not continue
  to the next node.
- **Node does not come back at all**: use the Proxmox console to see where
  boot stopped. The pattern used elsewhere in this repo for an unreachable
  node is console + `talosctl apply-config` with the last-known-good config
  from `clusters/core/nodes/`.
- **CP came back on a wrong IP**: the `etcdctl member update` repair above.
  Do not reboot again hoping it heals.
- **etcd healthy members < 2**: stop everything. Restore from the gate-4
  snapshot. Talos etcd recovery is a documented upstream procedure — follow
  the Talos docs for the running version rather than improvising, and treat
  it as an incident, not a step in this runbook.
- **Longhorn volumes degraded and not healing**: do not upgrade another
  worker. A degraded volume plus another worker reboot is how you lose the
  last good replica.

## Post-checks

- `kubectl get nodes -o wide` — all 8 nodes Ready, all on the new
  `KERNEL-VERSION` / `CONTAINER-RUNTIME`, none `SchedulingDisabled`.
- `talosctl -n <all-ips> version` — every node reports the target tag.
- `talosctl -n <all-ips> get extensions` — the same extensions as the baseline.
- `talosctl -n <cp-ips> etcd status` — 3/3, one leader, no alarms.
- `talosctl health` — cluster-level check across CPs and workers.
- `talosctl -n <all-ips> get ethernetstatus flannel.1` — all five offload
  features off on every node.
- Cross-node TCP verification (both directions) per
  [OPERATIONS.md](OPERATIONS.md).
- `kubectl -n longhorn-system get volumes.longhorn.io` — all Healthy, no
  rebuilds outstanding.
- ArgoCD: all apps Healthy/Synced.
- `kubectl top nodes` — CPs under 70% memory.
- `talops status` — no config drift.
- Commit the pin bump if it was not already merged, so the tracked target and
  the live cluster agree again.

## Abort criteria

- Any CP comes back on a different IP → stop immediately; repair the peer URL
  before anything else.
- etcd healthy members < 2, or a rebooted CP absent from the mesh after
  10 minutes → stop; treat as an incident.
- A node fails to reach Ready within ~10 minutes of the upgrade returning →
  stop and investigate. Roll it back only once both its version and schematic
  were read and either one is confirmed changed; if neither changed, or either
  cannot be read, stop and ask (see
  [Rollback and recovery](#rollback-and-recovery), and for a worker
  [Giving up](#giving-up)). Ten minutes is the per-gate timeout `talops upgrade`
  uses (`upgradeNodeTimeout`).
- Longhorn volumes still degraded after the heal wait → stop before the next
  worker.
- Cross-node pod TCP fails while ICMP passes → the VXLAN offload settings did
  not re-land; fix before continuing.
- Drained worker's pods stuck Pending, beyond the outage the owner agreed to →
  uncordon, investigate capacity before resuming (pve2/3/4 workers are the 4G
  ones).

## Out of scope

- **Kubernetes version upgrades.** `talosctl upgrade-k8s` is a separate
  operation with its own `--from`/`--to` and a `--dry-run` plan mode. Note
  that the talosctl client's default `--to` tracks the client's own bundled
  Kubernetes version and is **not** this cluster's target — always pass
  `--to` explicitly from `kubernetes_version` in tfvars. See
  [k8s-upgrade.md](k8s-upgrade.md) for that runbook.
- **Schematic changes.** Adding or removing a system extension changes the
  Image Factory schematic ID, not just the tag. Different change, different
  review. `talops upgrade` applies one if the target image names a different
  schematic.
- **Rebuild-in-place.** Replacing a node rather than upgrading it is
  `talops reconcile` territory.

## Unverified — confirm before relying on these

Stated explicitly so nobody treats them as established fact:

- **`talops upgrade` has never run against this cluster.** Its gates are
  covered by unit tests against fakes only. Rehearse it on cp-01 alone with
  `--nodes` before trusting a full run.
- **The node drains itself during a `talops upgrade`, but not safely.** Read in
  Talos v1.13.4 source, not tested: after 5 minutes it stops the remaining pods
  and reboots even if their eviction was refused.
- **No previous Talos upgrade of this cluster is recorded in the repo.** The
  v1.12.13 → v1.13.4 bump (`576baff`) moved pins only; its message says live
  node configs "are untracked and updated operationally during preflight".
  Nothing in `logs/` records an upgrade run. The per-node sequence here is
  reconstructed from the `talops upgrade` design, the surrounding runbooks,
  and `talosctl upgrade --help` — **it has not been executed end to end and
  reviewed against a real run.** Treat the first execution as a rehearsal:
  do cp-01 alone, then stop and re-read this document against what actually
  happened.
- **Version-skew rules.** Gate 1 says "confirm against upstream release
  notes" rather than naming a supported range, because this repo records only
  one data point (1.12 lost support at 1.13.0). Do not infer a general rule
  from it.
- **`talosctl upgrade` flag defaults** (`--wait` true, `--drain` true,
  `--drain-timeout 5m`) were read from client **v1.13.4** on the operator
  workstation. Re-run `talosctl upgrade --help` with the client you are
  actually holding.
- **Longhorn replica data and root wipes.** `clusters/core/patches/node-300.yaml`
  warns that "a Talos root wipe (upgrade --wipe, reinstall) destroys replica
  data" for workers whose Longhorn replicas still live on the EPHEMERAL
  partition. No `--wipe` flag appears in `talosctl upgrade --help` on client
  v1.13.4, so the exact mechanism named in that comment could not be
  confirmed — but the underlying risk is real and the dedicated-disk
  migration in
  [scenarios/longhorn-dedicated-disk.md](../scenarios/longhorn-dedicated-disk.md)
  is what removes it. Until that migration lands, assume an upgrade that
  wipes EPHEMERAL takes replica data with it, and rely on gate 6.
- **The live `installer_image` value** could not be read: `terraform.tfvars`
  is untracked and the vault was not hydrated while writing this. The
  schematic ID quoted above may lag the live value. Read the live one before
  upgrading.
- **Etcd leader placement.** Upgrading by ascending VMID takes no account of
  which member is leader; leadership simply re-elects when the leader
  reboots. Whether stepping down first is worth the extra step here is
  untested.

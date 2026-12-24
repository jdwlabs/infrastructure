# Runbook: Raise maxPods on the two large workers

Status: PLANNED — nothing is applied. A human runs every command that changes a
node. Live figures below were read on 2026-12-24; re-check them if this is more
than a few weeks old.

| Order | Proxmox guest | Kubernetes node | IP | Host |
|---|---|---|---|---|
| 1 | talos-worker-01 (300) | `talos-4h8-zy6` | 192.168.1.87 | pve1 |
| 2 | talos-worker-05 (304) | `talos-lx0-6a4` | 192.168.1.163 | pve5 |

worker-01 goes first: it has no game server on it, so a kubelet that fails to
come back is found where players are not. It does hold the single-instance
non-prod and LiteLLM databases, one of the three production Postgres instances
(check that it is not the primary), one of the three Vault pods, and Tempo,
which is why each node is verified before the next one is touched.

## What changes

`maxPods` goes from 110 to 200 in the kubelet config of these two nodes only
(`clusters/core/patches/node-{300,304}.yaml`).

Talos applies a kubelet config change without a reboot: it rewrites the config
and stops and starts the `kubelet` service. Containers belong to containerd, not
to the kubelet, so running pods are not restarted.

## Why, and what the number costs

Draining one large worker onto the other needs about 135 pods on one node (76
and 72 today, about 15 of each tied to their node and not evicted). Over the
last 15 days the peaks were 96 (`talos-lx0-6a4`) and 73 (`talos-4h8-zy6`). The limit is a
ceiling: raising it moves no pods.

It does not make every drain fit. `talos-4h8-zy6` has about 20 GiB allocatable,
so memory runs out there well before 200 pods.

- **Pod addresses.** Each node has one /24: 253 pod addresses. Cilium takes one
  of them for `cilium_host`, and host-network pods use none, so 200 pods still
  leaves more than 50 free.
- **Address reuse.** Flannel's IPAM does not know `cilium_host` is taken and
  hands addresses out in turn, so some new pod gets it once per pass through
  the range. That pod has no working network. A pass is shorter the more
  addresses are held: about 180 new pods with 70 held, about 60 with 190 held.
  This already happens today; a node that actually runs more pods will see it
  more often. The symptom and fix are in the platform repo's
  `docs/OPERATIONS.md` (delete the pod).
- **Reservations.** `kubeReserved` and `systemReserved` (512Mi and 250m each)
  stay as they are. The kubelet used about 300 MiB and 0.1 core at about 75
  pods. Each further pod also costs a runtime shim that no pod request covers
  (roughly 10 to 20 MiB, not measured here). Revisit the reservations if either
  node stays above about 120 pods.
- **Prometheus.** A higher limit adds no series. More running pods do (about
  17,000 series per large worker today, 369,000 in total), and Prometheus was at
  3.1 GiB of its 4 GiB limit. `KubeletTooManyPods` is relative to the node's
  capacity, so it now warns near 190 instead of 105.
- **Longhorn.** No setting changes and `instance-manager` is not restarted. The
  CSI plugin re-registers with the new kubelet; mounted volumes stay mounted.
  More pods with volumes on a node means more engines there.

## What players and users notice

Expected: nothing. No container restarts, so game connections stay up. The node
may report readiness changes for a few seconds. `kubectl logs` and
`kubectl exec` against that node fail while its kubelet is down.

If the kubelet does **not** come back: after about 50 seconds the node goes
`NotReady` and its pods drop out of their Services, and after 5 minutes they are
evicted, including the game servers on `talos-lx0-6a4`. Roll back inside those
5 minutes.

For `talos-lx0-6a4`, pick a time when nobody is playing.

## Pre-checks

Run from the repo root on an up-to-date checkout that contains this file.

```bash
ssh root@pve1 'pvecm status'          # Quorate, 5/5 votes
kubectl get nodes                     # 8 nodes, all Ready
kubectl -n longhorn-system get volumes.longhorn.io   # no ROBUSTNESS=degraded
kubectl get pods -A --field-selector status.phase=Pending   # note what is already there
talops secrets hydrate                # clusters/core/secrets/talosconfig
```

No drain: evicting the pods would cause the disruption this change avoids.

Write the two patch files. They hold one key, so nothing else in the live config
moves:

```bash
for n in 200 110; do
  printf 'machine:\n  kubelet:\n    extraConfig:\n      maxPods: %s\n' "$n" > "/tmp/maxpods-$n.yaml"
done
```

This form is for a node whose config is still v1alpha1 (`.machine.kubelet`),
which every node on Talos 1.13 is. A config regenerated at `talos_version` 1.14
or later uses a `KubeletConfig` document instead; the repo patch renders either.

## Apply, one node at a time

Do worker-01 completely, including verification, before worker-05.

```bash
NODE=talos-4h8-zy6 IP=192.168.1.87       # second pass: talos-lx0-6a4 192.168.1.163
T="talosctl --talosconfig clusters/core/secrets/talosconfig -e 192.168.1.241 -n $IP"

# Restart counts before, to prove nothing restarted
restarts() {
  kubectl get pods -A --field-selector spec.nodeName=$NODE -o json | jq -r \
    '.items[]|[.metadata.namespace,.metadata.name,([.status.containerStatuses[]?.restartCount]|add // 0)]|@tsv' | sort
}
restarts > /tmp/restarts-before

# Preview: the diff must be the single maxPods line
$T patch machineconfig --patch @/tmp/maxpods-200.yaml --mode=no-reboot --dry-run

# Apply. --mode=no-reboot refuses, rather than reboots, if a reboot were needed
$T patch machineconfig --patch @/tmp/maxpods-200.yaml --mode=no-reboot
```

Do not use `talops reconcile` for this. It regenerates whole configs and applies
everything that has drifted, not only this key.

## Verify

```bash
$T service kubelet                                   # STATE Running, HEALTH OK
kubectl get node $NODE                               # Ready
kubectl get node $NODE -o jsonpath='{.status.allocatable.pods}{"\n"}'   # 200
kubectl get --raw /api/v1/nodes/$NODE/proxy/configz | jq .kubeletconfig.maxPods   # 200
restarts > /tmp/restarts-after
diff /tmp/restarts-before /tmp/restarts-after        # only Jobs that came or went
kubectl -n longhorn-system get volumes.longhorn.io   # still healthy
kubectl get pods -A --field-selector status.phase=Pending   # nothing new
```

No pod should hold the node's `cilium_host` address. If one does, it is the
address fault above, not this change:

```bash
ip=$(kubectl get ciliumnode $NODE -o jsonpath='{.spec.addresses[?(@.type=="CiliumInternalIP")].ip}')
kubectl get pods -A -o wide --field-selector status.podIP=$ip
```

## Rollback

Count the node's pods first. The rollback restarts the kubelet, which admits
every pod again, oldest first, and marks each one past the limit `Failed`
(`OutOfpods`). Above 110 pods that stops the newest ones:

```bash
kubectl get pods -A --field-selector spec.nodeName=$NODE -o json |
  jq '[.items[]|select(.status.phase|IN("Succeeded","Failed")|not)]|length'
```

At 110 or less, go straight to the patch below. Above 110, get the count down
first. Until the patch is applied the node still accepts up to 200 pods, so
deleted pods can come straight back unless it is cordoned and another node can
take them:

```bash
kubectl uncordon <the other large worker>   # if it is still cordoned from a drain
kubectl cordon $NODE
# Evict one workload at a time, then count again. Leave game servers and
# databases alone. A pod that stays Pending has no room elsewhere: stop there.
kubectl drain $NODE --ignore-daemonsets --delete-emptydir-data \
  --pod-selector=<label>=<value> --dry-run=server
```

`drain` ignores `--namespace` and matches the label in every namespace, so check
that the dry run lists only the pods you meant. Then repeat it without
`--dry-run=server`. This needs a working kubelet on the node.

Then the same command as before with 110, again without a reboot:

```bash
$T patch machineconfig --patch @/tmp/maxpods-110.yaml --mode=no-reboot
kubectl uncordon $NODE                      # if you cordoned it
```

Revert the repo patch as well, or the next config apply raises the limit again.

If the node is `NotReady` and `talosctl` still answers, the rollback above is
the fix, and with 110 pods or less it stops none of them; `$T logs kubelet` says why it failed. If the Talos API does not answer
either, go to `scenarios/proxmox-host-dark.md`.

## Afterwards

`talops reconcile --plan` still reports vmid 300 and 304 as drifted, because
`talops` did not apply the change itself. That is expected until the next
`talops` config apply records the new template hash. More nodes than these two in
that list means other changes are waiting too, such as a new Talos version pin;
they are not from this change.

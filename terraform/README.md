# Terraform — Proxmox VM layer

This directory declares the Proxmox VMs (Talos control planes and workers, the
HAProxy load balancer, the GPU inference VM, devbox and devbox2), the cloud
images they import from, and the cloud-init snippets they boot with. State
lives on MinIO — `providers.tf` documents the backend and `docs/secrets.md` the
credentials.

Provisioning designs and runbooks live in `docs/`. This file covers one thing:
why the `lifecycle` blocks in here exist, and what they cost.

## The replacement traps

Two provider behaviours in `bpg/proxmox` will destroy running VMs during an
apply that looks routine. Both were live at once before the guards below
landed, and an untargeted plan read `6 to add, 2 to change, 6 to destroy` —
one of the six destroys being devbox, the machine the operator works from.

### Snippet content replaces the VM

`proxmox_virtual_environment_file.source_raw.data` is ForceNew. Any byte
difference replaces the snippet file, which makes its `id` unknown, which
makes `initialization[0].user_data_file_id` unknown on every VM that consumes
it — and that attribute is ForceNew too. So an edit to a cloud-init template
does not update a VM, it destroys and recreates it, losing the disk.

"Any byte difference" includes line endings. The snippets in state were
uploaded from a CRLF checkout; the templates render LF today. The content is
identical after normalising, and Terraform still planned a full rebuild of
devbox off the back of it. `.gitattributes` pins `*.tftpl` to LF so a CRLF
checkout cannot reintroduce the divergence, but it does not retroactively
correct state or the files already on the datastores.

### Image downloads replace themselves, then churn the VMs

`proxmox_virtual_environment_download_file` replaces itself when `checksum`,
`checksum_algorithm` or the observed `size` changes, and all three fire here:

- The three older image resources were applied before a checksum was added to
  their configuration, so state holds `null` and config holds a value.
- `overwrite` defaults to `true`, which makes the provider compare the
  datastore file's size against the URL's on every plan. The URL is a rolling
  pointer at the current Ubuntu point release, so each upstream respin makes
  every image resource plan as a replacement — indefinitely, and unprompted.

A replaced image also makes `disk.import_from` unknown on each VM that
imported from it. That is a spurious in-place diff rather than a rebuild —
`import_from` is `ForceNew: false` and is only read when the disk is created,
so the update is a no-op for a live VM — but it is noise in every plan, and
noise is what let the real replacement above go unnoticed.

## What is guarded, and why that is the right shape

Every VM that takes its cloud-init from a snippet — devbox, devbox2,
haproxy-1, the GPU VM — carries:

```hcl
lifecycle {
  ignore_changes = [initialization[0].user_data_file_id]
}
```

Every `download_file` carries `overwrite = false` and:

```hcl
lifecycle {
  ignore_changes = [checksum, checksum_algorithm]
}
```

`ignore_changes` on a nested block attribute is honoured — verified by plan,
not assumed: with the guard in place `dev_vm` drops from destroy-and-recreate
to a single in-place `memory` update. It also does not apply at resource
creation, so a genuinely new VM, or a rebuilt one, still gets whatever
cloud-init content and checksum are current at that time. What is suppressed
is only the proposal to reconcile an existing resource.

#### The case where the VM guard bites

`user_data_file_id` is not an opaque handle. Its value is
`<datastore>:snippets/<file_name>`, and `file_name` is derived from the VM
name variable — so **renaming a VM, or moving its snippet datastore, changes
the path, not just the resource's identity.** Terraform will destroy the old
snippet and create the new one, the guard will suppress the VM's side of it,
and the running VM's `cicustom` will keep pointing at a path that no longer
exists. Nothing fails at apply time. It fails at the next `qm start`.

So whenever `*_name` or `*_snippet_datastore` moves for a VM that is already
built, the snippet rename is not a self-contained change. Either rebuild the
VM deliberately (a [protected machine](#machines-terraform-may-not-destroy) needs
its guard removed first):

```sh
terraform plan -target=proxmox_virtual_environment_vm.<vm> \
  -replace=proxmox_virtual_environment_vm.<vm> -out=tfplan
```

or, if the VM must survive, repoint it by hand after the apply and before it
next stops:

```sh
ssh root@<node> 'qm set <vmid> --cicustom user=<datastore>:snippets/<new-name>'
```

The guard is deliberately narrow: it protects against content churn, which is
constant, at the cost of not noticing a path change, which is rare and
deliberate. Renames are the one case that has to be driven, not planned.

For the images the guard restates what the attributes actually mean: the
checksum is a download-time integrity gate, not a continuously enforced
property, and nothing verifies it against the datastore afterwards. Rolling
an image is therefore a deliberate act, not a plan side effect: bump the URL
and checksum, then, for each image,

```sh
terraform plan -target=<address> -replace=<address> -out=tfplan
terraform show tfplan
terraform apply tfplan
```

`-replace` marks a resource for replacement; it does not narrow what else the
plan picks up. Without `-target` an image roll would carry every other pending
change with it — today that means the `haproxy-1` snippet replacement and the
dnsmasq rollout it arms, which is exactly the coupling the sequencing below
exists to prevent. Both flags, every time.

Existing VMs are unaffected by the re-download: `import_from` is
`ForceNew: false` and is read only when the disk is created, so the image is
copied into the VM's own disk once and never consulted again.

### The part the guards do not fix

Guarding the VM stops the *VM* being replaced. It does not make replacing a
*snippet* invisible to the guest.

PVE rebuilds the NoCloud seed ISO from the `cicustom` snippet on every VM
start, and derives the seed's `instance-id` as a SHA-1 over the user-data and
network-data. Replacing the snippet therefore hands the guest a new
`instance-id`, and cloud-init treats the next boot as a new instance and
re-runs its per-instance modules — package installs, user and SSH key setup,
`runcmd`. Not at apply time; at the next reboot, which is easy to miss because
the apply looks clean and the guest keeps running.

That is why snippet replacements are sequenced with the reboot they imply
rather than folded into an unrelated apply. Concretely: the pending
`haproxy-1` snippet change carries the LAN split-horizon DNS config, so
applying it arms a dnsmasq rollout on the production load balancer that will
fire whenever that VM next restarts. It belongs with that work
(`scenarios/lan-dns-resolver-deploy.md`), not with a memory resize.

### `-target` on one instance still replaces the other instances' snippets

`-target` follows dependencies between resources, not between instances. A
plan targeted at `proxmox_virtual_environment_vm.haproxy["haproxy-2"]` depends
on the whole of `proxmox_virtual_environment_file.haproxy_cloud_init`, so it
also carries a pending replacement of `haproxy-1`'s snippet — and with it the
cloud-init re-run that fires at `haproxy-1`'s next boot. Targeting narrows the
VMs an apply touches; it does not narrow the snippets.

For the HAProxy group this is designed for rather than avoided. The snippet
and the VM's `ip_config` are separate objects and cannot be made to change
atomically, so the cloud-init carries its own guard: keepalived is skipped
unless the instance address its config was rendered for is configured on the
host. An instance that boots between the two applies comes back as the
standalone load balancer it was. `scenarios/haproxy-keepalived-cutover.md`
sequences the two applies around that window, and
`tests/haproxy.tftest.hcl` pins the standalone snippet's digest so a change
that would replace it on a live standalone load balancer fails CI instead of
arriving as a surprise in a plan.

## Machines Terraform may not destroy

devbox, devbox2, the HAProxy VMs and the GPU VM carry
`prevent_destroy = true`. Their disks hold data that lives nowhere else in this
repository, and they share one state with the Talos nodes. Terraform refuses any
plan that would destroy one, and the whole plan fails, so nothing else in it is
applied either. That covers:

- `terraform destroy` and `talops infra destroy`, with or without `--force`
- `-replace`, and a tainted VM (after a failed create, check the machine, then
  `terraform untaint <address>`)
- a change that forces replacement: `vm_id`, `node_name` (unless it follows a
  migration the VM has already made), a cloud-init `vendor_data_file_id`,
  `network_data_file_id` or `meta_data_file_id`, `initialization.type`, or the
  GPU VM's `efi_disk.type`
- dropping or renaming an entry in `haproxy_vms`, including by planning with a
  tfvars file that lacks it

Snippets and images are not protected, because a template edit or an image roll
replaces them on purpose. Nor does this survive deleting the resource block or
its `.tf` file, and it stops nothing done in Proxmox itself.

`talops up` and `talops infra deploy` check their plan too: one that deletes or
replaces any VM or container but a Talos node is not applied, whether or not
Terraform would protect it, and no flag overrides that. Do it with Terraform, as
below.

**`talops down` works on this state, and the Talos nodes are not protected.** It
targets only the control plane and worker VMs, so the guards above do not stop
it. Destroying those VMs deletes etcd and the Longhorn volumes on the workers'
disks. `talops down --dry-run` stops after the plan. `down` also stops, with no
node touched, if:

- the plan reaches anything but those VMs
- the state or the plan holds a VM the bootstrap record does not list, an empty
  record included. To destroy them anyway, such as the leftovers of a failed
  bootstrap, pass `--destroy-unrecorded-vms`; `--force` and `--auto-approve` do
  not imply it. A node already removed whose VM still exists is not such a VM
  (see below). A recorded VM the state no longer holds, as after a destroy that
  stopped part way, only warns: `down` destroys the rest
- `--cluster` names another cluster than `cluster_name` in the tfvars
- the state lists no Talos VM while the record still describes a cluster

`talops infra destroy` destroys everything in the state except other machines: a
plan that deletes any VM but a Talos node is refused, whatever the flags and
whether or not Terraform would protect it. It holds the Talos VMs to the same
record as `down`: it stops on a VM the record does not list, and on a state
with no Talos VM while the record describes a cluster. No flag overrides that.
It does not clear the record; run `talops down --clear-record` afterwards.

The last one is what a destroy that could not update the record leaves behind.
Once the machines really are gone, `talops down --clear-record` clears the
record and destroys nothing. Do that before `talops up`, which would otherwise
take the new machines for already bootstrapped.

`--force` skips the final confirmation and the graceful VM stop. It does not
override a refusal, retry a failed apply with a fresh plan, or put a time limit
on the destroy itself. That holds for `talops infra destroy` too: neither
command ever runs `terraform destroy`, which would plan afresh past every check.
Run the command again instead, which plans and checks anew.

### Stopping a run

On Ctrl-C, SIGTERM, the terminal closing or a planning timeout, `talops`
interrupts Terraform and waits for it to exit, so Terraform can finish the
operations in flight, write the state and release the lock. Leave it running:
on Linux and macOS, pressing Ctrl-C again does nothing. Under `nohup`, closing
the terminal leaves the run going. Ctrl-Z does not pause Terraform: it suspends
only `talops`. Terraform carries on applying or destroying until the pipe its
output goes through is full, then stalls, so resume `talops` soon with `fg`. If the terminal
closes, or Ctrl-C also stops a `tee` that `talops` is piped into, or the output
goes to a pager that has stopped reading, the output is lost there but still
written to `console.log` in the run's log directory, whose last `Run ended:` line
says how it ended at every log level (`SUMMARY.txt` next to it has the same):

- Terraform exited by itself after the interrupt. Its own output says what it
  finished, and `talops infra plan` shows what is left. If it could not upload
  the state, it leaves `errored.tfstate` in the Terraform directory: push that
  with `terraform state push errored.tfstate` before another apply.
- Terraform was still running 10 minutes after the interrupt (10 seconds for a
  command that writes no state) and was killed, with its child processes, or a
  signal ended it before it could finish. The state may be missing its last
  changes and the lock may still be held. Run `terraform plan` before anything
  else, and `terraform force-unlock <ID>` only once no Terraform process is left.

A cancel before the destroy apply powers off no further VM and destroys nothing
with Terraform. Nodes already drained and VMs already powered off stay that way.
A destroy that stops after its confirmation prints the VMs and nodes with the
commands to start and uncordon them, to finish the teardown
(`talops down --skip-drain`), or to clear the record once the VMs are gone
(`talops down --clear-record`). `up` and `reconcile` do the same for the nodes a
removal had drained or reset when it stopped.

On Windows `talops` cannot send the interrupt itself. A Ctrl-C at the console
reaches Terraform directly, and so does a second one, which makes Terraform
abandon its work: press it once. A planning timeout only waits, then kills, and
a kill there leaves Terraform's child processes running. Closing the console
window does not let Terraform finish: Windows ends the processes a few seconds
later, which can leave the lock held and the state behind.

`reconcile` (also part of `up`) renews an expired kubeconfig from the first
control plane that is proven to be its VM and gives one. If none does, it stops
with the error and leaves the bootstrap record as it is. Only when no recorded
control plane serves the Kubernetes API or answers an authenticated Talos call
does it ask whether to rebuild: answer `y` for recreated
VMs, not for a short outage. Each one is asked within its own time limit, and one
without an address in the record stops the offer. `--auto-approve` does not
answer it and stops the run instead.

The quorum check runs again after the question, before the first node is
removed, and before and after the drain of each control plane. A refusal after
the drain leaves that node cordoned.

The check counts an etcd member only if that control plane itself answers, within
10 seconds, that it has a leader and no errors. A listed but dead member does not
count. etcd reports its alarms on every member, so a `NOSPACE` alarm does not
disqualify any, and a `CORRUPT` alarm only the member it names. etcd
raises a `CORRUPT` alarm against one member only, whichever differed from the
leader, and the leader or a second member may be the bad one: before removing the
named one, save a snapshot of each member and compare them. While control planes are leaving or being replaced, every etcd member must
match a control plane in the bootstrap record: remove a stale one with
`talosctl -n <control-plane-ip> etcd remove-member <id>`, or correct the address
in the record.

It also covers a control plane the plan replaces, or that `talops infra deploy`
destroys. Neither is drained or taken out of etcd, so its member stays behind and
counts towards the majority until it is removed (see below). The plan must leave at
least one recorded control plane alone, so the only control plane of a cluster
cannot be replaced this way. `infra deploy` also refuses to delete a control
plane VM the bootstrap record does not list, unless given
`--destroy-unrecorded-vms`.

`--destroy-unrecorded-vms` does not skip the quorum check. Where the record
describes a running cluster and the plan deletes a control plane VM it does not
list, every member the record cannot place counts as lost: the recorded ones
that stay and answer must be a majority on their own.

A replaced control plane that is no etcd member does not count, and destroying
one is not held up: it cannot cost quorum.

Stopping a VM before a destroy gives up after a minute, or on Ctrl-C. The
`qm stop` may then still be running on the Proxmox host.

### Replaced control planes

`talops` does not configure a server it replaced: the record still lists it, so
`up` and `reconcile` take it for configured. Apply its config yourself, and do so
before replacing the next one:

    talosctl -n <its address> apply-config --insecure \
      --file clusters/<cluster>/nodes/node-control-plane-<vmid>.yaml

Talos removes an old etcd member with the same hostname as a server joins.
Generated hostnames differ between servers, so afterwards look with
`talosctl -n <a running control plane> etcd members`. If the old member ID that
`talops` printed is still there, remove that ID and no other:
`talosctl -n <a running control plane> etcd remove-member <id>`. Never remove one
that `etcd status` of a running server reports.

The old server's Kubernetes node stays listed, and a drained one stays cordoned,
which the automatic clean-up leaves alone. Once the new node is listed, delete the
old one with `kubectl delete node <old node>`.

### One VM at a time

`up` and `infra deploy` refuse a plan that updates, replaces or deletes more than
one Talos VM, more than one load balancer VM, or a Talos VM together with a load
balancer VM: Terraform works on several at once and may reboot each, and the load
balancer is the way to the API.
Creating several new VMs is allowed. No flag lifts this. Before an update of one
VM they also check that the cluster can spare it.

Change the tfvars for one VM only, run the command, and check the cluster before
the next. A change that comes from the Terraform files or the provider reaches
every VM at once and cannot be split that way. Run `terraform plan
-var-file=<tfvars>` in the `terraform` directory, and go by what it says for each
VM. **These steps have not been tried on a real cluster.** Nothing checks a plan
applied by hand, so read it: a target also takes what it depends on.

The health checks, before the first VM and after each one:

- `kubectl get nodes`: every node Ready, none `SchedulingDisabled`.
- `talosctl -n <every control plane> etcd status`: every member answers, with no
  error.
- `kubectl -n longhorn-system get volumes.longhorn.io`: none `degraded` or
  `faulted`.

**update in-place** (`~`), workers first, control planes last:

1. `kubectl drain <node> --ignore-daemonsets --delete-emptydir-data`
2. `terraform apply -var-file=<tfvars> -target='<address of that VM>'`
3. Wait for the node to be Ready, then `kubectl uncordon <node>`.

**replace** (`-/+`): the new VM is blank, so nothing becomes Ready by itself.
For a worker follow "Replaced workers", which has its own steps by hand. For a
control plane, first run the health checks and drain it, then
`terraform apply -var-file=<tfvars> -target='<address of that VM>'`, then follow
"Replaced control planes" to the end, old etcd member included.

**destroy** (`-`): take that one node out of the tfvars and remove it as usual,
with `talops up`. If the Terraform files destroy it
without a change to the tfvars, stop and find out why.

**A load balancer VM**: one instance per apply with
`-target='proxmox_virtual_environment_vm.haproxy["<vm_name>"]'`, and check that
the API and a website answer before the next. A replace is guarded, see
"Machines Terraform may not destroy".

### Replaced workers

A replaced worker takes its disks, and the Longhorn copies on them, with it. So
`up` and `infra deploy` apply a plan that replaces one worker at most, and remove
that one first as they would a departing node: prove it, drain it, delete it and
reset it. `--allow-failed-drain` and `--drain-timeout` work the same. The
`reconcile` that `up` runs then configures the new VM; after `infra deploy` run
`talops reconcile`. Wait for the Longhorn volumes to be healthy before the next
one.

A plan that replaces more than one worker is refused. If one change replaces them
all and cannot be split, do one worker at a time by hand:

1. `kubectl drain <node> --ignore-daemonsets --delete-emptydir-data`
2. `terraform apply -target='<address of that worker>'`
3. `kubectl delete node <node>`: the new VM registers under a new name, and the
   old entry stays cordoned, which the automatic clean-up leaves alone
4. `talosctl -n <its new address> apply-config --insecure \
   --file clusters/<cluster>/nodes/node-worker-<vmid>.yaml`, having compared
   `qm config <vmid>` with `talosctl -n <its new address> get systeminformation
   --insecure`
5. Wait for the new node to be Ready, and for Longhorn.

### Lost etcd quorum

With a majority of the control planes dead, etcd has no leader and `talops`
refuses every removal and replacement; no flag overrides that. Recover etcd to
one member on one surviving control plane with Talos's disaster recovery, then
let `talops` replace the others.

Step 5 wipes the only disk you recover from. Do not go past step 3 until its
checks pass.

1. Choose the survivor. If more than one control plane still runs, ask each with
   `talosctl -n <address> etcd status` and take the one with the highest
   `RAFT INDEX`; it has the newest data. `<survivor>` is its address.
2. Save its database as `db.snapshot`, in a new directory of your own:
   `talosctl -n <survivor> etcd snapshot db.snapshot`
   Without quorum this can fail. Then copy the database file instead, and add
   `--recover-skip-hash-check` in step 6:
   `talosctl -n <survivor> cp /var/lib/etcd/member/snap/db etcd-copy`
   `mv etcd-copy/db db.snapshot`
3. Check the file before anything is wiped. It must exist and not be empty
   (`ls -l db.snapshot`), and be about the `DB SIZE` that `etcd status` showed.
   If you have `etcdutl`, `etcdutl snapshot status db.snapshot` must read it.
   Then copy it to a second machine. If any of this fails, stop here.
4. Power off every other control plane, survivors included, so none returns
   with old etcd data.
5. Wipe the survivor's etcd data, which wipes all of its `/var`:
   `talosctl -n <survivor> reset --graceful=false --reboot --system-labels-to-wipe=EPHEMERAL`
6. Recover: `talosctl -n <survivor> bootstrap --recover-from=./db.snapshot`
   If this fails, keep `db.snapshot` and its copy and try again; do not wipe or
   delete anything else. Then wait until `kubectl get nodes` answers.
7. Remove the dead control planes, **one at a time**. `up` and `infra deploy`
   refuse a plan with two of them, and a server that is off may also show as an
   update, so do not use `up` here. Change nothing else in the tfvars, patches or
   Terraform files until step 8 is done. For each dead control plane:
   1. Take it, and only it, out of the tfvars.
   2. `talops reconcile --plan`: one control plane to remove and nothing to add
      or update, or stop. It ends with an error naming the servers that are off.
   3. `talops reconcile --allow-failed-drain`, as a node that is off cannot be
      drained. It is no etcd member any more, so this deletes its node and drops
      it from the record. Its VM stays.
   4. In the `terraform` directory, destroy that VM alone:

      ```bash
      terraform plan -var-file=<tfvars> -out=remove.tfplan \
        -target='proxmox_virtual_environment_vm.controlplane["<vm_name>"]'
      terraform apply remove.tfplan
      ```

      The plan must show exactly one VM to destroy and nothing to change, or stop.

   These Terraform commands have not been tried on a real cluster.
8. Put them back in the tfvars and run `talops up`, which creates and configures
   them.

### Which machine talops acts on

The record names a node by its address, and DHCP can hand that address to another
server. So before anything is done to a node, `talops` reads the VM's SMBIOS UUID
from Proxmox over SSH and requires it to match:

- the system UUID of the Kubernetes node listed at the address
- the system UUID the machine at the address gives over Talos, if one answers

Otherwise it stops, says what answers there and leaves it alone. This covers
`up`, `reconcile` and the drains of `down`. No flag overrides it for a removal;
`talops down --skip-drain` destroys without draining, and `--allow-failed-drain`
lets `down` go on while still draining only the nodes it identified. A machine
that answers nothing is removed from the cluster but not reset: it keeps its
configuration, and after `reconcile` its VM still exists, so power it off.

`up` and `reconcile` also refuse to remove a node whose address the record gives
to a second node. They therefore need the Proxmox SSH access that `reconcile`
already uses, host keys included.

`prune-nodes`, and the clean-up at the end of `reconcile` and `up`, delete a node
only if it is NotReady and not cordoned, listed at no recorded address, and none
of the recorded or wanted VMs by its system UUID. Otherwise it is kept and named.

A VM's settings are asked from its own Proxmox host. If that host is down, they
are read from `/etc/pve` on another, which holds every host's, and the messages
say the host is down. That is done only while the Proxmox cluster has quorum, as
a copy without it may be stale; without quorum the run stops.

If the VM is gone from Proxmox but its Kubernetes node is still listed, delete
that node object (`kubectl delete node <node>`) and run again.

`reconcile` asks the same of Proxmox and of the machine before it sends a config
to one: every node it is about to reconfigure before it changes any, and each
again just before its config goes. `reconcile --plan` asks it of every recorded
node and prints which are their VMs. A new machine in maintenance mode gives its
system UUID over the same unauthenticated API that takes its first config, so it
is asked before every attempt. No match, or no answer, sends it nothing and stops
the run. The answer of a machine in maintenance mode is not authenticated: it
tells a mixed-up address from the right one, not a server that lies about itself.
A node that is off therefore stops a `reconcile` that has a new config for it:
start its VM, or take it out of the tfvars.

`upgrade` vets every node of its run before it touches the first, then each one
again before the cordon, before the upgrade, after the reboot and before the
uncordon: the machine at the address, and the Kubernetes node of the name it acts
on, must both be the VM. A failure names the nodes already upgraded and says
whether one is left cordoned.

### New configs for running nodes

`reconcile` and `up` give nodes their new configs one at a time: workers first,
then control planes, so that a change which breaks a node shows on one that
holds no etcd member. The plan lists them and says which of them reboot, as each
node itself answers a dry run. It also shows what each node says its config
changes, with a value shown only if both its name and its form are known to be
harmless, as the difference holds the cluster's keys. A node that reboots is
cordoned and drained first. A node that does not is sent its config so that Talos
refuses it rather than reboot. On Talos 1.13.4 a dry run, by `talops` or by hand, cancels a
pending `talosctl apply-config --mode=try` rollback, which keeps the config on
trial: do not run `reconcile`, `reconcile --plan` or `up` during a trial.

While a recorded node is cordoned, `reconcile` sends no new config and `upgrade`
does not start: find out why it is, and uncordon it once it is healthy. Other
runs of `reconcile` warn about it.

Before the first node, and again before each, the cluster must be able to spare
it: every other recorded node is a Ready Kubernetes node, and for a control
plane the other etcd members must keep quorum and answer with no alarm (with
fewer than three control planes, all must). A node that reboots also needs every
Longhorn volume healthy.

The next node gets its config only once the last is back, within 10 minutes: it
is its VM, Talos says it is running and ready, Kubernetes reports it Ready, after
a reboot under a new boot ID, and a control plane answers as an etcd member with
no alarm. Then it is uncordoned and Longhorn must be healthy. A change without a
reboot is judged after 75 seconds, so a fault that shows later is not caught. At
the first node that does not come back the run stops, names the nodes done and
not yet given a config, and says whether one is left cordoned. A node is recorded
as done only once it is back, so the next `reconcile` starts with it; uncordon it
yourself first if it was left cordoned, as that run sends nothing until then.

`talops reconcile --nodes <address>[,<address>]` gives new configs to those nodes
only. It does not limit nodes being added or removed.

A change of Kubernetes version belongs to `talops upgrade-k8s`: applied this way,
kubelets on workers would move before the API server. `reconcile` therefore sends
no new config, and adds no node, unless every recorded node's kubelet and every
API server run `kubernetes_version`, and also when it cannot ask them. A cluster
part way through `upgrade-k8s` runs two versions and is refused until that
upgrade is finished and the tfvars say so.

The first bootstrap of a cluster does not wait like this, as there is no health
to protect yet. So a run whose record says the cluster was never started asks
each control plane address for etcd members first, and stops before any config
if one answers, or if etcd says it was already started.

### A first start that stopped

A first start that stops after etcd was started, by Ctrl-C or the 5 minute limit,
leaves a record that says the cluster was never started, and every later run
refuses it. `talops` does not guess whether such a record is current: an old copy
of one looks the same. Check by hand, and stop at the first check that fails.
**These steps have not been tried on a real cluster.**

Use this cluster's own login for every `talosctl` command:
`--talosconfig clusters/<cluster>/secrets/talosconfig -e <address> -n <address>`.

1. Open `clusters/<cluster>/state/bootstrap-state.json` and keep a copy.
   `control_planes` must list at least one node, with its `vmid` and `ip`. If the
   file is a backup or from another machine, stop: find the current one.
2. For every node it lists, the UUID in `qm config <vmid>` (the `smbios1` line) on
   its Proxmox host must be the one `talosctl ... get systeminformation -o yaml`
   reports at its address.
3. `talosctl ... etcd members` on the first listed control plane must answer and
   list at least one member, and every member must be at the address of a listed
   control plane. Stop if it errors, lists none or lists any other.
4. No control plane may run workloads. Fetch a login into a file of its own, and
   delete the file afterwards:

   ```bash
   talosctl ... kubeconfig ./first-start.kubeconfig --merge=false
   kubectl --kubeconfig ./first-start.kubeconfig --server=https://<address>:6443 \
     get namespaces,pods,pvc -A
   ```

   Expect only the namespaces of a new cluster, created when you started it, pods
   in `kube-system` only and no volume claim. Stop at anything else, or if the API
   does not answer.
5. Set `"bootstrap_completed": true` in the record.
6. The first start had not got to the load balancer: `talops haproxy apply`. The
   control plane endpoint must resolve to it from this machine.
7. `talops reconcile --plan`: it may add nodes. Stop at any update or removal.
   Then `talops reconcile`.

### Failed drains

A node counts as drained without a drain only if it is not listed at all: every
listed node has an address in the record, no two share one, and none has the VM's
system UUID. A node whose drain fails, or cannot be attempted, stops `up`, `down`
and `reconcile` before it is reset or destroyed. A drain waits five minutes for
pods to leave (`--drain-timeout`); running the command again may be all it takes.
Nodes may be left cordoned (`kubectl uncordon <node>`), and nodes removed earlier
in the run stay removed; the error names both. `--allow-failed-drain` carries on
regardless; `--force` and `--auto-approve` do not imply it. Draining every node
for `down` can fail on a PodDisruptionBudget, such as Longhorn's on the last
replica: `down` then needs `--allow-failed-drain`, or `--skip-drain` to drain
nothing.

`talops down` and `talops up` both plan before they touch a node. If Terraform
refuses the plan, or you decline it, no node is drained or reset. `up` removes
only nodes whose VMs the plan deletes and lists them before asking; the
reconcile it runs afterwards leaves the others in the cluster and prints how to
remove each: `talops reconcile`, preceded by `kubectl delete node <node>` if its
VM is already destroyed, since a node listed for a VM that no longer exists
cannot be identified. It stops
before asking if:

- the etcd quorum, Talos or kubeconfig check fails, or the removal would leave
  no recorded control plane
- the plan deletes a control plane or worker VM that the bootstrap record does
  not list. `--destroy-unrecorded-vms` applies it anyway, with no drain or etcd
  removal for those VMs; `--auto-approve` does not imply it
- a departing node has no address in the record, or shares it with another
- a departing node cannot be proved to be its VM
- `--cluster` names another cluster than `cluster_name` in the tfvars

If a run stops after removing a node and before its VM is deleted, `up` and
`down` accept that VM on the next run and report it as already removed. That
needs a completed bootstrap and a removal that this version of talops carried out
and recorded under the same role; applying a config to the VMID again discards
it.

A dead control plane can be removed while the others answer and keep quorum. A
talops built
before this ordering drains first: rebuild it before running either command. If
an old one has left nodes cordoned, `kubectl uncordon` each.

When a refused plan blocks urgent work on another resource, plan and apply that
one with `-target`.

To destroy or replace a protected machine on purpose:

1. Back up whatever on its disk you need.
2. On a branch, delete the `prevent_destroy = true` line from that resource and
   leave `ignore_changes` in place, then run `terraform fmt`. For HAProxy the
   line covers every instance.
3. Plan with `-target` on that machine, adding `-replace` if rebuilding it, and
   read the plan before applying.
4. Restore the line as soon as the apply lands.

To stop managing a VM while keeping it running, use `terraform state rm`
instead; the guard does not apply to it.

## Clearing the devbox snippet's line-ending drift

devbox's snippet differs from the rendered template in line endings only. The
honest repair is to correct the record rather than rewrite the file, because
rewriting the file changes devbox's `instance-id` and re-runs cloud-init on
the next boot — which is the resize reboot, the one boot where the operator
most needs the box to come back exactly as it left.

Run from devbox2, not from devbox, and keep the backup until a plan confirms
the result. The `.tfstate` extensions are load-bearing: `.gitignore` matches
them on `*.tfstate` but ignores nothing named `state-*.json`, and these files
hold the whole infrastructure state including secrets — so the same runbook
written with `.json` names puts them one `git add .` away from being
committed.

```sh
terraform state pull > state-backup.tfstate

python3 - <<'EOF'
import json, sys

d = json.load(open('state-backup.tfstate'))
hits = 0
for r in d['resources']:
    if r['type'] == 'proxmox_virtual_environment_file' and r['name'] == 'dev_vm_cloud_init':
        for i in r['instances']:
            a = i['attributes']['source_raw'][0]
            fixed = a['data'].replace('\r\n', '\n')
            if fixed != a['data']:
                a['data'] = fixed
                hits += 1

# Without this the script is a no-op that still bumps the serial and pushes
# byte-identical state — which reads as a successful repair and is not one.
if hits != 1:
    sys.exit(f'expected exactly 1 CRLF rewrite, made {hits}; check the resource address')

d['serial'] += 1
json.dump(d, open('state-fixed.tfstate', 'w'), indent=2)
EOF

terraform state push state-fixed.tfstate
terraform plan   # dev_vm_cloud_init must now be absent from the plan
```

If the plan is wrong and the push has to be undone, the backup's serial is now
behind the remote's and a plain push is refused. Force it — this is the one
place that flag is correct, because the backup is known-good state that was
deliberately superseded:

```sh
terraform state push -force state-backup.tfstate
```

Then shred both files; they are full state, and they do not belong in a
working tree any longer than the repair takes:

```sh
shred -u state-backup.tfstate state-fixed.tfstate
```

This touches no Proxmox object. The file on the datastore keeps its CRLF bytes
until the next genuine template edit replaces it, at which point the
`instance-id` change happens alongside a change that was worth a reboot
anyway.

Two alternatives were considered and rejected:

- **Render CRLF from the template** (a `replace()` in the `.tftpl`) so the
  content matches state byte for byte. Zero risk and zero Proxmox mutation,
  but it contradicts the `.gitattributes` LF pin, has to be reverted later in
  a second change, and leaves a permanent wart in a file whose whole job is to
  be readable cloud-config.
- **Let the snippet be replaced.** Simplest, and it makes state and the
  datastore both correct — but it spends the `instance-id` change, and
  therefore a cloud-init re-run of `package_update`, the `users` module and
  `runcmd`, on the resize reboot of the operator's only workstation. The
  cloud-init here is idempotent day-0 config so it would most likely be
  uneventful, and "most likely uneventful" is the wrong standard for the boot
  you are relying on to come back.

## Applying a devbox memory change

`balloon: 0` means devbox's allocation is dedicated and only re-read when the
VM is fully stopped and started; a guest reboot will not pick it up. `dev_vm`
sets `reboot_after_update = false`, so an apply writes the new size as pending
PVE config, warns that a reboot is required, and leaves the VM running. Stop
and start it by hand, after checking pve5 has room for the new size. Never
apply a memory change while devbox is stopped: the provider then starts it at
the new size, with no chance to check.

`docs/devbox2-provisioning.md` §6.1 has the steps for the current change. Run
them from devbox2 (192.168.1.57), and keep the plan `-target`ed: it is what
keeps a pending `haproxy-1` snippet replacement, and the dnsmasq rollout it
arms, out of an apply that is only supposed to resize a VM.

## First use on a live cluster

Do one step at a time, and stop at anything not listed as expected.

### Only looking

1. For every node, compare `qm config <vmid>` (the `smbios1` line) on its Proxmox
   host with `talosctl -n <address> get systeminformation -o yaml`.
2. `kubectl get nodes`, `talosctl -n <every control plane> etcd status` and the
   Longhorn volumes: all nodes Ready and none `SchedulingDisabled`, every etcd
   member healthy, all volumes healthy.
3. `talosctl -n <address> get machinestatus` for every node: `running` and ready.
   A node that is not ready stops every change to the others.
4. Save an etcd snapshot and copy it to a second machine.
5. `talops infra plan`: no changes. Stop at any update, delete or replace; even an
   update can reboot a VM, the load balancer included. `up` and `infra deploy`
   refuse more than one such VM (see "One VM at a time"), but stop at one too.
6. `talops haproxy plan`: no drift.
7. `talops reconcile --plan`: every node unchanged and reported as its VM. Stop at
   BOOTSTRAP, Add, Remove or Update. Use `--plan`, not `--dry-run`: with a wrong
   record, `--dry-run` can mark the cluster as started. It changes no node, but
   rewrites local config files and pings the network from the Proxmox hosts.

### First real run

1. `talops reconcile`, only after a clean look. It changes no node, but writes the
   load balancer config without asking, so check what is served through it.
2. Leave `up` until that has gone well. Do not use `--auto-approve`,
   `--force-reconfigure`, `--destroy-unrecorded-vms` or `--allow-failed-drain`.
3. Before any config change, compare `kubernetes_version` in the tfvars with
   `kubectl get nodes`. Stop if they differ: the change would also move
   Kubernetes to the version in the tfvars. `talops` refuses this too.
4. Look at what the change contains. `talops reconcile --plan` writes the new
   config files; then, for the one worker you start with:

   ```bash
   talosctl -n <address> apply-config --dry-run --file clusters/<cluster>/nodes/node-worker-<vmid>.yaml
   ```

   For a control plane the file is `node-control-plane-<vmid>.yaml`. It prints
   the whole difference, keys included, and changes nothing, except that on
   Talos 1.13.4 it cancels a pending `--mode=try` rollback. Stop at any line you
   did not intend.
5. Send it to that worker only, with `reconcile --nodes`. Check it before the next.

### First upgrade

Control planes first, then workers: Talos does not support a worker on a newer
version than its control planes.

1. Follow `docs/talos-upgrade.md`, one version step at a time: `talops` does not
   stop a skipped version.
2. Start with the control plane with the lowest VMID.
   `talops upgrade --plan --nodes <address> --image <installer of this step>`:
   exactly one node. Always give both: without `--nodes` it takes every node, and
   without `--image` the version in the tfvars.
3. Run it without `--plan`, then do the runbook's checks for a control plane: same
   address, new version, every etcd member healthy, node Ready and not cordoned,
   same extensions, Longhorn healthy. Wait as long as the runbook says.
4. Then the other control planes, by VMID, one per run, with the same checks.
5. Workers only after every control plane is done, and by the runbook's own worker
   steps, not with `talops upgrade`. Those steps are untested: begin with a worker
   that runs no game server or database.

Stop and investigate at "cannot prove which machine this is", a quorum refusal, a
node not Ready after 10 minutes, or an unhealthy volume. After "cannot prove", do
not roll back or reset by that address.

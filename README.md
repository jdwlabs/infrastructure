# Infrastructure

[![Bootstrap](https://github.com/jdwlabs/infrastructure/actions/workflows/bootstrap.yml/badge.svg?branch=main)](https://github.com/jdwlabs/infrastructure/actions/workflows/bootstrap.yml)
[![Terraform](https://github.com/jdwlabs/infrastructure/actions/workflows/terraform.yml/badge.svg?branch=main)](https://github.com/jdwlabs/infrastructure/actions/workflows/terraform.yml)
[![License](https://img.shields.io/badge/License-PolyForm%20NonCommercial%201.0-blue)](https://polyformproject.org/licenses/noncommercial/1.0.0/)

Proxmox infrastructure for jdwlabs: Terraform for the VMs, and `talops` to provision the Talos cluster and operate the hosts outside it.

## Architecture

```mermaid
flowchart TD
    tf["terraform/ VM definitions"]
    talops["bootstrap/ talops (Go CLI)"]
    proxmox["Proxmox VE hosts"]
    vms["VMs: control plane, workers, HAProxy, GPU, dev"]
    talos["Talos Kubernetes cluster"]
    haproxy["HAProxy load balancer"]
    vllm["vLLM GPU host"]
    state["Remote state: S3-compatible object storage"]
    vault["SOPS + age vault committed to git"]
    platform["jdwlabs/platform and tenant deployment repos"]

    tf --> proxmox
    proxmox --> vms
    talops --> tf
    talops --> vms
    talos --> vms
    talops -.-> haproxy
    talops -.-> vllm
    tf --> state
    talops --> vault
    platform -->|"ArgoCD deploys workloads onto"| talos
```

`talops` reads `terraform/terraform.tfvars`, plans the VMs through Terraform, then bootstraps and reconciles the Talos cluster from the same desired state. Two hosts outside the cluster are converged by `talops` too: the HAProxy load balancer (`talops haproxy`) and the vLLM GPU host (`talops vllm`). Workloads are not declared here — they belong to `platform` and the tenant deployment repos.

## Structure

```
terraform/    Proxmox VM definitions (providers, variables, control-plane and worker nodes)
bootstrap/    Go CLI tool (talops) - cluster bootstrap, reconciliation, infrastructure management
clusters/     Per-cluster runtime state created by talops (plaintext working files are
              gitignored; the SOPS+age encrypted vault is the shared source of truth)
inference/    Serving definitions for hosts outside the cluster (vllm/serving.yaml) and
              the weekly model audit's configuration (vllm/audit.yaml)
scenarios/    Step-by-step operational runbooks and scaling-test fixtures
extensions/   Talos system extension image sources (extensions/iscsi-tools)
docs/         Architecture and operations documentation
Makefile      Top-level build, lint and test targets for talops
```

## Stack

| Component | Role | Version pinned in |
| --- | --- | --- |
| Proxmox VE | Hypervisor | not pinned here |
| Terraform with the bpg/proxmox provider | VM definitions | `terraform/providers.tf` |
| Talos Linux and Kubernetes | Cluster nodes | `terraform/terraform.tfvars.example` |
| `talops` | Go CLI that bootstraps and reconciles the cluster | `bootstrap/go.mod` |
| SOPS and age | Encrypted secrets in git | not pinned here |
| HAProxy | Load balancer in front of the cluster | not pinned here |

## Quick Start

```bash
# 1. Configure terraform
cp terraform/terraform.tfvars.example terraform/terraform.tfvars
# Edit terraform.tfvars with your Proxmox credentials and cluster settings

# 2. Set up the secret vault (SOPS + age) — see docs/secrets.md
age-keygen -o ~/.config/sops/age/keys.txt
talops secrets add-device <your-age-public-key>   # existing repo: git pull instead

# 3. Terraform remote state credentials (MinIO) — see docs/secrets.md
sops -d terraform/backend-credentials.enc.yaml   # export as AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY

# 4. Build the bootstrap tool
cd bootstrap && make build

# 5. Provision and bootstrap
./build/talops up
```

Secrets (`terraform.tfvars`, the Talos secrets bundle, `talosconfig`, and bootstrap state)
are stored as SOPS+age encrypted files committed to git and shared across machines. Terraform
state lives in a remote S3 (MinIO) backend; its credentials are vaulted in
`terraform/backend-credentials.enc.yaml` and hydrated manually. See
[docs/secrets.md](docs/secrets.md) for setup, onboarding a new device, and revocation.

## Commands

```
talops up                    Provision VMs + bootstrap cluster
talops down                  Drain + destroy cluster (do not run on the shared state, see terraform/README.md)
talops bootstrap             Initial cluster deployment
talops reconcile             Reconcile cluster with terraform.tfvars
talops reconcile --plan      Preview changes without applying
talops status                Show cluster status
talops reset                 Reset cluster state
talops prune-nodes           Delete NotReady K8s node objects not in the desired state
talops upgrade --plan        Preview a rolling Talos upgrade of every node
talops upgrade               Rolling Talos upgrade, one node at a time
talops upgrade-k8s           Upgrade Kubernetes, previewed by default (--apply to run it)
talops infra deploy          Deploy/update infrastructure (Terraform)
talops infra destroy         Destroy infrastructure
talops infra plan            Preview infrastructure changes
talops infra status          Show infrastructure state
talops infra cleanup         Remove generated Terraform files
talops haproxy status        Health of the load-balancer VM, service, config drift, and backends
talops haproxy plan          Diff rendered config against deployed, without touching it
talops haproxy apply         Push the rendered config (validated, rolled back on failure)
talops vllm status           Compare serving.yaml, the applied record and the running container
talops vllm plan             Diff the rendered Quadlet unit against the one installed, without touching it
talops vllm apply --confirm  Restart the server to match serving.yaml (health-gated, rolled back on failure)
talops vllm audit            List new Hub models that could replace the served one and file them to Jira (--dry-run files nothing)
talops secrets status        Show vault recipients and artifact state
talops secrets hydrate/seal  Decrypt vault to working files / encrypt back
talops secrets lock          Seal the vault and remove plaintext working copies
talops secrets edit          Edit a secret in $EDITOR and re-seal it (takes tfvars|secrets|talosconfig|state)
talops secrets add-device    Authorize a device's age key and re-key the vault
talops version               Print the talops version
```

## Reuse this

The licence allows noncommercial use only.

- `terraform/` - Proxmox VM definitions on any Proxmox VE host, with Terraform state on S3-compatible storage declared in the backend block of `terraform/providers.tf`. Change `terraform/terraform.tfvars.example` (endpoint, API token, node names, CPU/RAM/disk, IP and MAC plan) and the backend block (bucket, endpoint, CA), or swap the backend. Delete the VM files for machines you do not have: `gpu-node.tf`, `haproxy-node.tf`, `devbox2-node.tf`, `dev-vm-node.tf`.
- `bootstrap/` - The `talops` CLI: provision, reconcile, status, rolling upgrades and secret management for a Talos cluster described by `terraform.tfvars`. Change the cluster name, the Talos and Kubernetes pins, and the age recipients in `.sops.yaml`. Drop the `haproxy` and `vllm` subcommands if you do not run those two hosts.
- SOPS+age vault pattern - Encrypted `*.enc.yaml` files in git with `talops secrets hydrate`, `seal`, `lock` and `add-device` around them. Reusable as-is; change which artifacts are vaulted and who holds keys, per `docs/secrets.md`.
- `scenarios/` - Runbooks and scaling-test fixtures. They assume this lab's hardware, so read them as reference; `scenarios/scaling_tests/*.tfvars` are reusable Terraform fixtures if you rename the nodes.
- `inference/vllm/` - `serving.yaml` for a Quadlet-managed vLLM host plus the weekly `audit.yaml`. Change the model, the host and the audit settings, or drop `talops vllm` entirely.

## Docs

- [Architecture](docs/ARCHITECTURE.md) - components and flows of the provisioning system
- [Operations](docs/OPERATIONS.md)
- [Cluster overview](docs/cluster-overview.md)
- [Secrets setup](docs/secrets.md) - SOPS+age vault, device onboarding, revocation
- [Talos upgrade](docs/talos-upgrade.md) and [Kubernetes upgrade](docs/k8s-upgrade.md)
- [vLLM serving](docs/vllm-serving.md)
- [Terraform layer](terraform/README.md) - why the `lifecycle` guards exist
- [Runbooks and scaling tests](scenarios/)

## Demo

https://github.com/user-attachments/assets/2cd27971-e04d-49a2-a943-11a4b5760b81

Sibling repos: [jdwlabs/apps](https://github.com/jdwlabs/apps), [jdwlabs/deployments](https://github.com/jdwlabs/deployments), [jdwlabs/platform](https://github.com/jdwlabs/platform), [jdwlabs/infrastructure](https://github.com/jdwlabs/infrastructure).

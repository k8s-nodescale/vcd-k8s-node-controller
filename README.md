# vcd-k8s-node-controller

## Description

Kubernetes controller (operator) that manages worker nodes for clusters running
on VMware Cloud Director (vCD) or VMware vSphere. It owns the worker lifecycle
through `K8sWorkerPool`: creates VMs from a template, boots and joins them to the
cluster, adopts existing workers by name prefix, scales in/out, replaces drifted
workers and rolls compute-spec changes. It also manages the worker IP plan,
guest bootstrap/profile policy, capacity pre-flight and reports pool state
through `K8sWorkerPool` status. One installation serves one
platform: `vcd` or `vsphere`.

## 🔴 Safety defaults — read before pointing this at an existing cluster

> [!CAUTION]
> **The defaults are non-destructive. Every feature below can still destroy or
> recreate running workers if enabled without understanding it. Never enable a
> destructive option on a production pool "just to test".**

Deploying the Helm chart on an existing cluster does **not** create, delete,
roll, drain or recreate worker VMs/Nodes. Helm upgrades replace only the
controller Deployment; existing `K8sWorkerPool`/`K8sWorkerProfile` objects and
their workers are left alone. Destructive actions require an explicit spec
change or annotation:

| Option / action | Safe default | 🔴 When it becomes dangerous |
|---|---|---|
| `spec.rollout.strategy` | **`Manual`** | `Rolling` automatically resizes/replaces workers whose flavor differs from `spec.flavor`. Only workers annotated `k8s-nodescale.github.io/resize=allow` are touched under `Manual`. |
| `spec.reconciliation.policy` | **`Notify`** | `AutoHeal` automatically creates a VM to replace a worker whose VM disappeared. |
| `spec.profileReconcile.allow` | **`false`** | `true` allows the controller/page to replace **every** worker built from another profile, one at a time. Keep it false on an existing cluster. |
| `spec.scaleDown.deleteWorkers` | **empty** | Naming a worker drains, deletes its Node and VM, and decrements `spec.replicas`. Never list healthy production workers. |
| `spec.scaleDown.minReplicas` | **`1`** | `0` allows the pool to be emptied; every pod on the last worker is evicted. |
| `spec.scaleDown.allowLastWorker` | **`false`** | `true` (requires `minReplicas: 0`) permits removing the last worker. |
| `spec.scaleDown.force` | **`false`** | `true` skips the node-local-volume data-loss guard. |
| `spec.scaleDown.waitForPDB` | **`false`** | Default removal escalates and deletes pods after `drainTimeout` when a PDB blocks eviction; set `true` to refuse instead and require a human. |
| `spec.capacity.preflight` | **`true`** | `false` admits creates/resizes even when the platform reports no free CPU/memory/storage. |
| `spec.profileRef` | existing profile | Changing it marks workers as `ProfileDrift` and blocks scaling/deletion until profile reconcile or status bookkeeping; it does not itself recreate workers. |
| Node annotations `replace-worker=true` / `force-delete=true` | absent | `replace-worker` drains and replaces that Node's slot; `force-delete` skips the node-local-volume guard. |
| Worker annotation `k8s-nodescale.github.io/resize=allow` | absent | Opts that worker into a resize under `rollout.strategy: Manual`. |

Additional safety rules:
- Deleting a `K8sWorkerPool` CR is **blocked by default**: the cleanup finalizer
  refuses to drain or delete any worker unless the pool carries the break-glass
  annotation `k8s-nodescale.github.io/allow-pool-delete: "true"`. A blocked pool
  stays in `Terminating` with condition `PoolDeletionBlocked` and an event; no
  worker is touched. See "Deleting a K8sWorkerPool (break-glass)" below.
- Apply updated CRDs explicitly when upgrading (`helm upgrade` does not upgrade
  `crds/` in place); CRD schema changes here are additive and do not rewrite
  existing CRs.
- A worker built from the current `profileRef` is never changed by a controller
  upgrade. New bootstrap behavior applies only to newly created/recreated VMs.
- Existing clusters that omit `spec.rollout.strategy` receive the CRD default
  `Manual`; set `Rolling` only deliberately.

## Deleting a `K8sWorkerPool` (break-glass)

A normal `kubectl delete k8sworkerpool <name>` does **not** delete workers. The
controller leaves the object in `Terminating` and reports:

```text
Ready=False reason=PoolDeletionBlocked
message: pool deletion is blocked: annotate this K8sWorkerPool with k8s-nodescale.github.io/allow-pool-delete=true to allow the controller to drain and delete its workers; no worker was touched
```

To intentionally delete a pool and all its workers, set the annotation first —
preferably before deleting, or on the Terminating object:

```bash
kubectl annotate k8sworkerpool <name> \
  k8s-nodescale.github.io/allow-pool-delete=true --overwrite
kubectl delete k8sworkerpool <name>
```

The controller then drains and deletes the workers one by one, removes the
finalizer and the object disappears. Annotating an already-Terminating pool
lets the blocked deletion resume. This annotation is the **break-glass** action;
do not add it to production pools in Git manifests. To protect the CRD itself
and prevent even the delete request, configure the Kyverno admission policy from
`docs/kyverno-admission-policy.md`.

## Features

1. `K8sWorkerPool` and `K8sWorkerProfile` CRDs for declarative worker pool and
   OS/runtime profile management.
2. Scale-out: creates worker VMs from the selected template, configures disks,
   joins them with a bootstrap token and ready Node reporting.
3. Adoption of existing workers by `<namePrefix>-wrk-*` without recreating them.
4. Scale-in: cordon, PDB-aware drain, volume-detach wait, Node delete, VM delete
   and address release, with `minReplicas`, last-worker, node-local-volume and
   break-glass finalizer guards.
5. Named removal and replacement via `scaleDown.deleteWorkers` and the
   `k8s-nodescale.github.io/replace-worker` annotation.
6. IPAM aware of Terraform's `ip_plan`: reservations, address windows, ledger
   persistence, `vmIPOffset`, explicit `ipPlan.gateway` (first host by default)
   and filling freed slots in numeric order.
7. vCD provider on `govcd`: catalog templates, paravirtual SCSI disks, org
   network NIC, guest customization and cloud-init.
8. vSphere provider: disk bus/unit addressing, `coresPerSocket`, placement and
   optional per-pool host pinning.
9. Guest bootstrap and profile policy: containerd, pinned Kubernetes packages,
   apt/containerd mirrors, CA bundle, NTP, timezone, SSSD/domain auth config,
   sudoers/access groups, cri-tools/crictl config, sysctls, kernel modules and
   `join.labels`/`join.taints`.
10. Drift detection and reconciliation: `Notify` or `AutoHeal` with retry budget;
    missing workers stay reserved as `Missing`.
11. Capacity pre-flight: parks work as `Queued` when the platform has no free
    CPU, memory or storage instead of failing a create halfway.
12. Rolling compute-spec changes: resizes or replaces workers within
    `rollout.maxUnavailable`.
13. Optional management UI served by the controller chart.
14. Helm chart with CRDs, RBAC, platform credentials Secret, guest-policy
    bootstrap and one-platform-per-installation validation.

## Installation

One installation serves one platform (`vcd` or `vsphere`); changing the platform
requires a separate installation.

The chart defaults the controller Deployment to the control plane even when
installed without Ansible: `nodeSelector: node-role.kubernetes.io/control-plane`,
the matching `NoSchedule` toleration, required `podAntiAffinity` across
hostnames, and `priorityClassName: system-cluster-critical`. Override them in
values only when a cluster uses different control-plane labels/taints.

### a) Terraform-managed cluster

For a cluster bootstrapped by Terraform, enable the `node_controller` block in
the module's tfvars: it installs the chart/CRDs, creates the platform Secret and
can create the initial `K8sWorkerPool`. See the [`tf-vcloud-k8s` repository](https://github.com/werton13/tf-vcloud-k8s),
the `node_controller` block in `example.tfvars` and the "Optional nodescale
worker controller" section in its README. The vSphere Terraform repository
`k8s-priv-bootstrap-tf-vsphere` uses the same `node_controller` block.

Once the controller is enabled, manage worker count and flavor through the
`K8sWorkerPool` CRD, not through Terraform worker settings.

### b) Existing cluster with Helm

Install credentials and the release in `nodescale-system`:

```bash
# 1. secret with platform access (vCD discrete keys, not INI)
kubectl -n nodescale-system create secret generic vcd-credentials \
  --from-literal=url=https://iaas.cloud.mts.ru/api \
  --from-literal=user=admin --from-literal=password='***' \
  --from-literal=org=Kub_cluster --from-literal=vdc=Kub_cluster-VDC \
  --from-literal=insecure=true

# 2. chart
helm repo add vcd-nodescale https://k8s-nodescale.github.io/vcd-k8s-node-controller
helm repo update
helm install vcd-nodescale vcd-nodescale/vcd-nodescale \
  -n nodescale-system --create-namespace \
  --set platform=vcd
```

For vSphere, create `vsphere-credentials` with `url`, `user`, `password` and
`insecure` keys, then install with `--set platform=vsphere` and set
`vsphere.folderRoot` to the allowed VM folder root.

### Create the initial CRs with nodescale-crgen

Run on the **highest-numbered worker** (for workers `wrk-01` ... `wrk-05`, run on
`wrk-05`) so `replicas` and `vmIPOffset` are anchored after the last worker:

```bash
kubectl debug -q --profile=general node/<cluster>-wrk-05 -it \
  --image=docker.io/werton13/nodescale-crgen:latest \
  -- /nodescale-crgen \
       --provider vcd \
       --template Ubuntu-24.04-ENG-Server \
  > nodescale-manifest.yaml
```

Use `--provider vsphere` for a vSphere cluster; clusters without internet access
can pull the image from `sregistry.mts.ru/k8s-nodescale/nodescale-crgen:latest`.
The output contains `K8sWorkerProfile` and `K8sWorkerPool` YAML; warnings are
written as `#` comments at the end.

Before `kubectl apply -f nodescale-manifest.yaml`, review and update:

- `spec.vcd.*` or `spec.vsphere.*` placement fields — the generated values are
  from `example.tfvars` and must be replaced with this cluster's values (the
  warning comment lists the fields).
- `spec.flavor.template` — must match the cluster's VM template.
- `spec.capacity`, `spec.reconciliation`, `spec.profileReconcile` and
  `spec.scaleDown` — omitted to use controller/CRD defaults; add them when the
  existing pool uses non-default values (for example `capacity.cpuPerCore` on
  vSphere).
- Profile fields — derived from the guest; compare the generated profile with
  the controller-produced profile conventions before applying.

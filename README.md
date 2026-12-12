# vcd-k8s-node-controller

A Go Kubernetes controller (operator) that scales **worker nodes** for Kubernetes
clusters running on **VMware Cloud Director (vCD)**.

This repository is intentionally **separate** from the Terraform module
`tf-vcloud-k8s-module`. Terraform performs the initial cluster bootstrap; this
controller owns worker scaling afterwards (see the ownership decision in the
design doc).

## Status

**1.0.0 is the first production-ready build.** The worker lifecycle, the
management page, the capacity snapshot and the address windows are signed off and
verified on a dev cluster (vCD, NSX-V): adding a replica to a `K8sWorkerPool`
creates a VM, lays out and grows its disks, boots the guest, joins it to the
cluster and reports it Ready - about five minutes per worker.

**1.1.0** adds the vSphere provider, the one-platform-per-installation rule and
the installation-wide guest policy (NTP, CA bundle, security sysctls, kernel
modules and containerd), so a controller-made worker can boot the same way as a
Terraform + cloud-init + Ansible one. See
[Guest policy](#guest-policy-containerd-and-the-ca-bundle).

**1.1.1** adds `vsphere.host`: a pool can pin its workers to the host the
Terraform tfvars names (`vsphere.esxi_host_name`), for a cluster whose hosts each
have their own switch and publish the worker port group on one of them.

### How work lands from here

One branch per feature, cut from `main`, named for what it delivers
(`vsphere-provider`, `admission-webhook`, ...). A feature is merged into `main`
only when it is complete and has been tested on the dev cluster; `main` stays the
released baseline, and no half-finished feature is committed to it. Releases are
tagged from `main` (`v1.0.0`, ...), and the chart on GitHub Pages is built from
that tag.

Implemented:

- `K8sWorkerPool` CRD (`k8s-nodescale.github.io/v1alpha1`) + generated deepcopy/CRD.
- `ipam` allocator aware of Terraform's `ip_plan` (gateway, VIPs, masters, DVM,
  explicit reservations). Worker names are derived from the address ordinal and
  existing VMs are adopted into the ledger on every pass, so a lost status can
  never produce a duplicate name or IP.
- `cloud/vcd` provider on `govcd`: create VM from a catalog template, grow the
  system disk when `flavor.osDiskGB` asks for it, paravirtual SCSI data disks,
  IP-assigned NIC on the org network, guest customization with the rendered
  cloud-init payload. `DeleteVM` powers the VM off and removes it together with
  its disks; it is idempotent.
- Scale-in: lowering `spec.replicas` removes the highest-ordinal worker, while
  `spec.scaleDown.deleteWorkers` and the `k8s-nodescale.github.io/replace-worker`
  annotation remove a worker **by name**. Every removal is cordon -> ingress-pool
  removal -> PDB-aware drain (eviction API, escalating past a stuck budget once
  `drainTimeout` is spent) -> volume-detach wait -> Node delete
  -> VM delete -> address release, bounded by `scaleDown.drainTimeout` and
  guarded by `minReplicas` (a floor on workers able to serve, so a `Missing`
  slot cannot make the pool look bigger than it is) and a node-local volume
  check. See
  [Scale in](#scale-in--removing-a-worker).
- Ingress pool membership: workers are added to the NSX-V edge pool once Ready
  and removed before the drain starts (`ingressPool.type/name/port/edge`).
- Guest bootstrap (`internal/cloudinit`) in two stages, because vCD runs the
  customisation script in a phase it can fail the VM in:
  - **preCustomization** writes only what vCD's own network step needs (netplan,
    NoCloud seed) and keeps the interface up, so the phase cannot stall;
  - **postCustomization** prepares the data disks (`/var`, `/var/lib`) and bumps
    the cloud-init instance epoch; vCD's reboot then pays for the move.
  Neither phase reboots or exits non-zero - a failing phase is terminal for the
  VM - and each stage records its result in `/etc/vcd-stage/state`.
- Boot work is done by two marker-guarded systemd units: `k8s-node-prereqs`
  (swap, modules, sysctl, containerd, pinned `pkgs.k8s.io` packages) and
  `k8s-node-join` (layout gate, wait for the API, bounded `kubeadm join`), both
  `Restart=on-failure`. A `vcd-ensure-layout` unit mounts the data disks where
  the spec says before either runs, and `vcd-verify-layout` refuses to run apt
  or `kubeadm join` on a guest whose `/var` move did not take effect.
- Every join prerequisite, so a created VM needs no manual cluster surgery: a
  bootstrap token (`bootstrap-token-<id>`), the matching `jws-kubeconfig-<id>`
  signature in `kube-public/cluster-info` (kubeadm 1.35 refuses token discovery
  without it) and the CA pin computed the way kubeadm does it - `sha256` of the
  CA **public key**, not of the certificate.
- Readiness: `Provisioning` -> `Joining` -> `Ready` from the real Node objects;
  allocatable CPU/memory, kubelet version, and `Ready=True/Converged` once every
  requested worker is Ready.
- `join.labels` and `join.taints` are patched onto the Node once it is Ready,
  including labels with an empty value such as
  `node-role.kubernetes.io/worker`, so nothing about labels is baked into
  user-data.
- Exactly one status write per pass, with conflicts treated as "retry next
  pass". Two writes per pass used to make the controller fight its own
  resourceVersion and never converge.
- Drift and reconciliation policy: a worker whose VM disappears keeps its slot
  (same name, address reserved) as `Missing` and is reported; `AutoHeal` instead
  recreates it in place with a bounded retry budget. See
  [Drift and the reconciliation policy](#drift-missing-workers-and-the-reconciliation-policy).
- `scaleDown.allowLastWorker` with `scaleDown.minReplicas: 0` empties the pool
  (refused on the controller's own node and on node-local volumes), and the chart
  exposes `replicaCount`, `nodeSelector`, `tolerations`, `affinity`,
  `priorityClassName` and `dnsPolicy` so the controller can live on the control
  plane.
- Capacity pre-flight: before a create or a resize the controller reads the
  vDC's free CPU, memory and storage and parks work that cannot fit as `Queued`
  with reason `NoResourceAvailable`, retrying as capacity appears instead of
  letting vCD fail a create halfway. See
  [When the vDC is full](#when-the-vdc-is-full).
- Rolling compute-spec changes: `spec.flavor` is the desired shape and
  `status.nodes[].flavor` the observed one; a mismatch drives the worker through
  cordon -> pool out -> drain -> power off -> resize -> power on -> Ready ->
  uncordon, resumable from `status`, bounded by `rollout.maxUnavailable`. A
  change vCD cannot apply in place - a shrink, or another `flavor.template` -
  replaces the worker instead: the same drain, then delete and create again under
  the same name and address. See
  [Rolling compute-spec changes](#rolling-compute-spec-changes).

Not implemented yet:

- NSX-T ingress pools (`ingressPool.type: nsxt` is rejected with a clear event;
  the node is still drained and deleted, but its pool member must be removed by
  hand). On vSphere the field is ignored entirely, silently - the planned
  optional HAProxy workflow is not written yet, so a pool that sets
  `ingressPool` there is a declaration, not a promise.
- Automatic repair of a worker that is `Failed`: it is reported and kept, and
  a `Failed` drain is not retried for you. A VM that boots but never joins is
  parked by `spec.provisioning.timeout` with the VM kept.
- Token renewal for joins that outlive `join.tokenTTL`; the token of a finished
  join is left to expire on its own, and its JWS entry with it. A failed create
  now revokes its token (the earlier leak left one usable credential per failed
  attempt), and every published JWS entry is read back before the join command
  is handed to the guest.

## The K8sWorkerPool resource

One `K8sWorkerPool` describes the worker set of a single cluster. You own
`spec`; the controller owns `status`.

`spec`:

| Field | Required | Meaning |
| --- | --- | --- |
| `replicas` | yes | Desired number of workers. |
| `namePrefix` | yes | DNS-safe prefix. Nodes are named `<prefix>-wrk-NN`, where `NN` is the ordinal of the worker address in `ipPlan`. |
| `bootstrap.osUser` | no | Guest account created by vCD guest customization. |
| `bootstrap.osPasswordHash` | no | `/etc/shadow` hash, not a plain password. |
| `bootstrap.sshAuthorizedKey` | no | Public key installed for `osUser`. |
| `bootstrap.sshAuthorizedKeysRef` | no | `kind` (`ConfigMap`/`Secret`), `name`, `key`, `namespace` (defaults to the controller's) - a store holding public keys, one per line; added to `sshAuthorizedKey`, duplicates dropped, blank and `#` lines ignored. Rotate a key in the store without editing the pool. The keys still travel in the guest user-data (that is how cloud-init installs them), so this keeps them out of a widely readable CR, not off the VM. A missing object or key fails the create, naming this field. |
| `bootstrap.nicName` | no | Guest NIC name (`ens192` on the Ubuntu template). |
| `bootstrap.sshAllowedSources[]` | no | Extra sshd `AllowUsers` patterns for the workers, e.g. `*@10.99.96.64/26`. The image ships a restrictive `AllowUsers` line; these are appended to it exactly like the Terraform baseline appends `allowed_ssh_ips`. Empty takes the installation default (`bootstrap.defaults.sshAllowedSources`), which is how the Terraform modules pass `os_config.allowed_ssh_ips` once for the whole cluster instead of repeating it in every pool. |
| `bootstrap.dns` | no | Resolvers written into the guest. |
| `bootstrap.k8sVersion` | no | Full apt version pinned in the guest, e.g. `1.35.9-1.1`. |
| `bootstrap.k8sMinorRepo` | no | `pkgs.k8s.io` minor repo, e.g. `v1.35`. |
| `bootstrap.criToolsVersion` | no | Apt version of `cri-tools` (the package that ships `crictl`), e.g. `1.35.0-1.1`. The Terraform baseline installs the release matrix's version; empty installs whatever the Kubernetes apt source carries. |
| `bootstrap.ntpServers[]` | no | chrony sources, each written as `server <host> iburst` in a marked block of `/etc/chrony/chrony.conf`. Empty keeps the image's sources; the installation default applies when the chart sets one. |
| `bootstrap.caBundleRef` | no | `{kind, name, namespace, key}` of a ConfigMap (default) or Secret holding the PEM bundle to trust in the guest. Usually inherited from the installation, see [Guest policy](#guest-policy-containerd-and-the-ca-bundle). |
| `bootstrap.sysctls` | no | Extra kernel parameters, written to `/etc/sysctl.d/99-zzz-nodescale.conf` (last in name order, so they win) and applied with `sysctl --system`. The Kubernetes-required ones are always written. The guest reads every configured key back afterwards and logs a warning when one is not live, which is what a parameter of an unloaded module looks like. |
| `bootstrap.kernelModules[]` | no | Modules loaded and persisted in `/etc/modules-load.d/nodescale.conf` before the sysctls apply. A parameter whose module is missing is skipped by `sysctl --system` without an error, so a `nf_conntrack` key needs its module here; the guest warns when a configured key is not live. A failed `modprobe` is logged, never fatal. |
| `bootstrap.containerd` | no | Site part of the runtime config: `sandboxImage`, `mirrors` (`{host: [endpoint,...]}`), `insecureSkipVerify`, and `configRef` as a full-file escape hatch. See [Guest policy](#guest-policy-containerd-and-the-ca-bundle). |
| `flavor.cpus` / `flavor.memoryMB` | yes | VM shape. |
| `flavor.osDiskGB` | no | Grows the cloned template's system disk (bus 0/unit 0) before the first power-on. Terraform nodes use `disks_config.osdisk.sizegb`; a clone without this keeps the template size (10 GB on the current Ubuntu template). A smaller value replaces the worker (see [Rolling compute-spec changes](#rolling-compute-spec-changes)). |
| `flavor.template` | no | Image to clone: a vCD catalog item, or on vSphere a VM name or inventory path (e.g. `noble-template_1.1.0_k8s`). Must expose `disk.EnableUUID`. Another value replaces the worker: a different image is a different VM. |
| `flavor.disks[]` | no | Data disks: `sizeGB`, `mount` (`/var`, `/var/lib`), `busType`, `busNumber`, `unitNumber`, `storageProfile`. Mirrors Terraform `diskw1` / `diskw2`, but `busNumber`/`unitNumber` must match the controllers the image actually has, not the Terraform variable: `govc device.info -vm <worker>` shows the controller's `BusNumber` and each disk's `UnitNumber` (the reference image has one paravirtual SCSI controller on bus 0, so its data disks are bus 0, units 1 and 2). A mismatch is read as drift and starts a resize. |
| `provider` | no | Platform that runs the workers: `vcd` or `vsphere`. Empty means the platform this installation serves, which is the normal case because one installation serves one platform; a value naming the other platform is refused with `InvalidSpec`. See [Platform providers](#platform-providers). |
| `vcd.org` / `vcd.vdc` / `vcd.vapp` / `vcd.orgNetwork` | yes* | Placement of the VM. Required when `provider` is `vcd`. |
| `vcd.catalog` / `vcd.catalogOrg` | no | Catalog holding the template (defaults to the controller org). |
| `vsphere.cluster` | yes* | Compute cluster the pool runs in (e.g. `mskdev`). Its hosts are the pool's capacity: a worker is never placed on a host of another cluster. Required on a vsphere installation. |
| `vsphere.datastore` | yes* | Datastore holding the worker disks; also the storage the capacity pre-flight reads. |
| `vsphere.folder` | yes* | VM folder the workers are cloned into. It must be at or below the installation's `vsphere.folderRoot` when one is configured. |
| `vsphere.network` | yes* | Port group the worker NIC is attached to. |
| `vsphere.host` | no | Pins every worker of the pool to one ESXi host of `vsphere.cluster`. Empty (the normal case) lets vCenter place each clone. Set it where the port group exists on one host only - a lab whose hosts each have their own switch; the same host the Terraform `vsphere.esxi_host_name` names. A host outside the cluster is refused. |
| `vsphere.datacenter` | yes* | vCenter datacenter, e.g. `MSK_Dev_DC`. Required: it is part of where the pool lives, like the cluster and the datastore, and there is no process-wide default to disagree with. |
| `vsphere.resourcePool` | no | Resource pool inside the cluster. Empty means the root pool of the cluster. |
| `ipPlan` | yes | Mirrors Terraform's `ip_plan`: `cidr`, `vmIPOffset`, `dvmOffset`, `kubeapiLB`, `ingressLB`, `lbNodeOffset`/`lbNodeCount`, `mNodeOffset`/`masterCount`, `wNodeOffset`, `nodeCount`, `reserved[]`. Every offset is relative to `vmIPOffset`: `address = prefix + vmIPOffset + offset`. Workers are allocated from `vmIPOffset+wNodeOffset` upwards. |
| `join.endpoint` | no | Control-plane address, `host:port` of the API VIP. |
| `join.tokenTTL` | no | Lifetime of the per-VM bootstrap token (default `1h`). |
| `join.labels` / `join.taints` | no | Pool-wide, applied to every Ready worker (`taints` in `key[=value]:Effect` form). |
| `ingressPool` | no | `type` (`nsxv`/`nsxt`), `name`, `port`, `edge`. One pool per pool object. `port` is the **node port** the pool forwards to, not the virtual-server port; `edge` is the NSX-V edge gateway that owns the pool. Workers are added when they turn Ready and removed before a drain; see [Ingress pool membership](#ingress-pool-membership). |
| `scaleDown.minReplicas` | no | Floor for the workers that can serve traffic (default `1`). A removal that would leave fewer is refused. Writing off a `Missing` slot takes nothing out of service, so the floor never blocks that cleanup. `0` disables the floor. |
| `scaleDown.drainTimeout` | no | Budget for cordon+drain of one worker (default `10m`), and for the drain a rollout performs. When it expires the removal escalates past a blocking PodDisruptionBudget: the pods left on the node are deleted, the budget is named in `status`, and the removal continues with a fresh budget. |
| `scaleDown.waitForPDB` | no | Refuse to bypass a PodDisruptionBudget (default `false`). With `true` a drain that cannot finish within `drainTimeout` parks the worker `Failed` and keeps its VM for a human instead of escalating. A rollout drain honours the same switch: the roll pauses with a `RolloutBlocked` warning and the worker untouched. |
| `scaleDown.deleteWorkers[]` | no | Worker names to remove regardless of their position. Each entry is drained and deleted, then removed from this list and `spec.replicas` is decremented so the worker is **not** recreated. |
| `scaleDown.force` | no | Skip the node-local volume guard. Per-node override: annotation `k8s-nodescale.github.io/force-delete=true`. Never bypasses a PodDisruptionBudget on its own and never skips the detach wait. |
| `scaleDown.allowLastWorker` | no | Permit a request that leaves the pool with zero workers. Needs `scaleDown.minReplicas: 0`; a higher floor is rejected as `InvalidSpec` instead of accepting a flag that could never be honoured. Refused anyway on the worker the controller runs on and on node-local volumes. |
| `reconciliation.policy` | no | `Notify` (default) or `AutoHeal`. What happens when a worker's VM disappears outside the controller. |
| `reconciliation.autoHealRetries` | no | Recreations AutoHeal attempts for one slot before parking it as `Failed` (default `3`). |
| `reconciliation.autoHealBackoff` | no | Minimum time between two AutoHeal attempts for the same slot (default `2m`). |
| `rollout.strategy` | no | `Rolling` (default) applies `spec.flavor` automatically; `Manual` only to workers annotated `k8s-nodescale.github.io/resize=allow`. |
| `rollout.maxUnavailable` | no | How many workers may be out of service at once during a roll (int or percentage, default `1`). PDBs are the real brake. |
| `rollout.order` | no | `Descending` (default, highest ordinal first) or `Ascending`. |
| `rollout.pauseOnFailure` | no | Stop the roll when a worker does not come back (default `true`). |
| `rollout.readyTimeout` | no | How long a resized worker may take to become Ready (default `10m`). A recreated worker bootstraps from scratch and is bounded by `provisioning.timeout` instead. |
| `provisioning.timeout` | no | How long a VM may run without its Kubernetes Node before the worker is parked as `Failed` (default `15m`). The VM is kept for inspection and the pool reports `Ready=False`/`WorkerFailed`; a registration that arrives later still promotes the worker to `Ready`. |
| `capacity.preflight` | no | Read the vDC's free capacity before a create or a resize and park work that cannot fit (default `true`). See [When the vDC is full](#when-the-vdc-is-full). |
| `capacity.cpuMhzPerCore` | no | MHz per vCPU used for the CPU estimate when the vDC does not report its own speed to the controller account (default `2000`). The admin view of the vDC is read once; a tenant account that cannot read it falls back to this number. |
| `capacity.cpuPerCore` | no | How many vCPUs the pre-flight lets one **physical** core carry, where the platform reports physical capacity (vSphere). `1` (default) charges a worker its whole vCPU count in core speed, `2` charges half of it. Ignored where the limit is a quota (vCD), and `status.capacity.cpuPerCore` is published only on a physical model, so the page never shows an assumption that does not apply. See [Overcommitting CPU](#overcommitting-cpu-where-the-limit-is-physical-vsphere). |

#### Platform providers

The controller talks to a platform through a narrow contract (`internal/cloud`):
`WorkerCompute` (list, read, create, delete, power, resize),
`CapacityReader`, and the optional `PoolMembership`. A `Factory` binds a
provider to one pool's `Placement`, so no call carries a vApp or network name
and the platform is a property of the pool, not of the process.

The installation picks the implementation: `platform` is a mandatory chart
value, exactly one factory is registered in the process, and `spec.provider`
may only agree with it (or stay empty). One installation serves one platform.

**`vcd`** - `internal/cloud/vcd` authenticates lazily, once, on the first vcd
pool, and hands out a provider per pool, bound to `spec.vcd`. The vApp is the scope of the pool;
the template comes from a catalog and the guest is customised by vCD (network,
hostname, credentials) with this controller's initscript running in its two
customization phases.

**`vsphere`** - `internal/cloud/vsphere` clones `spec.flavor.template` into
`spec.vsphere.folder`, in the named compute cluster, with the disks on the
named datastore. The controller account is not granted guest customization
(`VirtualMachine.Provisioning.Customize`), so the guest is configured the way
the Terraform module does it: the rendered cloud-config goes into
`guestinfo.userdata` and a network document into `guestinfo.metadata`, both
recursively base64 with the matching `.encoding` key, which is what cloud-init's
VMware datasource reads on the first boot. Nothing is uploaded to a datastore
and no agent runs inside the guest - the user-data itself writes netplan,
grows the disks and joins the cluster. A clone gets a regenerated MAC address;
a copied one would collide on the port group.

What the controller knows about a worker it created is recorded in the VM
annotation as JSON (`{"apiVersion":"nodescale.k8s/v1","metadata":{...},
"ip":"...","template":"..."}`) - the identity it was created with, the image it
was cloned from and the address it was given, because a guest that never boots
never reports an address either. Any other annotation (a human note, a VM
Terraform created) is not ours and is left alone, which is what lets a
Terraform-created worker be adopted by name without being rewritten. The VM id
is the vSphere managed object id, so `status.nodes[].providerID` is a bare
moRef value, not a URN.

The scope of a vSphere pool is its folder, the way a vApp is for vCD: VMs are
listed recursively below it and filtered by `namePrefix`, so the shared lab
folder that also holds the control plane and the deployment VM is not a
problem. The installation's `vsphere.folderRoot` is the boundary: a pool that
names a folder outside it is rejected before the first API call.
`spec.vsphere.datacenter` is required, because the datacenter is part of the
pool's placement rather than of the controller configuration.

Capacity is read in the terms of the same block the create uses: compute is the
named **compute cluster** - its hosts only, with the hosts in maintenance mode
or disconnected left out - and storage is the named **datastore**, reported as
the default profile. A host of another cluster is not a candidate for a worker,
so counting it would report room the pool cannot use. `spec.capacity.cpuMhzPerCore`
falls back to the host clock speed vCenter reports instead of the 2 GHz vCD
assumption.

Ingress-pool membership is a separate optional interface rather than part of the
main compute contract, because not every platform has a pool the controller can
reach. The vCD provider implements it for NSX-V; NSX-T is refused with
`ErrPoolNotConfigured`. On vSphere nothing implements it today, and the field is
therefore ignored - see [Ingress pool membership](#ingress-pool-membership) for
what the field promises and `docs/ingress-pool-contract.md` for the planned
optional HAProxy workflow.

`status`:

| Field | Meaning |
| --- | --- |
| `observedReplicas` | Worker **slots** the controller knows about: VMs that exist, slots whose VM disappeared and stay reserved (`Missing` / parked `Failed`), and slots waiting for capacity (`Queued`). |
| `ledger.nextIndex` / `used[]` / `free[]` | Address book. `used` holds every allocated worker IP; addresses of deleted VMs are never released automatically. |
| `nodes[]` | Per worker: `name` (the VM name in the platform), `nodeName` (the Kubernetes Node object name, lower case - the only name the controller passes to the Kubernetes API), `ip`, `providerID` (the VM id in the platform: `urn:vcloud:vm:...` on vCD, the managed object id on vSphere), `phase`, `cpu`, `memoryMB`, `diskGB`, `k8sReady`, `kubeletVersion`, `message`, `deleteStartedAt`, `flavor` (what the VM actually runs with, template included, read back from the platform), `healAttempts` / `healLastAttempt` (the AutoHeal budget), `resize` (the per-worker rollout step: `phase`, `recreate`, `drainStartedAt`, `message`), `provisioningStartedAt` (when the watchdog clock started for a VM that has no Node yet), `bootstrapTokenID` (the token kept alive until the join, then revoked; never the secret half). `message` is where a blocked removal explains itself (the PDB, the attached volume, the local PV). |
| `rollout` | `phase` (`Idle`, `Progressing`, `Paused`, `Queued`), `message` (why a roll is waiting, e.g. the capacity it needs), `targetFlavor`, `workersTotal`, `workersDone`, `currentWorker`, `lastError`, `startedAt`. |
| `conditions[]` | `Ready`, with reason `Converged` (`3/3 workers Ready`), `Progressing` while a worker is not Ready yet, `WorkerMissing` when a slot lost its VM, `WorkerFailed` when a worker is parked (drain timeout, exhausted AutoHeal, or no Node within `provisioning.timeout`), `LastWorkerProtected` / `WorkerHostsController` on a refused emptying, `RolloutInProgress` while a roll holds the pool, `RollingOut` while a worker is being replaced or resized (`2/3 workers Ready, rollout in progress (pool-wrk-03)`), `NoResourceAvailable` when workers are queued for vDC capacity, plus `ScaleUpFailed`, `ScaleDownFailed`, `RolloutFailed` and `InvalidSpec` on errors. |

Phases: `Provisioning` (VM created, Node not registered yet) -> `Joining` (Node
registered, not Ready) -> `Ready`. Removal uses `Draining` (cordon, pool
removal, pod eviction) -> `Deleting` (detach wait, Node and VM deletion).
`Resizing` marks a worker inside a rollout. `Queued` means the slot is reserved
but the vDC has no room for the VM yet: no VM, no Node, no token, retried every
pass. `Missing` means the VM disappeared outside the controller and its slot is
reserved; `Failed` means the drain hit `drainTimeout` (VM kept), AutoHeal
exhausted its attempts, or no Node appeared within `provisioning.timeout` (VM
kept).

Two complete objects, one per platform, with every value traced back to
where it can be read, live in
[Writing a K8sWorkerPool for an existing cluster](#writing-a-k8sworkerpool-for-an-existing-cluster).
In short: `spec.vcd` and `spec.vsphere` are alternatives, `spec.ipPlan` mirrors
Terraform's `ip_plan`, and `spec.provider` is optional because one installation
serves one platform.

## The K8sWorkerProfile resource

A pool can carry its OS/runtime declaration inline (`spec.bootstrap`) or name a
cluster-scoped **K8sWorkerProfile** in `spec.profileRef`. The profile is the
one bundle every worker of the pool is built from: OS user, password hash and
SSH keys, sshd allow list, NIC name, DNS, NTP, the exact Kubernetes and
containerd versions, the Kubernetes apt source and its keyring, containerd's
sandbox image and registry mirrors, the apt mirror, sysctls and kernel modules.

```yaml
apiVersion: k8s-nodescale.github.io/v1alpha1
kind: K8sWorkerProfile
metadata:
  name: nscl-test-avntg-os-k12815-c1712-1f92073d
  annotations:
    k8s-nodescale.github.io/profile-summary: >-
      k8s 1.28.15-1.1 · containerd 1.7.12-0ubuntu4 · pause 3.5 ·
      apt nexus/ubuntu-noble · mirrors 8 · sysctls 1 · modules 1
spec:
  osUser: kuberadm
  # Optional, and declared so the account does not depend on creation order:
  # the Terraform cloud-init passes the same ids and GECOS.
  osUserUid: 1002
  osUserGid: 1003
  osUserGecos: cluster admin
  osPasswordHash: "$6$..."
  sshAuthorizedKey: "ssh-ed25519 ..."
  sshAllowedSources: ["*@10.99.96.0/26"]
  nicName: ens192
  dns: [10.74.64.91, 10.73.1.45]
  ntpServers: [10.99.6.3, 10.97.6.3]
  k8sVersion: 1.28.15-1.1
  k8sMinorRepo: v1.28
  criToolsVersion: 1.28.0-1.1
  k8sAptSource: https://nexus.example/repository/k8s.core.stable.v1.28
  k8sAptKeyUrl: https://nexus.example/repository/hosted-repokeys/...gpg
  containerd:
    version: 1.7.12-0ubuntu4
    sandboxImage: k8s.gcr.io/pause:3.5
    insecureSkipVerify: true
    mirrors: {docker.io: ["http://central-mirror.example"]}
  apt: {mirror: "https://nexus.example/repository/ubuntu-noble"}
  sysctls: {net.netfilter.nf_conntrack_max: "2621440"}
  kernelModules: [nf_conntrack]
```

**The spec is immutable.** A CEL rule on the CRD (`self == oldSelf`) rejects
any edit, because changing a bundle in place would silently change the meaning
of every worker already built from it. A new declaration is a new object; the
name carries the versions and a hash of the full content:

```
<cluster>-os-k<k8s digits>-c<containerd digits>-<hash8>
nscl-test-avntg-os-k12815-c1712-1f92073d
```

The readable part is what an operator needs (Kubernetes and containerd
versions); the hash ties the name to every other field (mirrors, sysctls,
modules, apt mirror). `profile-summary` is generated by the bootstrap and shown
by the management page.

**The pool references it by name** (`spec.profileRef`). When a ref is set, the
profile replaces `spec.bootstrap` entirely - there is no three-way merge - and
references inside the profile resolve in the controller's namespace, because
the profile is cluster-scoped. Pools without a ref keep the old inline
behaviour, so existing installations keep working.

**Drift, block, reconcile.** Every worker records the profile name and revision
it was built from (`status.nodes[].profile`/`profileRevision`). When they differ
from the pool's current profile:

- the pool reports `ProfileDrift=True` and `Ready=False/ProfileDrift`;
- scaling, healing and rollouts are **blocked** - creating or removing a worker
  would mix two OS declarations;
- the page shows the drift banner, and offers the reconcile only when the pool
  itself allows it (below).

Reconcile is explicit and one worker at a time: the controller cordons and
drains a worker, deletes its VM and Node, recreates it in the same slot with the
same name and address from the current profile, waits for it to settle, then
moves to the next. The order is `spec.rollout.order` (`Descending` unless the
pool says `Ascending`), the same rule a rolling resize uses - the profile
reconcile does not invent a second one. Nothing is replaced automatically. A
ref change therefore never redeploys a worker by itself.

**The request names the profile it was approved for.** The
`k8s-nodescale.github.io/profile-reconcile` annotation carries the profile name
the page wrote, not a timestamp. If `spec.profileRef` moves to another profile
while the request is pending or running, the controller stops, drops the
request and reports `Ready=False/ProfileReconcileTargetChanged` naming both
profiles: a replacement approved for one OS declaration is never applied to
another. Start the reconcile again when the new declaration is the one meant.

**Starting the reconcile is gated.** Replacing every diverged worker is
destructive, so it is off by default and cannot be enabled from the page - the
same rule as `scaleDown.allowLastWorker`. The pool must say so:

```yaml
spec:
  profileReconcile:
    allow: true
```

With `allow` false (the default) the page explains the one-line change and
offers no button; an annotation set by hand is refused and removed, with a
`ProfileReconcileRefused` event, rather than firing later. With it true the
button stays disabled until the operator ticks "I understand this replaces
every diverged worker", and pressing it then asks to confirm the exact workers
and the profile they are rebuilt from ("replace 3 workers with <profile>?
wrk-01, wrk-02, wrk-03"). The sidecar enforces the same gate, so the checkbox
is a second pair of eyes, not the permission.

## The worker's CPU topology (vSphere)

`spec.flavor.coresPerSocket` is the CPU topology vSphere creates the worker
with: how many vCPUs share one socket. The installation decides the value - the
Terraform module uses `cpu/2` - so a controller-built worker is the same machine
as a Terraform-built one. Zero keeps the platform default. The controller sets
`NumCoresPerSocket` at clone time and reports it back, so a difference is a
shape difference like a vCPU count: the worker is replaced rather than
reconfigured in place.

vCD does not manage this field. Its provider neither sets nor reports it, and
the comparison treats an unreported topology as "no opinion", so a vCD pool is
unaffected even if the value appears in its spec.

## Ingress pool membership

A cluster's ingress traffic normally enters through a load balancer that forwards
to a **server pool**: a list of `node address : node port` entries. `spec.ingressPool`
is how nodescale keeps that list in step with the workers it manages. A worker
joins the pool when its Node turns Ready, and leaves the pool before anything is
drained.

What the controller does **not** do:

- it does not create the edge gateway, the server pool, its virtual server, its
  monitors or its TLS material - they must already exist;
- it does not discover pools, and it does not look for pools that already
  contain this cluster's addresses;
- it does not rewrite the pool it did not create: an NSX-V update starts from
  the pool as the edge reports it, so members added by Terraform or by hand
  survive the update untouched.

### The field and the members are written by different things

| | Written by | When |
| --- | --- | --- |
| `spec.ingressPool` (`type`, `name`, `edge`, `port`) | the installer (Terraform/Ansible) or a person applying the CR | once, when the pool object is created or changed |
| the pool's member list | the controller | continuously, following node state |

An empty `spec.ingressPool` means "no pool": no call is made on either
platform. A field that names a pool the provider cannot address is a different
case - see the table below.

### Configuration

```yaml
spec:
  ingressPool:
    type: nsxv                          # nsxv today; nsxt is refused
    edge: demo-edge-gateway             # edge gateway that owns the pool
    name: demo-cluster-ingress-pool     # LB server pool on that edge
    port: 30080                         # ingress-nginx NodePort, not the VIP port
```

- `edge` and `name` are the lookup: the controller finds the edge by name in the
  pool's VDC, then the server pool by name on that edge. A typo in either means
  the pool is never edited.
- `port` is the **node port** each member is created with, and the monitor port.
  It is not the port the client connects to.
- one `K8sWorkerPool` maps to **one** pool. Two node groups in two pools are two
  pool objects.
- the addresses of the load-balancer VMs themselves are reserved in the address
  plan (`ipPlan.kubeAPILB`, `ingressLB`, `lbNodeOffset`, `lbNodeCount`), so a
  worker is never handed a VIP address.

### What happens on each step

| Step | Pool call |
| --- | --- |
| worker cloned | none - a VM without a kubelet is not a member |
| Node turns Ready | `AddPoolMember` (event `IngressPoolMember`) |
| drain starts (scale-down, `deleteWorkers`) | `RemovePoolMember` before the first eviction (`WorkerDeletionStarted` / `IngressPoolMemberNotRemoved`) |
| rollout / recreate | removed before the drain, added back when the worker is Ready again |
| worker deleted | nothing further - the member is already gone and is not re-added |
| adopted (Terraform-created) worker | same as a created one: added on Ready |

Membership is **removal, not "pause"**: NSX-V has an enabled/disabled member
condition, but the controller splices the member out of the list and, for a
worker that comes back, adds a fresh enabled entry. The member it creates is
named `node-10-99-96-109` (NSX-V rejects a bare address as a member name), with
the node address, `port`, `monitorPort: port`, `condition: enabled`, weight 1 and
`maxConn: 100`.

### When it is skipped or fails

| Situation | What happens |
| --- | --- |
| `spec.ingressPool` empty | no call at all, on any platform |
| `edge` empty, pool not found on the edge, `port` not set | `ErrPoolNotConfigured`: the add is skipped **silently** |
| `type: nsxt` | refused with a named event; the worker is still drained and deleted, and its member has to be removed by hand |
| add fails, any other reason | `IngressPoolFailed` warning naming the worker; the worker stays Ready |
| removal fails during a scale-down | `IngressPoolMemberNotRemoved` warning, and the drain continues: the edge's health monitor takes the address out once the node stops answering |
| removal fails during a rollout | the rollout step fails and the pass retries |
| vSphere, no workflow configured | nothing, and no event - this is the honesty gap the planned workflow closes |

The asymmetry in that table is worth knowing before it bites: the same
misconfiguration is **silent when a worker joins** and only shows up as a warning
when a worker is removed. Nothing in `status` reports membership, so today the
events are the only trace (a dedicated status block is part of the planned
workflow).

### Checking it

```bash
kubectl -n nodescale-system get events \
  --field-selector involvedObject.name=<pool-name> \
  --sort-by=.lastTimestamp | grep IngressPool
```

And on the edge itself: the pool must list one member per Ready worker,
addressed `node-ip:30080`. Because the controller does not read the pool back,
a member removed by hand is not re-added until that worker leaves Ready and
returns.

### Limits

- NSX-V only. There is no NSX-T path, and no LB outside vCD.
- one pool per pool object; a worker cannot be in several pools through this
  field.
- members that are not slots of this pool object are preserved but never
  checked, repaired or reported.
- the update is a whole-pool `PUT` of the state read a moment earlier, so two
  writers on the same pool (two installations, or an operator editing it while a
  worker changes) can drop each other's change: the last writer wins.
- no read-back into `status`; membership is not part of `Ready`.

## Layout

```
api/v1alpha1/            CRD Go types, group registration, generated deepcopy
cmd/manager/             controller-runtime entrypoint
internal/controller/     WorkerPool reconciler (+ Node watch)
internal/cloud/          platform contract: WorkerCompute, CapacityReader,
                         optional PoolMembership, Factory + Placement
internal/cloud/vcd/      vCloud Director factory + per-pool provider
internal/cloud/vsphere/  vSphere factory + per-pool provider: clone, guestinfo,
                         annotation record, cluster/datastore capacity
internal/kube/           kube.Provider interface + client-go implementation
internal/ipam/           ip_plan-aware IP ledger/allocator (+ tests)
internal/cloudinit/      renderer + embedded templates
config/                  kustomize: crd, rbac, manager, samples
charts/vcd-nodescale/    published Helm chart (CRDs in crds/)
docs/                    design doc, ingress-pool contract (proposal)
test/                    test strategy / e2e notes
```

## Build & test

```
go build ./...
go test ./...
go vet ./...
helm lint charts/vcd-nodescale --set platform=vcd
helm lint charts/vcd-nodescale --set platform=vsphere
./hack/chart-matrix.sh
```

Regenerate deepcopy/CRD (requires `controller-gen`):

```
make generate
make manifests
```

## Install

One installation serves **one platform**. `platform` is a mandatory chart value
(`vcd` or `vsphere`) and has no default: the chart renders only that platform's
credentials, so a vSphere installation carries no vcd secret reference at all -
and the other way round. An installation never changes its platform; a second
platform needs a second installation.

1. Create the platform credentials Secret in the release namespace. The keys
   are discrete (no INI, no CSI format):

   vCD (`platform: vcd`):

   ```
   kubectl -n nodescale-system create secret generic vcd-credentials \
     --from-literal=url=https://vcd.example.com/api \
     --from-literal=user=svc-node-controller \
     --from-literal=password='***' \
     --from-literal=org=myorg \
     --from-literal=vdc=My-VDC-Name \
     --from-literal=insecure=false
   ```

   vSphere (`platform: vsphere`):

   ```
   kubectl -n nodescale-system create secret generic vsphere-credentials \
     --from-literal=url=https://vcenter.example.com \
     --from-literal=user=terraform@example.local \
     --from-literal=password='***' \
     --from-literal=insecure=true
   ```

   Only the connection lives in the vSphere Secret. The datacenter, cluster,
   resource pool, folder, datastore and network of a pool are in its
   `spec.vsphere`, and the folder root is a chart value (see step 2). Where the
   cluster already has a CSI `vsphere-config-secret`, copy its `server`, `user`
   and `password` out once - option A duplicates the values into our namespace
   in the discrete-key format; the controller is not granted read access to
   another namespace.

2. Install the chart from the published repository:

```
helm repo add vcd-nodescale https://k8s-nodescale.github.io/vcd-k8s-node-controller
helm repo update
helm install vcd-nodescale vcd-nodescale/vcd-nodescale \
  --namespace nodescale-system --create-namespace \
  --set platform=vsphere \
  --set vsphere.folderRoot="/HUB Infrastructure/dev/k8s-test-lab"
```

Or from a checkout:

```
helm install vcd-nodescale charts/vcd-nodescale \
  --namespace nodescale-system --create-namespace \
  --set platform=vcd
```

`vsphere.folderRoot` is the tenant boundary: every pool folder must be at or
below it. It is a policy of the installation rather than a credential, so it is
a plain chart value and not a Secret key.

The release also renders `nodescale-bootstrap`, the installation-wide guest
policy (NTP, CA bundle, sysctls, containerd mirrors) that every new worker
inherits; add `--set-file bootstrap.caBundle=...` and
`bootstrap.defaults` when they apply. See
[Guest policy](#guest-policy-containerd-and-the-ca-bundle).

The Pod starts even while the credentials Secret is missing or incomplete:
`/readyz` stays NotReady (so `helm --wait` fails) and every affected pool
reports `CloudError` naming the missing key. The controller never enters a
restart loop over credentials, and a wrong account is a condition on the pool
rather than a crash of the whole process.

The chart installs the CRD, the controller and the RBAC it needs, including
`configmaps` `get`/`update` in `kube-public` for the JWS publication.

3. Write the pools. This is a separate step, done when the existing worker set
   is handed to the controller; see
   [Writing a K8sWorkerPool for an existing cluster](#writing-a-k8sworkerpool-for-an-existing-cluster).

**Upgrading.** Helm applies `crds/` on install only: `helm upgrade` never touches a
CRD. An older CRD prunes the newer `status` fields and drops new subresources
(such as `scale`), so the CRDs of the *new* chart have to be applied before the
release is upgraded.

The Ansible playbook does that for you: the `k8s_addons_node_controller` role pulls
the pinned chart, applies every file from its `crds/` directory and installs the
release from that directory, on every run. A deploy through the playbook needs
no manual CRD step.

Upgrading by hand:

```
kubectl apply -f charts/vcd-nodescale/crds/k8s-nodescale.github.io_k8sworkerpools.yaml
helm upgrade vcd-nodescale charts/vcd-nodescale -n nodescale-system \
  --reuse-values --set image.tag=<version>
```

These are also the manual steps for an environment whose release was installed
by an older playbook, or by `helm install` straight from the repository: the
playbook does not migrate such a release, it only applies the CRDs of the
version it pins. Apply the new CRDs first, then upgrade the release, otherwise
the API server prunes the newer status fields and the new subresources are
missing. `kubectl scale` works only after the CRD that carries the subresource
is applied.

**Moving from 0.11.x to 0.12.0: the pool is cluster-scoped.** `scope` is
part of the CRD and cannot be patched in place, so an existing installation is
migrated by hand, once:

```
# 1. keep the pools: spec, finalizers and status - the status carries the IP
#    ledger, and losing it may hand out an address that is already in use
kubectl get k8sworkerpool -A -o yaml > pools-backup.yaml

# 2. stop the controller: with it running, deleting the CRs runs the cleanup
#    finalizer and the controller deletes the workers
kubectl -n nodescale-system scale deploy/vcd-nodescale --replicas=0

# 3. replace the CRD, which drops every K8sWorkerPool
kubectl delete crd k8sworkerpools.k8s-nodescale.github.io
kubectl apply -f charts/vcd-nodescale/crds/k8s-nodescale.github.io_k8sworkerpools.yaml

# 4. recreate each pool without metadata.namespace, then restore its status
kubectl apply -f pools-backup.yaml        # namespace: and status: removed
kubectl patch k8sworkerpool <name> --subresource=status --type=merge \
  -p '{"status":{...}}'                  # the status from the backup

# 5. upgrade the release (the chart ships the cluster-scoped CRD)
helm upgrade vcd-nodescale charts/vcd-nodescale -n nodescale-system \
  --set platform=vcd --set image.tag=0.12.0
```

**Moving the namespace from `vcd-nodescale-system` to `nodescale-system`.** The
pools are cluster-scoped and their IP ledger lives in `status`, so only the
release moves: install the new namespace, recreate the platform Secret there,
and remove the old release. Do not keep both releases running side by side -
leader election is per namespace, so two controllers would both be leaders and
reconcile the same pools.

```
helm -n nodescale-system install vcd-nodescale charts/vcd-nodescale \
  --create-namespace --set platform=<vcd|vsphere>
kubectl -n vcd-nodescale-system get secret <platform>-credentials -o yaml \
  | sed 's/namespace: vcd-nodescale-system/namespace: nodescale-system/' \
  | kubectl apply -f -
helm -n vcd-nodescale-system uninstall vcd-nodescale
```

Then write the pools as described in the next section (a release installed by an
older chart needs its CRD applied first, as above).

### Guest policy: containerd, the CA bundle, apt and the base OS

A worker is created from a **plain image**: nothing about the site is baked into
the template, and the controller assumes no prepared `/etc/containerd/config.toml`
either. The files that used to be copied into an image - the runtime
configuration, the trust bundle, the package source and the resolver - are
produced at boot from two inputs:

- the **installation** policy, one ConfigMap the chart renders, and
- the **pool** `spec.bootstrap`, which overrides it field by field.

```
nodescale-system/nodescale-bootstrap        (chart: values.bootstrap)
  bootstrap.yaml    same shape as spec.bootstrap: ntpServers, sysctls,
                    kernelModules, containerd, apt, caBundleRef
  ca-bundle.pem     the PEM bundle, when --set-file bootstrap.caBundle was used
```

The controller reads that ConfigMap once per reconcile and embeds the result
into the new worker's user-data; the guest never talks to the Kubernetes API,
and a pool that names nothing inherits everything. A pool reference
(`bootstrap.caBundleRef`, `bootstrap.containerd.configRef`,
`bootstrap.sshAuthorizedKeysRef`) resolves in the namespace it names, then in
the pool's namespace, then in the controller's own: a `K8sWorkerPool` is
cluster-scoped, so in practice the controller's namespace is where a reference
without one lands - that is where the chart puts the objects an installation
shares. A reference that comes from the installation ConfigMap always resolves
in the controller's namespace.

**containerd `config.toml`.** It is generated in the guest, not shipped whole:
the prerequisites script runs `containerd config default > /etc/containerd/config.toml`
only when the image has no file (the `containerd` package does not own that
path), writes `imports = ["/etc/containerd/conf.d/*.toml"]` once, and the
script generates `/etc/containerd/conf.d/10-nodescale.toml` with only the site
values:

```toml
# containerd 1.x layout
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
  SystemdCgroup = true
[plugins."io.containerd.grpc.v1.cri"]
  sandbox_image = "registry.example.com/pause:3.9"
[plugins."io.containerd.grpc.v1.cri".registry.mirrors."docker.io"]
  endpoint = ["http://mirror.example.com"]
```

The base therefore matches the binary that is actually installed, and the
fragment stays readable and version-free: containerd takes `version` from the
base file. The plugin layout does **not** come from a constant: containerd 2.x
renamed the CRI plugin (`io.containerd.cri.v1.runtime` for the runtime,
`io.containerd.cri.v1.images` for the sandbox image and the registry), and a
key written in the wrong layout is ignored with a warning while `SystemdCgroup`
silently stays `false`. The script therefore reads the layout from the
generated base and writes the matching keys - on 2.x the pause image becomes
`pinned_images.sandbox` and `insecureSkipVerify` becomes a per-registry
`/etc/containerd/certs.d/<host>/hosts.toml`, which is where 2.x keeps TLS
settings. The script then checks the effective result with
`containerd config dump` and logs a warning when `SystemdCgroup` did not take
effect (a 1.x-style drop-in against a 2.x binary, or the reverse).

A site whose runtime cannot be expressed this way sets
`bootstrap.containerd.configRef` to a full `config.toml` in a ConfigMap or
Secret; the controller then writes that file verbatim and generates no drop-in,
at the cost of coupling the pool to a containerd major version.

**CA bundle.** Never a literal in the CR and never in the chart source: install it
from a file, per installation, and every pool trusts it.

```
helm upgrade vcd-nodescale vcd-nodescale/vcd-nodescale \
  --namespace nodescale-system --reuse-values \
  --set-file bootstrap.caBundle=./environment-roots.pem
```

The chart stores it as `ca-bundle.pem` and points `bootstrap.caBundleRef` at its
own ConfigMap. The controller splits the bundle into one file per certificate
under `/usr/local/share/ca-certificates/nodescale-NN.crt` and runs
`update-ca-certificates` before anything reaches the network - apt, the
Kubernetes repository and the registry all use it. A pool overrides the bundle
with its own `caBundleRef` (for example a cluster that trusts one extra root),
or the installation sets `bootstrap.create=false` and something else owns the
ConfigMap.

**apt: the mirror comes before the first apt call.** An image built for the
public archive cannot install anything on a network without internet access,
and the first `apt-get` in the prerequisites script is the one that fails - on a
guest that has no way to report it. `bootstrap.apt.mirror` replaces the image's
sources with one deb822 file, exactly as `apt.sources_list` does in the
Terraform baseline:

```yaml
spec:
  bootstrap:
    apt:
      mirror: https://nexus.example.com/repository/ubuntu-noble   # required
      suites: [noble, noble-updates, noble-backports, noble-security]  # optional
      components: [main, universe, restricted, multiverse]             # optional
```

The suites default to the guest's own `VERSION_CODENAME` plus updates,
backports and security; the components default to
`main universe restricted multiverse`. The file is written as
`/etc/apt/sources.list.d/nodescale.sources`, every other `*.sources` and
`*.list` is renamed to `*.disabled-by-nodescale` (the Kubernetes repository
added later is exempt), and `deb` lines in `/etc/apt/sources.list` are commented
out - two active sources mean apt fetches every index twice and, worse, keeps a
URI this network cannot reach. The mirror is used as given: the path that
carries the release name is not guessed, because a Nexus repository path is a
site convention, not a distribution one. Without `mirror` the image's sources
are left untouched.

**Resolver: one global DNS set.** netplan is enough until a second source (a
DHCP lease on another NIC, a package that ships its own drop-in) takes the
default route. The controller writes the pool's `bootstrap.dns` into a second
place as well, the way the Ansible baseline does:
`/etc/systemd/resolved.conf.d/nodescale.conf` with `DNS=<servers>` and
`Domains=~.`, then restarts `systemd-resolved`. `Domains=~.` is what pins the
global resolver set instead of letting a per-link domain win.

**The `runc` apparmor profile is unloaded, defensively.** On kernels where
Ubuntu's `runc` profile denies a mount, a pod fails at start with no useful
message. Like the Ansible baseline, the prerequisites script links the profile
into `/etc/apparmor.d/disable` and runs `apparmor_parser -R`; both are guarded
by `command -v apparmor_parser` and by the profile existing, so an image that
ships no apparmor is not an error.

The two install scenarios differ only in who fills that ConfigMap:

- **Terraform + Ansible** (a cluster being promoted, the baseline these fields
  mirror). The same values already exist in that path: `ntp_srv1`/`ntp_srv2`,
  `containerd_mirror`, the CA files `templates/userdata_w.yaml` writes into
  `ca_certs.trusted`, the sysctls of `add_custom_kernel_params` and the
  `ubuntu_mirror_baseurl` of `apt.sources_list`. They have to reach the
  ConfigMap once, at install time:

  ```
  kubectl -n nodescale-system create configmap nodescale-bootstrap \
    --from-file=bootstrap.yaml=bootstrap.yaml \
    --from-file=ca-bundle.pem=environment-roots.pem
  ```

  `bootstrap.yaml` has the shape shown under `bootstrap.defaults` in the chart
  values (`ntpServers`, `sysctls`, `kernelModules`, `containerd`, `apt`, and the
  `caBundleRef` the chart adds when it renders a bundle). Set
  `bootstrap.create=false` in the release values when Ansible owns the object, so
  the chart does not overwrite it on upgrade. Wiring the
  `k8s_addons_node_controller` role to build the file from the variables it
  already carries is the remaining step on that side; the controller side is
  identical in both scenarios, and until the wiring lands the ConfigMap is
  applied once by hand (or by the playbook's own template task). A worker the
  controller creates afterwards then boots with the same NTP, trust bundle,
  mirror and runtime settings as the Terraform/Ansible ones next to it.
- **Helm + `kubectl apply -f pool.yaml`** (an existing cluster). There is no
  playbook, so the ConfigMap is chart values: `bootstrap.defaults` for NTP,
  sysctls, modules, the apt mirror and containerd; `--set-file
  bootstrap.caBundle` for trust. A single pool can still carry its own values in
  `spec.bootstrap`.

Both boxes must produce the same thing, and the fields are the same names, so
the two scenarios can be compared line by line:

| Guest change | Terraform + Ansible source | Chart / pool source |
| --- | --- | --- |
| chrony sources | `ntp_srv1`/`ntp_srv2` in `cluster_vars_content` | `bootstrap.defaults.ntpServers` |
| trusted roots | PEM files in `templates/userdata_w.yaml` (`ca_certs.trusted`) | `--set-file bootstrap.caBundle` |
| sysctls | site sysctl file on the DVM | `bootstrap.defaults.sysctls` |
| containerd mirrors | `containerd_mirror` (the private `config.toml` template) | `bootstrap.defaults.containerd.mirrors` |
| pause image | `sandbox_image` in that template | `bootstrap.defaults.containerd.sandboxImage` |
| cgroup driver | `SystemdCgroup = true` in that template | generated drop-in, always |
| apt mirror | `ubuntu_mirror_baseurl` (`apt.sources_list`) | `bootstrap.defaults.apt.mirror` (suites/components optional) |
| resolvers | Ansible `resolved.conf.d` drop-in | `bootstrap.dns`, always written to netplan and the drop-in |
| SSH allow list | `allowed_ssh_ips` -> sshd `AllowUsers` | `bootstrap.defaults.sshAllowedSources` (or the pool's `spec.bootstrap.sshAllowedSources`) |
| `runc` apparmor profile | Ansible `disable ubuntu's default apparmor runc profile` | unloaded in the prerequisites script, always |

Values apply to workers created after the change: an existing worker keeps the
bootstrap it was born with, exactly like a Terraform node keeps the user-data it
was cloned with. Replacing a worker is a rollout (see
[Rolling compute-spec changes](#rolling-compute-spec-changes)).

## Writing a K8sWorkerPool for an existing cluster

The chart installs the controller; it never creates a pool. A `K8sWorkerPool`
describes a worker set that **already exists**, so it is written at the moment
that set is handed over to the controller - possibly by someone who did not
install the controller and has no access to the Terraform files that built the
cluster.

Everything the object needs is observable from the running cluster and from the
platform. Read it, do not guess:

- a wrong `namePrefix` or `folder` means the existing VMs are not recognised and
  the controller creates new ones next to them;
- a wrong `ipPlan` means the next worker is handed an address the cluster
  already uses;
- a wrong `flavor` looks like drift and turns the next rollout into a resize of
  healthy nodes.

The object is cluster-scoped: no `metadata.namespace`, and `kubectl get
k8sworkerpool` takes no `-n`.

### 1. Read the placement (vSphere installation)

The example commands use `govc`; the vCenter inventory tree gives the same
answers. `$DC` is the datacenter, for example `MSK_Dev_DC`.

| Field | Where to read it |
| --- | --- |
| `vsphere.datacenter` | `govc datacenter.info` |
| `vsphere.cluster` | `govc find /$DC -type c` - the compute cluster, not a folder |
| `vsphere.folder` | the folder holding the existing workers: `govc find /$DC/vm -type m -name '<worker-prefix>-*'` prints the VM path, the folder is its parent |
| `vsphere.datastore` | `govc device.info -vm <worker>`: the hard-disk backing is `[datastore] ...` |
| `vsphere.network` | `govc device.info -vm <worker>`: the network adapter summary names the port group |
| `vsphere.host` | only when the pool must stay on one host: the `vsphere.esxi_host_name` of the tfvars that built the cluster, or `govc host.info` for the cluster's hosts |
| `flavor.template` | `govc vm.info -r <worker>`, or the image the cluster owner names; a VM built by hand has no template and any image that carries the same k8s packages will do |
| `flavor.cpus` / `memoryMB` / `osDiskGB` | `govc vm.info <worker>` |
| `flavor.disks[]` | `govc device.info -vm <worker>`: the SCSI controller's `BusNumber` and each data disk's `UnitNumber`/size |
| `bootstrap.nicName` | `ip -br link` inside a worker (`ens192` on the reference image) |
| `bootstrap.dns` | `cat /etc/resolv.conf` inside a worker |

`vsphere.datacenter` is required. There is deliberately no process-wide default:
the datacenter is part of where the pool lives, like the cluster and the
datastore, and two places to name it would be two places to disagree.

### 2. Read the cluster facts

| Field | Where to read it |
| --- | --- |
| `namePrefix` | the workers' names: `kubectl get nodes -o name` and strip the whole `-wrk-NN` suffix, so `nscl-test-avntg-wrk-01` gives `nscl-test-avntg`. The controller appends `-wrk-NN` itself, and `NN` is the **address ordinal** inside the pool window - not a counter. A prefix that keeps `-wrk` produces `...-wrk-wrk-01`, which matches no existing VM and starts a duplicate; if the names and the addresses disagree, stop and ask instead of renaming. |
| `replicas` | the number of worker Nodes **now**. The first apply describes the current size; scaling comes afterwards. |
| `join.endpoint` | `kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}'`, or the `kubernetes` Service in `default`; the API VIP and port. The controller mints join tokens itself and reads the CA hash from the cluster, so no token or certificate goes into the object. |
| `join.tokenTTL` | `1h` is a good default: long enough for a clone plus first boot, short enough that a leaked token is useless. |
| `masterCount` | `kubectl get nodes -l node-role.kubernetes.io/control-plane` |
| `bootstrap.k8sVersion` / `k8sMinorRepo` | `kubectl version`; the version must be one the configured apt repository really carries, `k8sMinorRepo` is `v1.<minor>` |
| `join.labels` / `join.taints` | what the existing workers carry: `kubectl get node <worker> -o jsonpath='{.metadata.labels}'`, `kubectl get node <worker> -o jsonpath='{.spec.taints}'` |

### 3. Derive `ipPlan` from the addresses already in use

`ipPlan` mirrors Terraform's `ip_plan`, so a cluster built by Terraform can be
copied from its tfvars. Without that file the plan is derived from the running
cluster:

1. `cidr` - from a node: `ip -4 -o addr show` gives the address and prefix;
   the network address is the pool base (`10.99.96.64/26` → base `.64`).
2. `vmIPOffset` - pick it so the cluster's own numbering reappears. Take the
   first worker address, the base and the worker offset the naming implies
   (`-wrk-01` → `wNodeOffset: 10`):

   `vmIPOffset = firstWorker - base - wNodeOffset`

   For the lab: `109 - 64 - 10 = 35`.
3. Check every other address with that same offset. Each named offset is
   `address - base - vmIPOffset`:

   | Observed | Offset | Field |
   | --- | --- | --- |
   | `.65` | 1 | the gateway - fixed, never shifted |
   | `.101` | 2 | `dvmOffset` |
   | `.102` | 3 | `kubeapiLB` |
   | `.104`, `.105` | 5, 6 | `lbNodeOffset: 5`, `lbNodeCount: 2` |
   | `.106`-`.108` | 7-9 | `mNodeOffset: 7`, `masterCount: 3` |
   | `.109`-`.111` | 10-12 | `wNodeOffset: 10` |
   | `.112`-`.125` | 13-26 | the rest of the worker window, `nodeCount: 17` |

4. Anything that does not land on a nameable offset goes into `reserved[]` with
   a comment saying what it is. Do not widen a window over it.

If one number cannot be made to fit - an address that no offset reproduces -
the cluster was built from a different plan. Ask the owner for it; a guessed
plan is how two machines end up with one address.

### 4. The object

vSphere installation: `platform: vsphere`, credentials in
`vsphere-credentials` (see [Install](#install)).

```yaml
apiVersion: k8s-nodescale.github.io/v1alpha1
kind: K8sWorkerPool
metadata:
  name: lab-cluster                  # any DNS-safe name; not the VM prefix
spec:
  replicas: 3                        # the worker count that exists NOW
  namePrefix: lab-cluster            # VMs are <prefix>-wrk-01, -02, ...
  provider: vsphere                  # optional; may be omitted on a vsphere install
  vsphere:
    datacenter: MSK_Dev_DC           # required; no process-wide fallback
    cluster: mskdev                  # the compute cluster: its hosts are the capacity
    folder: /HUB Infrastructure/dev/k8s-test-lab   # must stay below vsphere.folderRoot
    datastore: 99DOR13_DEV_NFS_L11   # where the worker disks live
    network: Avantage_VL_DEV_MGMT_CNO-330          # the port group of the NIC
    # host: esxi-01.example.local    # only when the port group exists on one
    #                                # host: it pins every worker of the pool
    # resourcePool: ""               # empty means the cluster's root pool
  bootstrap:
    osUser: ubuntu                   # an account the image already has
    nicName: ens192                  # the guest interface to configure
    dns: ["10.74.64.91", "10.73.1.45"]
    k8sVersion: 1.28.15-1.1          # a version the apt repository carries
    k8sMinorRepo: v1.28
    criToolsVersion: 1.28.0-1.1      # cri-tools carries crictl
    # Guest policy is normally installation-wide (the nodescale-bootstrap
    # ConfigMap, see "Guest policy"); a pool names a field only to differ:
    # ntpServers: [ntp1.example.com, ntp2.example.com]
    # caBundleRef: {name: environment-roots, key: ca.pem}
    # sshAllowedSources: ["*@10.99.231.0/24"]   # sshd AllowUsers
    # sysctls: {net.netfilter.nf_conntrack_max: "2621440"}
    # kernelModules: [nf_conntrack]
    # containerd:
    #   sandboxImage: registry.example.com/pause:3.9
    #   mirrors:
    #     docker.io: ["http://mirror.example.com"]
  flavor:
    template: noble-template_1.1.0_k8s
    cpus: 8
    memoryMB: 4096
    osDiskGB: 40
    disks:                           # omit for no data disks
      # bus/unit must be where the disk really is: `govc device.info -vm <worker>`
      # prints the controller's BusNumber and each disk's UnitNumber. A mismatched
      # bus/unit is drift, and drift starts a resize that power-cycles live nodes.
      - sizeGB: 60
        mount: /var/lib
        busType: paravirtual
        busNumber: 0
        unitNumber: 1
  ipPlan:
    cidr: 10.99.96.64/26
    vmIPOffset: 35                   # 10.99.96.64 + 35 = the VM range starts at .99
    dvmOffset: 2                     # .101 - the Terraform bootstrap host
    kubeapiLB: 3                     # .102 - the API VIP
    lbNodeOffset: 5                  # .104
    lbNodeCount: 2                   # .104-.105
    mNodeOffset: 7                   # .106
    masterCount: 3                   # .106-.108
    wNodeOffset: 10                  # .109 - the first worker
    nodeCount: 17                    # .109-.125
    # reserved: ["10.99.96.126"]     # anything the block does not name
  join:
    endpoint: 10.99.96.102:6443      # the API VIP, same address as kubeapiLB
    tokenTTL: 1h
    labels:
      node-role.kubernetes.io/worker: ""
  scaleDown:
    minReplicas: 1
    drainTimeout: 10m
```

vCD installation: `platform: vcd`, credentials in `vcd-credentials`.

```yaml
apiVersion: k8s-nodescale.github.io/v1alpha1
kind: K8sWorkerPool
metadata:
  name: demo-cluster
spec:
  replicas: 2
  namePrefix: demo-cluster
  provider: vcd                      # optional; may be omitted on a vcd install
  vcd:
    org: example-org                 # must match VCD_ORG of the installation
    vdc: example-vdc                 # must match VCD_VDC
    vapp: demo-cluster               # the vApp the workers live in
    orgNetwork: demo-cluster-net
    catalog: Templates               # where flavor.template is found
    # catalogOrg: ""                 # empty means the controller org
  bootstrap:
    osUser: ubuntu
    osPasswordHash: "$6$REPLACE_WITH_HASH"   # /etc/shadow hash, not a password
    sshAuthorizedKey: "ssh-ed25519 AAAA... ops@example.com"
    # Optional: more keys, one per line, kept outside the CR so they can be
    # rotated without touching the pool object. The inline key above stays.
    # sshAuthorizedKeysRef:
    #   kind: Secret              # ConfigMap (default) or Secret
    #   name: worker-ssh-keys
    #   key: authorized_keys
    nicName: ens192
    dns: ["8.8.8.8", "1.1.1.1"]
    k8sVersion: 1.35.9-1.1
    k8sMinorRepo: v1.35
  flavor:
    template: ubuntu-24.04-k8s
    cpus: 4
    memoryMB: 8192
    osDiskGB: 20
    disks:
      - sizeGB: 10
        mount: /var
        busType: paravirtual
        busNumber: 1
        unitNumber: 0
      - sizeGB: 30
        mount: /var/lib
        busType: paravirtual
        busNumber: 1
        unitNumber: 1
  ipPlan:
    cidr: 10.10.0.0/24
    dvmOffset: 2                     # .2
    kubeapiLB: 3                     # .3
    ingressLB: 4                     # .4
    lbNodeOffset: 5                  # .5
    lbNodeCount: 2                   # .5-.6
    mNodeOffset: 7                   # .7
    masterCount: 3                   # .7-.9
    wNodeOffset: 10                  # .10
    nodeCount: 10                    # .10-.19
    reserved: ["10.10.0.200"]
  join:
    endpoint: 10.10.0.3:6443
    tokenTTL: 1h
    labels:
      node-role.kubernetes.io/worker: ""
  ingressPool:                       # vCD only; omit when the provider cannot address it
    type: nsxv
    name: demo-cluster-ingress-pool
    edge: demo-edge-gateway
    port: 30080
  scaleDown:
    minReplicas: 2
    drainTimeout: 10m
```

`provider` is optional and empty means "the platform this installation serves".
Naming the other platform is refused with `InvalidSpec`: one installation
serves one platform, and a second one needs a second installation.

### 5. Apply, then prove it adopted instead of creating

```
kubectl apply -f pool.yaml
kubectl get k8sworkerpool lab-cluster -o yaml
```

Before scaling anything, check that:

- `status.observedReplicas` equals `spec.replicas` - the pool found the VMs it
  was told about;
- `status.ledger.used` lists exactly the worker addresses that already existed
  (`.109`, `.110`, `.111` in the example);
- no new VM appeared in the folder (`govc ls <folder>`);
- `Ready` has no `CloudError` condition.

Only then change `spec.replicas`. If the ledger is empty and the VM count in the
folder grew, the pool did not recognise the existing VMs: the `namePrefix` or
the `folder` is wrong. Stop, lower `replicas` back, delete the VMs the pool
created, and fix the object - do not delete the pool, because its finalizer
would take the adopted VMs with it.

### Checklist before applying

- [ ] `platform` of the installation is the one this pool needs (`spec.provider`
      is empty or equal to it)
- [ ] `vsphere.folder` is at or below `vsphere.folderRoot` of the installation
- [ ] `namePrefix` matches the existing VM names, and `replicas` matches their
      number
- [ ] `ipPlan.cidr`, `vmIPOffset` and every offset reproduce the addresses the
      cluster already uses; the gateway is not in the window
- [ ] `join.endpoint` is the API address with its port
- [ ] `flavor` matches the existing workers, otherwise the first pass reports
      drift and the next rollout resizes them
- [ ] nothing outside the plan is left unlisted: put it in `reserved[]`

## How to use

`spec.replicas` is the intent; the controller converges reality to it and every step
shows up in `status.nodes[].phase`. Both directions are supported:

| Goal | Request | Effect |
| --- | --- | --- |
| more workers | raise `spec.replicas` | creates the missing workers |
| fewer workers | lower `spec.replicas` | removes the highest-ordinal worker, never below `scaleDown.minReplicas` |
| one specific worker gone | `spec.scaleDown.deleteWorkers: ["<worker>"]` | removes that worker and decrements `replicas`; no replacement |
| one specific worker replaced | `kubectl annotate node <worker> k8s-nodescale.github.io/replace-worker=true` | removes it and creates a replacement (`replicas` untouched) |

The scale-out path is described next, the removal path under **Scale in /
removing a worker**. What the pool counts as its own is in **Ownership**, and
what happens when a worker disappears without a request is in **Drift, missing
workers and the reconciliation policy**.

### Scale out

Raise `spec.replicas` on the pool, one replica at a time:

```
kubectl patch k8sworkerpool demo-cluster --type merge -p '{"spec":{"replicas":3}}'
```

`kubectl edit k8sworkerpool demo-cluster` works as well, and so does
`kubectl scale k8sworkerpool demo-cluster --replicas=3`: the CRD
exposes the `scale` subresource (`spec.replicas` / `status.observedReplicas`),
which also keeps `replicas` out of the alphabetically ordered YAML an editor
shows.

The next reconcile then does the whole job in one pass:

1. takes the next address from `status.ledger` (workers start at
   `ipPlan.wNodeOffset`); the address ordinal names the node, e.g.
   `demo-cluster-wrk-03`;
2. creates a bootstrap token (`bootstrap-token-<id>`) and publishes its JWS
   signature in `kube-public/cluster-info`;
3. renders the cloud-init payload (join command, NIC, data disks) and clones the
   VM from `flavor.template`;
4. the guest bootstraps itself: swap off, containerd and kubelet from
   `bootstrap.k8sVersion`, `kubeadm join`, then one reboot to move `/var` and
   `/var/lib` onto the data disks;
5. as soon as the Node object exists the phase moves `Provisioning` ->
   `Joining` -> `Ready`, and `join.labels` / `join.taints` are applied.

The token is a live credential with a ttl (`join.tokenTTL`, `1h` by default).
While the worker is `Provisioning` or `Joining` the controller renews it
whenever less than half the ttl remains, so a guest that is slow to reach
`kubeadm join` does not find it expired. Once the Node is `Ready`, the token and
its `cluster-info` JWS entry are deleted: only the id is kept, in
`status.nodes[].bootstrapTokenID`, and never the secret half.

A new worker gets `flavor.osDiskGB` on its system disk (bus 0/unit 0), applied
to the clone before the first power-on. The knob does not resize anything: a
worker that already exists keeps the disk it was created with. A template whose
system disk is already larger than `osDiskGB` is an error rather than a silent
shrink.

Budget about five minutes per worker: ~2 min vCD clone and power-on, ~1 min
first boot with the disk move, ~1 min guest bootstrap and join, the rest waiting
for kubelet to report Ready.

#### When the vDC is full

`capacity.preflight` (default on) reads the vDC's free compute and storage
capacity before a create or a resize. vCD rates a vCPU at the speed configured on
the vDC (its admin view carries `VCpuInMhz2`; the controller reads it once and
falls back to `capacity.cpuMhzPerCore` when the account cannot), memory in MB,
and disks against the storage profile the request names - the default profile for
the system disk and for a data disk without `storageProfile`. A category the
vDC's allocation model does not cap is reported with no limit and is skipped.

When a request does not fit, the controller does not attempt it: the slot is
parked as `Queued`, its name and address stay reserved, and the pool reports

    Ready=False  reason=NoResourceAvailable
      "2 worker(s) queued for vDC capacity: demo-cluster-wrk-04 (10.10.0.10), ...
       (waiting for vDC capacity: memory: need 8192 MB, 4096 MB free)"

A scale-out is checked as a batch, not one worker at a time. The rule follows the
**capacity model** the provider declares (`status.capacity.capacityModel`), which
is the same word the page reads:

- `physical` (vSphere): the platform *measures* host usage, so a worker created a
  second ago has not moved the figure. The pass charges every worker the pool has
  (its entitlement) on top of the neighbours' measured load, so asking for four
  workers when two fit creates two and queues two.
- `quota` (vCD): the platform *books* a VM into its allocation as it is created,
  so the figure already includes the workers that exist and the one in flight. The
  check charges one worker per admission, and queueing happens exactly when the
  vDC's own numbers are spent.
- empty (a provider that declares nothing): the cautious reading, this pass's own
  admissions. It can only make the answer smaller.

The queue message names the platform with the model, not with a constant: a vCD
pool says `waiting for vDC capacity: ...` and a vSphere pool says `waiting for
vSphere cluster capacity: ...`, in the condition, the worker message and the
event.

`status.observedReplicas` counts the queued slots, so a scale-out is accepted and
visible instead of being retried as a failing create. Every pass retries the
queue: as soon as the vDC has room, the VM is created under the same name and
address. That create takes minutes, so the slot reports
`capacity is available; creating the VM` and keeps the `Queued` phase until the
VM exists: a restart in the middle of it retries the create (which converges)
instead of parking the slot as missing. A `Queued` slot costs nothing to
remove - a scale-in or `deleteWorkers` drops it and releases the address
(`WorkerDropped`), and it never counts as a serving worker for
`scaleDown.minReplicas`.

A capacity read that fails never blocks the pool: the controller logs it at
verbosity 1 and attempts the create, which is the behaviour without the
pre-flight. The check is an estimate in vCD's own units - vCD remains the
authority, and a create it still refuses is reported as before.

The snapshot says which question its numbers answer - `status.capacity.capacityModel`
is `physical` or `quota`, with `status.capacity.allocationModel` carrying the
platform's own name for the allocation (vCD's `AllocationPool`, `PayAsYouGo`) when
it has one. A reader that finds no `capacityModel` is looking at a snapshot from a
provider that did not declare one, and must apply the cautious rule above. The
distinction is not cosmetic: the two models differ in what `used` means, in
whether a starting worker is already charged, and in whether an overcommit
assumption is legal.

The system disk of a new worker is `spec.flavor.osDiskGB`. When that is unset the
clone keeps the template size, which the controller cannot read here, so it uses
an existing worker's `status.nodes[].flavor.osDiskGB` as the estimate (0 until
the pool has one).

#### Overcommitting CPU where the limit is physical (vSphere)

On vSphere the CPU limit is the real capacity of the pool's compute-cluster
hosts, and vSphere will not stop you from putting more vCPUs on those hosts than
they have cores. That is a decision the owner makes, and `capacity.cpuPerCore` is
where it is recorded: `1` (the default) charges one worker its whole vCPU count in
core speed - `6 vCPU x 2600 MHz = 15.6 GHz` - and `2` charges half of it, so the
same free capacity admits twice as many workers.

```
spec:
  capacity:
    cpuPerCore: 2     # 2 vCPU per physical core; 1 is the default (no overcommit)
```

Three properties worth knowing:

- It only changes the admission check. No worker is resized, none is removed, and
  a slot parked as `Queued` starts on the next pass once the assumption makes it
  fit. Lowering it never evicts anything: queued slots simply stay queued.
- It is ignored where the limit is a quota rather than physical capacity (vCD).
  Dividing a quota would admit a request the platform then refuses, which is the
  failure the pre-flight exists to prevent.
- The charge is the core speed divided by the assumption, rounded **up**, and the
  shortfall message names it: `CPU: 6 vCPU at 1300 MHz need 7800 MHz, 34700 MHz
  free (CPU charged at 2 vCPU : 1 core)`. Without the note, `1300 MHz` reads like
  a core speed that does not exist.

Memory and disk are never overcommitted here: their charge is the flavour's
allocation in full, because a VM that cannot get its pages stalls and a thin disk
that fills stops the datastore - neither is a recoverable scheduling choice.

#### Entitlement: our workers charged, the neighbours measured

Where the platform reports per-VM usage (vSphere: `summary.quickStats`), the
pre-flight turns "is the host idle now" into "can the cluster back what this pool
has committed to":

    ours   = sum of the measured CPU of the pool's own worker VMs
    others = total used - ours
    admit  = (N + 1) x charge + others <= capacity      // N = workers with a VM

The charge is the same 1:1 (or overcommitted) figure as above, and `N` counts a
worker from the moment it is created - a starting VM consumes almost nothing, so
counting only what is measured would let a scale-out add one worker per pass until
the hosts were oversubscribed. With this rule an idle worker still holds its
entitlement, which is what stops a pool from growing to a number of nodes the
cluster could never back once payload lands.

`status.capacity` publishes `capacityModel: physical` together with `ourCPU_MHz`
and `ourMemoryMB` - those two are read and published only on this model, because a
quota needs no split - and the page draws the pool's claim as the light segment
after the measured fill, so "92 GHz used" can read as "9 of it yours, 83 somebody
else's, and your eight workers already claim the machine".

When nothing fits, the `+0` chip is red and the breakdown replaces the one-line
basis with the arithmetic itself, generated from the live numbers:

    3 workers, 6 vCPU each, 1 vCPU : 1 core -> 15.6 GHz charge per worker
    used 88.9 GHz = ours 1.7 + others 87.2
    standing: others 87.2 + 3 x 15.6 = 134.0 of 124.8 -> already 9.2 GHz over
    one more: 87.2 + 4 x 15.6 = 149.6 -> room -24.8 -> 0

That is the answer to "the bar says 71 % used, why does nothing fit": the bar
measures, the entitlement charges.

A platform whose figure is a quota (vCD) has no such split and publishes
`capacityModel: quota` with both per-VM fields absent: its limit is already the
pool's, so every worker is charged its allocation once and nothing is divided. The
page reads the model and not the presence of a number, so the light "claim"
segment, the `Assume 2 vCPU : 1 core` switch and the entitlement arithmetic are
all simply absent there - the pane cannot offer a rule the gate will not apply.

The page offers the same setting as `Assume 2 vCPU : 1 core` beside its fit line
and writes this field, so the number it shows and the number that admits a worker
cannot disagree.

The snapshot it reads is ten minutes old by design (`capacityStatusTTL`); the
`refresh` beside the snapshot time asks for a new one immediately, which the page
does by writing `k8s-nodescale.github.io/capacity-refresh-at` and the controller
honours on its next pass.

`capacity planner` beside the fit line is `spec.capacity.preflight`. Turning it off
is a deliberate choice to plan the resources yourself: the controller stops reading
the platform's capacity, stops parking workers that do not fit, and takes no
snapshot - the page then says so instead of showing numbers nobody refreshes. The
switch sits above `Assume 2 vCPU : 1 core` in the right corner, and turning the
planner off greys that one out: with no admission check there is nothing for an
overcommit assumption to apply to. The value is kept, so switching the planner back
on restores it.

#### When a worker never registers

A VM that boots but never registers a Node (a broken cloud-init, an apt mirror
that does not answer, a full data disk) would otherwise sit in `Provisioning`
forever. `spec.provisioning.timeout` bounds that window:

```
$ kubectl get k8sworkerpool demo-cluster -o jsonpath='{range .status.nodes[*]}{.name} {.phase} {.message}{"\n"}{end}'
demo-cluster-wrk-03 Failed VM has run for 16m0s without a Kubernetes Node (spec.provisioning.timeout=15m0s); the VM is kept for inspection
```

The watchdog reports, it does not repair: it emits `WorkerProvisioningTimeout`,
parks the worker as `Failed` so the pool condition becomes
`Ready=False`/`WorkerFailed` instead of a permanent `Progressing`, and leaves
the VM running as evidence. If kubelet registers after all, the next pass
promotes the worker to `Ready` and clears the clock. Raise the timeout for a
slow template; do not remove the check.

Watch it:

```
kubectl get k8sworkerpool demo-cluster -w

kubectl get k8sworkerpool demo-cluster \
  -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.phase}{"\t"}{.ip}{"\n"}{end}'

kubectl get nodes -l node-role.kubernetes.io/worker
```

The pool is converged when the `Ready` condition says so:

```
kubectl get k8sworkerpool demo-cluster \
  -o jsonpath='{.status.conditions[?(@.type=="Ready")]}'
# {"type":"Ready","status":"True","reason":"Converged","message":"3/3 workers Ready",...}
```

Each worker is published in `status.nodes[]` before its VM exists (`phase:
Provisioning`, `message: creating the VM`) and again as soon as the VM id is
known, so a create that takes minutes is visible while it runs instead of
appearing only when the pass ends. The pass itself still creates one VM after
another, so asking for five replicas on an empty pool takes about five times as
long as one.

A create that a controller restart interrupted is finished on the next pass. The
interruption leaves the VM powered off with no Node behind it, and nothing else
would ever start it: the controller re-runs the (idempotent) configuration with
a fresh join command and powers it on, revoking the token of the interrupted
attempt. A VM that is already powered on had reached the last step of its create
and is left alone, and a VM the controller did not create itself (a Terraform
baseline worker) is never touched by this path.

### What not to do

- Don't edit `status`: the controller rewrites it on every pass. The only
  exception is pruning `status.ledger.used` after you deleted a VM by hand,
  because addresses of vanished VMs are not released automatically.
- Don't patch a VM or its user-data after creation. The join command is baked
  into user-data and vCD cannot change it, so a broken or expired token means
  deleting and recreating the VM.
- Don't manage worker count in Terraform once the controller is enabled.
- Remember that `join.labels` and `join.taints` are pool-wide: they apply to
  every Ready worker, not to one node.

### Scale in / removing a worker

Three ways to ask, one implementation:

| Request | Removes | Recreates? |
| --- | --- | --- |
| `spec.replicas: 2` (was 3) | the highest-ordinal worker (the one at the end of the pool) | no |
| `spec.scaleDown.deleteWorkers: ["demo-cluster-wrk-02"]` | exactly that worker; the entry is pruned and `replicas` is decremented when it is gone | no |
| `kubectl annotate node demo-cluster-wrk-03 k8s-nodescale.github.io/replace-worker=true` | exactly that worker, with `replicas` untouched | yes, a replacement is created (rolling replacement) |

The annotation is the **rolling replacement** request: it marks one Node object
instead of naming a worker in the spec. Because `spec.replicas` is untouched,
the pool creates a replacement in a fresh slot once the old worker is gone. Use
it to replace a worker whose guest is in a bad state, or to move it to a new
address, without changing the size of the pool.

```bash
kubectl annotate node demo-cluster-wrk-03 k8s-nodescale.github.io/replace-worker=true
```

Only the value `true` (case-insensitive) counts; any other value is ignored. The
annotation lives on the Node object, so it disappears with it - there is nothing
to clean up afterwards. The pool only creates the replacement while
`spec.replicas` still asks for it: if something lowered `replicas` to 2 in the
meantime, the pool stays at 2.

The request can be withdrawn while nothing has started, by removing the
annotation:

```bash
kubectl annotate node demo-cluster-wrk-03 k8s-nodescale.github.io/replace-worker-
```

Once the worker is `Draining` in `status.nodes[].phase` (with
`deleteStartedAt` set), the removal is in flight and withdrawing the
annotation no longer stops it; only a policy change does (see **The last worker
is a deliberate choice**). A request that a guard refuses stays in place and is
re-evaluated every minute - remove the annotation to stop the refusals.

A removal is one step per reconcile pass, visible in `status.nodes[].phase`:

1. **Guards.** Refuse to go below `scaleDown.minReplicas`, which counts workers
   able to serve: `Missing` and `Failed` slots do not count, so a pool with
   one `Ready` and one `Missing` worker is a one-worker pool. Refuse when Bound
   `hostPath` PVs used by the node or PVs pinned to it by `nodeAffinity`
   (local volumes) would lose their data - the message names the PVs and the
   override (`scaleDown.force: true` or the node annotation
   `k8s-nodescale.github.io/force-delete=true`).
2. **Cordon + ingress pool.** Patch `spec.unschedulable`, then remove the
   address from `ingressPool` so no new request is sent to a dying node. A pool
   removal that cannot be performed (NSX-T, missing `edge`, pool not found)
   raises a `IngressPoolMemberNotRemoved` event instead of silently pretending.
3. **Drain through the eviction API.** DaemonSet and mirror pods are skipped;
   every other pod is evicted with the eviction subresource, so a
   PodDisruptionBudget is honoured instead of being bypassed. While a budget has
   no disruptions left the worker stays `Draining` and the message names the
   budget. The step is bounded by `scaleDown.drainTimeout`; when it expires the
   removal **escalates**: the pods still on the node are deleted through the
   API (not the eviction API), which is the only way past a budget that can
   never allow a disruption (`minAvailable` equal to the replica count, one
   replica with nowhere to move). The status message and a `DrainEscalated`
   warning list every budget that was bypassed, the budget clock restarts and
   the removal continues. `scaleDown.waitForPDB: true` turns the escalation
   off: the phase becomes `Failed` and the VM is kept.
4. **Volume gate.** Wait until no `VolumeAttachment` references the node.
   Destroying a VM with an attached volume strands the volume in the storage
   backend and can leave the PV bound forever.
5. **Power off the guest.** A hard power-off, not a guest shutdown: the pods
   are already gone and a wedged guest must not be able to block its own
   removal. This is what makes the next step stick.
6. **Delete the Node object.** Only now: a Node deleted while kubelet still
   runs is re-registered within seconds and stays behind as a `NotReady` corpse
   that nothing owns and whose pods are never garbage collected.
7. **Remove the VM and free the address.** The VM leaves the vApp (data disks
   included), the address goes back to `status.ledger.free` and the worker
   leaves `status.nodes`. Pods of the deleted Node are reaped by the pod
   garbage collector.

#### What can hold a removal, and what the controller does about it

A drain has to get past everything that can keep a pod on a node. None of it is
allowed to strand a worker the pool was told to remove:

| Blocker | Handling |
| --- | --- |
| `PodDisruptionBudget` with no disruptions allowed | Honoured for `scaleDown.drainTimeout`. When the budget is spent the pods left on the node are deleted through the API - the only way past `minAvailable` equal to the replica count - and the status message and the `DrainEscalated` event name the budget. A rollout drain spends the same budget and escalates the same way, or pauses under `scaleDown.waitForPDB`. |
| Pod without a controller (bare pod) | Evicted like any other: removing the node is the point, and there is nowhere else for it to go. |
| DaemonSet and mirror (static) pods | Skipped by design: they belong to the node, and deleting the Node object is what reaps them. |
| Pod that tolerates `node.kubernetes.io/unschedulable` | Left to go with the node (`tigera-operator` is the classic case). Evicting it is a loop: it is rescheduled onto the cordoned node it was evicted from. |
| `VolumeAttachment` still pointing at the node | The removal waits for it and never skips it; destroying the VM first strands the volume in the storage backend. |
| `hostPath` / `local` PV on the node | Refused with `VolumeDataAtRisk` unless `scaleDown.force` or the per-node `force-delete` annotation accepts the data loss. |
| Pod with a long `terminationGracePeriodSeconds` | The escalation deletes it with its own grace period; the next pass moves on once it is gone. |

`scaleDown.waitForPDB: true` replaces the escalation in the first row with a
refusal: the worker is parked `Failed`, the VM is kept and the request is
retried with a fresh budget. Use it where a budget must always win.

#### What "deleting a Kubernetes node" means here

`DELETE /api/v1/nodes/<name>` removes one registry record. It does not stop
kubelet and it does not touch the VM, which is why the order above matters
twice: powering the guest off first stops kubelet from re-registering the Node,
and deleting the Node object is what lets the pod garbage collector reap the
DaemonSet and mirror pods a drained worker leaves behind - while the Node object
exists, they stay in the API forever, `Running` on a node that is not there.

The controller deletes a Node object only for a worker it is removing itself (or,
under `AutoHeal`, for the worker it is repairing). Masters, the DVM and VMs
outside `<namePrefix>-wrk-` are never touched: they are not part of the pool.

Notes:

- `PVs` are not deleted. A `Retain` PV survives its PVC and must be cleaned up
  by hand; a `Delete` PV is reclaimed only when its PVC is deleted.
- Pods using `emptyDir` are evicted and their data goes with them - that is the
  point of deleting a node.
- A `Failed` removal keeps retrying while the request stands: one pass reports
  `Failed` with the reason (a budget when `waitForPDB: true`, an attached
  volume, a refusal), the next one starts a fresh `drainTimeout` budget and goes
  back to `Draining`. A count-based scale-down refuses to start while any worker
  is `Failed`, so one stuck removal never cascades into a second one. Prune the
  request (`deleteWorkers` entry or the node annotation) to stop it; a request
  that is withdrawn is undone instead: the worker is uncordoned and serves again.
- Nothing is removed from the vApp except the VM: its disks are part of the VM,
  the data-disk VMDKs included.
- The removal is resumable. Every step is persisted in `status` before it is
  attempted, so a controller restart - or the controller's own pod being evicted
  by the drain it started - resumes where the previous pass stopped instead of
  starting over.

> **0.3.1 and earlier did not do this.** The removal path passed the vCD VM name
> (`KION-WEB-DEV-wrk-03`) to the Kubernetes API instead of the Node object name
> (`kion-web-dev-wrk-03`). `Cordon` and `DeleteNode` swallowed the 404 and `Drain`
> selected no pods, so a worker was removed with its guest still running: no
> cordon, no drain, no PodDisruptionBudget, no Node deletion, and a `NotReady`
> Node object left in the cluster forever. From 0.3.2 the Node name is kept in
> `status.nodes[].nodeName` and every Kubernetes call uses it, and the guest is
> powered off before the Node object is deleted.

### Rolling compute-spec changes

`spec.flavor` is what a worker should be; `status.nodes[].flavor` is what its VM
actually runs with, read back from vCD on every pass. A difference between them
is a roll-out candidate, so the loop also notices a VM somebody resized by hand.

    kubectl patch k8sworkerpool default --type merge -p '{"spec":{"flavor":{"cpus":8,"memoryMB":16384}}}'
    kubectl get k8sworkerpool default -o custom-columns=PHASE:.status.rollout.phase,DONE:.status.rollout.workersDone,TOTAL:.status.rollout.workersTotal,NOW:.status.rollout.currentWorker

Each worker goes through the removal pipeline with a resize in the middle
instead of a delete:

    cordon (nodeName) -> ingress pool out -> drain (PDB) -> VolumeAttachment wait
      -> read the VM -> power off -> grow CPU/memory/system disk/data disks
      -> verify the shape -> power on -> wait Node Ready and the flavor to match
      -> uncordon

**Data disks grow too.** `spec.flavor.disks[].sizeGB` is applied when the VM is
cloned and, since 0.14.0, also in place: raising one makes every worker a
rollout candidate (`grow`), lowering one is a `recreate` because vCD cannot
shrink a disk. The controller grows the virtual disk in the same powered-off
window as CPU and memory, and the guest turns it into space on the next boot:
`vcd-grow-data-disks.sh` runs at the top of the pre-requisites stage and does
`pvresize` -> `lvextend -l +100%FREE` -> `resize2fs` (or `xfs_growfs`) for every
volume group the spec names. It is idempotent, it never shrinks, and it never
touches the root volume group - that one is grown by `vcd-grow-root.sh`. The
`DISKS` column of the page is the filesystem size, so the result is visible the
moment the worker comes back.

**A disk bigger in vCD than in the spec is not repaired, it is reported.** That
shape is what a human who grew the disk by hand produces, and the only way to
"fix" it would be a new VM - which destroys what is on the disk. The pool goes
`Ready=False` with reason `DiskLargerThanSpec`, names the mount and the sizes,
and touches nothing until the spec is raised to match (or the disk is shrunk
back). Replacing a worker for a smaller disk is a deliberate act: delete the
worker, and the replacement is created with the spec's size.

**The page can do it.** Under the flavour sheet there is a `DISKS RESIZE`
section: the OS disk, /var and /var/lib with their current sizes and an input
for the new one. The inputs stay disabled until `change` is ticked; `apply`
checks that nothing shrinks, counts the storage the change needs across every
worker against the storage profile's free space, and then asks before it sends
the request - the same confirmation the delete button uses. The rollout restarts
the workers one at a time, exactly as the API path does.

A resize that fails leaves the worker **powered off** and its step in `Failed`
rather than booting it with a shape that does not match the spec. Fix the cause,
then clear the step to retry it:

    kubectl patch k8sworkerpool <name> --subresource=status --type=json \
      -p '[{"op":"remove","path":"/status/nodes/<i>/resize"}]'

Returning `spec.flavor` to the worker's current shape also closes it: the next
pass finds nothing to do.
      -> ingress pool in

A change that cannot be applied in place takes the recreate branch after the
drain instead of powering off:

    cordon (nodeName) -> ingress pool out -> drain (PDB) -> VolumeAttachment wait
      -> power off -> delete the Node object -> delete the VM
      -> create the VM again in the same slot (new shape, new image)
      -> wait Node Ready and the flavor to match -> uncordon -> ingress pool in

The VM is read before anything is powered off, so a step that a status conflict
re-drove does not power-cycle a worker whose shape already matches, and a VM that
something started again is stopped rather than failing the slot. CPU, memory and
the system disk change in that one power-off window, and the worker is only
powered on again once vCD reports the target shape: a resize that only half
applied parks the slot `Failed` with the VM stopped, instead of booting a worker
that reports Ready with the wrong disk.

One worker at a time by default. `rollout.maxUnavailable` (int or percentage)
lets a batch be out of service together; PDBs remain the real brake, and a batch
whose drain cannot finish keeps retrying with the reason in
`status.nodes[].resize.message`. `rollout.order: Ascending` rolls `wrk-01`
first instead of last.

The drain in that pipeline spends the same `scaleDown.drainTimeout` budget a
removal does, counted from `status.nodes[].resize.drainStartedAt`. When it is
spent the roll escalates exactly like a scale-down: the pods left on the worker
are deleted through the API, the status message and a `DrainEscalated` warning
name the budgets that were bypassed, and the worker keeps draining with a fresh
budget before it is powered off. `scaleDown.waitForPDB: true` is the opt-out:
the roll pauses instead - `status.rollout.phase: Paused`, the worker's
`resize.phase: Failed` with the reason, and a `RolloutBlocked` warning - and
nothing on the worker is touched, so the operator decides when it may go.

A roll checks capacity too, before it takes anyone out of service: the delta the
resize adds (CPU, memory, system disk) has to fit, not the whole target flavor.
When it does not, `status.rollout.phase` is `Queued` with the shortfall in
`status.rollout.message`, the condition is `Ready=False`/`NoResourceAvailable`,
and no worker is cordoned; workers already in flight finish their step. See
[When the vDC is full](#when-the-vdc-is-full).

Every step is persisted before it is attempted, so a controller restart in the
middle of a roll resumes at the same worker instead of starting over - the same
mechanism that makes a named removal resumable.

While a roll runs, scale-in and `deleteWorkers` are refused with
`RolloutInProgress`; scale-up is allowed and only adds capacity. The pool itself
reports `Ready=False` with reason `RollingOut` for the whole roll, so
`status.conditions[]` and `status.rollout` never disagree - a worker keeps
`Ready` in Kubernetes for most of its replacement (it is drained, then stopped),
which used to make the pool look `Converged` in the middle of a roll. A worker that
does not come back within `rollout.readyTimeout` (default `10m`) is parked as
`Failed` with its VM intact, and with `rollout.pauseOnFailure: true` (the
default) the whole roll pauses there: `status.rollout.phase: Paused` and
`lastError` name the worker. Resolve it (usually `deleteWorkers`, then let the
pool create a fresh worker at the current spec) and the roll resumes.

vCD cannot shrink a VM - CPU and memory have no smaller setting, and a smaller
disk would destroy data - and another `spec.flavor.template` is another operating
system. Both are a **recreate**, not a resize: the worker goes through the same
cordon, pool-out and drain, and then its VM is deleted and created again in the
same slot with the new shape and image, under the same name and address, so the
ledger and `status.nodes` do not move. `status.nodes[].resize.recreate` is `true`
for the whole operation, the phases are `Cordoned`, `Deleting`, `Creating` and
`Booting`, and a `WorkerRecreate` event names the reason before anything is
drained.

A recreate is a fresh provision, so it is bounded by `spec.provisioning.timeout`
rather than `rollout.readyTimeout`, the join token is renewed while the guest is
still installing, and it consumes no free vDC capacity: the old VM is deleted
before the new one is created. Data on the worker's disks does not survive it -
that is exactly what makes a shrink possible.

A worker the controller adopted carries no record of the image it was cloned
from, so `status.nodes[].flavor.template` stays empty, and an unknown image is no
opinion: changing `spec.flavor.template` does not replace an adopted worker.
Replace it once (`deleteWorkers`) and the worker that replaces it carries the
record.

`strategy: Manual` disables automatic rolls: only workers annotated
`k8s-nodescale.github.io/resize=allow` are resized, which suits environments where
the maintenance window matters more than the API.

## Ownership

The pool owns every VM in its placement's vApp whose name starts with
`<spec.namePrefix>-wrk-`, together with the Node object of each of those
workers. That is a name-prefix rule, not a metadata rule: a VM created by
Terraform during the initial bootstrap carries no controller metadata and is
adopted on the first pass exactly like one the controller created itself.
Adoption puts the worker into `status.nodes`, reserves its address in
`status.ledger` and makes it a candidate for every deletion path.

Consequences worth knowing:

- Everything in `status.nodes` is deletable by the pool. There is no read-only
  class of worker, and `DeleteVM` has no ownership check.
- A VM created outside the pool that happens to match the prefix (a manual
  clone, a `terraform apply` that re-creates a removed worker) is adopted on the
  next pass and counted towards `spec.replicas`.
- Adoption is visible: a VM that enters `status.nodes` for the first time
  raises a `WorkerAdopted` event, and a worker adopted in the current pass is
  skipped by the scale-down of that pass, so an outside `apply` cannot turn into
  "the controller deleted a different worker".
- Because ownership is by prefix, the Terraform workers are the pool's workers
  too; see the Terraform integration contract below for how to remove one.

## Managing K8sWorkerPool address ranges

A cluster usually has one node subnet, and more than one pool can live in it: a
pool of large workers, a pool of small ones, both on the same org network, with
a different `namePrefix`, `flavor` and template. Each pool therefore declares the
part of the subnet it owns - an **address window** - and never allocates outside
it. Two pools sharing a CIDR do not collide because each one's allocator is
physically unable to return the other's addresses.

```yaml
ipPlan:
  cidr: 192.168.100.0/24
  wNodeOffset: 40        # first address of the window (offset from the network)
  nodeCount: 24          # how many addresses: .40-.63
```

`nodeCount` defaults to **10** and must be at least 1: the API server writes the
default into every pool, so a limit always exists and can be read back from the
object. There is deliberately no "whole network" mode - a pool that may take
everything says so with a number, so the size is visible in `kubectl get -o yaml`
and in review.

`vmIPOffset` moves the whole VM range into the subnet. Terraform's `ip_plan`
writes the named offsets relative to the start of that range, and `vm_ip_offset`
says where the range begins, so the rule is
`address = prefix + vmIPOffset + offset`. The gateway is the one address that
does not move: it belongs to the subnet, not to the range. This is the
acceptance case, the lab subnet `10.99.96.64/26` with offset 35:

```yaml
ipPlan:
  cidr: 10.99.96.64/26
  vmIPOffset: 35      # the range starts at .99
  dvmOffset: 2        # .101
  kubeapiLB: 3        # .102
  lbNodeOffset: 5     # .104 (lbNodeCount: 2 covers .104-.105)
  mNodeOffset: 7      # .106, three masters: .106-.108
  wNodeOffset: 10     # .109, the first worker
  nodeCount: 17       # .109-.125; the gateway .65 is untouched
```

A plan whose shifted window starts at or below the gateway, or ends past the last
usable address, is refused as `InvalidSpec` - nothing is clamped and nothing is
silently moved. The named offsets are checked the same way: a VIP or master range
that falls outside the prefix would otherwise be a reservation that protects
nothing.

What the controller always keeps out of a window, whatever it is set to: the
network and broadcast addresses, the gateway (offset 1), `kubeapiLB`,
`ingressLB`, `lbNodeOffset`/`lbNodeCount`, the masters (`mNodeOffset` for
`masterCount`), `dvmOffset`, and everything listed in `reserved`. Ordinals in
worker names are relative to the (shifted) `wNodeOffset`, so the first worker of
a pool whose window starts at .40 is still `namePrefix-wrk-01`.

### The rules, including every edge

1. **The window must fit.** `vmIPOffset + wNodeOffset + nodeCount - 1` may not
   pass the last usable address (the broadcast, so `total - 2`). A pool that asks
   for more is refused with `InvalidSpec` and nothing is created.
2. **`nodeCount: 0` is not a mode.** The CRD minimum is 1 and the controller
   repeats the check, because a zero used to be read as "unbounded" and a typo
   would have handed a pool the entire subnet.
3. **Growth stops at the edge.** A `replicas` above the window's capacity does
   not fail the pool: the address is taken *before* the VM is cloned, so no
   half-created VM is left behind, the workers that exist stay untouched,
   `spec.replicas` keeps the operator's intent and `Ready=False` carries
   `ScaleUpFailed` with "no free IPs in the pool's window". The pass retries, so
   raising `nodeCount` recovers by itself.
4. **Scale-in frees addresses for the same pool only.** Freed addresses go to
   the pool's ledger and are reused first on the next scale-out. They are not
   "returned to the network": they are outside every other pool's window anyway.
5. **Lowering `nodeCount` below the number of addresses in use touches nothing.**
   Existing workers keep their addresses (ownership is by `namePrefix`, and an
   adopted worker is not asked where its address came from), nothing is drained
   or deleted, and no new address is handed out until in-use drops to the new
   limit. The pool then grows again - up to the new, smaller limit.
6. **A worker whose VM disappeared frees its address.** The write-off path
   releases it, and the next scale-out can take it back.
7. **A queued slot already holds an address.** The vDC capacity pre-flight parks
   a worker as `Queued`; that slot has its address reserved and counts against
   the window, because it is a worker that will exist.
8. **Adopted workers count too.** A VM created by Terraform or by hand that
   matches the prefix enters `status.nodes` and the ledger. If that leaves the
   pool over its window, growth stops (rule 3) but nothing is removed.
9. **Changing `cidr` in place is not a migration.** The ledger's addresses
   belong to the old network; treat a different CIDR as a new pool.
10. **Overlap between two pools is not refused by the API yet.** Each pool has
    its own ledger, so two pools with overlapping windows will really hand out
    the same address. Keep windows disjoint by hand; the admission webhook
    (roadmap 5) is what makes the API refuse the second one, and a
    controller-side guard reports the conflict until then.
11. **`vmIPOffset` moves the range, not the subnet.** Every named offset is
    applied on top of it; the gateway stays at `prefix+1`. `dvmOffset` used to
    live in `spec.vcd` and is now part of `spec.ipPlan`, because it is an address,
    not a platform detail: **move it when upgrading** - the CRD prunes the old
    field, so a pool that keeps `spec.vcd.dvmOffset` would silently stop
    reserving the deployment VM. `lbNodeOffset` with `lbNodeCount` covers the
    load-balancer pair; anything the block does not name still goes in
    `reserved[]`. The ledger stores addresses rather than offsets, so changing
    only `vmIPOffset` never moves a worker that is already allocated - but it
    does change which addresses are free, so check `status.ledger.used` before
    changing it on a live pool.

### A worked example on a /24

`192.168.100.0/24`, `.1` gateway, `.2` and `.3` the API and ingress VIPs,
`.4-.6` the masters, `.7-.253` for workers:

| pool | `wNodeOffset` | `nodeCount` | window |
|---|---|---|---|
| `large` | 7 | 48 | `.7-.54` |
| `small` | 55 | 8 | `.55-.62` |
| `gpu` | 63 | 8 | `.63-.70` |
| _free_ | 71 | - | `.71-.253` for the next pool |

The page shows the same thing per pool: a `NODE IPS` line with the window, the
addresses in use against `nodeCount`, and a warning when the pool is close to
its edge - the node-level equivalent of the pod-block warning.

## Drift, missing workers and the reconciliation policy

0.3.x behaviour, for the record: a worker that disappeared without a request
was replaced immediately and silently. `status.observedReplicas` simply drops, the pool sees
`spec.replicas > observed` and provisions a new worker - under a new address and
therefore a new name, because the vanished worker's address stays reserved in
`status.ledger.used`. A `deleteWorkers` entry that names an already-absent
worker is pruned without touching `replicas`, which then triggers that
replacement. Nothing reports the hole: the pool just converges to a smaller,
differently named cluster.

The behaviour is decided by `spec.reconciliation.policy`.

| Value | Meaning |
| --- | --- |
| `Notify` (default) | never create a VM for a worker that disappeared outside the loop; report it |
| `AutoHeal` | recreate the disappeared worker in its own slot: same name, same address |

`Notify` is the default because creating a VM is the expensive, state-creating
decision - healing has to be opted into. Both values act only on slots the pool
owns (see **Ownership**); neither touches masters, the DVM or VMs outside the
prefix, and a worker with a pending removal is never healed.

The unit of reconciliation is the **slot**: one address in `status.ledger.used`
plus the worker name derived from its ordinal. A slot whose VM is gone keeps its
address reserved and is reported in `status.nodes` with phase `Missing`, so
`status` shows a hole (`Ready=False`, reason `WorkerMissing`, message naming the
worker and its IP) instead of quietly shrinking to the new reality.

| Situation | `Notify` | `AutoHeal` |
| --- | --- | --- |
| VM gone, Node object gone or stale | report, keep the slot reserved, create nothing | recreate the worker in its slot; the new kubelet re-registers the same Node object |
| Node object gone, VM alive | report; the message carries the manual command | reboot the guest once and let kubelet re-register |
| `deleteWorkers` names a worker that is already gone | prune the entry and set `spec.replicas` to the observed count, so the CR is lined up with reality and nothing is created | same: an explicit removal always wins over healing |
| `spec.replicas` lowered while a slot is already missing | write the missing slot off, no running worker is deleted | same |

The reserved address belongs to that slot: writing the slot off (a scale-in, or
a `deleteWorkers` entry naming it) frees the address, and an `AutoHeal` refills
it with the same name. A plain scale-out never steals a reserved address, so a
missing worker cannot be silently replaced by a differently named successor.
`AutoHeal` is bounded - a fixed back-off (`reconciliation.autoHealBackoff`,
default `2m`) between attempts and a retry limit
(`reconciliation.autoHealRetries`, default `3`), after which the slot is parked
as `Failed` with the reason and nothing else is retried - so a broken template
cannot spin.

### Controller placement, the last worker, and scale from zero

The controller has to outlive the pool for two operations: removing the last
worker and going from zero workers back to N. Both need a pod that does not run
on a pool worker, because a pass that deletes its own last host cannot finish:
the process dies with the VM, and nothing is left to write `status` or to create
the next worker.

**Recommended: run the controller on the control plane.** It asks for 100m CPU
and 512Mi; the masters in this platform have 2 vCPU and ~3.8GiB allocatable, so
the footprint is negligible next to etcd, apiserver and CoreDNS. Masters are
never pool members - the pool only owns `<namePrefix>-wrk-*` - so they are not
deletable through the CRD and the controller cannot delete its own host.

```yaml
# values-control-plane.yaml
nodeSelector:
  node-role.kubernetes.io/control-plane: ""
tolerations:
  - key: node-role.kubernetes.io/control-plane
    effect: NoSchedule
replicaCount: 2
affinity:
  podAntiAffinity:
    requiredDuringSchedulingIgnoredDuringExecution:
      - labelSelector:
          matchLabels:
            app.kubernetes.io/name: vcd-nodescale
        topologyKey: kubernetes.io/hostname
```

```
helm upgrade vcd-nodescale vcd-nodescale -n nodescale-system \
  --repo https://k8s-nodescale.github.io/vcd-k8s-node-controller \
  -f values-control-plane.yaml
```

- Two replicas with `leaderElection: true` (the chart default) make a master
  rebuild or a restart a non-event; the required anti-affinity keeps them on
  different masters, and an unsatisfiable anti-affinity (single master) leaves
  one replica `Pending`, which is the right failure mode.
- With the controller off the pool, `scaleDown.minReplicas: 0` is supported and
  `spec.replicas` may go to 0 and back up. The pool at 0 reports `0/0 workers
  Ready` and `Converged`.
- Emptying the pool is possible, but it is a deliberate owner decision, not
  something the controller does because a number in the spec says so - see
  [The last worker is a deliberate choice](#the-last-worker-is-a-deliberate-choice).
- While the pool is at zero the cluster has no workers, so ingress, workload
  pods and the CSI node plugins are gone by definition. The control plane,
  CoreDNS, the controller and the vCD API remain, which is exactly what is
  needed to bring workers back.
- Check that CoreDNS can run on a master before emptying the pool: the
  controller resolves the vCD API through cluster DNS. kubeadm's CoreDNS
  tolerates the control-plane taint and normally lands there; if it does not,
  set `dnsPolicy: Default` on the controller (chart value from 0.4.0).

Caveats of the control-plane placement: the pod holds vCD credentials with
VM-delete rights, and now runs next to etcd - keep the vCD account scoped to the
cluster's VDC and vApp, and do not run the controller with an admin account. A
master that is destroyed takes the pod with it, though the CR `status` is the
source of truth and the remaining replica resumes immediately.

#### The last worker is a deliberate choice

Emptying the pool is never an accident and never a side effect of a count: it
needs `scaleDown.minReplicas: 0` and, from 0.4.0,
`scaleDown.allowLastWorker: true`. Without the flag a request that would take
the pool to zero is refused with `LastWorkerProtected` and the worker is left
alone. **Deleting the last worker is a critical event for everything that runs on
the cluster** - set the flag only when you mean it, and read the following first:

- Every pod on that worker is evicted: ingress-nginx, any CoreDNS replica that
  landed there, metrics-server, the CSI node plugins, the calico-node DaemonSet.
  A PodDisruptionBudget whose `minAvailable` equals its current replica count
  (the classic `minAvailable: 1` on a single-replica workload) is honoured
  until `drainTimeout` and then bypassed, with the budget named in `status`
  and in a `DrainEscalated` warning: on the last worker the workload has
  nowhere else to go, so waiting can never end differently. The pod is deleted
  and comes back when the pool does. Set `scaleDown.waitForPDB: true` to stop
  at `Failed` with the VM kept instead.
- What remains is the control plane, CoreDNS when it can run on a master, the
  controller and the vCD API. Nothing else can be scheduled, so every workload
  with a PDB, a `hostPort` or a `local`/`hostPath` PV is down until the pool is
  refilled. On a cluster with one worker this is a full outage of the payload, by
  design, on request.
- Scaling back up from 0 is a cold start: new VMs, cloud-init, kubelet join,
  calico and CSI - minutes per worker, not seconds. Do not empty the pool
  "overnight to save resources" and expect a fast morning.

Two cases are refused regardless of the flag, because they are physics rather
than policy: the node the controller itself runs on (a pass that deletes its own
host cannot write `status` or create the replacement - move the controller off
the pool instead), and a worker whose `hostPath`/`local` PVs would be destroyed
(`scaleDown.force` overrides only the PV check; a PDB is bypassed only by
the escalation after `drainTimeout`).

The floor and the flag are evaluated against what the pool can actually serve:

- `minReplicas` counts workers able to serve, not rows in `status`. A `Missing`
  slot (its VM is gone) and a `Failed` slot (a drain timed out) are not
  capacity, so a pool with one `Ready` and one `Missing` worker is treated as a
  one-worker pool.
- Writing off a `Missing` slot is the one removal that takes nothing out of
  service, so the floor never blocks it. It still may not empty the pool: the
  write-off of the last slot needs `allowLastWorker: true` like any other
  removal.
- `minReplicas` defaults to `1` in the CRD. A manifest that omits it is still
  protected; emptying the pool always needs `minReplicas: 0` written out.
- Setting `allowLastWorker: true` with a higher floor is contradictory and the
  pool reports `InvalidSpec` rather than quietly refusing every removal.
- If the policy changes while a drain is already under way, the removal is
  refused and the cordon is reverted: the worker is uncordoned, clears
  `deleteStartedAt` and goes back to `Ready` instead of staying `Draining`
  under a refusal. Once the phase is `Deleting` the VM is already being
  stopped, so the removal finishes rather than leaving a half-deleted worker.

| Situation | Result |
| --- | --- |
| `replicas: 3`, `minReplicas: 1`, remove one | allowed, 2 serving workers remain |
| 1 `Ready` + 1 `Missing`, `minReplicas: 1`, remove the `Ready` one | refused (`MinReplicasProtected`) |
| 1 `Missing` slot, `minReplicas: 1`, `deleteWorkers: [<that slot>]` | refused (`LastWorkerProtected`), address stays reserved |
| same, with `minReplicas: 0` + `allowLastWorker: true` | written off, pool becomes empty |
| `allowLastWorker: true`, `minReplicas: 1` | `InvalidSpec`, nothing reconciled |

### Deleting the pool object

`kubectl delete k8sworkerpool <name>` removes the pool **and its workers**. The
object carries the finalizer `k8s-nodescale.github.io/workerpool-cleanup`, so it
does not disappear until every worker has been drained, removed from the ingress
pool, stopped, deleted in vCD and had its address released. Only then is the
finalizer dropped and the CR garbage-collected:

    kubectl delete k8sworkerpool kion-web-dev
    kubectl get k8sworkerpool kion-web-dev -w   # Terminating until done

What this means in practice:

- **It is not a scale-down.** `minReplicas` and `allowLastWorker` do not apply:
  the owner asked for the whole pool, so every worker goes, including the last
  one. `status` reports `PoolDeleting` with the number of workers left.
- The two physics refusals still hold: a worker the controller itself runs on
  (`WorkerHostsController`) and a worker whose `hostPath`/`local` volumes would
  be lost (`VolumeDataAtRisk`). The object stays `Terminating` with the reason in
  `status.conditions` until the obstacle is removed - move the controller off
  the pool, or set `scaleDown.force` / annotate the node with
  `k8s-nodescale.github.io/force-delete=true` if the data really is disposable.
- One worker is advanced per pass, like a scale-down, so a drain that waits for
  a PDB does not block the work queue. The same `drainTimeout` budget and the
  same post-budget escalation apply; `waitForPDB` is ignored here, because a
  budget that never allows a disruption would otherwise pin the finalizer
  forever.
- Deleting the namespace or the vApp does not bypass this: the CR stays until
  the workers are gone. A pool created before the finalizer existed picks it up
  on the first reconcile, so an upgrade needs no migration.
- Do not strip the finalizer by hand (`kubectl patch ... -p
  '{"metadata":{"finalizers":null}}'`) unless the workers are already gone:
  that orphans the VMs, the Node objects and the ingress pool members with
  nothing left to own them.

## Management UI

The chart can run an optional second container in the same Pod, `nodescale-ui`.
It serves one page and a small JSON API over the same `K8sWorkerPool` objects.
It never talks to vCD: every action it offers is an edit to the CRD, so the
controller decides what happens exactly as it would for `kubectl`.

```yaml
ui:
  enabled: true
```

With `ui.enabled: true` the chart also creates a Service and an Ingress, both
named `nodescale-ui`, and the page answers under `/nodescale-ui`:

```
http://<any-node-ip>:<ingress-http-node-port>/nodescale-ui/
https://<any-node-ip>:<ingress-https-node-port>/nodescale-ui/
```

The ingress has no `host` by default (`ui.ingress.host`), so it answers on any
name; set one where a real hostname exists.

The header prints the release the page belongs to (the chart's `appVersion`,
passed as `--release`) beside the product name, so a screenshot or a support call
says which build is being looked at.

HTTPS works on the ingress controller's HTTPS port with its own self-signed
certificate, and the page is also served over plain HTTP. No redirect is set:
behind NodePorts a redirect drops the port and points at `:443`, which is not
open, and a certificate is matched by name, which a catch-all rule does not
have. With a real hostname, set `ui.ingress.tls.secretName` to a TLS Secret and
`ui.ingress.tls.redirect: true` to move everyone onto HTTPS.

### Resetting a UI password

The page has no "change password" form and no password store of its own: the
accounts are a `users.yaml` file inside a Kubernetes Secret, and the sidecar
re-reads that Secret every `ui.auth.refreshInterval` (60 seconds). A reset is
therefore a Secret edit, not a restart.

The Secret is `ui.auth.secretName` (`nodescale-ui-auth` by default) in the
release namespace, and the account list is its `users.yaml` key:

```yaml
admins:
  - username: admin
    passwordHash: <bcrypt>
viewers:
  - username: viewer
    passwordHash: <bcrypt>
```

Generate a hash and patch the file in place:

```bash
NS=nodescale-system
SECRET=nodescale-ui-auth
USER=admin

# 1. a bcrypt hash for the new password (any of these works)
HASH=$(htpasswd -nbB "$USER" 'new-password' | cut -d: -f2)
# or: HASH=$(docker run --rm httpd:2 htpasswd -nbB "$USER" 'new-password' | cut -d: -f2)

# 2. take the current file, swap the hash of that one user, put it back
kubectl -n "$NS" get secret "$SECRET" -o jsonpath='{.data.users\.yaml}' | base64 -d > /tmp/users.yaml
python3 - "$USER" "$HASH" <<'PY'
import sys, re, pathlib
user, h = sys.argv[1], sys.argv[2]
p = pathlib.Path("/tmp/users.yaml")
t = p.read_text()
t = re.sub(r"(- username: %s\n\s+passwordHash: )\S+" % re.escape(user), r"\g<1>" + h, t)
p.write_text(t)
PY
kubectl -n "$NS" create secret generic "$SECRET" \
  --from-file=users.yaml=/tmp/users.yaml \
  --dry-run=client -o yaml | kubectl apply -f -

# 3. the sidecar picks it up within ui.auth.refreshInterval
kubectl -n "$NS" logs deploy/vcd-nodescale -c ui --tail=5 | grep auth
```

Two consequences worth knowing before doing it:

- **Every session ends.** The cookie is signed with a key derived from the
  `users.yaml` bytes, so any edit - one password, one account added or removed -
  invalidates every signed-in browser. That is deliberate: a rotated password
  must not leave an old session alive.
- **Nothing rotates by itself.** The chart creates the Secret only when it does
  not exist (`lookup` guard plus `helm.sh/resource-policy: keep`), and the
  Ansible role writes it only when it is absent. Re-running either does not
  change a password; it would also overwrite an operator's reset. The Ansible
  path additionally leaves the generated plaintext on the control host in
  `<playbook_dir>/.credentials/<inventory_hostname>/nodescale-ui-{admin,viewer}`
  (mode 0600) - that file is a record, not the source of truth.

### Where the platform credentials live

Which Secret exists depends on `platform`, and only that one is rendered: a
vSphere installation has no `VCD_*` in its Pod at all, and a vCD installation
has no `VSPHERE_*`. The keys are discrete, one per setting - the CSI INI format
is not inherited, because a flat key set is easier to create, rotate and review.

- **vCD** (`platform: vcd`) - one Secret, `vcd.existingSecret` (default
  `vcd-credentials`) in the release namespace, keys `url`, `user`, `password`,
  `org`, `vdc`, `insecure`. The chart mounts it as `VCD_*`; the controller is the
  only thing that reads them. `org`/`vdc` are also the installation's answer to
  a pool that names a different org or vDC: the pool is refused rather than
  silently ignored. The Ansible role creates the Secret when it is missing, so a
  manual rotation survives a re-run.
- **vSphere** (`platform: vsphere`) - one Secret, `vsphere.existingSecret`
  (default `vsphere-credentials`) in the release namespace, keys `url`, `user`,
  `password`, `insecure`. Only the connection is here: `datacenter`, `cluster`,
  `resourcePool`, `folder`, `datastore` and `network` are in each pool's
  `spec.vsphere`, because they say where one pool lives rather than who the
  controller authenticates as. The connection is process-wide (one login,
  lazily, shared by every pool).
- **The folder boundary** is not a credential: `vsphere.folderRoot` is a chart
  value rendered as `VSPHERE_FOLDER_ROOT`, and every pool folder is checked
  against it. It is a property of the installation because a pool that names
  its own root would be naming its own limit.
- **Missing credentials do not restart the controller.** Every key is an
  optional `secretKeyRef`, so the Pod starts even when the Secret is absent or
  incomplete. `/readyz` then reports which variable is empty (Helm `--wait` sees
  the install is not done), and every affected pool carries a `CloudError`
  naming the key. Fix the Secret and restart the Deployment to pick it up: the
  values are read once at startup, not hot-reloaded.
- **Option A for a cluster that already has CSI credentials.** The cluster may
  have `vmware-system-csi/vsphere-config-secret` for the vSphere CSI driver. A
  Pod can only mount Secrets of its own namespace, and the chart cannot read
  another namespace, so copy the three connection values once into our
  namespace in the discrete-key format (see [Install](#install)). The
  controller is not granted `get` on Secrets in another namespace, and no Hook
  job sits between the two.
- **What protects them.** A Kubernetes Secret is base64, not encryption: it is
  protected by the API server's RBAC (only the controller's ServiceAccount and
  whoever may read Secrets in that namespace), by etcd access control, and by
  encryption-at-rest only if the cluster enables it. There is no second layer
  here - treat the Secret as the credential itself. The UI account hashes are
  different: they are bcrypt (one-way), and the plaintext of those passwords
  exists only where it was generated - the `nodescale-ui-initial-passwords`
  Secret until the cluster owner deletes it, or the control host's
  `.credentials` file.

```bash
# read the platform credential when you actually need it
kubectl -n nodescale-system get secret vsphere-credentials \
  -o jsonpath='{.data.url}' | base64 -d; echo
# and, if the cluster owner decides so, drop the generated UI passwords
kubectl -n nodescale-system delete secret nodescale-ui-initial-passwords
```

### Looking at the page during development

The pool picker above the flavour and replicas panes only appears when the
cluster has more than one K8sWorkerPool - with one pool there is nothing to
choose, and a dead control is worse than no control. Append `?dev=1` to see it
anyway:

```
http://<node-ip>:<ingress-http-node-port>/nodescale-ui/?dev=1
```

The parameter keeps the bar and its select on screen for a single-pool cluster
and changes nothing else; without it the page behaves exactly as documented.
It exists so the layout can be reviewed before a second pool exists.

### What the page does

| Action | What it changes |
| --- | --- |
| scale-out `+1`, scale-in `-1`, set replicas | `spec.replicas` |
| apply flavor | `spec.flavor.cpus`, `.memoryMB`, `.osDiskGB` (only the fields you fill in) |
| delete a worker | appends the name to `spec.scaleDown.deleteWorkers` |

The replicas pane counts what exists: `observed` is the workers that have a VM, and
a slot waiting for capacity is named beside it (`· 1 queued`), because a queued
slot has nothing in the platform to be counted as.

Every gate still applies: `scaleDown.minReplicas`, `allowLastWorker`, the drain,
the last-worker guard and the node-local-volume refusal. A request the pool
refuses shows up as the pool's `Ready` condition message, which the page
displays under the summary.

The capacity pane answers "how many more workers fit": each bar carries `+N`, the
binding dimension is highlighted, and `FITS n MORE WORKERS - limited by <dim>`
names it. `?` opens the five dimensions with their charge and the free slice each
was divided out of. The numbers are slices, not totals - the hosts are shared, and
a worker charges more than it burns, so shrinking the pool does not enlarge them
much. Where the platform reports physical capacity, `Assume 2 vCPU : 1 core`
writes `spec.capacity.cpuPerCore` (see [Overcommitting
CPU](#overcommitting-cpu-where-the-limit-is-physical-vsphere)); the write is
disabled while the pool has an operation in flight, like every other action.

The table is one row per slot: CPU and memory, each in three columns - requests,
limits and real utilisation. Each column is coloured on its own: green below
80%, orange from 80% to 90%, red at 90% and above. A node that is green on
requests and red on real utilisation is exactly the case worth looking at.

Requests and limits come from the pods on the node against its allocatable
capacity. Real utilisation is scraped from node-exporter pods
(`ui.nodeExporter`, default label
`app.kubernetes.io/name=prometheus-node-exporter`, port 9100); when those are
absent the sidecar falls back to `metrics.k8s.io`, and when neither answers the
column shows a dash instead of a number.

### Authentication

Authentication is on by default. Two groups live in one Secret
(`ui.auth.secretName`, default `nodescale-ui-auth`, key `users.yaml`):

```yaml
admins:
  - username: admin
    passwordHash: "$2a$10$..."
viewers:
  - username: viewer
    passwordHash: "$2a$10$..."
```

- `admins` may read and change, `viewers` may only read. The page hides the
  controls for a viewer and the server refuses the request with `403`, so the
  hiding is cosmetic and the refusal is the control.
- A name listed in both groups is an admin.
- Passwords are bcrypt hashes: `htpasswd -nB <user>` and copy the hash. The
  Secret is re-read every `ui.auth.refreshInterval` (60s), so a rotation needs
  no restart.
- A missing or unparsable Secret closes the page: everything except
  `/nodescale-ui/healthz` answers `503` instead of opening.

The chart creates **no** Secrets. Two must exist before `helm install`, and they
are a pair, because the passwords belong to the hashes:

| Secret | content | read by | deletion |
| --- | --- | --- | --- |
| `nodescale-ui-auth` (`ui.auth.secretName`) | `users.yaml`, bcrypt hashes | the page | never - signing in needs it |
| `nodescale-ui-initial-passwords` (`ui.auth.initialPasswordsSecretName`) | `passwords`, the plaintext | the owner, once | by the owner, when convenient |

Both are written in the same step, and only while `nodescale-ui-auth` does not
exist yet: if the accounts Secret is already there, the plaintext is unknown (or
was already deleted), and writing a new one would produce a Secret whose
passwords do not match the hashes.

The Terraform + Ansible pair does it for you: the role generates the passwords on
the control host (`lookup('password')`, kept in
`<playbook_dir>/.credentials/<host>/nodescale-ui-admin` and `…-viewer`, mode
`0600`) and creates both Secrets. Where Ansible does not install the chart, or
where an external secret store owns them, create the two by hand:

```bash
# users.yaml: the two groups, each account with its bcrypt hash
# (htpasswd -nB <user> prints "<user>:$2y$...", take the part after the colon)
cat > users.yaml <<EOF
admins:
  - username: admin
    passwordHash: "$(htpasswd -nB admin | cut -d: -f2)"
viewers:
  - username: viewer
    passwordHash: "$(htpasswd -nB viewer | cut -d: -f2)"
EOF

kubectl -n nodescale-system create secret generic nodescale-ui-auth \
  --from-file=users.yaml=users.yaml

kubectl -n nodescale-system create secret generic nodescale-ui-initial-passwords \
  --from-literal=passwords="admin: <admin-password>
viewer: <viewer-password>"
```

Reading the passwords, and removing them:

```bash
kubectl -n nodescale-system get secret nodescale-ui-initial-passwords \
  -o jsonpath='{.data.passwords}' | base64 -d

# nothing reads this Secret and no upgrade recreates it - deleting it is final
kubectl -n nodescale-system delete secret nodescale-ui-initial-passwords
```

Neither Secret is part of a release: `helm upgrade` never touches them and
`helm uninstall` leaves them, so a reinstall keeps the accounts. Rotation is one
command - put a new bcrypt hash into `users.yaml` of `nodescale-ui-auth`, and the
page picks it up within `ui.auth.refreshInterval`, ending every session (the
cookie key is derived from that file).

Signing in happens on a form at `/nodescale-ui/login`, not in the browser's
Basic dialog: the page sets a signed cookie (`HttpOnly`, `SameSite=Strict`,
`Secure` when the request is HTTPS, lifetime `ui.auth.sessionTTL`, 12h by
default) and `sign out` in the header clears it. An unauthenticated visitor is
redirected to the form; only the API answers `401`.

The cookie is signed with a key derived from `users.yaml`, so any change to the
accounts - a rotated password, an added or removed user - ends every session at
once, without a restart and without waiting for the cookie to expire.

HTTP Basic is still accepted, so a script or `curl` does not have to keep a
cookie. Writes additionally require the header `X-Requested-With:
nodescale-ui`, which a cross-site form cannot set:

```
curl -u admin:'<password>' -X POST \
  -H 'Content-Type: application/json' \
  -H 'X-Requested-With: nodescale-ui' \
  -d '{"replicas":3}' \
  http://<node>:<port>/nodescale-ui/api/pools/kion-web-dev/replicas
```

Every accepted change is logged with the account and recorded on the pool:

```
kubectl get k8sworkerpool kion-web-dev \
  -o jsonpath='{.metadata.annotations.k8s-nodescale\.github\.io/last-action-by}'
```

### Turning it off

`ui.enabled: false` is the default and deploys nothing: no container, no
Service, no Ingress, no Secret.

## Terraform integration contract

- The Terraform module installs this chart behind a `node_controller.enabled`
  toggle and pins `chart_version` / `image_tag` (currently `1.1.1`).
- The module also passes `platform` explicitly (`vcd` or `vsphere`), the
  platform Secret name, the vSphere folder root, and the namespace
  `nodescale-system`. The chart refuses to render without `platform`: the value
  decides which credentials are mounted, and guessing it would either leak an
  unused secret reference or leave the controller without the one it needs.
- **Once the controller is enabled, do not use Terraform to manage worker count
  or worker LB pool membership.** Use the CRD instead. The Terraform module's
  README must state this explicitly.
- Initial cluster bootstrap remains Terraform + Ansible/DVM; the controller only
  handles post-bootstrap scaling.
- The workers Terraform creates are adopted by the pool like any other
  (`<namePrefix>-wrk-*`), which makes them deletable by the CRD. Do not remove a
  bootstrap worker with `spec.scaleDown.deleteWorkers`: Terraform still owns
  that VM in state and will re-create it at the same address, while the pool has
  freed the address and may hand it to a different worker. Remove bootstrap
  workers through Terraform (`workers.vm_count`) and lower `spec.replicas` in the
  same change so the pool does not scale back up.
- `spec.reconciliation.policy` defaults to `Notify` from 0.4.0: a worker that
  disappears without a request is reported, not replaced. `AutoHeal` is an
  explicit opt-in.

### Address plan: the Terraform block and the CRD field

The controller reads the numbers the cluster was built with, so a manifest can be
read next to the tfvars it mirrors. Names are kept where they differ only in
spelling:

| `ip_plan` (Terraform) | `spec.ipPlan` (CRD) | Meaning |
| --- | --- | --- |
| `cidr` | `cidr` | The node subnet; the gateway is `prefix+1`. |
| `vm_ip_offset` | `vmIPOffset` | How many addresses are skipped before the VM range starts. |
| `dvm` | `dvmOffset` | The deployment VM (bootstrap host). |
| `kubeapi_lb` | `kubeapiLB` | The API VIP. |
| `ingress_lb` | `ingressLB` | A dedicated ingress VIP, when there is one. |
| `lb_node` | `lbNodeOffset` | The first load-balancer VM; `lbNodeCount` says how many follow (Terraform states only the first). |
| `m_node` | `mNodeOffset` | The first master; `masterCount` says how many. |
| `w_node` | `wNodeOffset` | The first worker. |
| - | `nodeCount` | The size of the pool's window, default 10. Terraform does not state it: the pool owns that part of the range. |
| - | `reserved[]` | Addresses the block does not name (a second ingress VIP, a jump host, ...). |

`vmIPOffset` defaults to 0, which is exactly the older shape where the offsets are
absolute inside the subnet. The vCloud project keeps that shape until it is
updated to write `vm_ip_offset` like the vSphere one; a manifest does not change
in that move except that the range start becomes explicit.

## Design

See [`docs/conception.md`](docs/conception.md) for the full decision record,
architecture, algorithms and open questions.

## Container image

The image is published to Docker Hub on a `v*` tag:
`docker.io/werton13/vcd-k8s-node-controller` (`.github/workflows/docker-publish.yaml`).

Build locally (the Dockerfile uses `golang:1.27.1-alpine` and
`gcr.io/distroless/static:nonroot`):

```
docker build -t docker.io/werton13/vcd-k8s-node-controller:1.4.11 .
```

Public module defaults are used inside the build. On a restricted network,
override them:

```
docker build \
  --build-arg GOPROXY=https://nexus.example.com/repository/golang/ \
  --build-arg GOSUMDB=off \
  -t docker.io/werton13/vcd-k8s-node-controller:1.4.11 .
```

Push (or use `make image-push`):

```
docker login docker.io
docker push docker.io/werton13/vcd-k8s-node-controller:1.4.11
docker push docker.io/werton13/vcd-k8s-node-controller:latest
```

The image is `linux/amd64` and runs as distroless `nonroot` (UID 65532).

## Releasing a new version

Every version of the controller ships to four places. Missing one is how the
chart, the image and the Terraform pin drift apart (`0.1.1` in tfvars while
`0.1.5` ran), so do all of them in one pass:

1. **Version bump in this repo** - `Makefile` (`TAG`), `charts/vcd-nodescale/Chart.yaml`
   (`version` + `appVersion`), `internal/cloudinit`'s `RenderVersion` when the guest
   scripts change, and the image examples in this README.
2. **Image** - `make image` then `make image-push` (pushes `:<tag>` and `:latest`).
   Built locally: the `docker-publish` workflow needs `DOCKERHUB_USERNAME` /
   `DOCKERHUB_TOKEN` and fails without them.
3. **Chart on GitHub Pages** - `helm package charts/vcd-nodescale`, copy the
   `.tgz` into a `gh-pages` checkout, `helm repo index . --url
   https://k8s-nodescale.github.io/vcd-k8s-node-controller/`, commit and push. The
   Pages deploy job can sit `queued` for 10+ minutes; verify
   `https://k8s-nodescale.github.io/vcd-k8s-node-controller/vcd-nodescale-<tag>.tgz`
   returns 200 before calling it done.
4. **Pins in the consumers** - the same version in all three:
   - `tf-vcloud-k8s` `variables.tf` (`node_controller.chart_version` /
     `image_tag` defaults) - commit and push branch `dev`;
   - test/production `terraform.tfvars` files (`node_controller` block) - the
     authoritative pin, it is what Ansible installs;
   - `k8s-kubeadm-r2` `roles/k8s_addons_node_controller/defaults/main.yml`
     (both vars) and the role README table - commit and push branch `dev`.

Finally tag `v<version>` and push: `ci` must be green, and `docker-publish`
runs even though it cannot log in.

## License

Apache-2.0, see [`LICENSE`](LICENSE).

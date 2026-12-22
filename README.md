# vcd-k8s-node-controller

## Description

Kubernetes controller (operator) for worker nodes on VMware Cloud Director (vCD)
or VMware vSphere. It owns the worker lifecycle through `K8sWorkerPool`: creates
VMs from a template, boots and joins them to the cluster, adopts existing
workers by name prefix, scales in/out, replaces drifted workers and rolls
compute-spec changes. It also manages the worker IP plan, guest bootstrap and
profile policy, capacity pre-flight and pool status. One installation serves one
platform: `vcd` or `vsphere`.

<details>
<summary><b>Features</b></summary>

- **Declarative CRDs:** cluster-scoped `K8sWorkerPool` and immutable
  `K8sWorkerProfile`; pools reference a profile by `spec.profileRef`. CRD
  defaults are safe: `rollout.strategy: Manual`, `reconciliation.policy: Notify`,
  `profileReconcile.allow: false`, `scaleDown.minReplicas: 1`,
  `capacity.preflight: true`.
- **Worker lifecycle:** scale-out with bootstrap token and cloud-init join,
  adoption of existing `<namePrefix>-wrk-*` workers, scale-in, named deletion
  (`scaleDown.deleteWorkers`), rolling replacement
  (`k8s-nodescale.github.io/replace-worker`), PDB-aware drain with escalation
  after `drainTimeout` or `waitForPDB`, node-local-volume guard with pool/per-node
  force, last-worker guard (`minReplicas: 0` + `allowLastWorker`), and
  break-glass finalizer guard for deletion of the pool object.
- **IP plan / IPAM:** Terraform `ip_plan` compatibility, non-negative
  `vmIPOffset`, explicit `ipPlan.gateway` with first-host fallback (validated and
  reserved, never shifted by `vmIPOffset`), address windows and `nodeCount`,
  infrastructure reservations, persistent ledger, lowest-free-ordinal
  allocation, and IP conflict avoidance.
- **Platform providers:** vCD (`govcd` catalog clone, guest customization) and
  vSphere (clone, SCSI bus/unit disk addressing,
  `coresPerSocket`, datacenter/cluster/resource pool/folder/datastore/network
  placement, optional ESXi host pin, `guestinfo` cloud-init, compute-cluster and
  datastore capacity).
- **Guest bootstrap and profiles:** containerd configuration (1.x/2.x layouts,
  sandbox image, mirrors, TLS), pinned Kubernetes and cri-tools versions,
  apt/Kubernetes source and key, custom CA bundle, NTP/chrony, timezone,
  SSSD/domain auth, sudoers and access groups, sysctls, kernel modules, SSH
  keys/allow sources, and installation-wide `nodescale-bootstrap` ConfigMap
  defaults; `spec.join.labels`/`spec.join.taints` apply node attributes;
  profile drift detection and gated one-by-one profile reconcile.
- **Drift and recovery:** `Notify` or `AutoHeal` (bounded retries and backoff),
  missing slots stay reserved, lost Node power-cycle heal, and provisioning
  timeout watchdog.
- **Capacity and resize:** quota and physical capacity models, batch scale-up
  charging, vSphere `capacity.cpuPerCore` overcommit assumption, single-host or
  whole-cluster scope (follows `spec.vsphere.host`), capacity snapshot in
  `status` (CPU, memory, storage, datastores, pod network), and Manual or
  Rolling compute-spec changes with in-place growth, recreate for shrink/template
  changes, `maxUnavailable`, order, pause-on-failure, timeouts and disk resize
  progress.
- **Operations and UI:** optional management UI with admin/viewer auth, pool
  overview, replica/flavor/disk changes, named removal, profile reconcile gate,
  capacity refresh, preflight and `cpuPerCore` controls; Helm chart with CRDs,
  RBAC, platform-specific credential Secret references, bootstrap ConfigMap,
  and control-plane placement defaults; Kyverno protection examples in
  `docs/kyverno-admission-policy.md`.

**Management UI example (generic — replace placeholders)**

```yaml
# chart values; the UI runs as a second container in the controller Pod
ui:
  enabled: true
  ingress:
    enabled: true
    className: nginx
    path: /nodescale-ui
  auth:
    enabled: true
    secretName: nodescale-ui-auth
    key: users.yaml
    initialPasswordsSecretName: nodescale-ui-initial-passwords
```

Create the two UI Secrets as shown in Installation, then open
`https://<ingress-host>/nodescale-ui/` and sign in with an account from
`users.yaml` (`admins` can change the pool, `viewers` are read-only).

![Management UI example (generic placeholders)](docs/management-ui-example.png)

*Example management UI with generic placeholders only: pool flavor/disks,
replica controls, OS profile, capacity bars, and the workers table with
per-worker phase, CPU/memory/disk usage and actions. Replace
`<ingress-host>`, `<pool-name>`, `<profile-name>` and `<worker-name>` with your
own values. For password reset and enabling/disabling the UI, see How-to.*

</details>

## Installation

`K8sWorkerPool` and `K8sWorkerProfile` are **cluster-scoped**: they have no
`metadata.namespace`, and `kubectl` commands for them take no `-n`.

An installation serves exactly one platform. The chart defaults the controller
Deployment to the control plane even when installed without Ansible:
`nodeSelector: node-role.kubernetes.io/control-plane`, the matching `NoSchedule`
toleration, required `podAntiAffinity` across hostnames, and
`priorityClassName: system-cluster-critical`.

> [!CAUTION]
> The defaults are non-destructive. Read [Safety defaults](#safety-defaults)
> before enabling Rolling, AutoHeal, profile reconcile or scale from zero.
> Applying the chart does not create, delete, drain, roll or recreate workers:
> existing `K8sWorkerPool`/`K8sWorkerProfile` objects and their workers are left
> alone.

<details>
<summary><b>Manual install — vCloud Director (platform: vcd)</b></summary>

**1. Create the namespace**

```bash
kubectl create namespace nodescale-system --dry-run=client -o yaml | kubectl apply -f -
```

**2. Create the platform credentials Secret**

The Secret `vcd-credentials` in `nodescale-system` uses discrete keys (not an
INI file):

| Key | Required | Meaning |
| --- | --- | --- |
| `url` | yes | vCD API URL, e.g. `https://vcd.example.com/api` (a bare host works too) |
| `user` | yes | Service account in the organization |
| `password` | yes | Its password |
| `org` | yes | Organization the controller works in |
| `vdc` | yes | Virtual data center the pools live in |
| `insecure` | no | `true`/`false`; skip vCD API certificate verification |

```bash
kubectl -n nodescale-system create secret generic vcd-credentials \
  --from-literal=url=https://vcd.example.com/api \
  --from-literal=user='<vcd-service-account>' \
  --from-literal=password='<password>' \
  --from-literal=org='<organization>' \
  --from-literal=vdc='<vdc>' \
  --from-literal=insecure='true' \
  --dry-run=client -o yaml | kubectl apply -f -
```

**3. Optional management UI Secrets (only when `ui.enabled=true`)**

The chart creates no Secrets. With the UI enabled and `ui.auth.enabled=true`
(the default), both Secrets must exist in `nodescale-system`:

| Secret | Key | Content |
| --- | --- | --- |
| `nodescale-ui-auth` (or `ui.auth.secretName`) | `users.yaml` (or `ui.auth.key`) | bcrypt password hashes for `admins` and `viewers` |
| `nodescale-ui-initial-passwords` (or `ui.auth.initialPasswordsSecretName`) | `passwords` | the same account passwords, plaintext, for the owner to read once |

```bash
# Generate both passwords once; the hashes and the plaintext note must use the same values.
ADMIN_PASSWORD="$(openssl rand -base64 18)"
VIEWER_PASSWORD="$(openssl rand -base64 18)"
ADMIN_HASH="$(htpasswd -nbB admin "$ADMIN_PASSWORD" | cut -d: -f2)"
VIEWER_HASH="$(htpasswd -nbB viewer "$VIEWER_PASSWORD" | cut -d: -f2)"

# Hash-only login file read by the UI auth sidecar (admins can change pools, viewers are read-only).
cat > users.yaml <<EOF
admins:
  - username: admin
    passwordHash: "$ADMIN_HASH"
viewers:
  - username: viewer
    passwordHash: "$VIEWER_HASH"
EOF

# UI login accounts (bcrypt hashes); this is the Secret the UI authenticates against.
kubectl -n nodescale-system create secret generic nodescale-ui-auth \
  --from-file=users.yaml=users.yaml \
  --dry-run=client -o yaml | kubectl apply -f -

# One-time plaintext copy of the same passwords for the owner; not read by the UI.
kubectl -n nodescale-system create secret generic nodescale-ui-initial-passwords \
  --from-literal=passwords="admin: ${ADMIN_PASSWORD}
viewer: ${VIEWER_PASSWORD}" \
  --dry-run=client -o yaml | kubectl apply -f -

# Read the one-time plaintext passwords (record them before deleting the Secret).
kubectl -n nodescale-system get secret nodescale-ui-initial-passwords \
  -o jsonpath='{.data.passwords}' | base64 -d
# Remove the plaintext Secret after recording the passwords; nothing reads it and no upgrade recreates it.
kubectl -n nodescale-system delete secret nodescale-ui-initial-passwords
```

**4. Guest bootstrap artifacts (optional)**

The chart renders the installation-wide `nodescale-bootstrap` ConfigMap
(`bootstrap.create=true`, `bootstrap.configMapName=nodescale-bootstrap`). Its
`bootstrap.yaml` carries the installation-wide guest policy keys
(`sshAllowedSources`, `ntpServers`, `timezone`, `sssdConfigRef`,
`sudoersGroups`, `accessGroups`, `sysctls`, `kernelModules`, `caBundleRef`,
`containerd`, `apt`). A pool's `spec.bootstrap` accepts those same policy
fields plus the account and key fields, and overrides per field:

`osUser`, `osUserUid`, `osUserGid`, `osUserGecos`, `osPasswordHash`, `users`,
`sshAuthorizedKey`, `sshAuthorizedKeysRef`, `sshAllowedSources`, `nicName`,
`dns`, `ntpServers`, `timezone`, `sssdConfigRef`, `sudoersGroups`,
`accessGroups`, `k8sVersion`, `k8sMinorRepo`, `criToolsVersion`,
`k8sAptSource`, `k8sAptKeyUrl`, `containerd` (`version`, `sandboxImage`,
`insecureSkipVerify`, `mirrors`, `configRef`), `apt` (`mirror`, `suites`,
`components`), `sysctls`, `kernelModules`, `caBundleRef`.

`users` is the multi-account form of `spec.bootstrap`: each item has `name`
and optional `uid`, `gid`, `gecos`, `shell`, `passwordHash` and
`sshAuthorizedKeys`. When non-empty it is the complete account declaration and
the legacy `osUser`/`osUserUid`/`osUserGid`/`osUserGecos`/`osPasswordHash`/
`sshAuthorizedKey`/`sshAuthorizedKeysRef` fields are ignored. Existing
single-account profiles keep the legacy fields and their profile revision.
`local` is the image's baseline account and is refused, as are duplicate names
and duplicate non-zero uids/gids.

Common installation values:

```bash
# installation-wide CA bundle stored in the ConfigMap under ca-bundle.pem
--set-file bootstrap.caBundle=/path/to/ca-bundle.pem

# examples of installation-wide defaults (use a values file for complex maps)
--set bootstrap.configMapName=nodescale-bootstrap
--set 'bootstrap.defaults.ntpServers={ntp1.example.com,ntp2.example.com}'
--set bootstrap.defaults.timezone=Europe/Moscow
--set 'bootstrap.defaults.sudoersGroups={0000-dl-unixauth-l2paas}'
--set 'bootstrap.defaults.accessGroups={0000-dl-unixauth-l2paas,unixmws}'
--set-json 'bootstrap.defaults.sysctls={"net.core.rmem_max":"67108864"}'
--set 'bootstrap.defaults.kernelModules={nf_conntrack}'
--set bootstrap.defaults.apt.mirror=https://nexus.example.com/repository/ubuntu-noble
--set bootstrap.defaults.containerd.sandboxImage=registry.example.com/pause:3.9
```

Corporate CA and SSSD artifacts can be created from a running worker with
`nodescale-crgen --corp <prefix>` (see step 6), which emits:

- ConfigMap `<prefix>-ca-bundle`, key `ca-bundle.pem`
- Secret `<prefix>-sssd`, key `sssd.conf` (contains bind credentials; keep it
  `chmod 600` if written to a file)

Or create them manually:

```bash
kubectl -n nodescale-system create configmap '<prefix>-ca-bundle' \
  --from-file=ca-bundle.pem=/path/to/ca-bundle.pem \
  --dry-run=client -o yaml | kubectl apply -f -

kubectl -n nodescale-system create secret generic '<prefix>-sssd' \
  --from-file=sssd.conf=/path/to/sssd.conf \
  --dry-run=client -o yaml | kubectl apply -f -
```

**5. Apply CRDs and install the chart**

Apply the CRDs explicitly first (Helm installs `crds/` on install only, and an
older CRD prunes newer fields):

```bash
helm show crds oci://registry.example.com/k8s-nodescale/vcd-nodescale \
  --version 1.7.0 | kubectl apply -f -

helm upgrade --install nodescale oci://registry.example.com/k8s-nodescale/vcd-nodescale \
  --version 1.7.0 \
  --namespace nodescale-system \
  --set platform=vcd \
  --set image.repository=registry.example.com/k8s-nodescale/vcd-k8s-node-controller \
  --set image.tag=1.7.0 \
  --set vcd.existingSecret=vcd-credentials \
  --set namespace.name=nodescale-system \
  --set bootstrap.create=true \
  --set bootstrap.configMapName=nodescale-bootstrap
```

Alternative chart source (public GitHub Pages; override the image repository for
internal clusters):

```bash
helm repo add vcd-nodescale https://k8s-nodescale.github.io/vcd-k8s-node-controller
helm repo update
helm upgrade --install nodescale vcd-nodescale/vcd-nodescale \
  --version 1.7.0 --namespace nodescale-system \
  --set platform=vcd --set vcd.existingSecret=vcd-credentials
```

Useful chart keys: `platform` (required: `vcd`/`vsphere`), `image.repository`,
`image.tag`, `image.pullPolicy`, `vcd.existingSecret`, `namespace.name`,
`bootstrap.create`, `bootstrap.configMapName`, `bootstrap.defaults`,
`bootstrap.caBundle`, `replicaCount`, `leaderElection`, `serviceAccount.create`,
`serviceAccount.name`, `rbac.create`, `resources`, `nodeSelector`, `tolerations`,
`affinity`, `priorityClassName`, `dnsPolicy`, and the `ui.*` keys
(`ui.enabled`, `ui.image.*`, `ui.auth.*`, `ui.ingress.*`, `ui.service.*`).

**6. Create the K8sWorkerProfile and K8sWorkerPool**

Run `nodescale-crgen` on the **highest-numbered worker** so `replicas` and
`vmIPOffset` are anchored after the last worker:

```bash
kubectl debug -q --profile=general node/<cluster>-wrk-<NN> -it \
  --image=registry.example.com/k8s-nodescale/nodescale-crgen:0.2.7 \
  -- /nodescale-crgen \
       --provider vcd \
       --template '<vcd-catalog-template>' \
       --corp '<cluster-name>' \
       --corp-namespace nodescale-system \
  > nodescale-manifest.yaml
chmod 600 nodescale-manifest.yaml
```

The output contains, in order: CA ConfigMap (when custom CAs exist), SSSD Secret
(when `/etc/sssd/sssd.conf` exists), `K8sWorkerProfile`, and `K8sWorkerPool`.
Review/edit before applying:

- `spec.vcd.org`, `vdc`, `vapp`, `orgNetwork`, `catalog`, `catalogOrg`
- `spec.flavor.template`, `cpus`, `memoryMB`, `osDiskGB`, `disks[]`
- `spec.ipPlan.cidr`, `vmIPOffset`, offsets, `nodeCount`, `gateway` (optional;
  empty means first host), `reserved[]`
- `spec.capacity`, `spec.reconciliation`, `spec.rollout`, `spec.profileReconcile`,
  `spec.scaleDown`
- warnings at the bottom are `#` comments

```bash
kubectl apply -f nodescale-manifest.yaml
kubectl get k8sworkerprofile,k8sworkerpool
kubectl get k8sworkerpool '<pool-name>' -o yaml
```

Confirm adoption before scaling: `status.observedReplicas` equals
`spec.replicas`, `status.ledger.used` lists the existing worker addresses, and no
new VMs appeared in the vApp/catalog folder.

</details>

<details>
<summary><b>Manual install — vSphere (platform: vsphere)</b></summary>

**1. Create the namespace**

```bash
kubectl create namespace nodescale-system --dry-run=client -o yaml | kubectl apply -f -
```

**2. Create the platform credentials Secret**

The Secret `vsphere-credentials` holds only the connection (placement is per
pool in `spec.vsphere`):

| Key | Required | Meaning |
| --- | --- | --- |
| `url` | yes | vCenter URL, e.g. `https://vcenter.example.com` (a bare host works too) |
| `user` | yes | vCenter account |
| `password` | yes | Its password |
| `insecure` | no | `true` for a self-signed vCenter certificate |

```bash
kubectl -n nodescale-system create secret generic vsphere-credentials \
  --from-literal=url=https://vcenter.example.com \
  --from-literal=user='<vcenter-user>' \
  --from-literal=password='<password>' \
  --from-literal=insecure='true' \
  --dry-run=client -o yaml | kubectl apply -f -
```

**3. Optional management UI Secrets (only when `ui.enabled=true`)**

Same two Secrets as the vCD case (`nodescale-ui-auth` with key `users.yaml`, and
`nodescale-ui-initial-passwords` with key `passwords`):

```bash
# Generate both passwords once; the hashes and the plaintext note must use the same values.
ADMIN_PASSWORD="$(openssl rand -base64 18)"
VIEWER_PASSWORD="$(openssl rand -base64 18)"
ADMIN_HASH="$(htpasswd -nbB admin "$ADMIN_PASSWORD" | cut -d: -f2)"
VIEWER_HASH="$(htpasswd -nbB viewer "$VIEWER_PASSWORD" | cut -d: -f2)"

# Hash-only login file read by the UI auth sidecar (admins can change pools, viewers are read-only).
cat > users.yaml <<EOF
admins:
  - username: admin
    passwordHash: "$ADMIN_HASH"
viewers:
  - username: viewer
    passwordHash: "$VIEWER_HASH"
EOF

# UI login accounts (bcrypt hashes); this is the Secret the UI authenticates against.
kubectl -n nodescale-system create secret generic nodescale-ui-auth \
  --from-file=users.yaml=users.yaml \
  --dry-run=client -o yaml | kubectl apply -f -

# One-time plaintext copy of the same passwords for the owner; not read by the UI.
kubectl -n nodescale-system create secret generic nodescale-ui-initial-passwords \
  --from-literal=passwords="admin: ${ADMIN_PASSWORD}
viewer: ${VIEWER_PASSWORD}" \
  --dry-run=client -o yaml | kubectl apply -f -

# Read the one-time plaintext passwords (record them before deleting the Secret).
kubectl -n nodescale-system get secret nodescale-ui-initial-passwords \
  -o jsonpath='{.data.passwords}' | base64 -d
# Remove the plaintext Secret after recording the passwords; nothing reads it and no upgrade recreates it.
kubectl -n nodescale-system delete secret nodescale-ui-initial-passwords
```

**4. Guest bootstrap artifacts (optional)**

The chart renders `nodescale-bootstrap` (`bootstrap.create=true`,
`bootstrap.configMapName=nodescale-bootstrap`). Its `bootstrap.defaults`
carries the installation-wide guest policy keys; a pool's `spec.bootstrap`
accepts the same policy fields plus the account and key fields:
`osUser`, `osUserUid`, `osUserGid`, `osUserGecos`, `osPasswordHash`, `users`,
`sshAuthorizedKey`, `sshAuthorizedKeysRef`, `sshAllowedSources`, `nicName`,
`dns`, `ntpServers`, `timezone`, `sssdConfigRef`, `sudoersGroups`,
`accessGroups`, `k8sVersion`, `k8sMinorRepo`, `criToolsVersion`,
`k8sAptSource`, `k8sAptKeyUrl`, `containerd`, `apt`, `sysctls`,
`kernelModules`, `caBundleRef`. The account declaration (`users` or the legacy
single-account fields) is per pool/profile and follows the vCD description
above.

```bash
--set-file bootstrap.caBundle=/path/to/ca-bundle.pem
--set bootstrap.configMapName=nodescale-bootstrap
--set 'bootstrap.defaults.ntpServers={ntp1.example.com,ntp2.example.com}'
--set bootstrap.defaults.timezone=Europe/Moscow
--set 'bootstrap.defaults.sudoersGroups={0000-dl-unixauth-l2paas}'
--set 'bootstrap.defaults.accessGroups={0000-dl-unixauth-l2paas,unixmws}'
--set-json 'bootstrap.defaults.sysctls={"net.core.rmem_max":"67108864"}'
--set 'bootstrap.defaults.kernelModules={nf_conntrack}'
```

Corporate CA/SSSD artifacts (`<prefix>-ca-bundle` ConfigMap key
`ca-bundle.pem`, `<prefix>-sssd` Secret key `sssd.conf`) can be generated by
`nodescale-crgen --corp` in step 6, or created manually:

```bash
kubectl -n nodescale-system create configmap '<prefix>-ca-bundle' \
  --from-file=ca-bundle.pem=/path/to/ca-bundle.pem \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n nodescale-system create secret generic '<prefix>-sssd' \
  --from-file=sssd.conf=/path/to/sssd.conf \
  --dry-run=client -o yaml | kubectl apply -f -
```

**5. Apply CRDs and install the chart**

`vsphere.folderRoot` is the installation's folder boundary (every pool folder
must be at or below it):

```bash
helm show crds oci://registry.example.com/k8s-nodescale/vcd-nodescale \
  --version 1.7.0 | kubectl apply -f -

helm upgrade --install nodescale oci://registry.example.com/k8s-nodescale/vcd-nodescale \
  --version 1.7.0 \
  --namespace nodescale-system \
  --set platform=vsphere \
  --set image.repository=registry.example.com/k8s-nodescale/vcd-k8s-node-controller \
  --set image.tag=1.7.0 \
  --set vsphere.existingSecret=vsphere-credentials \
  --set vsphere.folderRoot='/HUB Infrastructure/dev/k8s-test-lab' \
  --set namespace.name=nodescale-system \
  --set bootstrap.create=true \
  --set bootstrap.configMapName=nodescale-bootstrap
```

Useful chart keys: `platform`, `image.repository`, `image.tag`,
`vsphere.existingSecret`, `vsphere.folderRoot`, `bootstrap.create`,
`bootstrap.configMapName`, `bootstrap.defaults`, `bootstrap.caBundle`,
`namespace.name`, `replicaCount`, `leaderElection`, `serviceAccount.*`,
`rbac.create`, `resources`, `nodeSelector`, `tolerations`, `affinity`,
`priorityClassName`, `dnsPolicy`, `ui.*`.

**6. Create the K8sWorkerProfile and K8sWorkerPool**

```bash
kubectl debug -q --profile=general node/<cluster>-wrk-<NN> -it \
  --image=registry.example.com/k8s-nodescale/nodescale-crgen:0.2.7 \
  -- /nodescale-crgen \
       --provider vsphere \
       --template '<vm-template-or-inventory-path>' \
       --corp '<cluster-name>' \
       --corp-namespace nodescale-system \
  > nodescale-manifest.yaml
chmod 600 nodescale-manifest.yaml
```

The output contains CA ConfigMap, SSSD Secret (when present),
`K8sWorkerProfile` and `K8sWorkerPool`. Review/edit:

- `spec.vsphere.datacenter`, `cluster`, `resourcePool` (optional), `folder`,
  `datastore`, `network`, `host` (optional pin)
- `spec.flavor.template`, `cpus`, `coresPerSocket`, `memoryMB`, `osDiskGB`, `disks[]`
- `spec.ipPlan.cidr`, `vmIPOffset`, offsets, `nodeCount`, `gateway` (optional;
  set it when the gateway is not the first host, e.g. `cidrhost(cidr,-2)`),
  `reserved[]`
- `spec.capacity`, `spec.reconciliation`, `spec.rollout`, `spec.profileReconcile`,
  `spec.scaleDown`

```bash
kubectl apply -f nodescale-manifest.yaml
kubectl get k8sworkerprofile,k8sworkerpool
kubectl get k8sworkerpool '<pool-name>' -o yaml
```

Confirm adoption: `status.observedReplicas` equals `spec.replicas`,
`status.ledger.used` holds the existing worker addresses, and no new VMs appeared
in the vSphere folder.

</details>

<details>
<summary><b>Terraform + Ansible-managed cluster (both platforms)</b></summary>

For a cluster bootstrapped by Terraform, enable the `node_controller` block in
the module tfvars with `enabled = true` and
`acknowledge_terraform_ownership_loss = true`. The module/Ansible role creates
the namespace, credentials Secret, CRDs, chart release and initial pool. Pin
`chart_version` and `image_tag` together, and set `chart_repo` to
`oci://registry.example.com/k8s-nodescale` plus
`image_repository=registry.example.com/k8s-nodescale/vcd-k8s-node-controller` for
Harbor. Once enabled, manage worker count and worker LB membership through the
`K8sWorkerPool`, not Terraform.

</details>

## How to

`<pool>` is the cluster-scoped `K8sWorkerPool` name; do not pass `-n`.

<details>
<summary><b><img src="docs/badges/scale.svg" alt="SCALE">: Scale out / change worker count</b></summary>

Raise `spec.replicas` to the desired worker count:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{"replicas":3}}'

# or through the scale subresource
kubectl scale k8sworkerpool '<pool>' --replicas=3

# watch progress
kubectl get k8sworkerpool '<pool>' -w
kubectl get k8sworkerpool '<pool>' \
  -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.phase}{"\t"}{.ip}{"\n"}{end}'
```

The controller creates the missing workers from the current profile, starting
with the lowest free slot in the worker window. If the capacity pre-flight refuses
a slot, it is parked as `Queued` until room is available. For removing workers,
see "Scale in K8sWorkerPool" and "Scale the pool to zero and back".

</details>

<details>
<summary><b><img src="docs/badges/scale.svg" alt="SCALE">: Scale in K8sWorkerPool</b></summary>

Lower `spec.replicas` to the desired worker count:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{"replicas":2}}'

# or through the scale subresource
kubectl scale k8sworkerpool '<pool>' --replicas=2
```

The controller removes the highest-ordinal worker(s), one at a time:

1. **Guard checks** — refuses to go below `scaleDown.minReplicas` (default
   `1`), counting only workers able to serve (`Missing` and `Failed` slots do
   not count). Removing the last worker needs `scaleDown.minReplicas: 0` plus
   `scaleDown.allowLastWorker: true`. It also refuses the Node hosting the
   controller itself and a worker with node-local volumes unless
   `scaleDown.force: true` or the `force-delete=true` annotation accepts the
   data loss.
2. **Drain** — cordons the Node and evicts pods through the eviction API,
   honoring PodDisruptionBudgets. After `scaleDown.drainTimeout` (default
   `10m`), the remaining pods are deleted and their PDBs bypassed, unless
   `scaleDown.waitForPDB: true` keeps the worker parked as `Failed` for a human
   instead.
3. **Delete** — waits until no `VolumeAttachment` references the Node, powers
   off the guest, deletes the Kubernetes Node, deletes the VM and releases the
   IP address/ledger slot.
4. **Slots and ordering** — `Queued` and `Missing` slots are written off first
   (no drain needed); live workers are removed highest ordinal first; workers
   adopted in the same reconcile pass are skipped.
5. **Withdrawing** — raising `spec.replicas` again while the worker is still
   `Draining` or `Failed` reverts the cordon and returns it to service. Once the
   worker is `Deleting`, the removal finishes instead of leaving it half-deleted.

Scale-in is paused with `RolloutInProgress` while a rollout is active, and
blocked by `ProfileDrift` until the profile is reconciled. Use
"Delete one named worker" (`scaleDown.deleteWorkers`) to remove a specific
worker instead of the highest ordinal, and see "Scale the pool to zero and back"
for emptying the pool.

Watch progress:

```bash
kubectl get k8sworkerpool '<pool>' -w
kubectl get k8sworkerpool '<pool>' \
  -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.phase}{"\t"}{.ip}{"\t"}{.message}{"\n"}{end}'
```

</details>

<details>
<summary><b><img src="docs/badges/scale.svg" alt="SCALE">: Scale the pool to zero and back</b></summary>

Check that the controller itself runs on control-plane nodes, not on a pool
worker; the last-worker guard refuses to delete the node it runs on.

```bash
kubectl -n nodescale-system get pods -o wide
```

Then allow emptying the pool and set `replicas: 0`:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{
  "scaleDown":{"minReplicas":0,"allowLastWorker":true},
  "replicas":0
}}'
```

Every pod on the last worker is evicted, workloads/ingress go down, and scaling
back up is a cold start (new VMs, cloud-init and joins). Scale back up:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{"replicas":2}}'

# restore the safe floor afterwards
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{
  "scaleDown":{"minReplicas":1,"allowLastWorker":false}
}}'
```

A worker holding `hostPath`/local PVs is still refused unless
`scaleDown.force` or `force-delete=true` accepts the data loss. A PDB is
bypassed after `scaleDown.drainTimeout` unless `scaleDown.waitForPDB: true`.

</details>

<details>
<summary><b><img src="docs/badges/scale.svg" alt="SCALE">: Delete one named worker</b></summary>


Use the worker name from `status.nodes[].name` (not the lowercase Kubernetes Node
name) and do not decrement `spec.replicas` separately:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"scaleDown":{"deleteWorkers":["<worker-name>"]}}}'
```

The controller cordons, drains, deletes the Node and VM, prunes the entry from
`deleteWorkers`, and decrements `spec.replicas`; nothing is recreated in its
slot. To withdraw a removal before it starts, remove the entry:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"scaleDown":{"deleteWorkers":[]}}}'
```

</details>

<details>
<summary><b><img src="docs/badges/scale.svg" alt="SCALE">: Replace one worker (rolling replacement)</b></summary>


Replaces the worker and keeps `spec.replicas` unchanged:

```bash
kubectl annotate node '<node-name>' k8s-nodescale.github.io/replace-worker=true --overwrite
```

Withdraw before deletion starts:

```bash
kubectl annotate node '<node-name>' k8s-nodescale.github.io/replace-worker-
```

</details>

<details>
<summary><b><img src="docs/badges/scale.svg" alt="SCALE">: Resize flavor and disks (Manual or Rolling rollout)</b></summary>

Change `spec.flavor` to the desired shape:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{"flavor":{
  "cpus":8,"memoryMB":16384,"osDiskGB":100
}}}'
```

Data disks are addressed by SCSI `busNumber`/`unitNumber`; send the complete
existing disk list and raise only `sizeGB` (keep `mount`, `busType`, `busNumber`
and `unitNumber` identical):

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{"flavor":{"disks":[
  {"sizeGB":80,"mount":"/var","busType":"paravirtual","busNumber":0,"unitNumber":1},
  {"sizeGB":120,"mount":"/var/lib","busType":"paravirtual","busNumber":0,"unitNumber":2}
]}}}'
```

Under the default `rollout.strategy: Manual`, only workers opted in with an
annotation are resized. Set the desired flavor first, then annotate each worker
when its maintenance window is open:

```bash
kubectl annotate node '<node-name>' k8s-nodescale.github.io/resize=allow --overwrite

# withdraw the opt-in for a worker not yet started
kubectl annotate node '<node-name>' k8s-nodescale.github.io/resize=allow-
```

Under `Rolling`, every worker whose flavor differs from `spec.flavor` is rolled
automatically in batches:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{"rollout":{
  "strategy":"Rolling","maxUnavailable":1,"order":"Descending","pauseOnFailure":true
}}}'
```

A grow applies in place; a shrink or a changed `spec.flavor.template` recreates
the worker in place (its data does not survive a recreate). A disk larger than
the spec is reported as `DiskLargerThanSpec` and is not auto-repaired; raise the
spec or shrink it manually.

Watch progress:

```bash
kubectl get k8sworkerpool '<pool>' \
  -o jsonpath='{.status.rollout.phase}{"\t"}{.status.rollout.message}{"\n"}'

kubectl get k8sworkerpool '<pool>' -o json | jq -r \
  '.status.nodes | to_entries[] | "\(.key)\t\(.value.name)\t\(.value.phase)\t\(.value.resize.phase // "")\t\(.value.resize.message // "")"'
```

When a resize step is `Failed`, fix the cause and clear that node's resize state
so the next pass retries it (the index is the position in `status.nodes`):

```bash
kubectl patch k8sworkerpool '<pool>' --subresource=status --type=json \
  -p '[{"op":"remove","path":"/status/nodes/<index>/resize"}]'
```

A failed worker can also be removed with `scaleDown.deleteWorkers`, as described
in "Delete one named worker".

</details>

<details>
<summary><b><img src="docs/badges/config.svg" alt="CONFIG">: Switch policies between Manual/Notify and Rolling/AutoHeal</b></summary>


| Key | Safe default | Automatic / destructive value |
| --- | --- | --- |
| `spec.rollout.strategy` | `Manual` | `Rolling` |
| `spec.reconciliation.policy` | `Notify` | `AutoHeal` |
| `spec.profileReconcile.allow` | `false` | `true` |
| `spec.scaleDown.force` | `false` | `true` |
| `spec.scaleDown.waitForPDB` | `false` | `true` refuses escalation |
| `spec.scaleDown.allowLastWorker` | `false` | `true` with `minReplicas: 0` |
| `spec.capacity.preflight` | `true` | `false` disables pre-flight |

Reset to safe defaults:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{
  "rollout":{"strategy":"Manual"},
  "reconciliation":{"policy":"Notify"},
  "profileReconcile":{"allow":false},
  "scaleDown":{"force":false,"waitForPDB":false,"allowLastWorker":false},
  "capacity":{"preflight":true}
}}'
```

Switch rollout to automatic resize (requires understanding of `maxUnavailable`,
PDBs and capacity):

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"rollout":{"strategy":"Rolling"}}}'
```

Back to Manual (only nodes annotated `k8s-nodescale.github.io/resize=allow` are
touched):

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"rollout":{"strategy":"Manual"}}}'
```

</details>

<details>
<summary><b><img src="docs/badges/config.svg" alt="CONFIG">: Enable AutoHeal</b></summary>


```bash
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{
  "reconciliation":{"policy":"AutoHeal","autoHealRetries":3,"autoHealBackoff":"2m"}
}}'
```

Disable AutoHeal (back to Notify):

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"reconciliation":{"policy":"Notify"}}}'
```

AutoHeal only recreates a slot whose VM disappeared; an explicit removal
(`deleteWorkers` or scale-in) always wins and is not resurrected.

</details>

<details>
<summary><b><img src="docs/badges/config.svg" alt="CONFIG">: Point the pool at a new profile</b></summary>


`K8sWorkerProfile.spec` is immutable. Create a new profile object, then change
`spec.profileRef`:

```bash
# create the new immutable profile
kubectl apply -f new-profile.yaml

# point the pool at it
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"profileRef":"<new-profile-name>"}}'
```

Changing `profileRef` alone does **not** recreate workers. It sets
`ProfileDrift=True` and blocks scaling, healing and rollouts because workers were
built from another declaration. To replace drifted workers one at a time, enable
the gate and write the target profile annotation:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"profileReconcile":{"allow":true}}}'

kubectl annotate k8sworkerpool '<pool>' \
  k8s-nodescale.github.io/profile-reconcile='<new-profile-name>' --overwrite

# monitor; the controller removes the annotation when all workers match
kubectl get k8sworkerpool '<pool>' -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

After completion, close the gate again:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"profileReconcile":{"allow":false}}}'
```

If `spec.profileRef` changes while the annotation names another profile, the
controller stops with `ProfileReconcileTargetChanged` and nothing is replaced.

</details>

<details>
<summary><b><img src="docs/badges/config.svg" alt="CONFIG">: Update guest bootstrap, CA bundle, SSSD or SSH keys</b></summary>

Changes apply to newly created/recreated workers; existing workers keep the
configuration they booted with.

Installation-wide defaults live in the `nodescale-bootstrap` ConfigMap (or the
chart's `bootstrap.defaults` values):

```bash
kubectl -n nodescale-system edit configmap nodescale-bootstrap
```

Corporate CA and SSSD objects referenced by the profile (`<prefix>-ca-bundle`
key `ca-bundle.pem`, `<prefix>-sssd` key `sssd.conf`) can be updated in place:

```bash
kubectl -n nodescale-system create configmap '<prefix>-ca-bundle' \
  --from-file=ca-bundle.pem=/path/to/ca-bundle.pem \
  --dry-run=client -o yaml | kubectl apply -f -

kubectl -n nodescale-system create secret generic '<prefix>-sssd' \
  --from-file=sssd.conf=/path/to/sssd.conf \
  --dry-run=client -o yaml | kubectl apply -f -
```

`sshAuthorizedKeysRef` points at a ConfigMap or Secret key with one public key
per line; rotate the store without editing the pool. The keys are still embedded
in the cloud-init user-data of the next worker.

To change profile fields (`osUser`, `users`, versions, sysctls, mirrors, CA/SSSD
refs, etc.) create a new immutable `K8sWorkerProfile` and follow "Point the pool
at a new profile". To apply updated defaults/CA/SSSD to one existing worker,
replace it:

```bash
kubectl annotate node '<node-name>' k8s-nodescale.github.io/replace-worker=true --overwrite
```

</details>

<details>
<summary><b><img src="docs/badges/config.svg" alt="CONFIG">: Set or fix the IP plan gateway / vmIPOffset</b></summary>


`spec.ipPlan.gateway` is optional. Empty keeps the historical first host
(`network + 1`); set it when the gateway is another address (vSphere Terraform
commonly uses `cidrhost(cidr, -2)`). The gateway must be a usable IPv4 host
inside `cidr` and outside the worker window. It is reserved and is never shifted
by `vmIPOffset`.

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"ipPlan":{"gateway":"11.111.12.126"}}}'
```

`spec.ipPlan.vmIPOffset` must be `>= 0` (CRD minimum `0` and controller
validation reject negative values); a negative `--vm-ip-offset` or computed
negative offset is also rejected by `nodescale-crgen`. Correct the plan instead
of forcing a negative value:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"ipPlan":{"vmIPOffset":0,"gateway":"11.111.12.126"}}}'
```

</details>

<details>
<summary><b><img src="docs/badges/config.svg" alt="CONFIG">: Pin or unpin vSphere workers to one ESXi host</b></summary>

A non-empty `spec.vsphere.host` pins new clones to that host (it must belong to
`spec.vsphere.cluster`) and narrows the capacity pre-flight to that host:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"vsphere":{"host":"<esxi-host-name-or-inventory-path>"}}}'
```

Clear it to let vCenter place workers anywhere in the compute cluster and count
all usable cluster hosts in pre-flight:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"vsphere":{"host":""}}}'
```

Existing workers are not moved by either change.

</details>

<details>
<summary><b><img src="docs/badges/config.svg" alt="CONFIG">: Change capacity pre-flight scope (one ESXi host vs whole vSphere cluster)</b></summary>


There is no separate pre-flight scope switch. On vSphere the capacity
pre-flight counts the hosts of `spec.vsphere.cluster`, and a non-empty
`spec.vsphere.host` both pins new workers and narrows pre-flight to that single
ESXi host. To count all usable hosts of the compute cluster, clear `host`:

```bash
# inspect current scope
kubectl get k8sworkerpool '<pool>' -o jsonpath=\
'host={.spec.vsphere.host}{"\n"}cluster={.spec.vsphere.cluster}{"\n"}preflight={.spec.capacity.preflight}{"\n"}cpuPerCore={.spec.capacity.cpuPerCore}{"\n"}'

# count the whole compute cluster (all usable hosts; maintenance/disconnected excluded)
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{"vsphere":{"host":""}}}'

# verify the capacity snapshot
kubectl get k8sworkerpool '<pool>' -o jsonpath='{.status.capacity}{"\n"}'
```

Clearing `host` does not move existing workers; it lets vCenter place new
clones anywhere in the compute cluster and makes the pre-flight sum that
cluster's hosts. Disabling the pre-flight entirely or changing CPU overcommit is
separate:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"capacity":{"preflight":false}}}'

kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"capacity":{"cpuPerCore":2}}}'
```

</details>

<details>
<summary><b><img src="docs/badges/config.svg" alt="CONFIG">: Rotate platform credentials or reset the UI password</b></summary>

The controller reads platform credentials from environment variables, so update
the Secret and restart the Deployment:

```bash
# vCD: same keys as installation (url, user, password, org, vdc, insecure)
kubectl -n nodescale-system create secret generic vcd-credentials \
  --from-literal=url='https://vcd.example.com/api' \
  --from-literal=user='<new-user>' --from-literal=password='<new-password>' \
  --from-literal=org='<organization>' --from-literal=vdc='<vdc>' \
  --from-literal=insecure='true' \
  --dry-run=client -o yaml | kubectl apply -f -

# vSphere: vsphere-credentials with url, user, password, insecure
# kubectl -n nodescale-system create secret generic vsphere-credentials \
#   --from-literal=url=... --from-literal=user=... \
#   --from-literal=password=... --from-literal=insecure=true ...

kubectl -n nodescale-system rollout restart deploy/vcd-nodescale
kubectl -n nodescale-system rollout status deploy/vcd-nodescale
```

The management UI accounts live in the `nodescale-ui-auth` Secret's
`users.yaml` key (`admins`/`viewers`, bcrypt hashes). The sidecar re-reads it
within `ui.auth.refreshInterval` (default `60s`), without a restart; every
existing session ends because the cookie signing key derives from the file:

```bash
NS=nodescale-system
SECRET=nodescale-ui-auth
USER=admin
HASH=$(htpasswd -nbB "$USER" 'new-password' | cut -d: -f2)

kubectl -n "$NS" get secret "$SECRET" \
  -o jsonpath='{.data.users\.yaml}' | base64 -d > /tmp/users.yaml
python3 - "$USER" "$HASH" <<'PYINNER'
import sys, re, pathlib
user, h = sys.argv[1], sys.argv[2]
p = pathlib.Path("/tmp/users.yaml")
t = p.read_text()
t = re.sub(r"(- username: %s\n\s+passwordHash: )\S+" % re.escape(user), r"\g<1>" + h, t)
p.write_text(t)
PYINNER

kubectl -n "$NS" create secret generic "$SECRET" \
  --from-file=users.yaml=/tmp/users.yaml \
  --dry-run=client -o yaml | kubectl apply -f -
```

To enable the UI, create its Secrets, publish an Ingress/NodePort endpoint and
verify access, see "Enable the management UI and expose it outside the cluster".

</details>

<details>
<summary><b><img src="docs/badges/config.svg" alt="CONFIG">: Enable the management UI and expose it outside the cluster</b></summary>

**1. Create the UI Secrets (the chart creates none)**

```bash
# Generate both passwords once; the hashes and the plaintext note must use the same values.
ADMIN_PASSWORD="$(openssl rand -base64 18)"
VIEWER_PASSWORD="$(openssl rand -base64 18)"
ADMIN_HASH="$(htpasswd -nbB admin "$ADMIN_PASSWORD" | cut -d: -f2)"
VIEWER_HASH="$(htpasswd -nbB viewer "$VIEWER_PASSWORD" | cut -d: -f2)"

# Hash-only login file read by the UI auth sidecar (admins can change pools, viewers are read-only).
cat > users.yaml <<EOF
admins:
  - username: admin
    passwordHash: "$ADMIN_HASH"
viewers:
  - username: viewer
    passwordHash: "$VIEWER_HASH"
EOF

# UI login accounts (bcrypt hashes); this is the Secret the UI authenticates against.
kubectl -n nodescale-system create secret generic nodescale-ui-auth \
  --from-file=users.yaml=users.yaml \
  --dry-run=client -o yaml | kubectl apply -f -

# One-time plaintext copy of the same passwords for the owner; not read by the UI.
kubectl -n nodescale-system create secret generic nodescale-ui-initial-passwords \
  --from-literal=passwords="admin: ${ADMIN_PASSWORD}
viewer: ${VIEWER_PASSWORD}" \
  --dry-run=client -o yaml | kubectl apply -f -

# Read the one-time plaintext passwords (record them before deleting the Secret).
kubectl -n nodescale-system get secret nodescale-ui-initial-passwords \
  -o jsonpath='{.data.passwords}' | base64 -d
# Remove the plaintext Secret after recording the passwords; nothing reads it and no upgrade recreates it.
kubectl -n nodescale-system delete secret nodescale-ui-initial-passwords
```

**2. Enable the UI and the Ingress**

The chart deploys the UI as a second container in the controller Pod and creates:

- Service `nodescale-ui` (default `ClusterIP`, port `80` -> UI container port `ui`)
- Ingress `nodescale-ui` when `ui.ingress.enabled=true` (default class `nginx`,
  path `/nodescale-ui`)

For a host-based Ingress with TLS:

```bash
# certificate for <ui-host>; required only when ui.ingress.tls.secretName is set
kubectl -n nodescale-system create secret tls '<tls-secret>' \
  --cert=ui.crt --key=ui.key \
  --dry-run=client -o yaml | kubectl apply -f -

helm upgrade nodescale oci://registry.example.com/k8s-nodescale/vcd-nodescale \
  --version 1.7.0 \
  --namespace nodescale-system \
  --reuse-values \
  --set ui.enabled=true \
  --set ui.auth.enabled=true \
  --set ui.auth.secretName=nodescale-ui-auth \
  --set ui.auth.key=users.yaml \
  --set ui.ingress.enabled=true \
  --set ui.ingress.className=nginx \
  --set ui.ingress.host='<ui-host>' \
  --set ui.ingress.path=/nodescale-ui \
  --set ui.ingress.tls.secretName='<tls-secret>' \
  --set ui.ingress.tls.redirect=false

kubectl -n nodescale-system rollout status deploy/vcd-nodescale
```

`ui.ingress.host` must match the DNS name (and the certificate). Leave
`ui.ingress.tls.secretName` empty for plain HTTP (or the ingress controller's
own default certificate); if you change `ui.ingress.path`, also set
`ui.pathPrefix` to the same value. `ui.ingress.tls.redirect=true` adds the
`ssl-redirect` annotation for a standard TLS endpoint; keep it `false` behind
NodePorts where the redirect could drop the HTTPS node port.

**3. Publish the endpoint outside the cluster**

Check what was rendered:

```bash
kubectl -n nodescale-system get pods -l app.kubernetes.io/name=vcd-nodescale -o wide
kubectl -n nodescale-system get svc nodescale-ui
kubectl -n nodescale-system get ingress nodescale-ui -o yaml
```

- **LoadBalancer / external Ingress address:** point DNS `<ui-host>` at the
  ingress controller's external address and open:

  ```text
  https://<ui-host>/nodescale-ui/
  ```

  If the ingress controller is NodePort-only, find its HTTP/HTTPS node ports and
  use any node address:

  ```bash
  kubectl -n <ingress-namespace> get svc <ingress-controller-service>
  # open: http://<node-ip>:<http-node-port>/nodescale-ui/
  # or:   https://<node-ip>:<https-node-port>/nodescale-ui/  (certificate for <ui-host>)
  ```

- **Catch-all host (no DNS name required):** set `--set ui.ingress.host=''` (and
  no `tls.secretName`, unless the controller provides a default certificate).
  The Ingress answers on any name that reaches the ingress controller:

  ```text
  http://<ingress-address>/nodescale-ui/
  ```

- **Without an Ingress controller (NodePort):**

  ```bash
  helm upgrade nodescale oci://registry.example.com/k8s-nodescale/vcd-nodescale \
    --version 1.7.0 --namespace nodescale-system --reuse-values \
    --set ui.enabled=true \
    --set ui.ingress.enabled=false \
    --set ui.service.type=NodePort

  kubectl -n nodescale-system get svc nodescale-ui \
    -o jsonpath='{.spec.type}{"\t"}{.spec.ports[0].port}{"\t"}{.spec.ports[0].nodePort}{"\n"}'
  # open http://<node-ip>:<node-port>/nodescale-ui/
  ```

  `ui.service.type=LoadBalancer` works too when the cluster has a load-balancer
  implementation; read the external address from
  `kubectl -n nodescale-system get svc nodescale-ui`.

- **Temporary local tunnel (not published):**

  ```bash
  kubectl -n nodescale-system port-forward svc/nodescale-ui 8090:80
  # open http://localhost:8090/nodescale-ui/
  ```

Open the endpoint from an outside network only after the ingress controller's
HTTP/HTTPS NodePorts or load balancer are reachable from that network (firewall
rule). To restrict access, add an ingress annotation in chart values, for
example:

```yaml
ui:
  ingress:
    annotations:
      nginx.ingress.kubernetes.io/whitelist-source-range: "<allowed-cidr>"
```

**4. Verify and disable**

```bash
kubectl -n nodescale-system logs deploy/vcd-nodescale -c ui --tail=50
curl -skI https://<ui-host>/nodescale-ui/ | head -n 1
```

The login uses the accounts from `users.yaml` (`admins` may change the pool,
`viewers` are read-only). To remove the UI container, Service and Ingress:

```bash
helm upgrade nodescale oci://registry.example.com/k8s-nodescale/vcd-nodescale \
  --version 1.7.0 --namespace nodescale-system --reuse-values \
  --set ui.enabled=false
```

The chart does not create or delete the UI Secrets; delete
`nodescale-ui-auth` by hand if you no longer need the accounts.

</details>

<details>
<summary><b><img src="docs/badges/config.svg" alt="CONFIG">: Upgrade the controller version</b></summary>


Apply the new CRDs first (`helm upgrade` never upgrades `crds/` in place), then
upgrade the release:

```bash
VERSION=1.7.0

helm show crds oci://registry.example.com/k8s-nodescale/vcd-nodescale \
  --version "$VERSION" | kubectl apply -f -

helm upgrade nodescale oci://registry.example.com/k8s-nodescale/vcd-nodescale \
  --version "$VERSION" \
  --namespace nodescale-system \
  --reuse-values \
  --set image.repository=registry.example.com/k8s-nodescale/vcd-k8s-node-controller \
  --set image.tag="$VERSION" \
  --set ui.image.tag="$VERSION"

kubectl -n nodescale-system rollout status deploy/vcd-nodescale
kubectl -n nodescale-system get pods -o wide
```

If the old release values explicitly set `nodeSelector: {}`, `tolerations: []`
or `affinity: {}`, remove those keys so the chart 1.7.0 control-plane defaults
take effect. All controller pods should run on `*-mst-*` nodes. Running workers
are not recreated by a controller upgrade; new bootstrap behavior applies only
to newly created/recreated VMs.

</details>

<details>
<summary><b><img src="docs/badges/uninstall.svg" alt="UNINSTALL">: Uninstall nodescale without affecting existing nodes</b></summary>

> **Do not delete `K8sWorkerPool` CRs while the controller is running.** Its cleanup finalizer drains and deletes workers, and a pool carrying `k8s-nodescale.github.io/allow-pool-delete: "true"` will be emptied. Stop the controller first and strip the finalizer before deleting the CRs.

Back up the CRs and release values first:

```bash
kubectl get k8sworkerpools.k8s-nodescale.github.io -o yaml > nodescale-pools-backup.yaml
kubectl get k8sworkerprofiles.k8s-nodescale.github.io -o yaml > nodescale-profiles-backup.yaml
helm get values nodescale -n nodescale-system > nodescale-values-backup.yaml
kubectl -n nodescale-system get secret,configmap -o yaml > nodescale-ns-backup.yaml
```

Stop the controller:

```bash
kubectl -n nodescale-system scale deployment/vcd-nodescale --replicas=0
kubectl -n nodescale-system get pods
```

Wait until no `vcd-nodescale-*` pod remains, then remove the Helm release:

```bash
helm uninstall nodescale -n nodescale-system
```

`helm uninstall` removes the controller Deployment, Service, Ingress,
ServiceAccount/RBAC and bootstrap ConfigMap. It does **not** delete CRDs,
`K8sWorkerPool`/`K8sWorkerProfile` objects or the namespace, and it does **not**
delete Nodes or VMs.

Remove the cleanup finalizer from every pool before deleting the pool objects:

```bash
kubectl get k8sworkerpools.k8s-nodescale.github.io \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' |
while read -r pool; do
  [ -z "$pool" ] && continue
  kubectl patch k8sworkerpools.k8s-nodescale.github.io "$pool" \
    --type=merge -p '{"metadata":{"finalizers":[]}}'
  kubectl delete k8sworkerpools.k8s-nodescale.github.io "$pool" --wait=false
done
```

Delete the profiles, CRDs and namespace:

```bash
kubectl delete k8sworkerprofiles.k8s-nodescale.github.io --all

kubectl delete crd \
  k8sworkerpools.k8s-nodescale.github.io \
  k8sworkerprofiles.k8s-nodescale.github.io

kubectl delete namespace nodescale-system
```

Verify the existing nodes are still present and untouched:

```bash
kubectl get nodes -o wide
```

No node is cordoned, drained or deleted by these steps. Namespace deletion
removes leftover nodescale secrets/configmaps (CA bundle, SSSD config,
credential copies); existing worker OS/Kubernetes Nodes do not depend on them
after boot. A `bootstrap-token-*` secret in `kube-system` may remain for a
worker that was still provisioning/failed; those tokens expire by TTL. Node
labels/taints previously applied by `spec.join` and ingress LB pool membership
are outside the nodescale resources and remain as-is.

</details>

<details>
<summary><b><img src="docs/badges/recover.svg" alt="RECOVER">: Recover a Missing, Failed or stuck worker</b></summary>

Inspect each slot's phase and message:

```bash
kubectl get k8sworkerpool '<pool>' \
  -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.phase}{"\t"}{.ip}{"\t"}{.message}{"\n"}{end}'
```

- **`Missing`** — the VM disappeared outside the controller; under `Notify` the
  slot and its address stay reserved and nothing is created. Either enable
  `AutoHeal` so the same name/address is recreated in place, or write the slot
  off with a named deletion:

  ```bash
  kubectl patch k8sworkerpool '<pool>' --type=merge \
    -p '{"spec":{"scaleDown":{"deleteWorkers":["<worker-name>"]}}}'
  ```

  If it is the last worker, the last-worker guard applies; use
  `minReplicas: 0` + `allowLastWorker: true` or raise `replicas` first.

- **`Failed` / provisioning timeout** — a VM that never registers a Node (or
  whose Node never becomes Ready) is parked after `spec.provisioning.timeout`
  (default `15m`), with the VM kept for inspection. Fix the guest or template,
  then remove it with `deleteWorkers`; a late Node registration still promotes
  it to `Ready`. Raise the window only for a known-slow template:

  ```bash
  kubectl patch k8sworkerpool '<pool>' --type=merge \
    -p '{"spec":{"provisioning":{"timeout":"30m"}}}'
  ```

- **`Queued`** — no VM exists; waiting for capacity. Scale-in or
  `deleteWorkers` drops the slot and releases its address without a cloud call.

- **Failed drain** — fix the blocker (`waitForPDB`, local volumes, attached
  volume) or use the force options in "Force-delete a node...". Withdrawing a
  pending `deleteWorkers` entry or `replace-worker` annotation uncordons the
  worker if the removal has not passed `Draining`; a worker already `Deleting`
  finishes.

</details>

<details>
<summary><b><img src="docs/badges/recover.svg" alt="RECOVER">: Force-delete a node with objects preventing removal (e.g. PVC)</b></summary>


The controller removes workers through its own drain/delete pipeline. Inspect the
blocking message first:

```bash
kubectl get k8sworkerpool '<pool>' \
  -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.phase}{"\t"}{.message}{"\n"}{end}'
kubectl get pods -A --field-selector spec.nodeName='<node-name>' -o wide
kubectl get pvc,pv -A
kubectl get volumeattachments
```

Start a named removal (or `replace-worker` annotation if the slot must be
recreated):

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"scaleDown":{"deleteWorkers":["<worker-name>"]}}}'
```

**Blocked by local/hostPath PV or `VolumeDataAtRisk`** — accept the data loss
for one node (annotation) or the whole pool (spec), then retry/reconcile:

```bash
kubectl annotate node '<node-name>' k8s-nodescale.github.io/force-delete=true --overwrite

# or temporarily on the pool (remember to set it back to false afterwards)
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"scaleDown":{"force":true}}}'
```

**Blocked by a PodDisruptionBudget or pods that will not leave** — default
removal escalates after `drainTimeout` by deleting the remaining pods through
the API (bypassing the PDB). Make that quick and ensure `waitForPDB` is false:

```bash
kubectl patch k8sworkerpool '<pool>' --type=merge \
  -p '{"spec":{"scaleDown":{"drainTimeout":"1m","waitForPDB":false}}}'
```

With `waitForPDB: true` the worker parks `Failed` instead; set it to `false` to
allow escalation. `scaleDown.force` never skips the `VolumeAttachment` wait or
PDB behavior by itself.

**Stuck PVC / volume attachment** — CSI PVCs are detached after pods are
evicted. If a pod or PVC is stuck terminating, remove the stuck pod/PVC only
when its data is disposable or backed up; a `Retain` PV survives its PVC and
must be cleaned up by hand. The controller waits until no `VolumeAttachment`
references the node; if an attachment is stale after confirming the storage
backend has detached it, remove the stale object:

```bash
kubectl get volumeattachments | grep '<node-name>'
# LAST RESORT: only after confirming the storage backend is detached
kubectl delete volumeattachment '<volumeattachment-name>'
```

</details>

<details>
<summary><b><img src="docs/badges/safety.svg" alt="SAFETY">: Delete a K8sWorkerPool (break-glass)</b></summary>


Normal deletion is blocked by the cleanup finalizer unless the pool carries the
break-glass annotation. A blocked pool stays `Terminating` with
`Ready=False reason=PoolDeletionBlocked`; no worker is touched.

```bash
kubectl delete k8sworkerpool '<pool>'

# blocked: inspect
kubectl get k8sworkerpool '<pool>' -o yaml

# break-glass: allow the controller to drain and delete every worker
kubectl annotate k8sworkerpool '<pool>' \
  k8s-nodescale.github.io/allow-pool-delete=true --overwrite
kubectl delete k8sworkerpool '<pool>'
```

Annotating an already-Terminating pool unblocks it. If a worker holds
node-local volumes, also use `scaleDown.force: true` or the per-node
`force-delete=true` annotation first. Deleting the CRD itself
(`kubectl delete crd k8sworkerpools.k8s-nodescale.github.io`) deletes all pool
objects and bypasses the finalizer; protect CRDs with the Kyverno policy in
[`docs/kyverno-admission-policy.md`](docs/kyverno-admission-policy.md).

</details>

<details>
<summary><b><img src="docs/badges/debug.svg" alt="DEBUG">: Inspect pool status and events</b></summary>


```bash
kubectl get k8sworkerpool '<pool>' -o yaml
kubectl get k8sworkerpool '<pool>' -o jsonpath='{.status.conditions}{"\n"}'
kubectl get k8sworkerpool '<pool>' \
  -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.nodeName}{"\t"}{.phase}{"\t"}{.ip}{"\t"}{.message}{"\n"}{end}'

kubectl get events --field-selector involvedObject.name='<pool>' \
  --sort-by=.lastTimestamp | tail -40

# controller and UI logs
kubectl -n nodescale-system logs deploy/vcd-nodescale -c manager --tail=100 -f
kubectl -n nodescale-system logs deploy/vcd-nodescale -c ui --tail=50
```

</details>

<a id="safety-defaults"></a>

## 🔴 Safety defaults

> [!CAUTION]
> **The defaults are non-destructive. Every feature below can still destroy or
> recreate running workers if enabled without understanding it. Never enable a
> destructive option on a production pool "just to test".**

Deploying the Helm chart on an existing cluster does **not** create, delete,
roll, drain or recreate worker VMs/Nodes. Helm upgrades replace only the
controller Deployment; existing `K8sWorkerPool`/`K8sWorkerProfile` objects and
their workers are left alone. Destructive actions require an explicit spec
change or annotation:

<details>
<summary><b>Safe defaults and dangerous options</b></summary>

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

</details>

Additional safety rules:

- Deleting a `K8sWorkerPool` CR is **blocked by default**: the cleanup finalizer
  refuses to drain or delete any worker unless the pool carries the break-glass
  annotation `k8s-nodescale.github.io/allow-pool-delete: "true"`. A blocked pool
  stays in `Terminating` with condition `PoolDeletionBlocked` and an event; no
  worker is touched. See "Delete a K8sWorkerPool (break-glass)".
- Apply updated CRDs explicitly when upgrading (`helm upgrade` does not upgrade
  `crds/` in place); CRD schema changes here are additive and do not rewrite
  existing CRs.
- A worker built from the current `profileRef` is never changed by a controller
  upgrade. New bootstrap behavior applies only to newly created/recreated VMs.
- Existing clusters that omit `spec.rollout.strategy` receive the CRD default
  `Manual`; set `Rolling` only deliberately.
- To protect the CRD itself and prevent even the delete request, configure the
  Kyverno admission policy from
  [`docs/kyverno-admission-policy.md`](docs/kyverno-admission-policy.md), and
  restrict update/patch/delete RBAC to a break-glass group.

<a id="faq"></a>

## FAQ

<a id="drifts-handling"></a>

<details>
<summary><b>DRIFTS_HANDLING: worker compute drift (scenario)</b></summary>

When a worker VM's actual shape differs from `spec.flavor`, the controller
compares the observed vSphere values (`cpus`, `memoryMB`, `osDiskGB`, data
disks, `template`, `coresPerSocket`) with the spec on the next reconcile. This
is **flavor drift**, not `ProfileDrift` (which only tracks profile/revision
changes).

Indicators: 🟢 no automatic action / no destructive change · 🟡 action in
progress / pause / in-place resize · 🔴 recreate — the VM is replaced and its
disk data is lost.

| Scenario (worker vs `spec.flavor`) | Detected as | Manual policy (default) — Actions<br>`K8sWorkerPool {spec.rollout.strategy = Manual}` | Rolling policy — Actions<br>`K8sWorkerPool {spec.rollout.strategy = Rolling}` | Impact / notes |
|---|---|---|---|---|
| Fewer vCPU / less RAM / smaller OS or data disk; same `coresPerSocket` | `grow` | 🟢 No action until the Node has annotation `k8s-nodescale.github.io/resize=allow` | 🟡 Automatic batch resize in place: cordon → drain → wait volumes → power off → resize → verify shape → power on → wait Ready → uncordon | Disks and data preserved. Capacity preflight can queue the roll before draining if capacity is short. |
| More vCPU / more RAM / bigger disk than spec, or grow + shrink mixed | `shrink` / `mixed` | 🟢 No action until the Node has annotation `k8s-nodescale.github.io/resize=allow` | 🔴 Automatic recreate: drain → delete Node and VM → create a new VM with the same slot name/IP and target shape → boot and join | Data on the VM's disks does not survive. No extra capacity needed because the old VM is deleted first. |
| Same vCPUs, different `coresPerSocket` (e.g. 6/3 vs 6/2) | `topology` | 🟢 No action until the Node has annotation `k8s-nodescale.github.io/resize=allow` | 🔴 Automatic recreate | CPU topology is part of the worker shape and is not treated as an in-place resize; disks are lost. |
| Different template | `template` | 🟢 No action until the Node has annotation `k8s-nodescale.github.io/resize=allow` | 🔴 Automatic recreate | Different OS image; disks are lost. |
| Platform disk is bigger than spec | `disk-shrink` guard | 🟢 Refused — no automatic action | 🟢 Refused — no automatic action | Pool reports `DiskLargerThanSpec` and waits: raise `spec.flavor` to match, or shrink the disk manually. The controller never auto-recreates to fix this. |
| A rollout step fails (for any of the above) | failure | 🟡 Pauses only the opted-in worker; failed worker stays `Resizing/Failed` and out of service | 🟡 Pauses the whole roll (`RolloutPhasePaused`); no further workers are drained while `pauseOnFailure=true` | Fix the cause or remove the failed worker with `spec.scaleDown.deleteWorkers`; `deleteWorkers` works through a paused roll. |

**Policy settings that control drift handling**

| Policy setting | Default | Effect on drift handling |
|---|---|---|
| `spec.rollout.strategy` | `Manual` | `Manual`: only workers with Node annotation `k8s-nodescale.github.io/resize=allow` are changed. `Rolling`: automatically fixes every worker whose shape differs from `spec.flavor`. |
| `spec.rollout.maxUnavailable` | `1` | Maximum number of workers out of service / changing at once during a rollout. |
| `spec.rollout.order` | `Descending` | Order in which workers are rolled: highest ordinal first by default, so `wrk-01` moves last. |
| `spec.rollout.pauseOnFailure` | `true` | When true, one failed worker pauses the whole roll and prevents draining the next healthy worker. When false, the roll continues with the next eligible worker. |
| `spec.capacity.preflight` | `true` | For an in-place grow, checks free CPU/RAM/disk before draining; if insufficient, the roll becomes `Queued` and the worker stays untouched. Recreate does not need extra capacity. |
| `spec.profileReconcile.allow` | `false` | Not used for compute drift: it controls whether workers from another profile revision are replaced. Changing compute shape does not change `ProfileDrift`. |
| `spec.reconciliation.policy` | `Notify` | Does not repair compute drift. `AutoHeal` handles a missing VM outside the flavor rollout; `Notify` only reports it. |
| `spec.scaleDown.deleteWorkers` | empty | Operator escape hatch: removes a named worker (including a failed/drifted one); can be used while a rollout is paused. |

Under `Manual`, the observed shape still appears in `status.nodes[].flavor`,
but the controller changes nothing until you add the annotation.

</details>

<a id="drift-handling-profile"></a>

<details>
<summary><b>DRIFT_HANDLING: os profile drift (scenario)</b></summary>

OS profile drift means a worker was built from a different `K8sWorkerProfile`
name or profile revision hash than the pool's current `spec.profileRef`.
`K8sWorkerProfile.spec` is immutable: change the declaration by creating a new
profile and pointing `spec.profileRef` at it. This is separate from compute
(flavor) drift and from `spec.rollout.strategy`.

Indicators: 🟢 no automatic action / safe refusal · 🟡 action in progress / retry ·
🔴 recreate — the worker VM is replaced and its disk data is lost.

| Scenario (worker vs `spec.profileRef`) | Detected as | Manual policy (default) — Actions<br>`K8sWorkerPool {spec.rollout.strategy = Manual}` | Rolling policy — Actions<br>`K8sWorkerPool {spec.rollout.strategy = Rolling}` | Impact / notes |
|---|---|---|---|---|
| Worker built from another profile name or revision hash (pool switched `spec.profileRef`, profile recreated with changed spec, or worker predates the pool's profile) | `ProfileDrift=True`, reason `ProfileMismatch` | 🟢 No automatic action from the rollout strategy. Conditional action: with `spec.profileReconcile.allow=true` and annotation `k8s-nodescale.github.io/profile-reconcile=<profile>` equal to `spec.profileRef`, 🔴 recreate drifted workers one at a time | 🟢 No automatic action from the rollout strategy. Same gate and annotation required: 🔴 recreate drifted workers one at a time | While drifted: scaling, healing and rollouts are blocked; `Ready=False` reason `ProfileDrift`. Each replacement drains and deletes the old Node/VM, then recreates the same slot name and IP from the new profile. |
| Reconcile request annotation while `spec.profileReconcile.allow=false` (default) | `ProfileReconcileRefused` | 🟢 Request refused and annotation cleared; nothing replaced | 🟢 Request refused and annotation cleared; nothing replaced | A request made while the gate is closed is not queued to fire later. |
| Reconcile annotation names another profile than current `spec.profileRef` | `ProfileReconcileTargetChanged` | 🟢 Request cleared; nothing replaced | 🟢 Request cleared; nothing replaced | Start the reconcile again with the current profile name; the controller never follows a later `profileRef` change silently. |
| `spec.profileRef` names a missing profile | `Ready=False`, reason `InvalidSpec` | 🟢 No replacement | 🟢 No replacement | Operator must create/restore the profile or fix `spec.profileRef`. |
| Attempt to edit `K8sWorkerProfile.spec` | CRD validation error | 🟢 Rejected — profile spec is immutable | 🟢 Rejected — profile spec is immutable | Create a new profile object, then switch `spec.profileRef`; the pool starts reporting profile drift until reconciled. |
| A profile-reconcile step fails (drain, delete or recreate) | `Ready=False`, reason `ProfileReconcileFailed` | 🟡 Current worker stays out of service / unsettled; next pass retries | 🟡 Current worker stays out of service / unsettled; next pass retries | The next drifted worker is not started until the current one settles; fix the cause and the reconcile continues. |

**Policy settings that control OS profile drift**

| Policy setting | Default | Effect on profile drift handling |
|---|---|---|
| `spec.profileReconcile.allow` | `false` | Gate for the destructive replacement action. When false, reconcile requests are refused; when true, a matching annotation triggers replacement. Return it to `false` after the reconcile completes. |
| annotation `k8s-nodescale.github.io/profile-reconcile` | absent | Value must be the profile name currently in `spec.profileRef`; while present and allowed, the controller replaces drifted workers one at a time and clears the annotation when all workers match. |
| `spec.profileRef` | existing profile | Changing it marks workers built from the old profile as drifted (`ProfileDrift=True`) and blocks scaling, healing and rollouts until reconciled. |
| `K8sWorkerProfile.spec` | immutable | Editing a profile spec is rejected by the CRD; create a new profile object and update `spec.profileRef`. |
| `spec.rollout.order` | `Descending` | Order in which drifted workers are replaced during profile reconcile: highest ordinal first by default (`wrk-01` last). |
| `spec.rollout.strategy` | `Manual` | Controls compute/flavor rollouts only. Neither `Manual` nor `Rolling` replaces profile-drifted workers automatically; both require `spec.profileReconcile.allow=true` plus the matching annotation. |

</details>

<a id="ip-plan-parameters"></a>

<details>
<summary><b>IP_PLAN: parameters and how to set them</b></summary>

`spec.ipPlan` describes the cluster subnet layout. The controller uses it to
reserve infrastructure addresses and to choose the pool's worker addresses.
All positive offsets are relative to the CIDR network base and are shifted by
`vmIPOffset` (`absolute = vmIPOffset + offset`); negative offsets count from the
end of the prefix and are not shifted.

| Parameter | Meaning / how to set it |
|---|---|
| `cidr` | IPv4 subnet for the cluster (e.g. `192.168.10.0/24`). All addresses below are inside it. |
| `gateway` | Optional worker default gateway. Empty means the first host (`network + 1`). Must be inside `cidr`, outside the worker window, and is not shifted by `vmIPOffset`. |
| `vmIPOffset` | Number of addresses skipped at the start of the subnet before the VM range begins (Terraform `vm_ip_offset`). `>= 0`; default `0`. It shifts all positive named offsets. |
| `dvmOffset` | Deployment/bootstrap VM address offset. Reserved so no worker gets it; `0` if there is no DVM. |
| `mNodeOffset` | First control-plane master offset. Reserved together with `masterCount`; the pool does not manage masters. |
| `masterCount` | Number of master addresses reserved from `mNodeOffset`; `0` if not applicable. |
| `lbNodeOffset` | First load-balancer VM offset. Reserved together with `lbNodeCount`; `0` if none. |
| `lbNodeCount` | Number of load-balancer VM addresses reserved from `lbNodeOffset`; `0` or `1` means only the first. |
| `kubeapiLB` | Kubernetes API load-balancer VIP offset. Reserved and never given to a worker. |
| `ingressLB` | Ingress load-balancer VIP offset. Reserved; `0` when not used. |
| `wNodeOffset` | Offset of the first worker slot relative to the shifted VM range: `start = vmIPOffset + wNodeOffset`. |
| `nodeCount` | Number of worker addresses in this pool's window (`start .. start + nodeCount - 1`). Reserves the window; the pool fails instead of borrowing outside it. Default `10`, minimum `1`. |
| `reserved` | Extra individual IPv4 addresses to skip (not a range/CIDR), e.g. ingress status IP or other VIPs inside the window. |

</details>

<a id="ip-plan-second-pool"></a>

<details>
<summary><b>IP_PLAN: creating an additional worker pool in the same CIDR</b></summary>

Each `K8sWorkerPool` owns a worker window inside its `spec.ipPlan.cidr`:

```text
start offset    = vmIPOffset + wNodeOffset
end offset      = start offset + nodeCount - 1
first worker IP = CIDR network address + start offset
```

- `nodeCount` reserves the window for the pool.
- `reserved[]` only skips individual infrastructure/VIP addresses; it is not a range.
- Two pools may share one CIDR if their windows do not overlap.
- Keep the same `vmIPOffset` and copy the other `ipPlan` offsets from the first
  pool; use a different `namePrefix`. The same `profileRef` is supported.
- Add infrastructure/VIP addresses inside a window to `reserved[]` in both pools.

### Example 1 — first pool has `vmIPOffset: 0`

CIDR `192.168.10.0/24` (network `.0`).

```yaml
# first pool
ipPlan:
  cidr: 192.168.10.0/24
  vmIPOffset: 0
  wNodeOffset: 10   # 0 + 10 = offset 10 -> .10
  nodeCount: 4      # offsets 10..13 -> .10-.13
```

```yaml
# second pool
ipPlan:
  cidr: 192.168.10.0/24
  vmIPOffset: 0
  wNodeOffset: 14   # 0 + 14 = offset 14 -> .14
  nodeCount: 4      # offsets 14..17 -> .14-.17
```

### Example 2 — first pool has `vmIPOffset: 32`

CIDR `192.168.10.0/24` (network `.0`).

```yaml
# first pool
ipPlan:
  cidr: 192.168.10.0/24
  vmIPOffset: 32
  wNodeOffset: 10   # 32 + 10 = offset 42 -> .42
  nodeCount: 10     # offsets 42..51 -> .42-.51
```

Next free absolute offset is `52`. For the second pool subtract the same
`vmIPOffset`:

```yaml
# second pool
ipPlan:
  cidr: 192.168.10.0/24
  vmIPOffset: 32
  wNodeOffset: 20   # 32 + 20 = offset 52 -> .52
  nodeCount: 10     # offsets 52..61 -> .52-.61
```

If offset `52` is reserved for infrastructure, add `192.168.10.52` to
`reserved[]` and start at `wNodeOffset: 21` (absolute offset `53`).

</details>

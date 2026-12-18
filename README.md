# vcd-k8s-node-controller

## Description

Kubernetes controller (operator) for worker nodes on VMware Cloud Director (vCD)
or VMware vSphere. It owns the worker lifecycle through `K8sWorkerPool`: creates
VMs from a template, boots and joins them to the cluster, adopts existing
workers by name prefix, scales in/out, replaces drifted workers and rolls
compute-spec changes. It also manages the worker IP plan, guest bootstrap and
profile policy, capacity pre-flight and pool status. One installation serves one
platform: `vcd` or `vsphere`.

## Installation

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
| `url` | yes | vCD API URL, e.g. `https://iaas.cloud.mts.ru/api` (a bare host works too) |
| `user` | yes | Service account in the organization |
| `password` | yes | Its password |
| `org` | yes | Organization the controller works in |
| `vdc` | yes | Virtual data center the pools live in |
| `insecure` | no | `true`/`false`; skip vCD API certificate verification |

```bash
kubectl -n nodescale-system create secret generic vcd-credentials \
  --from-literal=url=https://iaas.cloud.mts.ru/api \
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
cat > users.yaml <<EOF
admins:
  - username: admin
    passwordHash: "$(htpasswd -nB admin | cut -d: -f2)"
viewers:
  - username: viewer
    passwordHash: "$(htpasswd -nB viewer | cut -d: -f2)"
EOF

kubectl -n nodescale-system create secret generic nodescale-ui-auth \
  --from-file=users.yaml=users.yaml \
  --dry-run=client -o yaml | kubectl apply -f -

kubectl -n nodescale-system create secret generic nodescale-ui-initial-passwords \
  --from-literal=passwords='admin: <admin-password>
viewer: <viewer-password>' \
  --dry-run=client -o yaml | kubectl apply -f -

# read once, then delete; nothing reads it and no upgrade recreates it
kubectl -n nodescale-system get secret nodescale-ui-initial-passwords \
  -o jsonpath='{.data.passwords}' | base64 -d
kubectl -n nodescale-system delete secret nodescale-ui-initial-passwords
```

**4. Guest bootstrap artifacts (optional)**

The chart renders the installation-wide `nodescale-bootstrap` ConfigMap
(`bootstrap.create=true`, `bootstrap.configMapName=nodescale-bootstrap`). Its
`bootstrap.yaml` has the same keys as `spec.bootstrap`; a pool overrides per
field:

`osUser`, `osUserUid`, `osUserGid`, `osUserGecos`, `osPasswordHash`,
`sshAuthorizedKey`, `sshAuthorizedKeysRef`, `sshAllowedSources`, `nicName`,
`dns`, `ntpServers`, `timezone`, `sssdConfigRef`, `sudoersGroups`,
`accessGroups`, `k8sVersion`, `k8sMinorRepo`, `criToolsVersion`,
`k8sAptSource`, `k8sAptKeyUrl`, `containerd` (`version`, `sandboxImage`,
`insecureSkipVerify`, `mirrors`, `configRef`), `apt` (`mirror`, `suites`,
`components`), `sysctls`, `kernelModules`, `caBundleRef`.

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
helm show crds oci://sregistry.mts.ru/k8s-nodescale/vcd-nodescale \
  --version 1.6.1 | kubectl apply -f -

helm upgrade --install nodescale oci://sregistry.mts.ru/k8s-nodescale/vcd-nodescale \
  --version 1.6.1 \
  --namespace nodescale-system \
  --set platform=vcd \
  --set image.repository=sregistry.mts.ru/k8s-nodescale/vcd-k8s-node-controller \
  --set image.tag=1.6.1 \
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
  --version 1.6.1 --namespace nodescale-system \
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
  --image=sregistry.mts.ru/k8s-nodescale/nodescale-crgen:0.2.0 \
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
cat > users.yaml <<EOF
admins:
  - username: admin
    passwordHash: "$(htpasswd -nB admin | cut -d: -f2)"
viewers:
  - username: viewer
    passwordHash: "$(htpasswd -nB viewer | cut -d: -f2)"
EOF

kubectl -n nodescale-system create secret generic nodescale-ui-auth \
  --from-file=users.yaml=users.yaml \
  --dry-run=client -o yaml | kubectl apply -f -

kubectl -n nodescale-system create secret generic nodescale-ui-initial-passwords \
  --from-literal=passwords='admin: <admin-password>
viewer: <viewer-password>' \
  --dry-run=client -o yaml | kubectl apply -f -
```

**4. Guest bootstrap artifacts (optional)**

The chart renders `nodescale-bootstrap` (`bootstrap.create=true`,
`bootstrap.configMapName=nodescale-bootstrap`) with `bootstrap.defaults` keys:
`osUser`, `osUserUid`, `osUserGid`, `osUserGecos`, `osPasswordHash`,
`sshAuthorizedKey`, `sshAuthorizedKeysRef`, `sshAllowedSources`, `nicName`,
`dns`, `ntpServers`, `timezone`, `sssdConfigRef`, `sudoersGroups`,
`accessGroups`, `k8sVersion`, `k8sMinorRepo`, `criToolsVersion`,
`k8sAptSource`, `k8sAptKeyUrl`, `containerd`, `apt`, `sysctls`,
`kernelModules`, `caBundleRef`.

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
helm show crds oci://sregistry.mts.ru/k8s-nodescale/vcd-nodescale \
  --version 1.6.1 | kubectl apply -f -

helm upgrade --install nodescale oci://sregistry.mts.ru/k8s-nodescale/vcd-nodescale \
  --version 1.6.1 \
  --namespace nodescale-system \
  --set platform=vsphere \
  --set image.repository=sregistry.mts.ru/k8s-nodescale/vcd-k8s-node-controller \
  --set image.tag=1.6.1 \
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
  --image=sregistry.mts.ru/k8s-nodescale/nodescale-crgen:0.2.0 \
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
`oci://sregistry.mts.ru/k8s-nodescale` plus
`image_repository=sregistry.mts.ru/k8s-nodescale/vcd-k8s-node-controller` for
Harbor. Once enabled, manage worker count and worker LB membership through the
`K8sWorkerPool`, not Terraform.

</details>

## How to

<details>
<summary><b>Change worker count (scale out / scale in)</b></summary>


```bash
# scale to N workers
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{"replicas":3}}'

# or through the scale subresource
kubectl scale k8sworkerpool '<pool>' --replicas=3

# scale in
kubectl patch k8sworkerpool '<pool>' --type=merge -p '{"spec":{"replicas":2}}'

# watch progress
kubectl get k8sworkerpool '<pool>' -w
kubectl get k8sworkerpool '<pool>' \
  -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.phase}{"\t"}{.ip}{"\n"}{end}'
```

Lowering `replicas` removes the highest-ordinal worker, never below
`scaleDown.minReplicas` (default `1`). To empty the pool deliberately:
`scaleDown.minReplicas: 0` plus `scaleDown.allowLastWorker: true`.

</details>

<details>
<summary><b>Delete one named worker</b></summary>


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
<summary><b>Replace one worker (rolling replacement)</b></summary>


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
<summary><b>Switch policies between Manual/Notify and Rolling/AutoHeal</b></summary>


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
<summary><b>Enable AutoHeal</b></summary>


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
<summary><b>Point the pool at a new profile</b></summary>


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
<summary><b>Delete a K8sWorkerPool (break-glass)</b></summary>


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
<summary><b>Upgrade the controller version</b></summary>


Apply the new CRDs first (`helm upgrade` never upgrades `crds/` in place), then
upgrade the release:

```bash
VERSION=1.6.1

helm show crds oci://sregistry.mts.ru/k8s-nodescale/vcd-nodescale \
  --version "$VERSION" | kubectl apply -f -

helm upgrade nodescale oci://sregistry.mts.ru/k8s-nodescale/vcd-nodescale \
  --version "$VERSION" \
  --namespace nodescale-system \
  --reuse-values \
  --set image.repository=sregistry.mts.ru/k8s-nodescale/vcd-k8s-node-controller \
  --set image.tag="$VERSION" \
  --set ui.image.tag="$VERSION"

kubectl -n nodescale-system rollout status deploy/vcd-nodescale
kubectl -n nodescale-system get pods -o wide
```

If the old release values explicitly set `nodeSelector: {}`, `tolerations: []`
or `affinity: {}`, remove those keys so the chart 1.6.1 control-plane defaults
take effect. All controller pods should run on `*-mst-*` nodes. Running workers
are not recreated by a controller upgrade; new bootstrap behavior applies only
to newly created/recreated VMs.

</details>

<details>
<summary><b>Force-delete a node with objects preventing removal (e.g. PVC)</b></summary>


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
<summary><b>Change capacity pre-flight scope (one ESXi host vs whole vSphere cluster)</b></summary>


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
<summary><b>Set or fix the IP plan gateway / vmIPOffset</b></summary>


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
<summary><b>Inspect pool status and events</b></summary>


```bash
kubectl get k8sworkerpool '<pool>' -o yaml
kubectl get k8sworkerpool '<pool>' -o jsonpath='{.status.conditions}{"\n"}'
kubectl get k8sworkerpool '<pool>' \
  -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.nodeName}{"\t"}{.phase}{"\t"}{.ip}{"\t"}{.message}{"\n"}{end}'

kubectl get events --field-selector involvedObject.name='<pool>' \
  --sort-by=.lastTimestamp | tail -40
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

## Features

- `K8sWorkerPool` and `K8sWorkerProfile` CRDs for declarative worker pool and
  OS/runtime profile management; profiles are immutable, pools reference them by
  `profileRef`.
- Scale-out, adoption by `<namePrefix>-wrk-*`, scale-in, named removal and
  replacement with PDB-aware drain, local-volume guard, last-worker guard and
  break-glass finalizer deletion guard.
- IPAM aware of Terraform's `ip_plan`: `vmIPOffset` (non-negative), explicit
  `ipPlan.gateway`, reservations, address windows, ledger persistence and
  lowest-free-ordinal allocation.
- vCD provider (`govcd`) and vSphere provider (disk bus/unit, `coresPerSocket`,
  placement, optional host pin, guestinfo cloud-init).
- Guest bootstrap/profile policy: containerd, pinned Kubernetes packages,
  apt/containerd mirrors, CA bundle, NTP/chrony, timezone, SSSD/domain auth,
  sudoers/access groups, cri-tools/crictl config, sysctls, kernel modules and
  `join.labels`/`join.taints`.
- Drift detection (`Notify`/`AutoHeal`), capacity pre-flight, rolling or manual
  compute-spec changes, optional management UI, Helm chart with CRDs and
  control-plane placement defaults.

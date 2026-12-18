# Kyverno admission policy for nodescale CRs and CRDs

The controller's finalizer deletion guard is the last line of defence. To stop
accidental deletes and destructive spec edits **before** they reach the API
server, add Kyverno admission policies. Adjust the break-glass group
(`nodescale-breakglass`) and annotation (`k8s-nodescale.github.io/break-glass`)
to the cluster's own change-control convention.

Start with `validationFailureAction: Audit` to observe what would be blocked,
then switch to `Enforce`.

## Protect the CRDs and pool/profile deletion

```yaml
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: nodescale-protect-deletion
spec:
  validationFailureAction: Enforce
  background: false
  rules:
    - name: deny-crd-delete
      match:
        any:
          - resources:
              kinds:
                - CustomResourceDefinition
              names:
                - k8sworkerpools.k8s-nodescale.github.io
                - k8sworkerprofiles.k8s-nodescale.github.io
      validate:
        message: "nodescale CRDs are protected from deletion; use a reviewed change with the policy removed for a planned uninstall"
        deny: {}

    - name: deny-pool-delete-without-breakglass
      match:
        any:
          - resources:
              kinds:
                - K8sWorkerPool
      exclude:
        any:
          - resources:
              kinds:
                - K8sWorkerPool
              selector:
                matchLabels:
                  nodescale-breakglass: "true"
      preconditions:
        all:
          - key: "{{ request.operation }}"
            operator: Equals
            value: DELETE
          - key: "{{ request.userInfo.groups }}"
            operator: AllNotIn
            value: ["nodescale-breakglass"]
      validate:
        message: "Deleting a K8sWorkerPool requires label nodescale-breakglass=true and membership in nodescale-breakglass; the controller finalizer also requires k8s-nodescale.github.io/allow-pool-delete=true"
        deny: {}

    - name: deny-profile-delete
      match:
        any:
          - resources:
              kinds:
                - K8sWorkerProfile
      validate:
        message: "K8sWorkerProfile objects are immutable, cluster-scoped declarations; deleting a referenced profile breaks pools"
        deny:
          conditions:
            any:
              - key: "{{ request.operation }}"
                operator: Equals
                value: DELETE
```

> Kyverno `selector` matching is evaluated against the request object; keep the
> break-glass label/annotation out of normal Git manifests. The controller's own
> finalizer guard (`k8s-nodescale.github.io/allow-pool-delete=true`) is still
> required for worker deletion and is independent of this policy.

## Block destructive pool spec changes without break-glass

```yaml
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: nodescale-protect-spec
spec:
  validationFailureAction: Enforce
  background: false
  rules:
    - name: deny-dangerous-pool-updates
      match:
        any:
          - resources:
              kinds:
                - K8sWorkerPool
      preconditions:
        all:
          - key: "{{ request.operation }}"
            operator: Equals
            value: UPDATE
          - key: "{{ request.userInfo.groups }}"
            operator: AllNotIn
            value: ["nodescale-breakglass"]
      validate:
        message: "Use an approved break-glass change for destructive K8sWorkerPool edits (rollout=Rolling, reconciliation=AutoHeal, profileReconcile.allow=true, scaleDown.deleteWorkers/force/allowLastWorker or lowering replicas)"
        deny:
          conditions:
            any:
              - key: "{{ request.object.spec.rollout.strategy }}"
                operator: Equals
                value: Rolling
              - key: "{{ request.object.spec.reconciliation.policy }}"
                operator: Equals
                value: AutoHeal
              - key: "{{ request.object.spec.profileReconcile.allow }}"
                operator: Equals
                value: true
              - key: "{{ request.object.spec.scaleDown.force }}"
                operator: Equals
                value: true
              - key: "{{ request.object.spec.scaleDown.allowLastWorker }}"
                operator: Equals
                value: true
              - key: "{{ length(request.object.spec.scaleDown.deleteWorkers) }}"
                operator: GreaterThan
                value: 0
              - key: "{{ request.object.spec.replicas }}"
                operator: LessThan
                value: "{{ request.oldObject.spec.replicas }}"
```

The `request.oldObject` / `request.object` fields are available on admission
requests in Kyverno; if your installed Kyverno version cannot compare old and
new scalars in one rule, split the replica-decrease rule into a dedicated
policy using a mutating/validating webhook or `request.oldObject`.

## RBAC and backup layering

1. Restrict `update`/`patch`/`delete` on `k8sworkerpools` and
   `k8sworkerprofiles` to the SRE group (`nodescale-breakglass`), separate from
   the controller's ServiceAccount. Admission stays necessary because
   `cluster-admin` bypasses RBAC.
2. Store CRDs, profiles and pools in Git (GitOps); keep a tested restore
   procedure and regular etcd snapshots/Velero backups.
3. Never run `kubectl delete crd k8sworkerpools.k8s-nodescale.github.io` or
   `kubectl delete crd k8sworkerprofiles.k8s-nodescale.github.io` outside a
   planned, reviewed uninstall; deleting the CRD deletes all its CRs.

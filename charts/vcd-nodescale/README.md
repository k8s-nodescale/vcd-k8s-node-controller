# vcd-nodescale

Kubernetes worker-node scaling for one platform per installation: vCloud Director
(`platform: vcd`) or vSphere (`platform: vsphere`). The chart installs the
controller and, optionally, its management page.

## Before `helm install`

`platform` is required — an installation never serves both:

```yaml
platform: vcd        # or vsphere
```

The chart creates **no Secrets**. These must exist in the release namespace
before the install:

| Secret (`ui.auth.*`) | content | read by |
| --- | --- | --- |
| `secretName` = `nodescale-ui-auth` | key `key` = `users.yaml`: bcrypt hashes | the page |
| `initialPasswordsSecretName` = `nodescale-ui-initial-passwords` | key `passwords`: the plaintext | the owner, once |

They are a pair — the passwords belong to the hashes — so they are written
together. If `nodescale-ui-auth` already exists, the plaintext is unknown (or was
already deleted); do not create a second one, or its passwords will not match the
hashes.

A platform credential Secret is needed as well: `vcd.existingSecret`
(default `vcd-credentials`) or `vsphere.existingSecret`
(default `vsphere-credentials`), holding the account the controller clones with.

```bash
NS=nodescale-system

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
kubectl -n $NS create secret generic nodescale-ui-auth --from-file=users.yaml=users.yaml

# One-time plaintext copy of the same passwords for the owner; not read by the UI.
kubectl -n $NS create secret generic nodescale-ui-initial-passwords \
  --from-literal=passwords="admin: ${ADMIN_PASSWORD}
viewer: ${VIEWER_PASSWORD}"

# Platform credentials used by the controller to clone/resize worker VMs.
kubectl -n $NS create secret generic vcd-credentials \
  --from-literal=url=https://vcd.example.com/api \
  --from-literal=user=svc-node-controller \
  --from-literal=password='***' \
  --from-literal=org=myorg \
  --from-literal=vdc=my-vdc \
  --from-literal=insecure=true
```

Read the passwords once, then delete that Secret whenever you like — nothing
reads it and no upgrade recreates it:

```bash
# Read the one-time plaintext passwords (record them before deleting the Secret).
kubectl -n $NS get secret nodescale-ui-initial-passwords -o jsonpath='{.data.passwords}' | base64 -d
# Remove the plaintext Secret after recording the passwords; nothing reads it and no upgrade recreates it.
kubectl -n $NS delete secret nodescale-ui-initial-passwords
```

An installation driven by the Terraform + Ansible pair needs none of this: the
role creates both UI Secrets in one step, keeps the passwords root-only on the
control host, and passes `bootstrap.defaults` from the same tfvars.

## Values worth knowing

| value | default | meaning |
| --- | --- | --- |
| `platform` | — | `vcd` or `vsphere`; required |
| `image.repository` / `image.tag` | Docker Hub, chart appVersion | the controller image |
| `bootstrap.defaults` | `{}` | installation-wide guest policy (`ntpServers`, `sysctls`, `kernelModules`, `containerd`, `apt`, `sshAllowedSources`); a pool overrides per field |
| `ui.enabled` | `false` | the management page and its API |
| `ui.auth.secretName` | `nodescale-ui-auth` | the hashes |
| `ui.auth.initialPasswordsSecretName` | `nodescale-ui-initial-passwords` | the plaintext, owner-readable |
| `ui.ingress.enabled` | `true` | publish the page through the cluster ingress on `ui.pathPrefix` |

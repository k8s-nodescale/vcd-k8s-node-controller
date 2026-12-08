#!/usr/bin/env bash
# lab-verify.sh — prove that the lab runs the release that was built and that
# the objects carry the declared configuration. Run after a deploy; a FAIL
# means the deploy is not done.
#
# Usage: hack/lab-verify.sh [version]
# Required: LAB_SSH_PASS (the kuberadm password) and GOVC_PASSWORD, GOVC_URL,
# GOVC_USERNAME for the VM checks. Nothing is written to the repository.
# Environment (defaults for the vSphere lab):
#   LAB_MASTER, LAB_USER, LAB_POOL, UI_URL, LAB_VM_BASE
set -u

ROOT=$(cd "$(dirname "$0")/.." && pwd)
VERSION=${1:-$(sed -n 's/^TAG ?= //p' "$ROOT/Makefile")}
LAB_MASTER=${LAB_MASTER:-10.99.96.108}
LAB_USER=${LAB_USER:-kuberadm}
LAB_POOL=${LAB_POOL:-nscl-test-avntg}
UI_URL=${UI_URL:-http://10.99.96.108:30888/nodescale-ui/login}
LAB_VM_BASE=${LAB_VM_BASE:-/MSK_Dev_DC/vm/HUB Infrastructure/dev/k8s-test-lab}
: "${LAB_SSH_PASS:?set LAB_SSH_PASS}"

FAIL=0
ok()  { printf 'OK    %s\n' "$*"; }
bad() { printf 'FAIL  %s\n' "$*"; FAIL=1; }
section() { printf '\n== %s\n' "$*"; }

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

remote() {
  SSHPASS="$LAB_SSH_PASS" sshpass -e ssh -o StrictHostKeyChecking=no -o ConnectTimeout=10 \
    "$LAB_USER@$LAB_MASTER" "$@"
}
k() {
  remote "printf '%s\n' '$LAB_SSH_PASS' | sudo -S env KUBECONFIG=/etc/kubernetes/admin.conf kubectl $* 2>/dev/null"
}
jget() { # jget <file> <python expression over `x`
  python3 -c "import json,sys;x=json.load(open('$1'));print($2)"
}

echo "lab verification for $VERSION on $LAB_POOL ($LAB_MASTER)"

section "cluster and controller"
k get nodes -o json > "$TMP/nodes.json"
NODE_TOTAL=$(jget "$TMP/nodes.json" 'len(x["items"])')
NODE_READY=$(jget "$TMP/nodes.json" 'sum(1 for n in x["items"] if any(c["type"]=="Ready" and c["status"]=="True" for c in n["status"]["conditions"]))')
[[ "$NODE_TOTAL" -gt 0 && "$NODE_READY" == "$NODE_TOTAL" ]] && ok "every node Ready ($NODE_READY/$NODE_TOTAL)" || bad "not every node Ready ($NODE_READY/$NODE_TOTAL)"

k -n nodescale-system get deploy -o json > "$TMP/deploy.json"
IMG=$(jget "$TMP/deploy.json" 'x["items"][0]["spec"]["template"]["spec"]["containers"][0]["image"]')
[[ "$IMG" == *":$VERSION" ]] && ok "controller image $IMG" || bad "controller image $IMG, want :$VERSION"

k get crd k8sworkerprofiles.k8s-nodescale.github.io -o yaml > "$TMP/crd-prof.yaml"
k get crd k8sworkerpools.k8s-nodescale.github.io -o yaml > "$TMP/crd-pool.yaml"
for field in osUserUid osUserGid osUserGecos; do
  grep -q "$field" "$TMP/crd-prof.yaml" && ok "profile CRD has $field" || bad "profile CRD lacks $field"
done
grep -q coresPerSocket "$TMP/crd-pool.yaml" && ok "pool CRD has coresPerSocket" || bad "pool CRD lacks coresPerSocket"

section "pool and profile"
k get k8sworkerpool "$LAB_POOL" -o json > "$TMP/pool.json"
DRIFT=$(jget "$TMP/pool.json" 'next((c["status"] for c in x["status"]["conditions"] if c["type"]=="ProfileDrift"), "")')
READY=$(jget "$TMP/pool.json" 'next((c["status"] for c in x["status"]["conditions"] if c["type"]=="Ready"), "")')
[[ "$DRIFT" == "False" ]] && ok "ProfileDrift=False" || bad "ProfileDrift=$DRIFT"
[[ "$READY" == "True" ]] && ok "Ready=True" || bad "Ready=$READY"

CORES_SPEC=$(jget "$TMP/pool.json" 'x["spec"]["flavor"].get("coresPerSocket",0)')
PROFILE_REF=$(jget "$TMP/pool.json" 'x["spec"].get("profileRef","")')
[[ -n "$PROFILE_REF" ]] && ok "pool references profile $PROFILE_REF" || bad "pool has no profileRef"
[[ "$CORES_SPEC" -gt 0 ]] && ok "pool flavor.coresPerSocket=$CORES_SPEC" || bad "pool flavor.coresPerSocket is 0"

k get k8sworkerprofile "$PROFILE_REF" -o json > "$TMP/profile.json"
UID_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUserUid",0)')
GID_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUserGid",0)')
GECOS_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUserGecos","")')
USER_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUser","")')
[[ "$UID_SPEC" -gt 0 && "$GID_SPEC" -gt 0 && -n "$GECOS_SPEC" ]] \
  && ok "profile account: $USER_SPEC uid=$UID_SPEC gid=$GID_SPEC gecos=$GECOS_SPEC" \
  || bad "profile account is incomplete: uid=$UID_SPEC gid=$GID_SPEC gecos=$GECOS_SPEC"

section "workers: account and VM shape"
python3 -c "import json;x=json.load(open('$TMP/pool.json'));[print(n['name'], n.get('ip','')) for n in x['status']['nodes']]" > "$TMP/workers.txt"
while read -r name ip; do
  [[ -n "${ip:-}" ]] || { bad "$name has no IP"; continue; }
  line=$(SSHPASS="$LAB_SSH_PASS" sshpass -e ssh -n -o StrictHostKeyChecking=no -o ConnectTimeout=10 "$LAB_USER@$ip" "getent passwd $USER_SPEC" 2>/dev/null)
  got=$(printf '%s' "$line" | awk -F: '{print $3":"$4":"$5}')
  want="$UID_SPEC:$GID_SPEC:$GECOS_SPEC"
  [[ "$got" == "$want" ]] && ok "$name account $got" || bad "$name account '$got', want '$want'"
  if SSHPASS="$LAB_SSH_PASS" sshpass -e ssh -n -o StrictHostKeyChecking=no -o ConnectTimeout=10 "$LAB_USER@$ip" "getent passwd local" >/dev/null 2>&1; then
    bad "$name still has the local account"
  else
    ok "$name has no local account"
  fi
  if [[ -n "${GOVC_URL:-}" ]]; then
    shape=$(govc object.collect -s "$LAB_VM_BASE/$name" config.hardware.numCPU config.hardware.numCoresPerSocket 2>/dev/null)
    cpus=$(printf '%s' "$shape" | sed -n '1p')
    cores=$(printf '%s' "$shape" | sed -n '2p')
    [[ "${cores:-0}" == "$CORES_SPEC" ]] && ok "$name VM $cpus vCPU / $cores cores-per-socket" || bad "$name VM cores-per-socket=${cores:-0}, want $CORES_SPEC"
  fi
done < "$TMP/workers.txt"

section "management page"
CODE=$(curl -s -o /dev/null -w '%{http_code}' "$UI_URL")
[[ "$CODE" == "200" ]] && ok "UI $UI_URL (200)" || bad "UI $UI_URL returns $CODE"

echo
if [[ "$FAIL" == "0" ]]; then
  echo "LAB VERIFY: PASS ($VERSION)"
else
  echo "LAB VERIFY: FAIL ($VERSION)"
fi
exit "$FAIL"

#!/usr/bin/env bash
# lab-verify.sh — prove that the lab runs the release that was built and that
# the objects carry the declared configuration. Run after a deploy; a FAIL
# means the deploy is not done.
#
# Usage: hack/lab-verify.sh [version]
# Required: LAB_SSH_PASS (the kuberadm password). For the vSphere lab also
# GOVC_URL/GOVC_USERNAME/GOVC_PASSWORD for the VM checks. Nothing is written to
# the repository.
#
# Environment:
#   LAB_PLATFORM=vsphere|vcd   (default vsphere)
#   vSphere: LAB_MASTER, LAB_USER, LAB_POOL, UI_URL, LAB_VM_BASE
#   vCD:     LAB_DVM_HOST, LAB_DVM_PORT, LAB_USER, LAB_POOL, UI_NODE_PORT
set -u

ROOT=$(cd "$(dirname "$0")/.." && pwd)
VERSION=${1:-$(sed -n 's/^TAG ?= //p' "$ROOT/Makefile")}
LAB_PLATFORM=${LAB_PLATFORM:-vsphere}
LAB_USER=${LAB_USER:-kuberadm}
: "${LAB_SSH_PASS:?set LAB_SSH_PASS}"

case "$LAB_PLATFORM" in
  vcd)
    LAB_DVM_HOST=${LAB_DVM_HOST:-91.185.90.106}
    LAB_DVM_PORT=${LAB_DVM_PORT:-31268}
    LAB_POOL=${LAB_POOL:-kion-web-devx}
    LAB_POOL_NS=${LAB_POOL_NS:-default}
    UI_NODE_PORT=${UI_NODE_PORT:-30888}
    ;;
  vsphere)
    LAB_MASTER=${LAB_MASTER:-10.99.96.108}
    LAB_POOL=${LAB_POOL:-nscl-test-avntg}
    LAB_POOL_NS=${LAB_POOL_NS:-default}
    UI_URL=${UI_URL:-http://10.99.96.108:30888/nodescale-ui/login}
    LAB_VM_BASE=${LAB_VM_BASE:-/MSK_Dev_DC/vm/HUB Infrastructure/dev/k8s-test-lab}
    ;;
  *) echo "LAB_PLATFORM must be vsphere or vcd" >&2; exit 2 ;;
esac

FAIL=0
ok()  { printf 'OK    %s\n' "$*"; }
bad() { printf 'FAIL  %s\n' "$*"; FAIL=1; }
section() { printf '\n== %s\n' "$*"; }

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

remote() {
  if [[ "$LAB_PLATFORM" == "vcd" ]]; then
    SSHPASS="$LAB_SSH_PASS" sshpass -e ssh -n -p "$LAB_DVM_PORT" -o StrictHostKeyChecking=no \
      -o ConnectTimeout=10 "$LAB_USER@$LAB_DVM_HOST" "$@"
  else
    SSHPASS="$LAB_SSH_PASS" sshpass -e ssh -n -o StrictHostKeyChecking=no -o ConnectTimeout=10 \
      "$LAB_USER@$LAB_MASTER" "$@"
  fi
}
k() {
  if [[ "$LAB_PLATFORM" == "vcd" ]]; then
    # The vCD DVM carries kubectl and ~/.kube/config.
    remote "kubectl $* 2>/dev/null"
  else
    remote "printf '%s\n' '$LAB_SSH_PASS' | sudo -S env KUBECONFIG=/etc/kubernetes/admin.conf kubectl $* 2>/dev/null"
  fi
}
jget() { # jget <file> <python expression over `x`
  python3 -c "import json,sys;x=json.load(open('$1'));print($2)"
}

echo "lab verification for $VERSION on $LAB_POOL ($LAB_PLATFORM)"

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
if grep -q "osUserUid" "$TMP/crd-prof.yaml" 2>/dev/null; then
  for field in osUserUid osUserGid osUserGecos; do
    grep -q "$field" "$TMP/crd-prof.yaml" && ok "profile CRD has $field" || bad "profile CRD lacks $field"
  done
else
  bad "profile CRD is missing or older than 1.4.8"
fi
grep -q coresPerSocket "$TMP/crd-pool.yaml" && ok "pool CRD has coresPerSocket" || bad "pool CRD lacks coresPerSocket"

section "pool"
k get k8sworkerpool "$LAB_POOL" -n "$LAB_POOL_NS" -o json > "$TMP/pool.json"
DRIFT=$(jget "$TMP/pool.json" 'next((c["status"] for c in x["status"]["conditions"] if c["type"]=="ProfileDrift"), "absent")')
READY=$(jget "$TMP/pool.json" 'next((c["status"] for c in x["status"]["conditions"] if c["type"]=="Ready"), "")')
if [[ "$DRIFT" == "absent" ]]; then
  ok "no profileRef on this installation (inline bootstrap)"
else
  [[ "$DRIFT" == "False" ]] && ok "ProfileDrift=False" || bad "ProfileDrift=$DRIFT"
fi
[[ "$READY" == "True" ]] && ok "Ready=True" || bad "Ready=$READY"

if [[ "$LAB_PLATFORM" == "vsphere" ]]; then
  CORES_SPEC=$(jget "$TMP/pool.json" 'x["spec"]["flavor"].get("coresPerSocket",0)')
  PROFILE_REF=$(jget "$TMP/pool.json" 'x["spec"].get("profileRef","")')
  [[ -n "$PROFILE_REF" ]] && ok "pool references profile $PROFILE_REF" || bad "pool has no profileRef"
  [[ "$CORES_SPEC" -gt 0 ]] && ok "pool flavor.coresPerSocket=$CORES_SPEC" || bad "pool flavor.coresPerSocket is 0"

  section "profile"
  k get k8sworkerprofile "$PROFILE_REF" -o json > "$TMP/profile.json"
  UID_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUserUid",0)')
  GID_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUserGid",0)')
  GECOS_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUserGecos","")')
  USER_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUser","")')
else
  VCD_PROFILE_REF=$(jget "$TMP/pool.json" 'x["spec"].get("profileRef","")')
  if [[ -n "$VCD_PROFILE_REF" ]]; then
    section "profile"
    k get k8sworkerprofile "$VCD_PROFILE_REF" -o json > "$TMP/profile.json"
    UID_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUserUid",0)')
    GID_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUserGid",0)')
    GECOS_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUserGecos","")')
    USER_SPEC=$(jget "$TMP/profile.json" 'x["spec"].get("osUser","")')
    ok "pool references profile $VCD_PROFILE_REF"
  else
    section "inline bootstrap account"
    UID_SPEC=$(jget "$TMP/pool.json" 'x["spec"]["bootstrap"].get("osUserUid",0)')
    GID_SPEC=$(jget "$TMP/pool.json" 'x["spec"]["bootstrap"].get("osUserGid",0)')
    GECOS_SPEC=$(jget "$TMP/pool.json" 'x["spec"]["bootstrap"].get("osUserGecos","")')
    USER_SPEC=$(jget "$TMP/pool.json" 'x["spec"]["bootstrap"].get("osUser","")')
  fi
fi
[[ "$UID_SPEC" -gt 0 && "$GID_SPEC" -gt 0 && -n "$GECOS_SPEC" ]] \
  && ok "account: $USER_SPEC uid=$UID_SPEC gid=$GID_SPEC gecos=$GECOS_SPEC" \
  || bad "account is incomplete: uid=$UID_SPEC gid=$GID_SPEC gecos=$GECOS_SPEC"

section "workers: account and shape"
python3 -c "import json;x=json.load(open('$TMP/pool.json'));[print(n['name'], n.get('ip','')) for n in x['status']['nodes']]" > "$TMP/workers.txt"
while read -r name ip; do
  [[ -n "${ip:-}" ]] || { bad "$name has no IP"; continue; }
  if [[ "$LAB_PLATFORM" == "vcd" ]]; then
    line=$(remote "sshpass -p '$LAB_SSH_PASS' ssh -n -o StrictHostKeyChecking=no -o ConnectTimeout=10 $LAB_USER@$ip 'getent passwd $USER_SPEC'" 2>/dev/null)
    local_check=$(remote "sshpass -p '$LAB_SSH_PASS' ssh -n -o StrictHostKeyChecking=no -o ConnectTimeout=10 $LAB_USER@$ip 'getent passwd local'" 2>/dev/null)
  else
    line=$(SSHPASS="$LAB_SSH_PASS" sshpass -e ssh -n -o StrictHostKeyChecking=no -o ConnectTimeout=10 "$LAB_USER@$ip" "getent passwd $USER_SPEC" 2>/dev/null)
    local_check=$(SSHPASS="$LAB_SSH_PASS" sshpass -e ssh -n -o StrictHostKeyChecking=no -o ConnectTimeout=10 "$LAB_USER@$ip" "getent passwd local" 2>/dev/null)
  fi
  got=$(printf '%s' "$line" | awk -F: '{print $3":"$4":"$5}')
  want="$UID_SPEC:$GID_SPEC:$GECOS_SPEC"
  [[ "$got" == "$want" ]] && ok "$name account $got" || bad "$name account '$got', want '$want'"
  [[ -z "$local_check" ]] && ok "$name has no local account" || bad "$name still has the local account"
  if [[ "$LAB_PLATFORM" == "vsphere" && -n "${GOVC_URL:-}" ]]; then
    shape=$(govc object.collect -s "$LAB_VM_BASE/$name" config.hardware.numCPU config.hardware.numCoresPerSocket 2>/dev/null)
    cpus=$(printf '%s' "$shape" | sed -n '1p')
    cores=$(printf '%s' "$shape" | sed -n '2p')
    [[ "${cores:-0}" == "$CORES_SPEC" ]] && ok "$name VM $cpus vCPU / $cores cores-per-socket" || bad "$name VM cores-per-socket=${cores:-0}, want $CORES_SPEC"
  fi
done < "$TMP/workers.txt"

if [[ "$LAB_PLATFORM" == "vsphere" ]]; then
  # kubelet starts every node with --cloud-provider=external, so each one carries
  # node.cloudprovider.kubernetes.io/uninitialized:NoSchedule until the vSphere
  # cloud-controller-manager initialises it. This lab's CPI cannot do that (its
  # account may not sweep the datacenter) and re-adds the taint every ~5 s, so
  # the lab procedure parks it (hack/lab-park-cpi.sh) and strips the taint once.
  # A parked CPI is therefore the expected state; a taint is the failure.
  section "cloud provider (CPI)"
  python3 - "$TMP/nodes.json" > "$TMP/cpi.txt" <<'CPIEOF'
import json,sys
d=json.load(open(sys.argv[1]))
bad=[]
for n in d["items"]:
    for t in n["spec"].get("taints") or []:
        if t["key"].startswith("node.cloudprovider.kubernetes.io/"):
            bad.append(f'{n["metadata"]["name"]}:{t["key"]}:{t["effect"]}')
print("\n".join(bad))
CPIEOF
  # python prints "" (a bare newline) when there is nothing to report: test the
  # content, not the file size, or every healthy run fails this check.
  if [[ -n "$(tr -d '\n' < "$TMP/cpi.txt")" ]]; then
    bad "cloud-provider taint still present on $(grep -c . "$TMP/cpi.txt") node(s): $(tr '\n' ' ' < "$TMP/cpi.txt")"
  else
    ok "no node.cloudprovider.kubernetes.io taint on any node"
  fi
  k -n kube-system get pods -o wide > "$TMP/pods.txt"
  CCM=$(grep -cE "cloud-controller-manager.*Running" "$TMP/pods.txt" || true)
  if [[ "${CCM:-0}" -gt 0 ]]; then
    ok "cloud-controller-manager running ($CCM pod(s))"
  else
    DS=$(k -n kube-system get ds vsphere-cloud-controller-manager -o name 2>/dev/null | grep -c daemonset || true)
    if [[ "${DS:-0}" -eq 0 ]]; then
      ok "CPI parked for the lab (DaemonSet absent), taint cleared outside it"
    else
      RDY=$(k -n kube-system get ds vsphere-cloud-controller-manager -o jsonpath='{.status.numberReady}' 2>/dev/null | tr -d '\r')
      [[ "${RDY:-1}" == "0" ]] && ok "CPI parked for the lab (DaemonSet scaled to 0), taint cleared outside it"         || bad "cloud-controller-manager not running and not parked (ready=${RDY:-?})"
    fi
  fi
fi

section "management page"
if [[ "$LAB_PLATFORM" == "vcd" ]]; then
  NODE_IP=$(jget "$TMP/nodes.json" 'next(a["address"] for n in x["items"] for a in n["status"]["addresses"] if a["type"]=="InternalIP")')
  CODE=$(remote "curl -s -o /dev/null -m 8 -w '%{http_code}' http://$NODE_IP:$UI_NODE_PORT/nodescale-ui/login" 2>/dev/null)
  [[ "$CODE" == "200" ]] && ok "UI http://$NODE_IP:$UI_NODE_PORT/nodescale-ui/login (200)" || bad "UI returns $CODE"
else
  CODE=$(curl -s -o /dev/null -w '%{http_code}' "$UI_URL")
  [[ "$CODE" == "200" ]] && ok "UI $UI_URL (200)" || bad "UI $UI_URL returns $CODE"
fi

echo
if [[ "$FAIL" == "0" ]]; then
  echo "LAB VERIFY: PASS ($VERSION)"
else
  echo "LAB VERIFY: FAIL ($VERSION)"
fi
exit "$FAIL"

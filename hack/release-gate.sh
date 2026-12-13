#!/usr/bin/env bash
# release-gate.sh — prove that the code, the chart, the published artifacts and
# every consumer pin describe one and the same release. Run before publishing
# and before deploying; a FAIL means stop.
#
# Usage: hack/release-gate.sh [version]
#   version defaults to TAG in the Makefile.
#   HARBOR=required (default) also proves the image and the chart are published
#   to Harbor; HARBOR=optional skips those three checks with SKIP lines, for the
#   networks where sregistry.mts.ru does not resolve. The lab consumes gh-pages
#   and Docker Hub, so the release is still one artifact either way.
# Environment (defaults are this workstation's layout):
#   WORK, TF_VSPHERE, ANSIBLE, VCD_MODULE, VCD_ANSIBLE, LAB_DIR, VCD_TFVARS
# The Docker CLI and Helm OCI auth must already be logged in for the registry
# checks; the script never prints credentials.
set -u

ROOT=$(cd "$(dirname "$0")/.." && pwd)
VERSION=${1:-$(sed -n 's/^TAG ?= //p' "$ROOT/Makefile")}
WORK=${WORK:-$HOME/Documents}
TF_VSPHERE=${TF_VSPHERE:-$WORK/PROJECTS/terraform-projects/k8s-priv-bootstrap-tf-vsphere}
ANSIBLE=${ANSIBLE:-$WORK/PROJECTS/ansible-projects/k8s-priv-bootstrap-ansible}
VCD_MODULE=${VCD_MODULE:-$WORK/PROJECTS/terraform-projects/tf-vcloud/tf-vcloud-k8s-module}
VCD_ANSIBLE=${VCD_ANSIBLE:-$WORK/PROJECTS/terraform-projects/tf-vcloud/k8s-kubeadm-r2}
LAB_DIR=${LAB_DIR:-$WORK/WORK_2026/tf_k8s_vsphere_r8_test}
VCD_TFVARS=${VCD_TFVARS:-$WORK/PROJECTS/terraform-projects/tf-vcloud/tf-vcloud-test-dev_2026/terraform.tfvars}
VCD_LAB_DIR=${VCD_LAB_DIR:-$(dirname "$VCD_TFVARS")}
HARBOR_MODE=${HARBOR:-required}
VSPHERE_MODE=${VSPHERE:-required}
HARBOR=sregistry.mts.ru/k8s-nodescale/vcd-k8s-node-controller
HARBOR_CHART=oci://sregistry.mts.ru/k8s-nodescale
DOCKER=docker.io/werton13/vcd-k8s-node-controller
PAGES=https://k8s-nodescale.github.io/vcd-k8s-node-controller

FAIL=0
ok()  { printf 'OK    %s\n' "$*"; }
bad() { printf 'FAIL  %s\n' "$*"; FAIL=1; }
skip() { printf 'SKIP  %s\n' "$*"; }
section() { printf '\n== %s\n' "$*"; }

eq() { # eq <label> <expected> <actual>
  if [[ "$2" == "$3" ]]; then ok "$1 = $3"; else bad "$1: expected '$2', got '$3'"; fi
}

echo "release gate for $VERSION"

section "versions"
eq "Makefile TAG" "$VERSION" "$(sed -n 's/^TAG ?= //p' "$ROOT/Makefile")"
eq "Chart version" "$VERSION" "$(sed -n 's/^version: //p' "$ROOT/charts/vcd-nodescale/Chart.yaml")"
eq "Chart appVersion" "$VERSION" "$(sed -n 's/^appVersion: "\(.*\)"/\1/p' "$ROOT/charts/vcd-nodescale/Chart.yaml")"
eq "ansible chart_version" "$VERSION" "$(sed -n 's/^node_controller_chart_version: "\(.*\)"/\1/p' "$ANSIBLE/roles/k8s_addons_node_controller/defaults/main.yml")"
eq "ansible image_tag" "$VERSION" "$(sed -n 's/^node_controller_image_tag: "\(.*\)"/\1/p' "$ANSIBLE/roles/k8s_addons_node_controller/defaults/main.yml")"
if [[ "$VSPHERE_MODE" == "optional" ]]; then
  skip "vSphere module pins (VSPHERE=optional)"
else
  eq "vSphere module pins (2)" "2" "$(grep -c "optional(string, \"$VERSION\")" "$TF_VSPHERE/variables.tf")"
fi
eq "vCD module pins (2)" "2" "$(grep -c "optional(string, \"$VERSION\")" "$VCD_MODULE/variables.tf")"
eq "vCD role chart_version" "$VERSION" "$(sed -n 's/^node_controller_chart_version: "\(.*\)"/\1/p' "$VCD_ANSIBLE/roles/k8s_addons_node_controller/defaults/main.yml")"
eq "vCD role image_tag" "$VERSION" "$(sed -n 's/^node_controller_image_tag: "\(.*\)"/\1/p' "$VCD_ANSIBLE/roles/k8s_addons_node_controller/defaults/main.yml")"
if [[ "$VSPHERE_MODE" == "optional" ]]; then
  skip "vSphere lab tfvars pins (VSPHERE=optional)"
else
  eq "lab tfvars chart_version" "$VERSION" "$(sed -n 's/^[[:space:]]*chart_version[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$LAB_DIR/nscl_dev.tfvars")"
  eq "lab tfvars image_tag" "$VERSION" "$(sed -n 's/^[[:space:]]*image_tag[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$LAB_DIR/nscl_dev.tfvars")"
fi
eq "vCD tfvars chart_version" "$VERSION" "$(sed -n 's/^[[:space:]]*chart_version[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$VCD_TFVARS")"
eq "vCD tfvars image_tag" "$VERSION" "$(sed -n 's/^[[:space:]]*image_tag[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$VCD_TFVARS")"

section "repositories clean and pushed"
for repo in "$ROOT" "$ANSIBLE" "$TF_VSPHERE" "$VCD_MODULE" "$VCD_ANSIBLE"; do
  name=$(basename "$repo")
  if [[ "$VSPHERE_MODE" == "optional" && ( "$repo" == "$ANSIBLE" || "$repo" == "$TF_VSPHERE" ) ]]; then
    skip "$name (VSPHERE=optional)"
    continue
  fi
  dirty=$(git -C "$repo" status --porcelain | wc -l)
  branch=$(git -C "$repo" rev-parse --abbrev-ref HEAD)
  if git -C "$repo" rev-parse "origin/$branch" >/dev/null 2>&1; then
    ahead=$(git -C "$repo" rev-list --count "origin/$branch..HEAD")
  else
    ahead="no-upstream"
  fi
  if [[ "$dirty" == "0" && "$ahead" == "0" ]]; then
    ok "$name [$branch] $(git -C "$repo" rev-parse --short HEAD) clean, pushed"
  else
    bad "$name [$branch] dirty=$dirty ahead=$ahead"
  fi
done

section "CRDs byte-identical between config and chart"
shopt -s nullglob
for base in "$ROOT"/config/crd/bases/*.yaml; do
  n=$(basename "$base")
  if [[ -f "$ROOT/charts/vcd-nodescale/crds/$n" ]] && cmp -s "$base" "$ROOT/charts/vcd-nodescale/crds/$n"; then
    ok "chart/crds/$n matches config"
  else
    bad "chart/crds/$n differs from config (or is missing)"
  fi
done
for extra in "$ROOT"/charts/vcd-nodescale/crds/*.yaml; do
  n=$(basename "$extra")
  [[ -f "$ROOT/config/crd/bases/$n" ]] || bad "chart/crds/$n has no config counterpart"
done

section "CRD carries every field of this release"
for f in osUserUid osUserGid osUserGecos; do
  if grep -q "$f" "$ROOT/config/crd/bases/k8s-nodescale.github.io_k8sworkerprofiles.yaml" &&
     grep -q "$f" "$ROOT/config/crd/bases/k8s-nodescale.github.io_k8sworkerpools.yaml"; then
    ok "$f in both pool and profile CRDs"
  else
    bad "$f missing from a CRD"
  fi
done
if grep -q coresPerSocket "$ROOT/config/crd/bases/k8s-nodescale.github.io_k8sworkerpools.yaml"; then
  ok "coresPerSocket in the pool CRD"
else
  bad "coresPerSocket missing from the pool CRD"
fi

section "packaged chart equals the tree"
TMP=$(mktemp -d)
TGZ=
trap 'rm -rf "$TMP"' EXIT
if helm package "$ROOT/charts/vcd-nodescale" -d "$TMP" >/dev/null; then
  TGZ="$TMP/vcd-nodescale-$VERSION.tgz"
  if [[ -f "$TGZ" ]]; then
    ok "helm package produced vcd-nodescale-$VERSION.tgz"
    for base in "$ROOT"/config/crd/bases/*.yaml; do
      n=$(basename "$base")
      if tar -xOf "$TGZ" "vcd-nodescale/crds/$n" 2>/dev/null | cmp -s - "$base"; then
        ok "tgz crds/$n matches config"
      else
        bad "tgz crds/$n differs from config"
      fi
    done
  else
    bad "helm package did not produce $VERSION"
  fi
else
  bad "helm package failed"
fi
if helm template gate "$ROOT/charts/vcd-nodescale" --set platform=vsphere --kube-version 1.28.0 >/dev/null 2>&1; then
  ok "helm template renders (vsphere)"
else
  bad "helm template fails (vsphere)"
fi

section "deploy inputs produce every variable the roles read"
M="$TF_VSPHERE/data.tf"; T="$TF_VSPHERE/templates/userdata_dvm_priv.yaml"
for k in vm_user_uid vm_user_gid vm_user_displayname; do
  grep -q "$k" "$M" && ok "module data.tf has $k" || bad "module data.tf lacks $k"
  grep -q "\${$k}" "$T" && ok "DVM extra_vars has $k" || bad "DVM extra_vars lacks $k"
done
grep -q node_controller_pool_cores_per_socket "$M" && ok "module data.tf has node_controller_pool_cores_per_socket" || bad "module data.tf lacks node_controller_pool_cores_per_socket"
grep -q '\${node_controller_pool_cores_per_socket}' "$T" && ok "DVM extra_vars has node_controller_pool_cores_per_socket" || bad "DVM extra_vars lacks node_controller_pool_cores_per_socket"
grep -q 'vm_user_uid' "$ANSIBLE/roles/k8s_addons_node_controller_pool/defaults/main.yml" && ok "pool role consumes vm_user_uid" || bad "pool role does not consume vm_user_uid"
grep -q osUserUid "$ANSIBLE/roles/k8s_addons_node_controller_pool/templates/profile-spec.yaml.j2" && ok "pool role profile carries osUserUid" || bad "pool role profile lacks osUserUid"
grep -q coresPerSocket "$ANSIBLE/roles/k8s_addons_node_controller_pool/templates/pool.yaml.j2" && ok "pool role flavor carries coresPerSocket" || bad "pool role flavor lacks coresPerSocket"
grep -q profileRef "$VCD_ANSIBLE/roles/k8s_addons_node_controller_pool/templates/pool.yaml.j2" && ok "vCD pool references an OS profile" || bad "vCD pool still uses an inline bootstrap"
grep -q os_user_uid "$VCD_ANSIBLE/roles/k8s_addons_node_controller_pool/defaults/main.yml" && ok "vCD pool defines the account defaults" || bad "vCD pool lacks the account defaults the profile reads"
grep -q osUserUid "$VCD_ANSIBLE/roles/k8s_addons_node_controller_pool/templates/profile-spec.yaml.j2" && ok "vCD profile carries osUserUid" || bad "vCD profile lacks osUserUid"
grep -q sandboxImage "$VCD_ANSIBLE/roles/k8s_addons_node_controller_pool/templates/profile-spec.yaml.j2" && ok "vCD profile carries the containerd sandbox" || bad "vCD profile lacks the containerd sandbox"
grep -q apt_mirror "$VCD_ANSIBLE/roles/k8s_addons_node_controller_pool/templates/profile-spec.yaml.j2" && ok "vCD profile carries the apt mirror" || bad "vCD profile lacks the apt mirror"
test -f "$VCD_ANSIBLE/roles/k8s_addons_node_controller_pool/templates/profile-spec.yaml.j2" && ok "vCD profile template exists" || bad "vCD profile template missing"
grep -q "Wait until the ingress-nginx" "$VCD_ANSIBLE/roles/k8s_addons_node_controller/tasks/main.yml" && ok "vCD chart install waits for ingress-nginx" || bad "vCD chart install does not wait for ingress-nginx"

section "the vCD release matrix owns the guest defaults"
has() { # has <file> <pattern> <label>
  grep -q -- "$2" "$1" && ok "$3" || bad "$3"
}
hasnt() { # hasnt <file> <pattern> <label>
  grep -q -- "$2" "$1" && bad "$3" || ok "$3"
}
has "$VCD_MODULE/variables.tf" 'sandbox_image = string' "module: versions declares sandbox_image"
has "$VCD_MODULE/variables.tf" 'type = map(object({' "module: versions has a real type"
hasnt "$VCD_MODULE/variables.tf" 'containerd_sandbox_image' "module: node_controller.bootstrap no longer carries the sandbox"
has "$VCD_MODULE/locals.tf" 'local.target_version.sandbox_image' "module: sandbox comes from the matrix (profile value)"
has "$VCD_MODULE/locals.tf" 'k8s_containerd_sandbox_image: "${local.target_version.sandbox_image}"' "module: sandbox comes from the matrix (cluster vars)"
has "$VCD_MODULE/locals.tf" 'var.node_controller.bootstrap.apt_mirror != ""' "module: pool apt mirror falls back to os_config.apt_mirror"
has "$VCD_MODULE/locals.tf" 'worker_hosts_content' "module: workers get their own /etc/hosts set"
has "$VCD_MODULE/locals.tf" 'lower(node.name)' "module: worker hosts names are lower case"
has "$VCD_MODULE/example.tfvars" 'sandbox_image = "registry.k8s.io/pause' "example.tfvars shows the sandbox in the matrix"
hasnt "$VCD_MODULE/example.tfvars" 'cri-tools  =' "example.tfvars uses cri_tools"
for t in containerd_config_common_v2.toml.j2 containerd_config_private.toml.j2 containerd_config_public.toml; do
  has "$VCD_ANSIBLE/roles/prepare_k8s_nodes/templates/$t" '{{ k8s_containerd_sandbox_image }}' "ansible: $t renders the matrix sandbox"
  hasnt "$VCD_ANSIBLE/roles/prepare_k8s_nodes/templates/$t" 'pause:' "ansible: $t has no literal pause image"
done
has "$VCD_ANSIBLE/roles/k8s_addons_node_controller_pool/templates/profile-spec.yaml.j2" 'sandboxImage: {{ k8s_containerd_sandbox_image' "ansible: profile renders the matrix sandbox"
for t in userdata_w.yaml userdata_m.yaml userdata_dvm.yaml; do
  has "$VCD_MODULE/templates/$t" 'nodescale.sources' "module: $t writes the mirror as the only apt source"
  has "$VCD_MODULE/templates/$t" "if grep -q '^AllowUsers'" "module: $t appends AllowUsers when the image has no line"
done
if grep -A12 'templates/userdata_w.yaml' "$VCD_MODULE/locals.tf" | grep -q 'worker_hosts_content'; then
  ok "module: the worker template renders the worker hosts set"
else
  bad "module: the worker template does not render worker_hosts_content"
fi

if [[ "$VSPHERE_MODE" == "optional" ]]; then
  section "vSphere lab module (skipped)"
  skip "vSphere lab module ref and cache (VSPHERE=optional)"
else
section "lab consumes the pushed module and a matching cache"
REF=$(grep -o 'ref=[0-9a-f]\{7,\}' "$LAB_DIR/main.tf" | head -1 | cut -d= -f2)
HEAD=$(git -C "$TF_VSPHERE" rev-parse HEAD)
if [[ -n "$REF" && ( "$HEAD" == "$REF" || "$HEAD" == "$REF"* ) ]]; then
  ok "lab main.tf ref=$REF is the module HEAD"
else
  bad "lab main.tf ref=$REF is not the module HEAD $HEAD"
fi
MOD="$LAB_DIR/.terraform/modules/vsphere-k8s-cluster"
if [[ -d "$MOD" ]]; then
  ARCH="$TMP/module"; mkdir -p "$ARCH"
  if git -C "$TF_VSPHERE" archive "$REF" | tar -x -C "$ARCH" 2>/dev/null; then
    if diff -r --exclude=.git "$ARCH" "$MOD" >/dev/null 2>&1; then
      ok "module cache matches ref $REF"
    else
      bad "module cache differs from ref $REF (run terraform init -upgrade)"
    fi
  else
    bad "cannot archive ref $REF"
  fi
else
  bad "no module cache at $MOD"
fi

fi

chart_content() { # <tgz> <label>: compare what a published chart contains to the tree
  local tgz=$1 label=$2 d
  d=$(mktemp -d "$TMP/chart.XXXXXX")
  if ! tar -xzf "$tgz" -C "$d" 2>/dev/null || [[ ! -d "$d/vcd-nodescale" ]]; then
    bad "$label cannot be unpacked"; return
  fi
  grep -q "^version: $VERSION$" "$d/vcd-nodescale/Chart.yaml" && ok "$label Chart.yaml version $VERSION" || bad "$label Chart.yaml version differs"
  local allok=1
  for base in "$ROOT"/config/crd/bases/*.yaml; do
    n=$(basename "$base")
    cmp -s "$d/vcd-nodescale/crds/$n" "$base" || { bad "$label crds/$n differs from the tree"; allok=0; }
  done
  [[ "$allok" == "1" ]] && ok "$label CRDs match the tree"
}

section "deploy wiring: playbooks include the roles the deploy needs"
VSPHERE_ANS_BRANCH=$(sed -n 's/.*repo_branch *= *"\(.*\)".*/\1/p' "$LAB_DIR/nscl_dev.tfvars" | head -1)
VCD_ANS_BRANCH=$(sed -n 's/.*repo_branch *= *"\(.*\)".*/\1/p' "$VCD_TFVARS" | head -1)
check_ansible() { # <label> <repo> <branch>
  local label=$1 repo=$2 branch=$3 head rem
  head=$(git -C "$repo" rev-parse HEAD)
  rem=$(git -C "$repo" rev-parse "origin/$branch" 2>/dev/null || true)
  if [[ "$label" == vSphere && "$VSPHERE_MODE" == "optional" ]]; then
    skip "$label ansible $branch is HEAD (VSPHERE=optional)"
    local rem_ok=1
  elif [[ -n "$rem" && "$head" == "$rem" ]]; then
    ok "$label ansible $branch is HEAD"
  else
    bad "$label ansible $branch ($rem) is not HEAD ($head)"
  fi
  for role in k8s_addons_node_controller k8s_addons_node_controller_pool wait_nodes; do
    git -C "$repo" cat-file -e "origin/$branch:roles/$role/tasks/main.yml" 2>/dev/null       && ok "$label $branch has role $role" || bad "$label $branch lacks role $role"
  done
  git -C "$repo" show "origin/$branch:stage_plays/07_create_k8s_cluster.yaml" 2>/dev/null | grep -q k8s_addons_node_controller_pool     && ok "$label playbook includes the pool role" || bad "$label playbook does NOT include the pool role"
  git -C "$repo" show "origin/$branch:roles/wait_nodes/tasks/main.yml" 2>/dev/null | grep -q wait_for_connection     && ok "$label wait_nodes waits for a real login" || bad "$label wait_nodes still waits for a port"
}
check_ansible vSphere "$ANSIBLE" "$VSPHERE_ANS_BRANCH"
check_ansible vCD "$VCD_ANSIBLE" "$VCD_ANS_BRANCH"
git -C "$VCD_ANSIBLE" show "origin/$VCD_ANS_BRANCH:roles/k8s_addons_node_controller/tasks/main.yml" 2>/dev/null | grep -q "Wait until the ingress-nginx"   && ok "vCD chart install waits for ingress-nginx" || bad "vCD chart install does not wait for ingress-nginx"
git -C "$VCD_ANSIBLE" show "origin/$VCD_ANS_BRANCH:roles/k8s_addons_node_controller_pool/templates/pool.yaml.j2" 2>/dev/null | grep -q profileRef   && ok "vCD pool references a profile (branch)" || bad "vCD pool has no profileRef (branch)"
git -C "$VCD_ANSIBLE" show "origin/$VCD_ANS_BRANCH:roles/k8s_addons_node_controller_pool/templates/profile-spec.yaml.j2" 2>/dev/null | grep -q sandboxImage   && ok "vCD profile carries the OS baseline (branch)" || bad "vCD profile lacks the OS baseline (branch)"
git -C "$ANSIBLE" show "origin/$VSPHERE_ANS_BRANCH:roles/k8s_addons_node_controller/tasks/main.yml" 2>/dev/null | grep -q "Wait until the ingress-nginx"   && ok "vSphere chart install waits for ingress-nginx" || bad "vSphere chart install does not wait for ingress-nginx"

VCD_REF=$(grep -o 'ref=[A-Za-z0-9._-]*' "$VCD_LAB_DIR/main.tf" | head -1 | cut -d= -f2)
VCD_HEAD=$(git -C "$VCD_MODULE" rev-parse HEAD)
if [[ "$VCD_REF" =~ ^[0-9a-f]{7,40}$ ]]; then
  [[ "$VCD_HEAD" == "$VCD_REF"* ]] && ok "vCD lab module ref=$VCD_REF is the module HEAD" || bad "vCD lab module ref=$VCD_REF is not the module HEAD ${VCD_HEAD:0:7}"
else
  branch_head=$(git -C "$VCD_MODULE" rev-parse "origin/$VCD_REF" 2>/dev/null || true)
  if [[ -n "$branch_head" && "$branch_head" == "$VCD_HEAD" ]]; then
    ok "vCD lab module ref=$VCD_REF follows a pushed branch (== HEAD)"
  else
    bad "vCD lab module ref=$VCD_REF does not resolve to the pushed module HEAD"
  fi
fi
VCD_MOD="$VCD_LAB_DIR/.terraform/modules/vcloud-k8s-cluster"
if [[ -d "$VCD_MOD" ]]; then
  VARCH="$TMP/vcd-module"; mkdir -p "$VARCH"
  if git -C "$VCD_MODULE" archive "$VCD_REF" | tar -x -C "$VARCH" 2>/dev/null; then
    if diff -r --exclude=.git "$VARCH" "$VCD_MOD" >/dev/null 2>&1; then
      ok "vCD module cache matches $VCD_REF"
    else
      bad "vCD module cache differs from $VCD_REF (run terraform init -upgrade)"
    fi
  else
    bad "cannot archive $VCD_REF of the vCD module"
  fi
else
  bad "no vCD module cache at $VCD_MOD"
fi

section "published artifacts"
if [[ "$HARBOR_MODE" == "optional" ]]; then
  skip "Harbor image $VERSION (HARBOR=optional)"
else
  docker manifest inspect "$HARBOR:$VERSION" >/dev/null 2>&1 && ok "Harbor image $VERSION exists" || bad "Harbor image $VERSION missing"
fi
docker manifest inspect "$DOCKER:$VERSION" >/dev/null 2>&1 && ok "Docker Hub image $VERSION exists" || bad "Docker Hub image $VERSION missing"
CODE=$(curl -s -o /dev/null -w '%{http_code}' "$PAGES/vcd-nodescale-$VERSION.tgz")
[[ "$CODE" == "200" ]] && ok "gh-pages chart $VERSION resolves (200)" || bad "gh-pages chart $VERSION returns $CODE"

if [[ "$HARBOR_MODE" == "optional" ]]; then
  LOCAL_ID=$(docker image inspect -f '{{.Id}}' "$DOCKER:$VERSION" 2>/dev/null || true)
  skip "Harbor image digest (HARBOR=optional)"
else
  LOCAL_ID=$(docker image inspect -f '{{.Id}}' "$HARBOR:$VERSION" 2>/dev/null || true)
fi
if [[ -z "$LOCAL_ID" ]]; then
  bad "no local image $HARBOR:$VERSION to compare"
else
  for img in $( [[ "$HARBOR_MODE" == "optional" ]] && echo "$DOCKER:$VERSION" || echo "$HARBOR:$VERSION $DOCKER:$VERSION" ); do
    docker pull -q "$img" >/dev/null 2>&1
    id=$(docker image inspect -f '{{.Id}}' "$img" 2>/dev/null || true)
    [[ "$id" == "$LOCAL_ID" ]] && ok "published $(basename "$img") digest matches the built image" || bad "published $img differs from the built image"
  done
fi
if [[ -n "$TGZ" ]]; then
CHART_PULL="$TMP/pulled"; mkdir -p "$CHART_PULL"
if [[ "$HARBOR_MODE" == "optional" ]]; then
  skip "Harbor chart $VERSION (HARBOR=optional)"
elif helm pull "$HARBOR_CHART/vcd-nodescale" --version "$VERSION" -d "$CHART_PULL" >/dev/null 2>&1; then
  chart_content "$CHART_PULL/vcd-nodescale-$VERSION.tgz" "Harbor chart"
else
  bad "cannot pull the chart from Harbor"
fi
if curl -fsS -o "$TMP/pages.tgz" "$PAGES/vcd-nodescale-$VERSION.tgz" 2>/dev/null; then
  chart_content "$TMP/pages.tgz" "gh-pages chart"
else
  bad "cannot download the gh-pages chart"
fi
fi

echo
if [[ "$FAIL" == "0" ]]; then
  echo "RELEASE GATE: PASS ($VERSION)"
else
  echo "RELEASE GATE: FAIL ($VERSION)"
fi
exit "$FAIL"

#!/usr/bin/env bash
# vCD guest-customization initscript: staged dispatcher.
# render=0.7.1 hash=e5a24d6a5353
#
# vCD runs this twice with the phase in $1: preCustomization (before vCD sets
# hostname/network/credentials) and postCustomization (just before vCD's
# reboot). Contract, see customization-phases.md R1-R4: never reboot, never
# exit non-zero (a failing phase is terminal for the VM: "Customization.pm
# line 637" / GC_FAILED), every stage idempotent and recorded in
# /etc/vcd-stage/state, and only work that makes the next boot possible.
set -uo pipefail   # deliberately no -e: a failing stage must not abort the phase

PHASE="${1:-postCustomization}"
LOG=/var/log/vcd-cloudinit.log
# On the root filesystem, not /var/lib: the disk stage moves /var between the
# pre and post phases, and state kept there would be copied away mid-run.
STAGE_DIR=/etc/vcd-stage
mkdir -p "$STAGE_DIR"
exec >>"$LOG" 2>&1

log() { echo "[$(date -Is)] $*"; }
log "initscript phase=$PHASE render=0.7.1 hash=e5a24d6a5353"

NIC="ens192"
NODE_NAME="pool-wrk-01"
NODE_IP="192.0.2.10"
CIDR_PREFIX="24"
GATEWAY="192.0.2.1"
DNS_JSON='["192.0.2.53"]'
SPEC_HASH="f8043f03"

record() { # stage rc
  printf '%s stage=%s rc=%s phase=%s %s\n' \
    "$(date -Is)" "$1" "$2" "$PHASE" "render=0.7.1 hash=e5a24d6a5353" >>"$STAGE_DIR/state"
}

# run_stage NAME FUNCTION
# Skips a stage whose marker exists, runs it otherwise, records the result and
# always returns 0 so the phase keeps going (R2).
run_stage() {
  local name="$1" fn="$2" rc=0
  if [[ -f "$STAGE_DIR/$name.done" ]]; then
    log "stage $name: already done"
    record "$name" skipped
    return 0
  fi
  log "stage $name: start"
  "$fn" || rc=$?
  if [[ "$rc" -eq 0 ]]; then
    touch "$STAGE_DIR/$name.done"
    log "stage $name: ok"
  else
    log "stage $name: FAILED rc=$rc; the phase continues, the next boot retries"
  fi
  record "$name" "$rc"
  return 0
}

stage_net() {
  cat > /etc/netplan/01-netplan.yaml <<EOF
network:
  version: 2
  renderer: networkd
  ethernets:
    $NIC:
      dhcp4: false
      dhcp6: false
      addresses:
        - $NODE_IP/$CIDR_PREFIX
      routes:
        - to: default
          via: $GATEWAY
      nameservers:
        addresses: $DNS_JSON
EOF
  chmod 0600 /etc/netplan/01-netplan.yaml
  rm -f /etc/netplan/50-cloud-init.yaml || true
  netplan apply || log "netplan apply returned non-zero"

  # vCD applies its own network settings right after this phase and stalls when
  # the guest has no working network (observed: GC_PENDING for 20+ minutes).
  # Wait for the address and the default route, but never reboot here: a reboot
  # in this phase is what produced "Customization.pm line 637".
  local i
  for i in $(seq 1 20); do
    if ip -4 addr show dev "$NIC" 2>/dev/null | grep -q "inet $NODE_IP/" \
       && ip route 2>/dev/null | grep -q '^default'; then
      log "network up: $NODE_IP/$CIDR_PREFIX via $GATEWAY"
      return 0
    fi
    sleep 1
  done
  log "network did not come up within 20 s on $NIC"
  return 1
}

stage_seed() {
  mkdir -p /var/lib/cloud/seed/nocloud
  cat > /var/lib/cloud/seed/nocloud/meta-data <<EOF
instance-id: $NODE_NAME-$SPEC_HASH
local-hostname: $NODE_NAME
EOF
  base64 -d <<'CLOUDINIT' | gzip -d > /var/lib/cloud/seed/nocloud/user-data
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
CLOUDINIT
  sync
  log "NoCloud seed written: instance-id $NODE_NAME-$SPEC_HASH"
}

stage_disks() {
  cat > /usr/local/sbin/prepare-data-disks.sh <<'DISKSETUP'
#!/usr/bin/env bash
# Option A data-disk preparation, mirroring the Ansible prepare_k8s_nodes role:
#   LVM on the data disks -> temporary mounts -> move /var and /var/lib ->
#   rewrite fstab by UUID -> the guest is rebooted by vCD afterwards.
#
# The script never reboots: it runs during the vCD post-customization phase and
# vCD power-cycles the guest once the phase returns. A marker on the root
# filesystem keeps it idempotent, and LVM/filesystem creation is skipped when
# it already exists.
set -euo pipefail

MARKER=/etc/vcd-data-disks.done
LOG=/root/vcd-data-disks.log
exec >>"$LOG" 2>&1

log() {
  echo "[$(date -Is)] $*"
}

if [[ -f "$MARKER" ]]; then
  log "data disks already prepared; nothing to do"
  exit 0
fi

for tool in pvcreate vgcreate lvcreate pvs vgs lvs mkfs blkid rsync blockdev mountpoint; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    log "missing required tool: $tool"
    exit 1
  fi
done

wait_for_device() {
  local dev="$1" size_gb="$2" i bytes expected
  expected=$((size_gb * 1024 * 1024 * 1024))
  for i in $(seq 1 60); do
    if [[ -b "$dev" ]]; then
      bytes=$(blockdev --getsize64 "$dev")
      # Allow 1 GiB tolerance for controller/geometry rounding.
      if (( bytes >= expected - 1073741824 && bytes <= expected + 1073741824 )); then
        return 0
      fi
      log "device $dev has unexpected size $bytes (expected about $expected)"
      return 1
    fi
    sleep 2
  done
  log "timed out waiting for $dev"
  return 1
}

prepare_disk() {
  local dev="$1" vg="$2" lv="$3" temp="$4" fs="$5" size_gb="$6"
  local lvdev existing_fs

  wait_for_device "$dev" "$size_gb"

  if pvs --noheadings -o pv_name "$dev" 2>/dev/null | grep -qw "$dev"; then
    log "$dev is already an LVM physical volume"
  else
    # Never overwrite a disk that already carries a filesystem or partition
    # table. A blank data disk has no signature.
    if blkid -p "$dev" >/dev/null 2>&1; then
      log "$dev already has a filesystem/partition signature; refusing to overwrite"
      return 1
    fi
    log "creating physical volume on $dev"
    pvcreate -ff -y "$dev"
  fi

  if ! vgs "$vg" >/dev/null 2>&1; then
    log "creating volume group $vg"
    vgcreate "$vg" "$dev"
  fi

  if ! lvs "$vg/$lv" >/dev/null 2>&1; then
    log "creating logical volume $vg/$lv"
    lvcreate -l 100%FREE -n "$lv" "$vg"
  fi

  lvdev=$(readlink -f "/dev/${vg}/${lv}")
  existing_fs=$(blkid -p -s TYPE -o value "$lvdev" 2>/dev/null || true)
  if [[ -n "$existing_fs" && "$existing_fs" != "$fs" ]]; then
    log "$lvdev already contains filesystem $existing_fs, expected $fs; refusing to format"
    return 1
  fi
  if [[ -z "$existing_fs" ]]; then
    log "formatting $lvdev as $fs"
    mkfs -t "$fs" "$lvdev"
  fi

  mkdir -p "$temp"
  if ! mountpoint -q "$temp"; then
    log "mounting $lvdev at $temp"
    mount "$lvdev" "$temp"
  fi
}

sync_data() {
  local src="$1" dst="$2"
  shift 2
  local excludes=() e

  if [[ ! -d "$src" ]]; then
    log "source $src does not exist; skipping copy"
    return 0
  fi
  # Skip only when the target volume already carries the data. The source being
  # a mount point is not enough: on a controller-made worker /var or /var/lib
  # can be mounted when this runs, and skipping there left the new volume empty
  # (no /var/lib/dpkg, apt then failed with "Unable to acquire the dpkg frontend
  # lock").
  if [[ -n "$(ls -A "$dst" 2>/dev/null | grep -v '^lost+found$')" ]]; then
    log "$dst already contains data; skipping copy of $src"
    return 0
  fi
  if [[ -z "$(ls -A "$src" 2>/dev/null)" ]]; then
    log "source $src is empty; skipping copy"
    return 0
  fi

  for e in "$@"; do
    excludes+=("--exclude=$e")
  done
  log "copying $src -> $dst (excludes: ${*:-none})"
  rsync -aHAX --one-file-system "${excludes[@]}" "$src"/ "$dst"/

  # Keep excluded child mount points present under the parent so the later
  # nested mount (e.g. /var/lib on data2) has a directory to mount over.
  for e in "$@"; do
    mkdir -p "$dst$e"
  done
}

write_fstab() {
  local final="$1" temp="$2" vg="$3" lv="$4" fs="$5"
  local lvdev uuid

  lvdev=$(readlink -f "/dev/${vg}/${lv}")
  uuid=$(blkid -s UUID -o value "$lvdev")
  if [[ -z "$uuid" ]]; then
    log "no UUID found on $lvdev"
    return 1
  fi

  # Remove stale entries for the temporary and final mount points, but keep
  # comments. The trailing whitespace in the pattern prevents /var from
  # matching /var/lib.
  sed -i "\#^[^#].*[[:space:]]${temp}[[:space:]]#d" /etc/fstab
  sed -i "\#^[^#].*[[:space:]]${final}[[:space:]]#d" /etc/fstab
  echo "UUID=$uuid $final $fs defaults 0 2" >>/etc/fstab
  log "fstab entry: UUID=$uuid $final $fs"
}
prepare_disk "/dev/sdb" "data1_vg" "data1_lv" "/data1" "ext4" 10
sync_data "/var" "/data1" "/lib"
write_fstab "/var" "/data1" "data1_vg" "data1_lv" "ext4"
prepare_disk "/dev/sdc" "data2_vg" "data2_lv" "/data2" "ext4" 30
sync_data "/var/lib" "/data2"
write_fstab "/var/lib" "/data2" "data2_vg" "data2_lv" "ext4"

touch "$MARKER"
sync
log "data disks prepared; vCD reboots the guest after post-customization so the new mounts take effect"
exit 0

DISKSETUP
  chmod 0700 /usr/local/sbin/prepare-data-disks.sh
  log "preparing data disks"
  /usr/local/sbin/prepare-data-disks.sh
}

stage_epoch() {
  # Belt and braces: the instance-id already differs from whatever the OVF
  # datasource recorded at first boot (it carries the spec hash), so cloud-init
  # runs the seed on the next boot even without this. Keeping the wipe means a
  # VM re-created from the same spec also converges.
  if cloud-init clean; then
    log "cloud-init state reset"
  else
    log "cloud-init clean failed (the instance-id still differs)"
  fi
}

log "stage plan for phase $PHASE"
case "$PHASE" in
  preCustomization|precustomization)
    # Only the network and the seed. Both need no egress and cannot block.
    run_stage net  stage_net
    run_stage seed stage_seed
    ;;
  postCustomization|postcustomization)
    # The seed is re-checked here so a VM whose pre phase was skipped still
    # converges; epoch runs last, immediately before vCD's reboot.
    run_stage seed  stage_seed
    run_stage disks stage_disks
    run_stage epoch stage_epoch
    ;;
  *)
    log "unknown phase '$PHASE': running the post-customization stages"
    run_stage seed  stage_seed
    run_stage disks stage_disks
    run_stage epoch stage_epoch
    ;;
esac

log "initscript finished phase=$PHASE; vCD owns the reboot"
exit 0

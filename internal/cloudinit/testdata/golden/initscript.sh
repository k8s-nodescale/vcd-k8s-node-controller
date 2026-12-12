#!/usr/bin/env bash
# vCD guest-customization initscript: staged dispatcher.
# render=0.9.0 hash=0ccafaea5642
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
log "initscript phase=$PHASE render=0.9.0 hash=0ccafaea5642"

NIC="ens192"
NODE_NAME="pool-wrk-01"
NODE_IP="192.0.2.10"
CIDR_PREFIX="24"
GATEWAY="192.0.2.1"
DNS_JSON='["192.0.2.53"]'
SPEC_HASH="0ee695a5"

record() { # stage rc
  printf '%s stage=%s rc=%s phase=%s %s\n' \
    "$(date -Is)" "$1" "$2" "$PHASE" "render=0.9.0 hash=0ccafaea5642" >>"$STAGE_DIR/state"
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

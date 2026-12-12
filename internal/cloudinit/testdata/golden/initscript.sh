#!/usr/bin/env bash
# vCD guest-customization initscript: staged dispatcher.
# render=0.9.1 hash=9d47d5ee8e88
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
log "initscript phase=$PHASE render=0.9.1 hash=9d47d5ee8e88"

NIC="ens192"
NODE_NAME="pool-wrk-01"
NODE_IP="192.0.2.10"
CIDR_PREFIX="24"
GATEWAY="192.0.2.1"
DNS_JSON='["192.0.2.53"]'
SPEC_HASH="0ee695a5"

record() { # stage rc
  printf '%s stage=%s rc=%s phase=%s %s\n' \
    "$(date -Is)" "$1" "$2" "$PHASE" "render=0.9.1 hash=9d47d5ee8e88" >>"$STAGE_DIR/state"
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

#!/usr/bin/env bash
# vCD guest-customization initscript: staged dispatcher.
# render=0.7.1 hash=ae1101e2617b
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
log "initscript phase=$PHASE render=0.7.1 hash=ae1101e2617b"

NIC="ens192"
NODE_NAME="pool-wrk-01"
NODE_IP="192.0.2.10"
CIDR_PREFIX="24"
GATEWAY="192.0.2.1"
DNS_JSON='["192.0.2.53"]'
SPEC_HASH="e7567d22"

record() { # stage rc
  printf '%s stage=%s rc=%s phase=%s %s\n' \
    "$(date -Is)" "$1" "$2" "$PHASE" "render=0.7.1 hash=ae1101e2617b" >>"$STAGE_DIR/state"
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

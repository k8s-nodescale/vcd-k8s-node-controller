#!/usr/bin/env bash
# vCD guest-customization initscript: staged dispatcher.
# render=0.8.1 hash=6c3f20792464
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
log "initscript phase=$PHASE render=0.8.1 hash=6c3f20792464"

NIC="ens192"
NODE_NAME="pool-wrk-01"
NODE_IP="192.0.2.10"
CIDR_PREFIX="24"
GATEWAY="192.0.2.1"
DNS_JSON='["192.0.2.53"]'
SPEC_HASH="f8043f03"

record() { # stage rc
  printf '%s stage=%s rc=%s phase=%s %s\n' \
    "$(date -Is)" "$1" "$2" "$PHASE" "render=0.8.1 hash=6c3f20792464" >>"$STAGE_DIR/state"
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

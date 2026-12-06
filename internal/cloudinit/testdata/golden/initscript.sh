#!/usr/bin/env bash
# vCD guest-customization initscript: staged dispatcher.
# render=0.7.1 hash=594359789006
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
log "initscript phase=$PHASE render=0.7.1 hash=594359789006"

NIC="ens192"
NODE_NAME="pool-wrk-01"
NODE_IP="192.0.2.10"
CIDR_PREFIX="24"
GATEWAY="192.0.2.1"
DNS_JSON='["192.0.2.53"]'
SPEC_HASH="f8043f03"

record() { # stage rc
  printf '%s stage=%s rc=%s phase=%s %s\n' \
    "$(date -Is)" "$1" "$2" "$PHASE" "render=0.7.1 hash=594359789006" >>"$STAGE_DIR/state"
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

#!/usr/bin/env bash
# vCD guest-customization initscript: staged dispatcher.
# render=0.11.0 hash=2a75cbbb4790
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
log "initscript phase=$PHASE render=0.11.0 hash=2a75cbbb4790"

NIC="ens192"
NODE_NAME="pool-wrk-01"
NODE_IP="192.0.2.10"
CIDR_PREFIX="24"
GATEWAY="192.0.2.1"
DNS_JSON='["192.0.2.53"]'
SPEC_HASH="e2c21909"

record() { # stage rc
  printf '%s stage=%s rc=%s phase=%s %s\n' \
    "$(date -Is)" "$1" "$2" "$PHASE" "render=0.11.0 hash=2a75cbbb4790" >>"$STAGE_DIR/state"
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

# A data disk is identified by the SCSI address the platform attached it at
# (bus:unit), not by a kernel letter. /dev/sdb and /dev/sdc follow the order the
# guest happened to enumerate its disks in, and that order is not stable across
# clones: a controller-made worker came up with the 30G disk as sdb and the 10G
# one as sdc, pvcreate was refused on the wrong disk and the worker never joined.
# /dev/disk/by-path is built by udev from the address itself, so it always names
# the disk the spec asked for. Sizes are checked here and, when the address does
# not resolve at all (another controller layout), the one whole disk of the
# expected size is used; two matching disks is an error, never a guess.
dev_bytes() { blockdev --getsize64 "$1" 2>/dev/null || echo 0; }

whole_disk_by_size() { # size_gb -> /dev/sdX
  local size_gb="$1" expected bytes p hits=()
  expected=$((size_gb * 1024 * 1024 * 1024))
  for p in /dev/sd*; do
    [[ -b "$p" ]] || continue
    # a partition table or any child means this is not a blank data disk
    [[ -e "/sys/block/${p##*/}/${p##*/}1" ]] && continue
    mountpoint -q "$p" 2>/dev/null && continue
    bytes=$(dev_bytes "$p")
    if (( bytes >= expected - 1073741824 && bytes <= expected + 1073741824 )); then
      hits+=("$p")
    fi
  done
  if (( ${#hits[@]} != 1 )); then
    echo "about ${size_gb}G: expected one whole disk, found ${#hits[@]}${hits[*]:+: ${hits[*]}}" >&2
    return 1
  fi
  printf '%s\n' "${hits[0]}"
}

resolve_device() { # bus unit size_gb -> /dev/disk/by-path/... or /dev/sdX
  local bus="$1" unit="$2" size_gb="$3" i p
  local expected=$((size_gb * 1024 * 1024 * 1024))
  for i in $(seq 1 60); do
    for p in /dev/disk/by-path/pci-*-scsi-"${bus}":*:"${unit}":0; do
      [[ -b "$p" ]] || continue
      if (( $(dev_bytes "$p") >= expected - 1073741824 )); then
        printf '%s\n' "$p"
        return 0
      fi
      echo "bus ${bus} unit ${unit} resolved to ${p}, which is not about ${size_gb}G; matching by size" >&2
      break
    done
    if p=$(whole_disk_by_size "$size_gb"); then
      echo "bus ${bus} unit ${unit} is not in by-path; using ${p} by size" >&2
      printf '%s\n' "$p"
      return 0
    fi
    sleep 2
  done
  echo "timed out resolving the data disk at bus ${bus} unit ${unit} (${size_gb}G)" >&2
  return 1
}
prepare_disk() {
  local dev="$1" vg="$2" lv="$3" temp="$4" fs="$5" size_gb="$6"
  local lvdev existing_fs

  # Resolve the address to the kernel name once: pvs reports /dev/sdX whatever
  # path was used, and the "already a physical volume" test compares against it.
  dev=$(readlink -f "$dev")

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
disk_dev=$(resolve_device 0 1 10) || exit 1
prepare_disk "$disk_dev" "data1_vg" "data1_lv" "/data1" "ext4" 10
sync_data "/var" "/data1" "/lib"
write_fstab "/var" "/data1" "data1_vg" "data1_lv" "ext4"
disk_dev=$(resolve_device 0 2 30) || exit 1
prepare_disk "$disk_dev" "data2_vg" "data2_lv" "/data2" "ext4" 30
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

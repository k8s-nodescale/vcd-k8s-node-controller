#!/usr/bin/env bash
# vCD guest-customization initscript: staged dispatcher.
# render=0.10.1 hash=2f52d0c8bd6f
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
log "initscript phase=$PHASE render=0.10.1 hash=2f52d0c8bd6f"

NIC="ens192"
NODE_NAME="pool-wrk-01"
NODE_IP="192.0.2.10"
CIDR_PREFIX="24"
GATEWAY="192.0.2.1"
DNS_JSON='["192.0.2.53"]'
SPEC_HASH="b4a64b2d"

record() { # stage rc
  printf '%s stage=%s rc=%s phase=%s %s\n' \
    "$(date -Is)" "$1" "$2" "$PHASE" "render=0.10.1 hash=2f52d0c8bd6f" >>"$STAGE_DIR/state"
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

#!/usr/bin/env bash
# vCD guest-customization initscript: staged dispatcher.
# render=0.9.2 hash=9c470fc74e5c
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
log "initscript phase=$PHASE render=0.9.2 hash=9c470fc74e5c"

NIC="ens192"
NODE_NAME="pool-wrk-01"
NODE_IP="192.0.2.10"
CIDR_PREFIX="24"
GATEWAY="192.0.2.1"
DNS_JSON='["192.0.2.53"]'
SPEC_HASH="d1d9a5f6"

record() { # stage rc
  printf '%s stage=%s rc=%s phase=%s %s\n' \
    "$(date -Is)" "$1" "$2" "$PHASE" "render=0.9.2 hash=9c470fc74e5c" >>"$STAGE_DIR/state"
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

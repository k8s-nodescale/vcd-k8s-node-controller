package controller

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infrav1 "github.com/k8s-nodescale/vcd-k8s-node-controller/api/v1alpha1"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/cloud"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/ipam"
)

// defaultCPUMHzPerCore converts a vCPU into the MHz a vDC rates it at when
// neither the vDC nor spec.capacity says otherwise: 2 GHz per vCPU.
const defaultCPUMHzPerCore = 2000

// capacityPreflightEnabled reports whether the vDC capacity is read before a
// create or a resize. The zero value means on: a pool written before the field
// existed keeps the protection.
func capacityPreflightEnabled(pool *infrav1.K8sWorkerPool) bool {
	if p := pool.Spec.Capacity.Preflight; p != nil {
		return *p
	}
	return true
}

// cpuMHzPerCore is the speed a vCPU is rated at. The vDC's own setting wins,
// then the pool's assumption, then the usual 2 GHz.
func cpuMHzPerCore(pool *infrav1.K8sWorkerPool, capacity cloud.PlatformCapacity) int64 {
	if capacity.CPUMHzPerCore > 0 {
		return capacity.CPUMHzPerCore
	}
	if n := pool.Spec.Capacity.CPUMHzPerCore; n > 0 {
		return n
	}
	return defaultCPUMHzPerCore
}

// cpuPerCore is how many vCPUs the pre-flight lets one physical core carry.
//
// Only a physical number may be overcommitted. A quota is what the platform will
// actually grant, so dividing it would admit a request the platform then refuses
// - exactly the failure the pre-flight exists to prevent. The model says which
// one this is; a provider that does not say gets the cautious answer.
func cpuPerCore(pool *infrav1.K8sWorkerPool, capacity cloud.PlatformCapacity) int64 {
	if capacity.Model != cloud.CapacityPhysical {
		return 1
	}
	if n := pool.Spec.Capacity.CPUPerCore; n != nil && *n > 1 {
		return int64(*n)
	}
	return 1
}

// cpuChargeMHz is the MHz one vCPU is charged at: the core speed divided by the
// overcommit assumption, rounded up so the charge is never optimistic.
func cpuChargeMHz(pool *infrav1.K8sWorkerPool, capacity cloud.PlatformCapacity) int64 {
	mhz := cpuMHzPerCore(pool, capacity)
	ratio := cpuPerCore(pool, capacity)
	if ratio <= 1 || mhz <= 0 {
		return mhz
	}
	return (mhz + ratio - 1) / ratio
}

// poolMeasured sums what the pool's own VMs are measured to consume. It is the
// part of the platform's used figure that belongs to this pool, and subtracting it
// is what lets the pre-flight charge the pool's workers their entitlement without
// also counting their measured draw as a neighbour's.
func poolMeasured(vms []cloud.VM) (cpuMHz, memMB int64) {
	for i := range vms {
		cpuMHz += vms[i].UsedCPUMHz
		memMB += vms[i].UsedMemoryMB
	}
	return cpuMHz, memMB
}

// capacityAllows runs the pre-flight for one request and returns why it does not
// fit when it does not.
//
// A capacity read that fails never blocks the pool: vCD is still the authority,
// and attempting the create (the behaviour before the pre-flight existed) is
// better than a pool that cannot scale because a read broke.
func (r *WorkerPoolReconciler) capacityAllows(ctx context.Context, pool *infrav1.K8sWorkerPool, req cloud.CapacityRequest) (bool, string) {
	return r.capacityAllowsBatch(ctx, pool, req, 1, 0, 0)
}

// workersWithVM counts the slots the pool has actually spent: queued slots have no
// VM, missing ones have none any more.
func workersWithVM(nodes []infrav1.WorkerNodeStatus) int32 {
	var n int32
	for i := range nodes {
		switch nodes[i].Phase {
		case infrav1.NodePhaseQueued, infrav1.NodePhaseMissing:
		default:
			n++
		}
	}
	return n
}

// capacityAllowsBatch is capacityAllows for a scale-out that admits several
// workers in one pass. Where the platform's Used is measured (vSphere) the
// workers admitted earlier in the pass are charged too, because their usage is
// not in the figure yet; where it is allocated (vCD) they are already counted and
// charging them again would halve the batch.
func (r *WorkerPoolReconciler) capacityAllowsBatch(ctx context.Context, pool *infrav1.K8sWorkerPool, req cloud.CapacityRequest, admitted int32, ourCPUMHz, ourMemoryMB int64) (bool, string) {
	if !capacityPreflightEnabled(pool) {
		return true, ""
	}
	prov, perr := r.platform(pool)
	if perr != nil {
		log.FromContext(ctx).V(1).Info("capacity pre-flight skipped: no platform provider",
			"pool", pool.Name, "error", perr)
		return true, ""
	}
	capacity, err := prov.Capacity(ctx)
	if err != nil {
		log.FromContext(ctx).V(1).Info("capacity pre-flight skipped: the platform capacity could not be read",
			"pool", pool.Name, "error", err)
		return true, ""
	}
	// The neighbours' load is what the cluster has to back our entitlement
	// against: on a physical platform the total covers everyone, so it is the
	// total minus our own measured draw. This turns the check from "is the host
	// idle now" into "can the cluster still back the workers this pool has
	// committed to". A quota has no neighbours to separate - it is already only
	// this pool's - so nothing is subtracted there.
	if capacity.Model == cloud.CapacityPhysical {
		others := capacity.CPU.Used - ourCPUMHz
		if others < 0 {
			others = 0
		}
		capacity.CPU.Used = others
		othersMem := capacity.MemoryMB.Used - ourMemoryMB
		if othersMem < 0 {
			othersMem = 0
		}
		capacity.MemoryMB.Used = othersMem
	}

	// How many charges to apply follows from the model, and getting it wrong is
	// how a third worker was admitted while the pane said none fit (2026-11-20):
	//
	//   - physical (vSphere): usage is measured and per-VM, so every worker the
	//     pool has is charged, because "ours" was just subtracted from used;
	//   - quota (vCD): one worker, because the platform has already booked the
	//     ones that exist and the one in flight;
	//   - undeclared: this pass's own admissions, the cautious reading of a
	//     figure that was measured but cannot be split.
	switch capacity.Model {
	case cloud.CapacityPhysical:
		admitted = workersWithVM(pool.Status.Nodes) + 1
	case cloud.CapacityQuota:
		admitted = 1
	}
	if admitted > 1 {
		req = batchRequest(req, admitted)
	}
	ok, short := capacity.Fits(req, cpuChargeMHz(pool, capacity))
	if ok {
		return true, ""
	}
	why := strings.Join(short, "; ")
	// The shortfall is stated in the charge the gate used; say which assumption
	// that was, or the number looks like a plain core speed.
	if ratio := cpuPerCore(pool, capacity); ratio > 1 {
		why += fmt.Sprintf(" (CPU charged at %d vCPU : 1 core)", ratio)
	}
	return false, why
}

// workerCapacityRequest is the capacity one new worker of this pool adds.
func workerCapacityRequest(pool *infrav1.K8sWorkerPool, nodes []infrav1.WorkerNodeStatus) cloud.CapacityRequest {
	req := cloud.CapacityRequest{CPUs: pool.Spec.Flavor.CPUs, MemoryMB: pool.Spec.Flavor.MemoryMB}
	osGB := pool.Spec.Flavor.OSDiskGB
	if osGB <= 0 {
		osGB = siblingOSDiskGB(nodes)
	}
	req.StorageMB = map[string]int64{"": int64(osGB) * 1024}
	for _, d := range pool.Spec.Flavor.Disks {
		req.StorageMB[d.StorageProfile] += int64(d.SizeGB) * 1024
	}
	return req
}

// siblingOSDiskGB estimates the system disk of a new worker from a worker that
// already exists. spec.flavor.osDiskGB is exact when it is set; when it is not,
// the clone keeps the template size, and a worker of the same pool and template
// is the closest number the controller has without another vCD call. Zero means
// the pool has no worker yet and the template disk is not counted.
func siblingOSDiskGB(nodes []infrav1.WorkerNodeStatus) int32 {
	var gb int32
	for i := range nodes {
		n := &nodes[i]
		if n.Flavor == nil || n.Flavor.OSDiskGB <= 0 ||
			n.Phase == infrav1.NodePhaseQueued || n.Phase == infrav1.NodePhaseMissing {
			continue
		}
		if n.Flavor.OSDiskGB > gb {
			gb = n.Flavor.OSDiskGB
		}
	}
	return gb
}

// resizeCapacityRequest is the extra capacity a worker needs to reach target.
// A resize only ever grows the system disk; the data disks are not part of it.
func resizeCapacityRequest(have, target *infrav1.FlavorStatus) cloud.CapacityRequest {
	var req cloud.CapacityRequest
	if have == nil || target == nil {
		return req
	}
	if target.CPUs > have.CPUs {
		req.CPUs = target.CPUs - have.CPUs
	}
	if target.MemoryMB > have.MemoryMB {
		req.MemoryMB = target.MemoryMB - have.MemoryMB
	}
	if d := target.OSDiskGB - have.OSDiskGB; d > 0 {
		req.StorageMB = map[string]int64{"": int64(d) * 1024}
	}
	return req
}

// inFlight counts the pool's workers whose VM exists but whose load the platform
// has not measured yet: a worker in Provisioning or Joining consumes almost
// nothing, so the free figure does not move when it is admitted. Their standing
// charge is what keeps a scale-out from being optimistic pass after pass.
func inFlight(nodes []infrav1.WorkerNodeStatus) int32 {
	var n int32
	for i := range nodes {
		switch nodes[i].Phase {
		case infrav1.NodePhaseProvisioning, infrav1.NodePhaseJoining:
			n++
		}
	}
	return n
}

// batchRequest is n copies of one worker's request: what this pass has already
// admitted plus the one it is about to admit. The pre-flight charges nominal
// MHz per worker while the platform reports measured usage, so without counting
// its own batch it sees the same free capacity for every worker of a scale-out.
func batchRequest(one cloud.CapacityRequest, n int32) cloud.CapacityRequest {
	if n <= 1 {
		return one
	}
	out := one
	for i := int32(1); i < n; i++ {
		out = addCapacityRequest(out, one)
	}
	out.Workers = n
	return out
}

// addCapacityRequest sums two requests, so a batch can be checked as one.
func addCapacityRequest(a, b cloud.CapacityRequest) cloud.CapacityRequest {
	out := cloud.CapacityRequest{CPUs: a.CPUs + b.CPUs, MemoryMB: a.MemoryMB + b.MemoryMB}
	if len(a.StorageMB) == 0 && len(b.StorageMB) == 0 {
		return out
	}
	out.StorageMB = make(map[string]int64, len(a.StorageMB)+len(b.StorageMB))
	for k, v := range a.StorageMB {
		out.StorageMB[k] += v
	}
	for k, v := range b.StorageMB {
		out.StorageMB[k] += v
	}
	return out
}

// applyCreatedWorker records a VM that now exists in a slot. The flavor falls
// back to the spec when vCD has not reported the shape yet.
func applyCreatedWorker(n *infrav1.WorkerNodeStatus, vm cloud.VM, tokID string, flavor infrav1.NodeFlavor) {
	cpu, memMB := vm.CPU, vm.MemoryMB
	if cpu == 0 {
		cpu = flavor.CPUs
	}
	if memMB == 0 {
		memMB = flavor.MemoryMB
	}
	n.ProviderID = vm.ID
	n.Phase = infrav1.NodePhaseProvisioning
	n.Message = ""
	n.CPU = cpu
	n.MemoryMB = memMB
	n.DiskGB = vm.DiskGB
	n.Flavor = flavorOf(vm)
	n.BootstrapTokenID = tokID
}

// capacityNoun names the platform whose capacity a worker is waiting for, so a
// vSphere pool does not report a vDC it does not run on.
func capacityNoun(pool *infrav1.K8sWorkerPool) string {
	if pool.Spec.Provider == cloud.ProviderVSphere {
		return "vSphere cluster capacity"
	}
	return "vDC capacity"
}

// queueSlots parks count slots as Queued. They have no VM, so the address and
// the name stay reserved and the ledger is published with them: the pool keeps
// reporting the request instead of silently reading the shortfall as "nothing
// to do".
func (r *WorkerPoolReconciler) queueSlots(ctx context.Context, pool *infrav1.K8sWorkerPool, alloc *ipam.Allocator, count int32, why string) error {
	profileName, profileRev, perr := r.profileIdentity(ctx, pool)
	if perr != nil {
		return perr
	}
	for i := int32(0); i < count; i++ {
		ip, err := alloc.Allocate()
		if err != nil {
			return err
		}
		ordinal, err := alloc.Ordinal(ip)
		if err != nil {
			_ = alloc.Free(ip)
			return err
		}
		pool.Status.Nodes = append(pool.Status.Nodes, infrav1.WorkerNodeStatus{
			Name:            workerName(pool.Spec.NamePrefix, ordinal),
			IP:              ip,
			Phase:           infrav1.NodePhaseQueued,
			Message:         "waiting for " + capacityNoun(pool) + ": " + why,
			Profile:         profileName,
			ProfileRevision: profileRev,
			CPU:             pool.Spec.Flavor.CPUs,
			MemoryMB:        pool.Spec.Flavor.MemoryMB,
			Flavor: &infrav1.FlavorStatus{
				CPUs:     pool.Spec.Flavor.CPUs,
				MemoryMB: pool.Spec.Flavor.MemoryMB,
				OSDiskGB: pool.Spec.Flavor.OSDiskGB,
				Template: pool.Spec.Flavor.Template,
			},
		})
	}
	pool.Status.ObservedReplicas = int32(len(pool.Status.Nodes))
	pool.Status.Ledger = toStatusLedger(alloc.Ledger())
	log.FromContext(ctx).Info("workers queued for capacity", "pool", pool.Name, "queued", count, "reason", why)
	return nil
}

// resumeQueuedCreates starts the slots the capacity pre-flight parked as Queued.
// A queued slot has no VM, no Node and no token, so it is simply retried: the
// same name and address are used, and nothing about the slot changes until the
// vDC has room. It returns handled=true once a create was attempted, which keeps
// the pass from also running the replica arithmetic on the queue.
func (r *WorkerPoolReconciler) resumeQueuedCreates(ctx context.Context, before, pool *infrav1.K8sWorkerPool, alloc *ipam.Allocator) (bool, error) {
	logger := log.FromContext(ctx)
	handled := false
	for i := range pool.Status.Nodes {
		n := &pool.Status.Nodes[i]
		if n.Phase != infrav1.NodePhaseQueued || n.DeleteStartedAt != nil {
			continue
		}
		if ok, why := r.capacityAllows(ctx, pool, workerCapacityRequest(pool, pool.Status.Nodes)); !ok {
			// One read per pass is enough: every queued slot asks for the same
			// worker shape, so a shortfall here is a shortfall for the rest of
			// the queue too. Refresh their report and wait.
			msg := "waiting for " + capacityNoun(pool) + ": " + why
			for j := i; j < len(pool.Status.Nodes); j++ {
				if q := &pool.Status.Nodes[j]; q.Phase == infrav1.NodePhaseQueued && q.DeleteStartedAt == nil {
					q.Message = msg
				}
			}
			return handled, nil
		}
		// A queued slot is published as creating before the VM exists: the
		// create takes minutes, and the slot would otherwise keep reporting
		// the shortfall that parked it. The phase stays Queued, so a crash
		// mid-create is retried by the next pass instead of reading Missing.
		n.Message = "capacity is available; creating the VM"
		if err := r.flush(ctx, before, pool); err != nil {
			return true, err
		}
		// The write above replaced status.nodes, so the pointer into it is
		// stale: take it again before recording the VM.
		n = &pool.Status.Nodes[i]

		vm, tokID, err := r.createWorker(ctx, pool, alloc, n.Name, n.IP)
		if err != nil {
			n.Message = "the create failed: " + err.Error()
			logger.Error(err, "start a queued worker", "worker", n.Name)
			r.eventf(pool, corev1.EventTypeWarning, "WorkerQueuedCreateFailed",
				fmt.Sprintf("worker %s (%s): %v", n.Name, n.IP, err))
			return true, err
		}
		now := metav1.Now()
		n.ProvisioningStartedAt = &now
		applyCreatedWorker(n, vm, tokID, pool.Spec.Flavor)
		pool.Status.Ledger = toStatusLedger(alloc.Ledger())
		// Publish the VM id before the next create: a restart adopts the VM
		// instead of creating a second one in the same slot.
		if err := r.flush(ctx, before, pool); err != nil {
			return true, err
		}
		logger.Info("started a queued worker", "worker", n.Name, "ip", n.IP, "providerID", vm.ID)
		r.eventf(pool, corev1.EventTypeNormal, "WorkerDequeued",
			fmt.Sprintf("%s is available again; worker %s (%s) is being created", capacityNoun(pool), n.Name, n.IP))
		handled = true
	}
	return handled, nil
}

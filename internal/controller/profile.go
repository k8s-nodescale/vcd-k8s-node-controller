package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infrav1 "github.com/k8s-nodescale/vcd-k8s-node-controller/api/v1alpha1"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/cloud"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/ipam"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/kube"
)

// ProfileReconcileAnnotation asks the controller to replace every worker whose
// OS configuration does not match spec.profileRef, one at a time. Its value is
// the profile the operator approved - the name written when the page asked -
// so the request cannot silently follow a later spec.profileRef change: the
// controller refuses a request whose target is no longer the pool's profile.
// The request is cleared when every worker matches. It never happens on its own.
const ProfileReconcileAnnotation = "k8s-nodescale.github.io/profile-reconcile"

// ProfileDriftCondition says the pool holds workers built from a profile other
// than the one spec.profileRef names. While it is True the pool does not scale,
// heal or roll: creating or removing a worker would mix two OS declarations.
const ProfileDriftCondition = "ProfileDrift"

// readProfile loads the cluster-scoped profile a pool references.
func (r *WorkerPoolReconciler) readProfile(ctx context.Context, name string) (*infrav1.K8sWorkerProfile, error) {
	var p infrav1.K8sWorkerProfile
	if err := r.Get(ctx, types.NamespacedName{Name: name}, &p); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("spec.profileRef: K8sWorkerProfile %q not found", name)
		}
		return nil, fmt.Errorf("spec.profileRef: read K8sWorkerProfile %q: %w", name, err)
	}
	return &p, nil
}

// profileRevision is the identity of a profile spec: a short hash, so a worker
// can say which exact declaration it was built from.
func profileRevision(spec infrav1.BootstrapConfig) string {
	raw, err := json.Marshal(spec)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// profileIdentity resolves spec.profileRef to the profile name and revision.
// Empty when the pool keeps its inline bootstrap.
func (r *WorkerPoolReconciler) profileIdentity(ctx context.Context, pool *infrav1.K8sWorkerPool) (name, revision string, err error) {
	if pool.Spec.ProfileRef == "" {
		return "", "", nil
	}
	p, err := r.readProfile(ctx, pool.Spec.ProfileRef)
	if err != nil {
		return "", "", err
	}
	return p.Name, profileRevision(p.Spec), nil
}

// driftedWorkers lists the status entries whose recorded profile differs from
// the pool's current one.
func driftedWorkers(nodes []infrav1.WorkerNodeStatus, name, revision string) []int {
	var out []int
	for i := range nodes {
		if nodes[i].Profile != name || nodes[i].ProfileRevision != revision {
			out = append(out, i)
		}
	}
	return out
}

func (r *WorkerPoolReconciler) setProfileCondition(pool *infrav1.K8sWorkerPool, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:               ProfileDriftCondition,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: pool.Generation,
	})
}

func profileReconcileRequested(pool *infrav1.K8sWorkerPool) bool {
	return profileReconcileTarget(pool) != ""
}

// profileReconcileTarget is the profile the request was approved for. An
// annotation written by an older version (or by hand) is a value that names no
// profile, and is refused rather than guessed at.
func profileReconcileTarget(pool *infrav1.K8sWorkerPool) string {
	return pool.Annotations[ProfileReconcileAnnotation]
}

// allowProfileReconcile reports whether this pool lets an operator replace the
// workers built from another profile. The zero value refuses: the action
// replaces every diverged worker, so enabling it takes a change to the object
// itself, never a click in the page.
func allowProfileReconcile(pool *infrav1.K8sWorkerPool) bool {
	return pool.Spec.ProfileReconcile.Allow
}

// publishLivePhases refreshes the phases a live Node proves while the drift
// block returns before the readiness pass. It never starts, stops or times out
// provisioning: refreshReadiness stays the only owner of those transitions, so
// a slow guest is still bounded by spec.provisioning.timeout.
func (r *WorkerPoolReconciler) publishLivePhases(ctx context.Context, pool *infrav1.K8sWorkerPool) {
	nodes, err := r.Kube.ListNodes(ctx)
	if err != nil {
		return
	}
	byName := make(map[string]kube.NodeInfo, len(nodes))
	for _, n := range nodes {
		byName[strings.ToLower(n.Name)] = n
	}
	for i := range pool.Status.Nodes {
		st := &pool.Status.Nodes[i]
		// A slot that is being deleted, parked, queued or resized carries a
		// phase the operator or the watchdog set; a live Node must not undo it.
		if st.DeleteStartedAt != nil || st.Phase == infrav1.NodePhaseMissing ||
			st.Phase == infrav1.NodePhaseQueued || st.Phase == infrav1.NodePhaseFailed ||
			st.Resize != nil {
			continue
		}
		info, ok := byName[strings.ToLower(st.Name)]
		if !ok {
			continue
		}
		st.NodeName = info.Name
		if info.Ready {
			st.Phase = infrav1.NodePhaseReady
			st.K8sReady = true
			st.Message = ""
			st.ProvisioningStartedAt = nil
			if info.KubeletVersion != "" {
				st.KubeletVersion = info.KubeletVersion
			}
			continue
		}
		if st.Phase == infrav1.NodePhaseProvisioning || st.Phase == infrav1.NodePhaseJoining {
			st.Phase = infrav1.NodePhaseJoining
			st.K8sReady = false
			st.Message = "node registered, waiting for Ready"
		}
	}
}

// clearProfileReconcileRequest removes the annotation through a merge patch:
// status updates do not carry metadata, so the request would otherwise stay on
// the object forever.
func (r *WorkerPoolReconciler) clearProfileReconcileRequest(ctx context.Context, pool *infrav1.K8sWorkerPool) {
	if pool.Annotations == nil || pool.Annotations[ProfileReconcileAnnotation] == "" {
		return
	}
	base := pool.DeepCopy()
	delete(pool.Annotations, ProfileReconcileAnnotation)
	// Patch a copy: the API server answers a patch with the stored object, and
	// the stored status is one pass behind the phases this pass has already
	// published. Decoding it into pool would undo them, and the flush that
	// follows would then find nothing to write.
	patched := pool.DeepCopy()
	if err := r.Patch(ctx, patched, client.MergeFrom(base)); err != nil {
		// Not fatal: the condition already says the work is done, and the next
		// pass retries the removal.
		return
	}
	pool.ResourceVersion = patched.ResourceVersion
}

// seedAdoptedProfiles records the current profile on workers that entered
// status in this pass. A worker adopted before the pool named a profile keeps
// its empty record and is reported as drifted, which is the point: the operator
// changed the declaration under it.
func seedAdoptedProfiles(pool *infrav1.K8sWorkerPool, adopted []string, name, revision string) {
	if len(adopted) == 0 || name == "" {
		return
	}
	set := make(map[string]bool, len(adopted))
	for _, n := range adopted {
		set[n] = true
	}
	for i := range pool.Status.Nodes {
		n := &pool.Status.Nodes[i]
		if set[n.Name] {
			n.Profile = name
			n.ProfileRevision = revision
		}
	}
}

// reconcileProfileStep replaces one drifted worker with a fresh one from the
// pool's current profile. It drains and deletes in place, then recreates the
// same name and address, so the pool keeps its identities and the ledger stays
// the authority on addresses. Only one worker is touched per pass; the caller
// waits for it to settle before picking the next.
func (r *WorkerPoolReconciler) reconcileProfileStep(
	ctx context.Context,
	before, pool *infrav1.K8sWorkerPool,
	alloc *ipam.Allocator,
	prov cloud.Provider,
	drifted []int,
	name, revision string,
) (bool, ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// One at a time: do not start the next replacement while another worker is
	// still provisioning or being removed. The status of a worker recreated in
	// this pass is still Provisioning (the drift block returns before the usual
	// readiness pass), so the live Node list decides whether it has settled.
	live, lerr := r.Kube.ListNodes(ctx)
	liveReady := make(map[string]bool, len(live))
	if lerr == nil {
		for _, ln := range live {
			liveReady[strings.ToLower(ln.Name)] = ln.Ready
		}
	}
	for i := range pool.Status.Nodes {
		if containsInt(drifted, i) {
			continue
		}
		n := &pool.Status.Nodes[i]
		name := n.NodeName
		if name == "" {
			name = n.Name
		}
		settled := liveReady[strings.ToLower(name)] ||
			(n.K8sReady && n.Phase != infrav1.NodePhaseProvisioning &&
				n.Phase != infrav1.NodePhaseJoining && n.Phase != infrav1.NodePhaseDraining &&
				n.Phase != infrav1.NodePhaseDeleting && n.Phase != infrav1.NodePhaseResizing)
		if !settled {
			msg := fmt.Sprintf("profile reconcile: waiting for %s (%s) to settle before replacing the next worker", n.Name, n.Phase)
			r.setCondition(pool, metav1.ConditionFalse, "ProfileReconcile", msg)
			r.setProfileCondition(pool, metav1.ConditionTrue, "ProfileReconcile", msg)
			if err := r.flush(ctx, before, pool); err != nil {
				return true, ctrl.Result{}, err
			}
			return true, ctrl.Result{RequeueAfter: requeueProgressing}, nil
		}
	}

	// The rollout's order: spec.rollout.order decides (Descending by default,
	// so the longest-lived worker moves last; Ascending moves wrk-01 first).
	ascending := strings.EqualFold(pool.Spec.Rollout.Order, infrav1.RolloutOrderAscending)
	sort.Slice(drifted, func(i, j int) bool {
		a := pool.Status.Nodes[drifted[i]].Name
		b := pool.Status.Nodes[drifted[j]].Name
		if ascending {
			return a < b
		}
		return a > b
	})
	idx := drifted[0]
	n := &pool.Status.Nodes[idx]

	if n.NodeName != "" && n.K8sReady {
		if err := r.Kube.Cordon(ctx, n.NodeName); err != nil {
			msg := fmt.Sprintf("profile reconcile: cordon %s: %v", n.NodeName, err)
			r.setCondition(pool, metav1.ConditionFalse, "ProfileReconcile", msg)
			r.setProfileCondition(pool, metav1.ConditionTrue, "ProfileReconcile", msg)
			_ = r.flush(ctx, before, pool)
			return true, ctrl.Result{RequeueAfter: requeueProgressing}, nil
		}
		// A bounded pass budget: the overall drain is retried on the next pass
		// instead of holding the work queue for ten minutes.
		if err := r.Kube.Drain(ctx, n.NodeName, 2*time.Minute); err != nil {
			n.Phase = infrav1.NodePhaseDraining
			n.Message = "profile reconcile: draining the worker: " + err.Error()
			msg := fmt.Sprintf("profile reconcile: draining %s", n.Name)
			r.setCondition(pool, metav1.ConditionFalse, "ProfileReconcile", msg)
			r.setProfileCondition(pool, metav1.ConditionTrue, "ProfileReconcile", msg)
			_ = r.flush(ctx, before, pool)
			return true, ctrl.Result{RequeueAfter: requeueProgressing}, nil
		}
	}

	if n.ProviderID != "" {
		if err := prov.DeleteVM(ctx, n.ProviderID); err != nil {
			msg := fmt.Sprintf("profile reconcile: delete VM of %s: %v", n.Name, err)
			r.setCondition(pool, metav1.ConditionFalse, "ProfileReconcile", msg)
			r.setProfileCondition(pool, metav1.ConditionTrue, "ProfileReconcile", msg)
			_ = r.flush(ctx, before, pool)
			return true, ctrl.Result{RequeueAfter: requeueProgressing}, nil
		}
	}
	if n.NodeName != "" {
		if err := r.Kube.DeleteNode(ctx, n.NodeName); err != nil && !apierrors.IsNotFound(err) {
			logger.Error(err, "profile reconcile: delete Node", "worker", n.Name, "node", n.NodeName)
		}
	}
	if n.BootstrapTokenID != "" {
		_ = r.Kube.RevokeBootstrapTokenID(ctx, n.BootstrapTokenID)
	}

	// The slot stays: same name, same address, same ledger reservation. Only
	// the bytes inside the VM change.
	n.ProviderID = ""
	n.NodeName = ""
	n.K8sReady = false
	n.BootstrapTokenID = ""
	n.Phase = infrav1.NodePhaseProvisioning
	n.Message = "recreating from profile " + name
	pool.Status.Ledger = toStatusLedger(alloc.Ledger())
	r.setCondition(pool, metav1.ConditionFalse, "ProfileReconcile",
		fmt.Sprintf("profile reconcile: recreating %s from profile %s", n.Name, name))
	if err := r.flush(ctx, before, pool); err != nil {
		return true, ctrl.Result{}, err
	}

	vm, tok, err := r.createWorker(ctx, pool, alloc, n.Name, n.IP)
	if err != nil {
		n.Message = "profile reconcile: create failed: " + err.Error()
		_ = r.flush(ctx, before, pool)
		return true, ctrl.Result{}, err
	}

	// The flush before the create decoded the object back from the server, so
	// the pointer taken above no longer points into pool.Status.Nodes. Take the
	// slot again: without it the new provider id and profile are written into a
	// detached copy and the worker keeps its old profile forever.
	if again := statusNode(pool, n.Name); again != nil {
		n = again
	}

	n.ProviderID = vm.ID
	n.BootstrapTokenID = tok
	n.Phase = infrav1.NodePhaseProvisioning
	n.Message = ""
	n.Profile = name
	n.ProfileRevision = revision
	if vm.CPU > 0 {
		n.CPU = vm.CPU
	}
	if vm.MemoryMB > 0 {
		n.MemoryMB = vm.MemoryMB
	}
	if vm.DiskGB > 0 {
		n.DiskGB = vm.DiskGB
	}
	n.Flavor = flavorOf(vm)
	pool.Status.Ledger = toStatusLedger(alloc.Ledger())
	r.eventf(pool, corev1.EventTypeNormal, "WorkerProfileReconciled",
		fmt.Sprintf("worker %s is being recreated from profile %s", n.Name, name))
	if err := r.flush(ctx, before, pool); err != nil {
		return true, ctrl.Result{}, err
	}
	return true, ctrl.Result{RequeueAfter: requeueProgressing}, nil
}

// statusNode finds a worker's status entry by name.
func statusNode(pool *infrav1.K8sWorkerPool, name string) *infrav1.WorkerNodeStatus {
	for i := range pool.Status.Nodes {
		if pool.Status.Nodes[i].Name == name {
			return &pool.Status.Nodes[i]
		}
	}
	return nil
}

func containsInt(xs []int, v int) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

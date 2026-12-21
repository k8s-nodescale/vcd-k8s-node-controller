package controller

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/k8s-nodescale/vcd-k8s-node-controller/api/v1alpha1"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/cloud"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/cloudinit"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/ipam"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/kube"
)

const (
	// requeueConverged is the level-based resync interval once the pool matches.
	requeueConverged = 60 * time.Second
	// requeueProgressing is used while the pool is still converging.
	requeueProgressing = 15 * time.Second
	// requeueInvalidSpec avoids a hot loop while the user fixes the CR.
	requeueInvalidSpec = 10 * time.Minute
)

// WorkerPoolReconciler reconciles a K8sWorkerPool object.
type WorkerPoolReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Cloud    cloud.Factory
	Kube     kube.Provider
	Renderer *cloudinit.Renderer
	Recorder record.EventRecorder

	// Org and VDC are the vCD org/VDC the vCD factory is authenticated
	// against (VCD_ORG/VCD_VDC). They are used to reject a CR whose
	// spec.vcd.org/vdc points somewhere else instead of silently ignoring it.
	// They are empty on a vsphere installation.
	Org string
	VDC string

	// Platform is the one platform this installation serves (NODESCALE_PLATFORM):
	// vcd or vsphere. Empty is read as vcd so a binary started by hand, without
	// the chart, keeps its old behaviour.
	//
	// A pool may omit spec.provider, in which case it means this platform; a
	// pool that names the other one is rejected with InvalidSpec instead of
	// failing later with "no cloud provider named ...", because the other
	// factory is not even registered.
	Platform string

	// VSphereFolderRoot is the vCenter folder boundary the installation was
	// configured with (VSPHERE_FOLDER_ROOT). It is checked here so a CR that
	// points outside the granted folder is rejected with a message that names
	// it, instead of failing on the first platform call. The provider checks
	// the resolved inventory path, which is the authority.
	VSphereFolderRoot string

	// PodName and PodNamespace identify this controller's Pod (downward API).
	// They let the last-worker guard refuse to delete the worker the pass
	// itself runs on.
	PodName      string
	PodNamespace string

	// BootstrapConfigMap is the installation-wide bootstrap policy
	// (NODESCALE_BOOTSTRAP_CONFIGMAP): one ConfigMap in PodNamespace whose
	// bootstrap.yaml key holds the defaults for NTP, the CA bundle, sysctls and
	// containerd. Empty means an installation without defaults, in which case
	// every pool must carry what it needs.
	BootstrapConfigMap string

	// ownNode caches the Node resolved from PodName, including an empty
	// result, so the guard costs one API call per process.
	ownNode *string
}

// +kubebuilder:rbac:groups=k8s-nodescale.github.io,resources=k8sworkerpools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=k8s-nodescale.github.io,resources=k8sworkerpools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=k8s-nodescale.github.io,resources=k8sworkerpools/finalizers,verbs=update
// +kubebuilder:rbac:groups=k8s-nodescale.github.io,resources=k8sworkerprofiles,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=k8s-nodescale.github.io,resources=k8sworkerprofiles/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=volumeattachments,verbs=get;list;watch
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

// Reconcile drives the worker pool towards spec.replicas.
//
// Observed state is rebuilt from vCD on every pass: VMs are adopted into the IP
// ledger before anything is created, so a lost or partially written status can
// never cause a duplicate address.
//
// The pass computes the whole observed state first and persists it with exactly
// one status write at the end. Two writes per pass would make the controller
// race against its own write: the second update carries the resourceVersion from
// before the first one and is rejected with "the object has been modified", so
// the status would churn forever and never converge.
func (r *WorkerPoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var pool infrav1.K8sWorkerPool
	if err := r.Get(ctx, req.NamespacedName, &pool); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := pool.DeepCopy()

	// A pool being deleted is not reconciled towards its spec: the finalizer
	// drains and removes every worker first, then releases the object.
	if !pool.DeletionTimestamp.IsZero() {
		res, err := r.reconcilePoolDeletion(ctx, &pool)
		// The final status write is expected to lose the object once the
		// finalizer is gone; that is not an error.
		if ferr := r.flush(ctx, before, &pool); ferr != nil && !apierrors.IsNotFound(ferr) {
			if apierrors.IsConflict(ferr) {
				// The cache was one revision behind (the delete request and the
				// status write race): the next pass recomputes from the server.
				logger.V(1).Info("status update conflicted during deletion, retrying",
					"pool", pool.Name)
				return ctrl.Result{Requeue: true}, nil
			}
			if err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, ferr
		}
		return res, err
	}

	res, err := r.reconcile(ctx, before, &pool)

	// Publish the platform capacity while the pass is still cheap: the page
	// needs it for the bars and the controller is the only thing that can ask
	// the platform. It is throttled inside.
	r.refreshCapacityStatus(ctx, &pool)

	// The write that closes the pass. A create may already have published its
	// progress (see scaleUp); this one records everything else.
	if ferr := r.flush(ctx, before, &pool); ferr != nil {
		if apierrors.IsConflict(ferr) {
			// Our cache was one revision behind. The next pass recomputes
			// everything from the server state, so this is not an error.
			logger.V(1).Info("status update conflicted, retrying on the next pass",
				"pool", pool.Name)
			return ctrl.Result{Requeue: true}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, ferr
	}
	return res, err
}

// reconcile computes the observed state and moves the pool towards the spec.
// It writes status only from scaleUp, which publishes a slot before and after
// a create that can take minutes (I-19); everything else is written by
// Reconcile once, after this returns.
func (r *WorkerPoolReconciler) reconcile(ctx context.Context, before, pool *infrav1.K8sWorkerPool) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// The finalizer is what turns "delete the CR" into "delete the workers".
	// It is added before anything is created, so a pool can never own a VM
	// without owning its own cleanup.
	if err := r.ensureFinalizer(ctx, pool); err != nil {
		r.setCondition(pool, metav1.ConditionFalse, "FinalizerFailed", err.Error())
		return ctrl.Result{}, err
	}

	bootstrapSpec := pool.Spec.Bootstrap
	if pool.Spec.ProfileRef != "" {
		prof, err := r.readProfile(ctx, pool.Spec.ProfileRef)
		if err != nil {
			r.setCondition(pool, metav1.ConditionFalse, "InvalidSpec", err.Error())
			return ctrl.Result{RequeueAfter: requeueInvalidSpec}, nil
		}
		bootstrapSpec = prof.Spec
	}
	if msg := r.validateSpecFor(ctx, pool, bootstrapSpec); msg != "" {
		r.setCondition(pool, metav1.ConditionFalse, "InvalidSpec", msg)
		logger.Info("worker pool spec is invalid", "reason", msg)
		return ctrl.Result{RequeueAfter: requeueInvalidSpec}, nil
	}

	prov, perr := r.platform(pool)
	if perr != nil {
		r.setCondition(pool, metav1.ConditionFalse, "CloudError", perr.Error())
		return ctrl.Result{}, perr
	}

	// List the whole pool and match by name prefix: VMs adopted from the
	// Terraform baseline have no controller metadata, and the pool is shared
	// with the masters and DVM.
	all, err := prov.ListWorkerVMs(ctx, nil)
	if err != nil {
		r.setCondition(pool, metav1.ConditionFalse, "CloudError", err.Error())
		return ctrl.Result{}, err
	}
	actual := ownedWorkerVMs(pool, all)

	alloc, err := ipam.New(toIPAMPlan(pool.Spec.IPPlan), toIPAMLedger(pool.Status.Ledger))
	if err != nil {
		r.setCondition(pool, metav1.ConditionFalse, "InvalidIPPlan", err.Error())
		return ctrl.Result{RequeueAfter: requeueInvalidSpec}, nil
	}

	// An address another VM in the pool's scope already answers on is not free,
	// even when that VM is not ours: the masters, the load balancers, the
	// deployment VM, a machine someone cloned by hand. The ledger cannot know
	// about a VM the pool did not adopt, so without this a wrong namePrefix
	// turns into a duplicate address.
	alloc.Block(foreignAddresses(actual, all)...)

	nodes, adopted, err := mergeNodes(pool, actual, alloc)
	if err != nil {
		r.setCondition(pool, metav1.ConditionFalse, "InvalidIPPlan", err.Error())
		return ctrl.Result{RequeueAfter: requeueInvalidSpec}, nil
	}

	// A worker whose VM disappeared outside the loop keeps its slot: the
	// address stays reserved and the entry stays in status.nodes with phase
	// Missing (or as Failed once AutoHeal gives up). Without this the replica
	// arithmetic would read the loss as a shortfall and silently provision a
	// successor under a new name, which is what 0.3.x did.
	nodes, err = r.mergeMissingSlots(pool, nodes, alloc)
	if err != nil {
		r.setCondition(pool, metav1.ConditionFalse, "InvalidIPPlan", err.Error())
		return ctrl.Result{RequeueAfter: requeueInvalidSpec}, nil
	}

	pool.Status.Nodes = nodes
	pool.Status.ObservedReplicas = int32(len(nodes))
	pool.Status.Ledger = toStatusLedger(alloc.Ledger())

	// Terraform's bootstrap workers carry no controller metadata and are
	// adopted on the first pass. Make the ownership transfer visible, and do
	// not remove one in the same pass it was adopted in: an outside
	// terraform apply must not turn into "the controller deleted a worker".
	for _, name := range adopted {
		logger.Info("adopted worker", "node", name, "pool", pool.Name)
		r.eventf(pool, corev1.EventTypeNormal, "WorkerAdopted",
			fmt.Sprintf("worker %s is owned by pool %s from now on", name, pool.Name))
	}

	// A worker built from another profile is not a reason to touch it by
	// itself, but it is a reason not to mix the pool: creating, removing,
	// healing or rolling a worker while the declarations differ would leave the
	// pool with two OS configurations and no record of which is intended. New
	// nodes are blocked until an operator starts the reconcile, which replaces
	// them one at a time in their own slots.
	profileName, profileRev, perr := r.profileIdentity(ctx, pool)
	if perr != nil {
		r.setCondition(pool, metav1.ConditionFalse, "InvalidSpec", perr.Error())
		return ctrl.Result{RequeueAfter: requeueInvalidSpec}, nil
	}
	seedAdoptedProfiles(pool, adopted, profileName, profileRev)
	drifted := driftedWorkers(pool.Status.Nodes, profileName, profileRev)
	if len(drifted) > 0 {
		// This branch returns before the readiness pass, so publish the phases
		// a live Node proves: without it a worker that is Ready in the cluster
		// keeps the Provisioning phase for as long as the drift lasts.
		r.publishLivePhases(ctx, pool)
		if !allowProfileReconcile(pool) {
			if profileReconcileRequested(pool) {
				// Refuse rather than queue: the request cannot run while the
				// gate is closed, and a request set with kubectl must not fire
				// silently later.
				r.clearProfileReconcileRequest(ctx, pool)
				r.eventf(pool, corev1.EventTypeWarning, "ProfileReconcileRefused",
					"profile reconcile was requested but spec.profileReconcile.allow is false; set it with kubectl to enable the action")
			}
			msg := fmt.Sprintf("%d of %d workers were built from a different profile; scaling, healing and rollouts are blocked, and profile reconcile is disabled for this pool (spec.profileReconcile.allow=false)",
				len(drifted), len(pool.Status.Nodes))
			r.setProfileCondition(pool, metav1.ConditionTrue, "ProfileMismatch", msg)
			r.setCondition(pool, metav1.ConditionFalse, "ProfileDrift", msg)
			r.eventf(pool, corev1.EventTypeWarning, "ProfileDrift", msg)
			if err := r.flush(ctx, before, pool); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: requeueProgressing}, nil
		}
		if target := profileReconcileTarget(pool); target != "" && target != profileName {
			// The operator approved replacing these workers for another
			// declaration. Carrying on would apply a change nobody confirmed.
			r.clearProfileReconcileRequest(ctx, pool)
			tm := fmt.Sprintf("the reconcile was approved for profile %q, but the pool now uses %q; nothing was replaced - start the reconcile again", target, profileName)
			r.setCondition(pool, metav1.ConditionFalse, "ProfileReconcileTargetChanged", tm)
			r.eventf(pool, corev1.EventTypeWarning, "ProfileReconcileTargetChanged", tm)
			if err := r.flush(ctx, before, pool); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: requeueProgressing}, nil
		}
		msg := fmt.Sprintf("%d of %d workers were built from a different profile; scaling, healing and rollouts are blocked until an operator starts the profile reconcile",
			len(drifted), len(pool.Status.Nodes))
		r.setProfileCondition(pool, metav1.ConditionTrue, "ProfileMismatch", msg)
		if profileReconcileRequested(pool) {
			handled, res, err := r.reconcileProfileStep(ctx, before, pool, alloc, prov, drifted, profileName, profileRev)
			if handled {
				if err != nil {
					logger.Error(err, "profile reconcile failed", "pool", pool.Name)
					r.setCondition(pool, metav1.ConditionFalse, "ProfileReconcileFailed", err.Error())
					return res, err
				}
				return res, nil
			}
		}
		r.setCondition(pool, metav1.ConditionFalse, "ProfileDrift", msg)
		r.eventf(pool, corev1.EventTypeWarning, "ProfileDrift", msg)
		if err := r.flush(ctx, before, pool); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: requeueProgressing}, nil
	}
	r.setProfileCondition(pool, metav1.ConditionFalse, "ProfileMatches",
		"every worker was built from the current profile")
	if profileReconcileRequested(pool) {
		r.clearProfileReconcileRequest(ctx, pool)
	}

	// A rollout owns the pool while it runs: taking a worker out of service
	// and removing another at the same time would spend the same disruption
	// budget twice.
	if rolloutBlocksRemoval(pool) {
		switch {
		case len(pool.Spec.ScaleDown.DeleteWorkers) > 0:
			msg := "scaleDown.deleteWorkers is paused: a rollout is in progress (RolloutInProgress)"
			r.setCondition(pool, metav1.ConditionFalse, "RolloutInProgress", msg)
			r.eventf(pool, corev1.EventTypeWarning, "RolloutInProgress", msg)
			return ctrl.Result{RequeueAfter: requeueProgressing}, nil
		case pool.Spec.Replicas < int32(len(pool.Status.Nodes)):
			msg := "scale-in is paused: a rollout is in progress (RolloutInProgress)"
			r.setCondition(pool, metav1.ConditionFalse, "RolloutInProgress", msg)
			r.eventf(pool, corev1.EventTypeWarning, "RolloutInProgress", msg)
			return ctrl.Result{RequeueAfter: requeueProgressing}, nil
		}
	}

	// A removal the operator no longer asks for is reverted before the deletion
	// pass: appendInFlightDeletions keeps a Draining worker alive
	// unconditionally, which would otherwise finish a removal that
	// spec.replicas has already taken back.
	if handled, res, err := r.reconcileWithdrawnDeletions(ctx, pool); handled {
		if err != nil {
			logger.Error(err, "could not revert a withdrawn removal", "pool", pool.Name)
			r.setCondition(pool, metav1.ConditionFalse, "ScaleDownFailed", err.Error())
			return res, err
		}
		return res, nil
	}

	// Named deletions (spec.scaleDown.deleteWorkers and the per-node
	// annotation) run before the replica arithmetic: deleting a specific
	// worker must not be read as a scale-up.
	deletionsHandled, deletionsRes, deletionsErr := r.reconcileDeletions(ctx, pool, alloc)
	if deletionsHandled {
		if deletionsErr != nil {
			logger.Error(deletionsErr, "worker deletion failed", "pool", pool.Name)
			r.setCondition(pool, metav1.ConditionFalse, "ScaleDownFailed", deletionsErr.Error())
			return deletionsRes, deletionsErr
		}
		return deletionsRes, nil
	}

	if handled, res, err := r.reconcileMissing(ctx, pool, alloc); handled {
		if err != nil {
			logger.Error(err, "AutoHeal failed", "pool", pool.Name)
			r.setCondition(pool, metav1.ConditionFalse, "AutoHealFailed", err.Error())
			return res, err
		}
		return res, nil
	}

	// A create that a restart interrupted leaves a powered-off VM with no Node
	// behind it. Finish it before the replica arithmetic reads the slot as
	// healthy; the watchdog would otherwise park it Failed (I-18).
	if handled, err := r.resumeInterruptedCreates(ctx, pool, alloc); handled {
		if err != nil {
			logger.Error(err, "could not resume an interrupted create", "pool", pool.Name)
			r.setCondition(pool, metav1.ConditionFalse, "CreateResumeFailed", err.Error())
			return ctrl.Result{}, err
		}
		// Same as above: a deletion message from an earlier pass must not
		// outlive the deletion.
		r.setCondition(pool, metav1.ConditionFalse, "Provisioning", fmt.Sprintf(
			"%d/%d workers Ready, finishing a worker create interrupted by a restart",
			readyWorkers(pool.Status.Nodes), pool.Spec.Replicas))
		return ctrl.Result{RequeueAfter: requeueProgressing}, nil
	}

	// A slot the capacity pre-flight parked is retried here, before the replica
	// arithmetic reads the queue as a shortfall.
	if handled, err := r.resumeQueuedCreates(ctx, before, pool, alloc); handled {
		if err != nil {
			logger.Error(err, "could not start a queued worker", "pool", pool.Name)
			r.setCondition(pool, metav1.ConditionFalse, "ScaleUpFailed", err.Error())
			return ctrl.Result{}, err
		}
		// This pass ends before the readiness evaluation, so it has to say
		// what it did: otherwise the condition keeps the previous pass's
		// message and reports a state the pool is no longer in.
		r.setCondition(pool, metav1.ConditionFalse, "NoResourceAvailable", fmt.Sprintf(
			"%d/%d workers Ready, %d worker(s) queued for vDC capacity",
			readyWorkers(pool.Status.Nodes), pool.Spec.Replicas,
			countPhase(pool.Status.Nodes, infrav1.NodePhaseQueued)))
		return ctrl.Result{RequeueAfter: requeueProgressing}, nil
	}

	desired := pool.Spec.Replicas
	switch {
	case desired > pool.Status.ObservedReplicas:
		ourCPU, ourMem := poolMeasured(actual)
		if err := r.scaleUp(ctx, before, pool, alloc, desired-pool.Status.ObservedReplicas, ourCPU, ourMem); err != nil {
			logger.Error(err, "scale up failed", "pool", pool.Name)
			r.setCondition(pool, metav1.ConditionFalse, "ScaleUpFailed", err.Error())
			return ctrl.Result{}, err
		}
	case desired < pool.Status.ObservedReplicas:
		handled, res, err := r.scaleDown(ctx, pool, alloc, pool.Status.ObservedReplicas-desired, adopted)
		if err != nil {
			logger.Error(err, "scale down failed", "pool", pool.Name)
			r.setCondition(pool, metav1.ConditionFalse, "ScaleDownFailed", err.Error())
			return res, err
		}
		if handled {
			return res, nil
		}
	}

	// The rollout runs after the replica arithmetic so a scale-up during a
	// roll is allowed; a scale-in is refused inside the rollout itself.
	if handled, res, err := r.reconcileRollout(ctx, pool, alloc); handled {
		if err != nil {
			logger.Error(err, "rollout failed", "pool", pool.Name)
			r.setCondition(pool, metav1.ConditionFalse, "RolloutFailed", err.Error())
			return res, err
		}
		return res, nil
	}

	if err := r.refreshReadiness(ctx, pool); err != nil {
		r.setCondition(pool, metav1.ConditionFalse, "NodeReadinessUnknown", err.Error())
		return ctrl.Result{RequeueAfter: requeueProgressing}, nil
	}

	condStatus, reason, msg := evaluatePoolCondition(pool)
	r.setCondition(pool, condStatus, reason, msg)

	if err := r.applyNodeAttributes(ctx, pool); err != nil {
		r.setCondition(pool, metav1.ConditionFalse, "NodePatchFailed", err.Error())
		return ctrl.Result{}, err
	}

	requeue := requeueConverged
	if condStatus != metav1.ConditionTrue {
		requeue = requeueProgressing
	}
	// A removal the guard refused is the last word on this pass's condition:
	// the readiness evaluation above would otherwise report the pool as
	// converged and hide a request that is still waiting for a human.
	var refused removalRefused
	if errors.As(deletionsErr, &refused) {
		r.setCondition(pool, metav1.ConditionFalse, refused.reason, refused.msg)
		requeue = requeueProgressing
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// refreshReadiness maps the actual Kubernetes Nodes onto status.nodes.
// ensureIngressPool puts a worker that has just become Ready into the ingress
// pool. Creation does not do it on purpose: a clone is not a pool member until
// its kubelet serves the node port. An absent or unsupported pool is fine (the
// pool is optional), but a rejected update is reported so a Ready worker is not
// silently left out of the load balancer.
func (r *WorkerPoolReconciler) ensureIngressPool(ctx context.Context, pool *infrav1.K8sWorkerPool, st *infrav1.WorkerNodeStatus) {
	if pool.Spec.IngressPool.Name == "" || st.IP == "" {
		return
	}
	m, merr := r.membership(pool)
	if merr != nil {
		log.FromContext(ctx).Error(merr, "resolve the ingress pool provider", "worker", st.Name, "ip", st.IP)
		r.eventf(pool, corev1.EventTypeWarning, "IngressPoolFailed",
			fmt.Sprintf("worker %s (%s) is Ready but the ingress pool could not be resolved: %v", st.Name, st.IP, merr))
		return
	}
	if m == nil {
		return
	}
	if err := m.AddPoolMember(ctx, toPoolRef(pool), st.IP); err != nil {
		if errors.Is(err, cloud.ErrPoolNotConfigured) {
			return
		}
		log.FromContext(ctx).Error(err, "add the worker to the ingress pool", "worker", st.Name, "ip", st.IP)
		r.eventf(pool, corev1.EventTypeWarning, "IngressPoolFailed",
			fmt.Sprintf("worker %s (%s) is Ready but not in the ingress pool: %v", st.Name, st.IP, err))
		return
	}
	r.eventf(pool, corev1.EventTypeNormal, "IngressPoolMember",
		fmt.Sprintf("worker %s (%s) added to the ingress pool", st.Name, st.IP))
}

func (r *WorkerPoolReconciler) refreshReadiness(ctx context.Context, pool *infrav1.K8sWorkerPool) error {
	nodes, err := r.Kube.ListNodes(ctx)
	if err != nil {
		return err
	}
	// kubelet registers Node names in lower case, while VM names keep the
	// configured prefix case, so match case-insensitively.
	byName := make(map[string]kube.NodeInfo, len(nodes))
	for _, n := range nodes {
		byName[strings.ToLower(n.Name)] = n
	}

	for i := range pool.Status.Nodes {
		st := &pool.Status.Nodes[i]
		// A worker that is being deleted keeps its phase: overwriting it with
		// Ready would restart the drain on every pass. A Missing or a parked
		// Failed slot has no VM to ask, and its phase is the report itself.
		if st.DeleteStartedAt != nil || st.Phase == infrav1.NodePhaseMissing ||
			st.Phase == infrav1.NodePhaseQueued || st.Resize != nil {
			continue
		}
		if st.ProviderID == "" && st.Phase == infrav1.NodePhaseFailed {
			continue
		}
		info, ok := byName[strings.ToLower(st.Name)]
		if ok {
			// Remember the real Node object name: status.name is the vCD name,
			// kubelet registers the Node in lower case.
			st.NodeName = info.Name
		}
		switch {
		case !ok && st.NodeName != "" && st.ProviderID != "":
			// The VM is alive but its Node object is gone: kubelet lost its
			// registration (stopped, certificates rotated away, or the Node was
			// deleted by hand). Only a reboot repairs that; Notify reports it
			// and leaves the worker alone.
			st.K8sReady = false
			st.Phase = infrav1.NodePhaseJoining
			st.Message = "lost its Node registration; the VM is still running"
			if policyFor(pool) == infrav1.ReconciliationAutoHeal {
				r.healLostNode(ctx, pool, st)
			}
		case !ok:
			// The VM exists but no Node has registered yet. The clock starts
			// on the first pass that sees this state, so a stuck cloud-init is
			// bounded by spec.provisioning.timeout instead of waiting forever.
			if st.ProvisioningStartedAt == nil {
				now := metav1.Now()
				st.ProvisioningStartedAt = &now
			}
			if st.Phase == infrav1.NodePhaseFailed {
				// Already parked by the watchdog: keep the report and the VM.
				// A late registration is still picked up by the ok branches.
				st.K8sReady = false
				break
			}
			// A slow guest must not find its token expired by the time it
			// reaches kubeadm join.
			r.renewBootstrapToken(ctx, pool, st)
			elapsed := time.Since(st.ProvisioningStartedAt.Time)
			if budget := provisioningTimeout(pool); elapsed >= budget {
				st.Phase = infrav1.NodePhaseFailed
				st.K8sReady = false
				st.Message = fmt.Sprintf("VM has run for %s without a Kubernetes Node (spec.provisioning.timeout=%s); the VM is kept for inspection",
					elapsed.Round(time.Minute), budget)
				r.eventf(pool, corev1.EventTypeWarning, "WorkerProvisioningTimeout",
					fmt.Sprintf("worker %s (%s): %s", st.Name, st.IP, st.Message))
				break
			}
			st.Phase = infrav1.NodePhaseProvisioning
			st.K8sReady = false
			st.Message = "waiting for the node to register"
		case info.Ready:
			becameReady := st.Phase != infrav1.NodePhaseReady
			st.Phase = infrav1.NodePhaseReady
			st.K8sReady = true
			st.Message = ""
			// A worker that came back is a healthy slot again: the AutoHeal
			// budget starts over.
			st.HealAttempts = 0
			st.HealLastAttempt = nil
			st.ProvisioningStartedAt = nil
			// The guest has joined: its token is a live credential for a node
			// that no longer needs one.
			r.revokeBootstrapToken(ctx, st)
			if info.KubeletVersion != "" {
				st.KubeletVersion = info.KubeletVersion
			}
			if becameReady {
				r.ensureIngressPool(ctx, pool, st)
			}
		default:
			// The Node exists but is not Ready. The clock bounds this state the
			// same way it bounds a VM that never registered: without it a NotReady
			// worker has no timer at all, and since a converging worker is not
			// deletable from the page (earlier work, 2026-11-20), nothing could
			// ever end it.
			wasJoining := st.Phase == infrav1.NodePhaseJoining
			st.Phase = infrav1.NodePhaseJoining
			st.K8sReady = false
			st.Message = "node registered, waiting for Ready"
			if !wasJoining || st.ProvisioningStartedAt == nil {
				now := metav1.Now()
				st.ProvisioningStartedAt = &now
			}
			if budget := provisioningTimeout(pool); time.Since(st.ProvisioningStartedAt.Time) >= budget {
				st.Phase = infrav1.NodePhaseFailed
				st.Message = fmt.Sprintf(
					"the Node has been registered but not Ready for %s (spec.provisioning.timeout=%s); the VM is kept for inspection",
					time.Since(st.ProvisioningStartedAt.Time).Round(time.Minute), budget)
				r.eventf(pool, corev1.EventTypeWarning, "WorkerNotReadyTimeout",
					fmt.Sprintf("worker %s: %s", st.Name, st.Message))
				break
			}
			r.renewBootstrapToken(ctx, pool, st)
		}
		if !ok {
			continue
		}
		// The Node is the source of truth for resources as soon as kubelet has
		// registered it, Ready or not. mergeNodes only fills these fields while
		// no Node exists, so the two paths cannot flip the value every pass.
		if info.CPU > 0 {
			st.CPU = int32((info.CPU + 999) / 1000) // millicores -> cores, rounded up
		}
		if info.MemoryBytes > 0 {
			st.MemoryMB = int32(info.MemoryBytes / (1024 * 1024))
		}
	}
	return nil
}

// readyWorkers counts the slots whose node is Ready, the same way
// evaluatePoolCondition does.
func readyWorkers(nodes []infrav1.WorkerNodeStatus) int32 {
	return countPhase(nodes, infrav1.NodePhaseReady)
}

// countPhase is how many slots are in one phase, for the progress messages a
// pass writes when it returns before the readiness evaluation.
func countPhase(nodes []infrav1.WorkerNodeStatus, phase infrav1.NodePhase) int32 {
	var n int32
	for i := range nodes {
		if nodes[i].Phase == phase {
			n++
		}
	}
	return n
}

// evaluatePoolCondition makes Ready mean "the requested workers are Ready",
// not "the last API calls succeeded".
func evaluatePoolCondition(pool *infrav1.K8sWorkerPool) (metav1.ConditionStatus, string, string) {
	desired := pool.Spec.Replicas
	var ready int32
	var missing, failed, queued []string
	queuedMessage := ""
	for _, n := range pool.Status.Nodes {
		switch n.Phase {
		case infrav1.NodePhaseReady:
			ready++
		case infrav1.NodePhaseMissing:
			missing = append(missing, fmt.Sprintf("%s (%s)", n.Name, n.IP))
		case infrav1.NodePhaseFailed:
			failed = append(failed, fmt.Sprintf("%s (%s)", n.Name, n.IP))
		case infrav1.NodePhaseQueued:
			queued = append(queued, fmt.Sprintf("%s (%s)", n.Name, n.IP))
			if queuedMessage == "" {
				queuedMessage = n.Message
			}
		}
	}
	switch {
	case len(missing) > 0:
		// A slot whose VM disappeared is never "just progressing": name what is
		// gone, so an operator can recreate or write it off.
		return metav1.ConditionFalse, "WorkerMissing",
			fmt.Sprintf("%d worker(s) missing from vCD: %s", len(missing), strings.Join(missing, ", "))
	case len(failed) > 0:
		// A parked worker is not "still converging": name it so the operator
		// sees the slot that needs a decision.
		return metav1.ConditionFalse, "WorkerFailed",
			fmt.Sprintf("%d worker(s) parked as Failed: %s", len(failed), strings.Join(failed, ", "))
	case len(queued) > 0:
		// The request is accepted but the vDC has no room for it. The slots
		// are reserved and retried; the reason carries the numbers so an
		// operator knows what to grow.
		msg := fmt.Sprintf("%d worker(s) queued for vDC capacity: %s", len(queued), strings.Join(queued, ", "))
		if queuedMessage != "" {
			msg += " (" + queuedMessage + ")"
		}
		return metav1.ConditionFalse, "NoResourceAvailable", msg
	case pool.Status.Rollout.Phase == infrav1.RolloutPhaseProgressing:
		// A worker being replaced or resized keeps Ready=1 for most of the roll
		// (it is drained, then stopped), so counting Ready alone called the pool
		// "Converged" while status.rollout said Progressing. The two must agree.
		msg := fmt.Sprintf("%d/%d workers Ready, rollout in progress", ready, desired)
		if w := pool.Status.Rollout.CurrentWorker; w != "" {
			msg += " (" + w + ")"
		}
		return metav1.ConditionFalse, "RollingOut", msg
	case pool.Status.ObservedReplicas != desired:
		return metav1.ConditionFalse, "Scaling",
			fmt.Sprintf("desired=%d observed=%d ready=%d", desired, pool.Status.ObservedReplicas, ready)
	case ready != desired:
		return metav1.ConditionFalse, "Progressing",
			fmt.Sprintf("%d/%d workers Ready", ready, desired)
	default:
		return metav1.ConditionTrue, "Converged",
			fmt.Sprintf("%d/%d workers Ready", ready, desired)
	}
}

// applyNodeAttributes applies spec.join.labels and spec.join.taints to every
// Ready node. Names are lower-cased because that is how kubelet registers them.
func (r *WorkerPoolReconciler) applyNodeAttributes(ctx context.Context, pool *infrav1.K8sWorkerPool) error {
	var taints []corev1.Taint
	if len(pool.Spec.Join.Taints) > 0 {
		parsed, err := parseTaints(pool.Spec.Join.Taints)
		if err != nil {
			return err
		}
		taints = parsed
	}
	if len(pool.Spec.Join.Labels) == 0 && len(taints) == 0 {
		return nil
	}
	for _, n := range pool.Status.Nodes {
		if n.Phase != infrav1.NodePhaseReady {
			continue
		}
		name := strings.ToLower(n.Name)
		if len(pool.Spec.Join.Labels) > 0 {
			if err := r.Kube.SetLabels(ctx, name, pool.Spec.Join.Labels); err != nil {
				return fmt.Errorf("set labels on %s: %w", name, err)
			}
		}
		if len(taints) > 0 {
			if err := r.Kube.SetTaints(ctx, name, taints); err != nil {
				return fmt.Errorf("set taints on %s: %w", name, err)
			}
		}
	}
	return nil
}

// parseTaints accepts the kubectl notation key[=value]:Effect.
func parseTaints(in []string) ([]corev1.Taint, error) {
	out := make([]corev1.Taint, 0, len(in))
	for _, raw := range in {
		spec := strings.TrimSpace(raw)
		if spec == "" {
			continue
		}
		i := strings.LastIndex(spec, ":")
		if i < 0 {
			return nil, fmt.Errorf("taint %q must end with :Effect", raw)
		}
		effect := corev1.TaintEffect(spec[i+1:])
		spec = spec[:i]
		switch effect {
		case corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute:
		default:
			return nil, fmt.Errorf("taint %q has invalid effect %q", raw, effect)
		}

		key, value := spec, ""
		if j := strings.Index(spec, "="); j >= 0 {
			key, value = spec[:j], spec[j+1:]
		}
		if errs := utilvalidation.IsQualifiedName(key); len(errs) > 0 {
			return nil, fmt.Errorf("taint %q has an invalid key: %s", raw, strings.Join(errs, "; "))
		}
		if value != "" {
			if errs := utilvalidation.IsValidLabelValue(value); len(errs) > 0 {
				return nil, fmt.Errorf("taint %q has an invalid value: %s", raw, strings.Join(errs, "; "))
			}
		}
		out = append(out, corev1.Taint{Key: key, Value: value, Effect: effect})
	}
	return out, nil
}

// flush writes status only when it changed. Writing an identical status would
// bump resourceVersion and re-trigger the reconcile loop.
func (r *WorkerPoolReconciler) flush(ctx context.Context, before, pool *infrav1.K8sWorkerPool) error {
	if reflect.DeepEqual(before.Spec, pool.Spec) {
		if reflect.DeepEqual(before.Status, pool.Status) {
			return nil
		}
		return r.Status().Update(ctx, pool)
	}

	// A completed named deletion prunes spec.scaleDown.deleteWorkers and
	// decrements spec.replicas. Merge patches carry no resourceVersion for an
	// unchanged object, so the spec write cannot conflict with the status
	// write that follows it.
	computed := pool.DeepCopy()
	spec := pool.DeepCopy()
	if err := r.Patch(ctx, spec, client.MergeFrom(before.DeepCopy())); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	computed.ResourceVersion = spec.ResourceVersion
	if reflect.DeepEqual(before.Status, computed.Status) {
		return nil
	}
	return r.Status().Update(ctx, computed)
}

func (r *WorkerPoolReconciler) setCondition(pool *infrav1.K8sWorkerPool, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: pool.Generation,
	})
}

// platform returns the provider for this pool, bound to its placement. The
// factory is the only thing the reconciler knows about the platform, so a pool
// that names another implementation is served by that implementation.
func (r *WorkerPoolReconciler) platform(pool *infrav1.K8sWorkerPool) (cloud.Provider, error) {
	spec := pool.Spec.Bootstrap
	if pool.Spec.ProfileRef != "" {
		prof, err := r.readProfile(context.Background(), pool.Spec.ProfileRef)
		if err != nil {
			return nil, err
		}
		spec = prof.Spec
	}
	return r.Cloud.For(placementForSpec(pool, r.installationPlatform(), spec))
}

// installationPlatform is the platform this installation serves. An empty
// value is read as vcd so a binary started by hand behaves as it did before
// the platform became an installation property.
func (r *WorkerPoolReconciler) installationPlatform() string {
	if p := strings.ToLower(strings.TrimSpace(r.Platform)); p != "" {
		return p
	}
	return cloud.ProviderVCD
}

// membership returns the load-balancer half of the pool's provider. It is nil
// when the platform has no pool the controller can address, and callers then
// leave membership to the operator.
func (r *WorkerPoolReconciler) membership(pool *infrav1.K8sWorkerPool) (cloud.PoolMembership, error) {
	prov, err := r.platform(pool)
	if err != nil {
		return nil, err
	}
	m, _ := prov.(cloud.PoolMembership)
	return m, nil
}

// placementFor maps a pool's CR onto the provider-neutral placement the factory
// takes. An empty spec.provider means the platform this installation serves,
// which is also what validateSpec enforces.
func placementFor(pool *infrav1.K8sWorkerPool, platform string) cloud.Placement {
	return placementForSpec(pool, platform, pool.Spec.Bootstrap)
}

// placementForSpec is placementFor with the OS declaration made explicit: a
// pool that references a profile takes the NIC name and resolvers from the
// profile, and the guest network document the provider renders must agree with
// the user-data.
func placementForSpec(pool *infrav1.K8sWorkerPool, platform string, spec infrav1.BootstrapConfig) cloud.Placement {
	pl := cloud.Placement{Provider: strings.ToLower(strings.TrimSpace(pool.Spec.Provider))}
	if pl.Provider == "" {
		pl.Provider = platform
	}
	if v := pool.Spec.VCD; v != nil {
		pl.VCD = &cloud.VCDPlacement{
			Org:        v.Org,
			VDC:        v.VDC,
			VApp:       v.VApp,
			OrgNetwork: v.OrgNetwork,
			Catalog:    v.Catalog,
			CatalogOrg: v.CatalogOrg,
		}
	}
	if v := pool.Spec.VSphere; v != nil {
		// The guest network is derived the same way the renderer derives it:
		// the gateway is spec.ipPlan.gateway when set and the first host of the
		// subnet otherwise, and the prefix is the one that subnet declares, so
		// the placement cannot disagree with the user-data the guest is given.
		// The interface name and the resolvers are the bootstrap ones, shared
		// with vCD.
		prefix, _ := strconv.Atoi(cidrPrefix(pool.Spec.IPPlan.CIDR))
		pl.VSphere = &cloud.VSpherePlacement{
			Datacenter:   v.Datacenter,
			Cluster:      v.Cluster,
			ResourcePool: v.ResourcePool,
			Datastore:    v.Datastore,
			Network:      v.Network,
			Folder:       v.Folder,
			Host:         v.Host,
			NICName:      spec.NICName,
			Gateway:      poolGatewayIP(pool.Spec.IPPlan),
			DNSServers:   spec.DNS,
			PrefixLen:    prefix,
		}
	}
	return pl
}

// validateSpec rejects values the controller would otherwise silently ignore
// (org/vdc come from the process environment) or that cannot produce a working
// worker (no template, no join endpoint).
func (r *WorkerPoolReconciler) validateSpec(pool *infrav1.K8sWorkerPool) string {
	return r.validateSpecFor(context.Background(), pool, pool.Spec.Bootstrap)
}

// validateSpecFor checks the OS declaration the pool actually uses: its inline
// bootstrap or the profile it references.
func (r *WorkerPoolReconciler) validateSpecFor(ctx context.Context, pool *infrav1.K8sWorkerPool, spec infrav1.BootstrapConfig) string {
	switch {
	case strings.TrimSpace(pool.Spec.NamePrefix) == "":
		return "spec.namePrefix is required"
	case strings.TrimSpace(spec.OSUser) == "" && len(spec.Users) == 0:
		return "spec.bootstrap.osUser or spec.bootstrap.users is required"
	case strings.TrimSpace(spec.K8sMinorRepo) == "":
		return "spec.bootstrap.k8sMinorRepo is required"
	case strings.TrimSpace(pool.Spec.Flavor.Template) == "":
		return "spec.flavor.template is required"
	case strings.TrimSpace(pool.Spec.Join.Endpoint) == "":
		return "spec.join.endpoint is required"
	}
	if msg := validateGuestPolicy(spec); msg != "" {
		return msg
	}
	platform := r.installationPlatform()
	if p := strings.ToLower(strings.TrimSpace(pool.Spec.Provider)); p != "" && p != platform {
		return fmt.Sprintf("spec.provider %q does not match the platform of this installation (%s): the platform is chosen when the controller is installed and never per pool, so a second platform needs a second installation", pool.Spec.Provider, platform)
	}
	switch platform {
	case cloud.ProviderVCD:
		switch {
		case pool.Spec.VCD == nil:
			return "spec.vcd is required on a vcd installation"
		case strings.TrimSpace(pool.Spec.VCD.VApp) == "":
			return "spec.vcd.vapp is required"
		case strings.TrimSpace(pool.Spec.VCD.OrgNetwork) == "":
			return "spec.vcd.orgNetwork is required"
		}
		if r.Org != "" && pool.Spec.VCD.Org != "" && !strings.EqualFold(r.Org, pool.Spec.VCD.Org) {
			return fmt.Sprintf("spec.vcd.org %q does not match the controller org %q (VCD_ORG)", pool.Spec.VCD.Org, r.Org)
		}
		if r.VDC != "" && pool.Spec.VCD.VDC != "" && !strings.EqualFold(r.VDC, pool.Spec.VCD.VDC) {
			return fmt.Sprintf("spec.vcd.vdc %q does not match the controller VDC %q (VCD_VDC)", pool.Spec.VCD.VDC, r.VDC)
		}
	case cloud.ProviderVSphere:
		v := pool.Spec.VSphere
		switch {
		case v == nil:
			return "spec.vsphere is required on a vsphere installation"
		case strings.TrimSpace(v.Datacenter) == "":
			return "spec.vsphere.datacenter is required: the datacenter is part of the pool's placement"
		case strings.TrimSpace(v.Cluster) == "":
			return "spec.vsphere.cluster is required"
		case strings.TrimSpace(v.Folder) == "":
			return "spec.vsphere.folder is required"
		case strings.TrimSpace(v.Datastore) == "":
			return "spec.vsphere.datastore is required"
		case strings.TrimSpace(v.Network) == "":
			return "spec.vsphere.network is required"
		}
		if root := strings.TrimSpace(r.VSphereFolderRoot); root != "" {
			folder := normalizeVSphereFolder(v.Datacenter, v.Folder)
			rootPath := normalizeVSphereFolder(v.Datacenter, root)
			if folder != rootPath && !strings.HasPrefix(folder, rootPath+"/") {
				return fmt.Sprintf("spec.vsphere.folder %q is outside the allowed root %q (VSPHERE_FOLDER_ROOT)", v.Folder, root)
			}
		}
	default:
		return fmt.Sprintf("this installation runs platform %q, which is not supported (vcd, vsphere)", platform)
	}
	if msg := validateIPWindow(pool.Spec.IPPlan); msg != "" {
		return msg
	}
	if pool.Spec.ScaleDown.AllowLastWorker && pool.Spec.ScaleDown.MinReplicas > 0 {
		return "spec.scaleDown.allowLastWorker requires spec.scaleDown.minReplicas: 0: the flag could never be honoured while the floor is higher"
	}
	for k, v := range pool.Spec.Join.Labels {
		if errs := utilvalidation.IsQualifiedName(k); len(errs) > 0 {
			return fmt.Sprintf("spec.join.labels key %q is invalid: %s", k, strings.Join(errs, "; "))
		}
		if errs := utilvalidation.IsValidLabelValue(v); len(errs) > 0 {
			return fmt.Sprintf("spec.join.labels value %q for %q is invalid: %s", v, k, strings.Join(errs, "; "))
		}
	}
	if _, err := parseTaints(pool.Spec.Join.Taints); err != nil {
		return err.Error()
	}
	return ""
}

// normalizeVSphereFolder reduces a folder to the path below the datacenter
// VM folder, so spec.vsphere.folder written as "HUB/dev", "/HUB/dev",
// "vm/HUB/dev" or "/DC/vm/HUB/dev" all compare the same way.
func normalizeVSphereFolder(dc, folder string) string {
	rel := strings.TrimSpace(folder)
	rel = strings.TrimPrefix(rel, "/")
	if dc = strings.TrimSpace(dc); dc != "" {
		rel = strings.TrimPrefix(rel, dc+"/vm/")
	}
	rel = strings.TrimPrefix(rel, "vm/")
	return strings.Trim(rel, "/")
}

// validateIPWindow checks that the window is usable and fits the network. It is
// a per-object check: whether the window overlaps another pool's is the job of
// the admission webhook, because that needs the other objects.
//
// The arithmetic - vm_ip_offset, the gateway, the named offsets - lives in the
// allocator, so the condition an operator sees names the same numbers New will
// enforce.
func validateIPWindow(plan infrav1.IPPlan) string {
	if plan.NodeCount < 1 {
		return fmt.Sprintf("spec.ipPlan.nodeCount %d must be at least 1: a pool without a window would take the whole network", plan.NodeCount)
	}
	_, network, err := net.ParseCIDR(plan.CIDR)
	if err != nil {
		return fmt.Sprintf("spec.ipPlan.cidr %q is not a CIDR: %v", plan.CIDR, err)
	}
	if ones, bits := network.Mask.Size(); bits != 32 {
		return fmt.Sprintf("spec.ipPlan.cidr %q is not IPv4", plan.CIDR)
	} else if ones > 30 {
		return fmt.Sprintf("spec.ipPlan.cidr %q is too small for a pool", plan.CIDR)
	}
	if err := ipam.Validate(toIPAMPlan(plan)); err != nil {
		return "spec.ipPlan: " + err.Error()
	}
	return ""
}

// mergeNodes rebuilds status.nodes from the VMs that actually exist and adopts
// their addresses into the ledger. Per-node phase and Kubernetes readiness are
// carried over by name.
func mergeNodes(pool *infrav1.K8sWorkerPool, vms []cloud.VM, alloc *ipam.Allocator) ([]infrav1.WorkerNodeStatus, []string, error) {
	previous := make(map[string]infrav1.WorkerNodeStatus, len(pool.Status.Nodes))
	for _, n := range pool.Status.Nodes {
		previous[n.Name] = n
	}

	var adopted []string
	out := make([]infrav1.WorkerNodeStatus, 0, len(vms))
	for _, vm := range vms {
		node, known := previous[vm.Name]
		if !known {
			// No status entry for this VM: a Terraform bootstrap worker on the
			// first pass, or a VM somebody created by hand. It is adopted into
			// the pool instead of being a VM the pool reports on but cannot
			// remove.
			adopted = append(adopted, vm.Name)
		}
		node.Name = vm.Name
		if vm.IP != "" {
			if err := alloc.Adopt(vm.IP); err != nil {
				return nil, nil, fmt.Errorf("VM %q: %w", vm.Name, err)
			}
			node.IP = vm.IP
		}
		node.ProviderID = vm.ID
		if node.Phase == "" {
			node.Phase = infrav1.NodePhaseProvisioning
		}
		// CPU and memory have two sources: the vCD flavor and the Node
		// allocatable. The Node wins as soon as kubelet has registered (see
		// refreshReadiness), and the flavor only fills the gap before that.
		// Overwriting unconditionally here would make both paths flip the
		// value on every pass (8192 MB flavor vs 7841 MiB allocatable) and
		// the status would never converge.
		if node.CPU == 0 && vm.CPU > 0 {
			node.CPU = vm.CPU
		}
		if node.MemoryMB == 0 && vm.MemoryMB > 0 {
			node.MemoryMB = vm.MemoryMB
		}
		if vm.DiskGB > 0 {
			node.DiskGB = vm.DiskGB
		}
		// What the VM actually runs with; spec.flavor is the desired side. A VM
		// resized or re-cloned by hand is noticed by the same comparison the
		// rollout uses, template included.
		node.Flavor = flavorOf(vm)
		out = append(out, node)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, adopted, nil
}

// scaleUp provisions n workers. The ledger is kept in memory and persisted by
// the single status write at the end of the pass; a crash in between is
// harmless because the next pass adopts the VMs that exist in vCD again. If a
// create fails, the address is kept reserved only when the VM still exists in
// vCD; otherwise it is released for reuse.
func (r *WorkerPoolReconciler) scaleUp(ctx context.Context, before, pool *infrav1.K8sWorkerPool, alloc *ipam.Allocator, n int32, ourCPUMHz, ourMemoryMB int64) error {
	logger := log.FromContext(ctx)

	profileName, profileRev, perr := r.profileIdentity(ctx, pool)
	if perr != nil {
		return perr
	}

	for i := int32(0); i < n; i++ {
		// A create that cannot fit fails in vCD halfway through (after the
		// clone, on a disk grow or on the power-on) and is retried every
		// pass. Park the rest of the request instead: the slots keep their
		// name and address and resumeQueuedCreates starts them once the vDC
		// has room.
		//
		// The check charges this pass's own admissions, not just the one worker
		// about to be created. The platform reports what the hosts *measure*,
		// while the pre-flight charges a nominal amount per worker, so a VM
		// admitted a second ago has not moved the free figure yet: four one-worker
		// checks against the same free MHz would all pass, which is how a request
		// for four workers was created in full while the page said two fit
		// (2026-11-20). batchRequest counts them.
		// capacityAllowsBatch decides how many charges apply: on an entitlement
		// platform every worker the pool has, otherwise this pass's admissions.
		if ok, why := r.capacityAllowsBatch(ctx, pool, workerCapacityRequest(pool, pool.Status.Nodes),
			1+inFlight(pool.Status.Nodes), ourCPUMHz, ourMemoryMB); !ok {
			if err := r.queueSlots(ctx, pool, alloc, n-i, why); err != nil {
				return err
			}
			r.eventf(pool, corev1.EventTypeWarning, "WorkerQueued",
				fmt.Sprintf("%d worker(s) are queued: %s", n-i, why))
			return nil
		}

		ip, err := alloc.Allocate()
		if err != nil {
			return err
		}
		ordinal, err := alloc.Ordinal(ip)
		if err != nil {
			_ = alloc.Free(ip)
			return err
		}
		name := workerName(pool.Spec.NamePrefix, ordinal)

		// The slot is written before the VM exists, so a create that takes
		// minutes is visible instead of the pool reporting nothing until the
		// pass ends (I-19). A crash between this write and the VM is harmless:
		// the slot is reserved, and AutoHeal recreates it.
		now := metav1.Now()
		pool.Status.Nodes = append(pool.Status.Nodes, infrav1.WorkerNodeStatus{
			Name:                  name,
			IP:                    ip,
			Phase:                 infrav1.NodePhaseProvisioning,
			ProvisioningStartedAt: &now,
			Message:               "creating the VM",
			Profile:               profileName,
			ProfileRevision:       profileRev,
			CPU:                   pool.Spec.Flavor.CPUs,
			MemoryMB:              pool.Spec.Flavor.MemoryMB,
			Flavor: &infrav1.FlavorStatus{
				CPUs:     pool.Spec.Flavor.CPUs,
				MemoryMB: pool.Spec.Flavor.MemoryMB,
				OSDiskGB: pool.Spec.Flavor.OSDiskGB,
				Template: pool.Spec.Flavor.Template,
			},
		})
		pool.Status.ObservedReplicas = int32(len(pool.Status.Nodes))
		pool.Status.Ledger = toStatusLedger(alloc.Ledger())
		// The condition goes out with the slot, not at the end of the pass: a
		// clone takes minutes, and until this line the published status still
		// read "Converged N/N" from the pass before the scale-up (seen live on
		// vSphere: desired=2, observed=2, message "1/1 workers Ready").
		r.setCondition(pool, metav1.ConditionFalse, "Provisioning", fmt.Sprintf(
			"%d/%d workers Ready, creating %s",
			readyWorkers(pool.Status.Nodes), pool.Spec.Replicas, name))
		if err := r.flush(ctx, before, pool); err != nil {
			return err
		}

		vm, tokID, err := r.createWorker(ctx, pool, alloc, name, ip)
		if err != nil {
			// The placeholder must not survive a failed create: it has no VM
			// and would read as a Missing slot.
			pool.Status.Nodes = pool.Status.Nodes[:len(pool.Status.Nodes)-1]
			pool.Status.ObservedReplicas = int32(len(pool.Status.Nodes))
			pool.Status.Ledger = toStatusLedger(alloc.Ledger())
			return err
		}

		cpu, memMB := vm.CPU, vm.MemoryMB
		if cpu == 0 {
			cpu = pool.Spec.Flavor.CPUs
		}
		if memMB == 0 {
			memMB = pool.Spec.Flavor.MemoryMB
		}
		st := &pool.Status.Nodes[len(pool.Status.Nodes)-1]
		st.ProviderID = vm.ID
		st.Phase = infrav1.NodePhaseProvisioning
		st.Message = ""
		st.CPU = cpu
		st.MemoryMB = memMB
		st.DiskGB = vm.DiskGB
		st.Flavor = flavorOf(vm)
		st.BootstrapTokenID = tokID
		pool.Status.Ledger = toStatusLedger(alloc.Ledger())
		// Persist the VM id as soon as it exists: a restart after this point
		// adopts the VM instead of creating a second one.
		if err := r.flush(ctx, before, pool); err != nil {
			return err
		}
		logger.Info("created worker", "node", name, "ip", ip, "providerID", vm.ID)
	}
	return nil
}

// resumeInterruptedCreates finishes a create the controller did not reach the
// end of. A restart in the middle of CreateVM leaves a VM the controller made
// powered off, with no Node behind it and no bootstrap token recorded for it
// (I-18). Nothing else would ever start it, so the create is simply run again:
// CreateVM converges on the existing VM and every step is idempotent. A VM that
// is powered on had reached the last step of its create and is left alone, and
// so is anything the controller did not create itself.
func (r *WorkerPoolReconciler) resumeInterruptedCreates(ctx context.Context, pool *infrav1.K8sWorkerPool, alloc *ipam.Allocator) (bool, error) {
	logger := log.FromContext(ctx)
	prov, perr := r.platform(pool)
	if perr != nil {
		return false, perr
	}

	for i := range pool.Status.Nodes {
		n := &pool.Status.Nodes[i]
		if n.ProviderID == "" || n.Phase != infrav1.NodePhaseProvisioning ||
			n.Resize != nil || n.DeleteStartedAt != nil || n.NodeName != "" ||
			n.BootstrapTokenID != "" {
			continue
		}
		vm, err := prov.GetVM(ctx, n.ProviderID)
		if err != nil {
			if errors.Is(err, cloud.ErrVMNotFound) {
				// mergeMissingSlots and AutoHeal own a slot whose VM is gone.
				continue
			}
			return true, err
		}
		if vm.PoweredOn || vm.Metadata["managed-by"] != "vcd-nodescale" {
			continue
		}

		staleToken := vm.Metadata["token-id"]
		resumed, tokID, err := r.createWorker(ctx, pool, alloc, n.Name, n.IP)
		if err != nil {
			n.Message = "resuming the interrupted create failed: " + err.Error()
			logger.Error(err, "resume an interrupted create", "worker", n.Name)
			r.eventf(pool, corev1.EventTypeWarning, "WorkerCreateResumeFailed",
				fmt.Sprintf("worker %s (%s): %v", n.Name, n.IP, err))
			return true, err
		}
		if staleToken != "" && staleToken != tokID {
			if err := r.Kube.RevokeBootstrapTokenID(ctx, staleToken); err != nil {
				logger.Error(err, "revoke the token of the interrupted create", "worker", n.Name, "token", staleToken)
			}
		}
		now := metav1.Now()
		n.ProviderID = resumed.ID
		n.Phase = infrav1.NodePhaseProvisioning
		n.ProvisioningStartedAt = &now
		n.BootstrapTokenID = tokID
		n.Message = ""
		n.CPU = resumed.CPU
		n.MemoryMB = resumed.MemoryMB
		n.DiskGB = resumed.DiskGB
		n.Flavor = flavorOf(resumed)
		pool.Status.Ledger = toStatusLedger(alloc.Ledger())
		logger.Info("resumed an interrupted create", "worker", n.Name, "providerID", resumed.ID)
		r.eventf(pool, corev1.EventTypeNormal, "WorkerCreateResumed",
			fmt.Sprintf("worker %s (%s) was left powered off by an interrupted create; the create was finished", n.Name, n.IP))
		return true, nil
	}
	return false, nil
}

// createWorker provisions one worker VM into the slot (name, ip). It owns the
// bootstrap token lifecycle and the address bookkeeping of a failed attempt:
// the token is revoked and the address released unless the VM itself survived,
// because a token that outlives a failed create is a live credential for a node
// that will never exist (customization-phases.md §5.4: 21 leaked tokens in one
// afternoon).
func (r *WorkerPoolReconciler) createWorker(ctx context.Context, pool *infrav1.K8sWorkerPool, alloc *ipam.Allocator, name, ip string) (cloud.VM, string, error) {
	logger := log.FromContext(ctx)
	prov, perr := r.platform(pool)
	if perr != nil {
		return cloud.VM{}, "", perr
	}

	ttl := pool.Spec.Join.TokenTTL.Duration
	if ttl <= 0 {
		ttl = time.Hour
	}
	guest, err := r.effectiveBootstrap(ctx, pool)
	if err != nil {
		return cloud.VM{}, "", err
	}
	dnsJSON, err := json.Marshal(guest.DNS)
	if err != nil {
		return cloud.VM{}, "", fmt.Errorf("encode DNS servers: %w", err)
	}
	cloudInitDisks, err := toCloudInitDisks(pool.Spec.Flavor.Disks)
	if err != nil {
		return cloud.VM{}, "", err
	}

	var token string
	release := func(cause error) (cloud.VM, string, error) {
		_ = alloc.Free(ip)
		pool.Status.Ledger = toStatusLedger(alloc.Ledger())
		if token != "" {
			if err := r.Kube.RevokeBootstrapToken(ctx, token); err != nil {
				logger.Error(err, "revoke bootstrap token", "node", name, "token", tokenID(token))
			}
		}
		return cloud.VM{}, "", cause
	}

	token, err = r.Kube.CreateBootstrapToken(ctx, ttl)
	if err != nil {
		return release(fmt.Errorf("create bootstrap token for %s: %w", name, err))
	}
	caHash, err := r.Kube.CAHash(ctx)
	if err != nil {
		return release(fmt.Errorf("compute CA hash for %s: %w", name, err))
	}
	join, err := buildJoinCommand(pool.Spec.Join.Endpoint, token, caHash)
	if err != nil {
		return release(fmt.Errorf("build join command for %s: %w", name, err))
	}

	userData, initscript, err := r.Renderer.Render(cloudinit.Params{
		NodeName:               name,
		NodeNameLower:          strings.ToLower(name),
		NodeIP:                 ip,
		CIDRPrefix:             cidrPrefix(pool.Spec.IPPlan.CIDR),
		GatewayIP:              poolGatewayIP(pool.Spec.IPPlan),
		NICName:                guest.NICName,
		DNSServersJSON:         string(dnsJSON),
		DNSServersLine:         strings.Join(guest.DNS, " "),
		Users:                  guest.Users,
		OSUser:                 guest.OSUser,
		OSPasswordHash:         guest.OSPasswordHash,
		OSUserUID:              guest.OSUserUID,
		OSUserGID:              guest.OSUserGID,
		OSUserGecos:            guest.OSUserGecos,
		SSHAuthorizedKeys:      guest.SSHAuthorizedKeys,
		SSHAllowedSources:      guest.SSHAllowedSources,
		K8sVersion:             guest.K8sVersion,
		CriToolsVersion:        guest.CriToolsVersion,
		K8sMinorRepo:           guest.K8sMinorRepo,
		K8sAptSource:           guest.K8sAptSource,
		K8sAptKeyURL:           guest.K8sAptKeyURL,
		ContainerdVersion:      guest.ContainerdVersion,
		JoinEndpoint:           pool.Spec.Join.Endpoint,
		JoinCommand:            join,
		Disks:                  cloudInitDisks,
		HostsLines:             r.hostsLines(ctx, pool),
		NTPServers:             guest.NTPServers,
		CACerts:                guest.CACerts,
		Sysctls:                guest.Sysctls,
		SysctlNames:            guest.SysctlNames,
		KernelModules:          guest.KernelModules,
		ContainerdSandboxImage: guest.ContainerdSandboxImage,
		ContainerdMirrors:      guest.ContainerdMirrors,
		ContainerdInsecure:     guest.ContainerdInsecure,
		ContainerdFullConfig:   guest.ContainerdFull,
		AptMirror:              guest.AptMirror,
		AptSuites:              guest.AptSuites,
		AptComponents:          guest.AptComponents,
		Timezone:               guest.Timezone,
		SSSDConfig:             guest.SSSDConfig,
		SudoersGroups:          guest.SudoersGroups,
		AccessGroups:           guest.AccessGroups,
	})
	if err != nil {
		return release(fmt.Errorf("render bootstrap for %s: %w", name, err))
	}

	vm, err := prov.CreateVM(ctx, cloud.CreateVMSpec{
		Name:           name,
		IP:             ip,
		Template:       pool.Spec.Flavor.Template,
		CPUs:           pool.Spec.Flavor.CPUs,
		MemoryMB:       pool.Spec.Flavor.MemoryMB,
		CoresPerSocket: pool.Spec.Flavor.CoresPerSocket,
		OSDiskGB:       pool.Spec.Flavor.OSDiskGB,
		Disks:          toCloudDisks(pool.Spec.Flavor.Disks),
		Initscript:     initscript,
		UserData:       userData,
		Metadata: map[string]string{
			"managed-by": "vcd-nodescale",
			"pool":       pool.Name,
			"node-name":  name,
			// Which build baked this VM, and which bootstrap token it holds:
			// without these a stuck guest cannot be traced or cleaned up
			// (customization-phases.md §5.1, §5.4).
			"render":   r.Renderer.Stamp(),
			"token-id": tokenID(token),
		},
		EnableUUID: true,
	})
	if err != nil {
		cause := fmt.Errorf("create worker %s: %w", name, err)
		_ = r.reserveUnlessGone(ctx, pool, alloc, ip, name, cause)
		return cloud.VM{}, "", cause
	}
	return vm, tokenID(token), nil
}

// hostsLines is what a worker's /etc/hosts gains beyond its own line: every
// node of the cluster by name and address, which is what the Terraform
// baseline writes and what lets a worker resolve its peers before DNS knows
// them. The pool's own workers come from status (their addresses are the
// ledger's); the rest is read from the cluster, so control-plane nodes are in
// there too. Names are sorted to keep the render deterministic.
//
// Failing to read the Nodes is not a reason to fail a create: the guest comes
// up with an incomplete hosts file, which is a nuisance, not a broken node.
func (r *WorkerPoolReconciler) hostsLines(ctx context.Context, pool *infrav1.K8sWorkerPool) []string {
	byName := map[string]string{}
	for i := range pool.Status.Nodes {
		n := &pool.Status.Nodes[i]
		// NodeName, not the VM name: peers resolve the name the kubelet
		// registers, and the VM name may carry a different case.
		if n.NodeName != "" && n.IP != "" {
			byName[n.NodeName] = n.IP
		}
	}
	nodes := &corev1.NodeList{}
	if err := r.Client.List(ctx, nodes); err == nil {
		for i := range nodes.Items {
			n := &nodes.Items[i]
			for _, a := range n.Status.Addresses {
				if a.Type == corev1.NodeInternalIP {
					byName[n.Name] = a.Address
					break
				}
			}
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	lines := make([]string, 0, len(names))
	for _, name := range names {
		lines = append(lines, byName[name]+" "+name)
	}
	return lines
}

// ownedWorkerVMs keeps the VMs that belong to the pool. Ownership is decided by
// the name prefix, not by metadata: workers that already existed before the
// controller was installed carry no labels, and adopting them is what prevents
// duplicate names and addresses.
func ownedWorkerVMs(pool *infrav1.K8sWorkerPool, vms []cloud.VM) []cloud.VM {
	prefix := pool.Spec.NamePrefix + "-wrk-"
	out := make([]cloud.VM, 0, len(vms))
	for _, vm := range vms {
		if strings.HasPrefix(vm.Name, prefix) {
			out = append(out, vm)
		}
	}
	return out
}

// foreignAddresses lists the addresses of VMs in the pool's scope that the pool
// does not own. The pool must never hand them to a worker: the plan reserves
// what it knows about, and this covers what it cannot know - a VM the
// namePrefix did not recognise, an address a human added by hand.
func foreignAddresses(owned, all []cloud.VM) []string {
	isOwned := make(map[string]bool, len(owned))
	for _, vm := range owned {
		isOwned[vm.Name] = true
	}
	out := make([]string, 0, len(all))
	for _, vm := range all {
		if isOwned[vm.Name] {
			continue
		}
		if ip := strings.TrimSpace(vm.IP); ip != "" {
			out = append(out, ip)
		}
	}
	return out
}

// reserveUnlessGone keeps the address when a VM survived a failed create and
// frees it otherwise, so repeated failures cannot leak the worker range.
func (r *WorkerPoolReconciler) reserveUnlessGone(ctx context.Context, pool *infrav1.K8sWorkerPool, alloc *ipam.Allocator, ip, name string, cause error) error {
	prov, perr := r.platform(pool)
	if perr != nil {
		return perr
	}
	exists := true // assume the worst when the lookup fails
	if vms, err := prov.ListWorkerVMs(ctx, nil); err == nil {
		exists = false
		for _, vm := range vms {
			if vm.Name == name {
				exists = true
				break
			}
		}
	}
	if !exists {
		_ = alloc.Free(ip)
	}
	pool.Status.Ledger = toStatusLedger(alloc.Ledger())
	return cause
}

// scaleDown removes n workers. TODO: cordon -> drain (PDB-aware) -> remove from
// ingress LB pool -> kubeadm reset -> delete VM + disks -> free IP -> delete Node.
// SetupWithManager registers the controller and watches Nodes to trigger reconciliation.
func (r *WorkerPoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&infrav1.K8sWorkerPool{}).
		Watches(&infrav1.K8sWorkerProfile{}, handler.EnqueueRequestsFromMapFunc(r.mapProfileToPools)).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.mapNodeToPools)).
		Complete(r)
}

// mapProfileToPools enqueues every pool that references the changed profile, so
// creating, deleting or (for an unused profile) editing one is noticed without
// waiting for the next periodic pass.
func (r *WorkerPoolReconciler) mapProfileToPools(ctx context.Context, obj client.Object) []reconcile.Request {
	profile, ok := obj.(*infrav1.K8sWorkerProfile)
	if !ok {
		return nil
	}
	var pools infrav1.K8sWorkerPoolList
	if err := r.List(ctx, &pools); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range pools.Items {
		if pools.Items[i].Spec.ProfileRef == profile.Name {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: pools.Items[i].Name}})
		}
	}
	return out
}

// mapNodeToPools enqueues only the pools whose name prefix owns the node.
// Enqueueing every pool for every Node event caused a reconcile storm.
func (r *WorkerPoolReconciler) mapNodeToPools(ctx context.Context, obj client.Object) []reconcile.Request {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return nil
	}
	var pools infrav1.K8sWorkerPoolList
	if err := r.List(ctx, &pools); err != nil {
		return nil
	}
	out := make([]reconcile.Request, 0, 2)
	for i := range pools.Items {
		prefix := strings.ToLower(strings.TrimSpace(pools.Items[i].Spec.NamePrefix))
		if prefix == "" || !strings.HasPrefix(strings.ToLower(node.Name), prefix+"-wrk-") {
			continue
		}
		out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&pools.Items[i])})
	}
	return out
}

// workerName ties the node name to the IP ordinal, so a reused address keeps
// the name it was originally created with instead of shifting indices.
// tokenID returns the id half of a bootstrap token ("<id>.<secret>"), which is
// also the suffix of the Secret and of the kube-public JWS entry.
func tokenID(token string) string {
	id, _, _ := strings.Cut(strings.TrimSpace(token), ".")
	return id
}

// renewBootstrapToken keeps a worker's token alive while it installs. The
// secret half never enters status; the id is enough to extend the expiration.
func (r *WorkerPoolReconciler) renewBootstrapToken(ctx context.Context, pool *infrav1.K8sWorkerPool, st *infrav1.WorkerNodeStatus) {
	if st.BootstrapTokenID == "" {
		return
	}
	ttl := pool.Spec.Join.TokenTTL.Duration
	if ttl <= 0 {
		ttl = time.Hour
	}
	if err := r.Kube.RenewBootstrapTokenID(ctx, st.BootstrapTokenID, ttl); err != nil {
		log.FromContext(ctx).Error(err, "renew bootstrap token", "worker", st.Name, "token", st.BootstrapTokenID)
	}
}

// revokeBootstrapToken removes the credential once the node is Ready. A failed
// revoke stays in status and is retried on the next pass.
func (r *WorkerPoolReconciler) revokeBootstrapToken(ctx context.Context, st *infrav1.WorkerNodeStatus) {
	if st.BootstrapTokenID == "" {
		return
	}
	if err := r.Kube.RevokeBootstrapTokenID(ctx, st.BootstrapTokenID); err != nil {
		log.FromContext(ctx).Error(err, "revoke bootstrap token", "worker", st.Name, "token", st.BootstrapTokenID)
		return
	}
	st.BootstrapTokenID = ""
}

func workerName(prefix string, ordinal int) string {
	return fmt.Sprintf("%s-wrk-%02d", prefix, ordinal)
}

// buildJoinCommand renders a shell-safe kubeadm join command with validated
// node labels.
func buildJoinCommand(endpoint, token, caHash string) (string, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return "", fmt.Errorf("join.endpoint is empty")
	}
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil || strings.TrimSpace(host) == "" {
		return "", fmt.Errorf("join.endpoint %q must be host:port", endpoint)
	}
	if _, err := strconv.Atoi(port); err != nil {
		return "", fmt.Errorf("join.endpoint %q has a non-numeric port", endpoint)
	}
	if token == "" || caHash == "" {
		return "", fmt.Errorf("bootstrap token and CA hash are required")
	}

	// Node labels from spec.join.labels are patched onto the Node once it is
	// Ready (applyNodeAttributes), so the join command stays minimal.
	return fmt.Sprintf("kubeadm join %s --token %s --discovery-token-ca-cert-hash %s", endpoint, token, caHash), nil
}

func toIPAMPlan(p infrav1.IPPlan) ipam.Plan {
	return ipam.Plan{
		CIDR:         p.CIDR,
		Gateway:      p.Gateway,
		VMIPOffset:   p.VMIPOffset,
		MNodeOffset:  p.MNodeOffset,
		WNodeOffset:  p.WNodeOffset,
		DVMOffset:    p.DVMOffset,
		KubeAPILB:    p.KubeAPILB,
		IngressLB:    p.IngressLB,
		LBNodeOffset: p.LBNodeOffset,
		LBNodeCount:  p.LBNodeCount,
		MasterCount:  p.MasterCount,
		NodeCount:    p.NodeCount,
		Reserved:     p.Reserved,
	}
}

func toIPAMLedger(l infrav1.IPLedger) ipam.Ledger {
	return ipam.Ledger{NextIndex: l.NextIndex, Used: l.Used, Free: l.Free}
}

func toStatusLedger(l ipam.Ledger) infrav1.IPLedger {
	return infrav1.IPLedger{
		NextIndex: l.NextIndex,
		Used:      append([]string(nil), l.Used...),
		Free:      append([]string(nil), l.Free...),
	}
}

func toCloudInitDisks(in []infrav1.DiskSpec) ([]cloudinit.DiskParam, error) {
	if len(in) == 0 {
		return nil, nil
	}

	// Use the same placement algorithm as the vCD provider so the guest device
	// order (sdb, sdc, ...) matches the order in which AddInternalDisk attaches
	// the disks. The template OS disk occupies bus 0/unit 0.
	placements, err := cloud.PlanDiskPlacements(toCloudDisks(in), []cloud.DiskPlacement{
		{Index: -1, BusNumber: 0, UnitNumber: 0},
	})
	if err != nil {
		return nil, err
	}

	out := make([]cloudinit.DiskParam, 0, len(placements))
	for i, placement := range placements {
		tempMount := fmt.Sprintf("/data%d", i+1)
		mount := placement.Spec.Mount
		if mount == "" {
			mount = tempMount
		}
		if !strings.HasPrefix(mount, "/") {
			return nil, fmt.Errorf("disk %d: mount %q must be an absolute path", placement.Index, mount)
		}

		var excludes []string
		for j, other := range placements {
			if j == i {
				continue
			}
			otherMount := other.Spec.Mount
			if otherMount == "" {
				otherMount = fmt.Sprintf("/data%d", j+1)
			}
			if strings.HasPrefix(otherMount, mount+"/") {
				excludes = append(excludes, strings.TrimPrefix(otherMount, mount))
			}
		}

		out = append(out, cloudinit.DiskParam{
			// The address the disk is attached at, not its kernel letter:
			// the guest resolves it through /dev/disk/by-path. Letters follow
			// enumeration order and came out reversed on cloned workers.
			Bus:           placement.BusNumber,
			Unit:          placement.UnitNumber,
			VG:            fmt.Sprintf("data%d_vg", i+1),
			LV:            fmt.Sprintf("data%d_lv", i+1),
			TempMount:     tempMount,
			Mount:         mount,
			FSType:        "ext4",
			SizeGB:        placement.Spec.SizeGB,
			RsyncExcludes: excludes,
		})
	}
	return out, nil
}

func toCloudDisks(in []infrav1.DiskSpec) []cloud.DiskSpec {
	out := make([]cloud.DiskSpec, 0, len(in))
	for _, d := range in {
		out = append(out, cloud.DiskSpec{
			SizeGB:         d.SizeGB,
			Mount:          d.Mount,
			BusType:        d.BusType,
			BusNumber:      d.BusNumber,
			UnitNumber:     d.UnitNumber,
			StorageProfile: d.StorageProfile,
		})
	}
	return out
}

func cidrPrefix(cidr string) string {
	p, err := netip.ParsePrefix(cidr)
	if err != nil {
		return ""
	}
	return strconv.Itoa(p.Bits())
}

// poolGatewayIP returns the configured gateway, or the historical first-host
// default when spec.ipPlan.gateway is empty.
func poolGatewayIP(p infrav1.IPPlan) string {
	if gw := strings.TrimSpace(p.Gateway); gw != "" {
		return gw
	}
	return gatewayIP(p.CIDR)
}

func gatewayIP(cidr string) string {
	p, err := netip.ParsePrefix(cidr)
	if err != nil {
		return ""
	}
	b := p.Masked().Addr().As4()
	v := binary.BigEndian.Uint32(b[:]) + 1
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], v)
	return netip.AddrFrom4(out).String()
}

package mgmt

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/k8s-nodescale/vcd-k8s-node-controller/api/v1alpha1"
)

// lastActionAnnotation records who changed the pool and what they asked for, so
// kubectl describe shows the same trail as the log.
const lastActionAnnotation = "k8s-nodescale.github.io/last-action-by"

// profileReconcileAnnotation mirrors controller.ProfileReconcileAnnotation: the
// page only writes the request, the controller replaces the workers one by one.
const profileReconcileAnnotation = "k8s-nodescale.github.io/profile-reconcile"

// profileDriftCondition is the condition the controller sets while the pool
// holds workers built from another profile.
const profileDriftCondition = "ProfileDrift"

// profileDriftReason returns the drift message while it blocks the pool.
func profileDriftReason(p *infrav1.K8sWorkerPool) string {
	for _, c := range p.Status.Conditions {
		if c.Type == profileDriftCondition && c.Status == "True" {
			return c.Message
		}
	}
	return ""
}

// ReconcileProfile asks the controller to replace, one at a time, every worker
// built from a profile other than spec.profileRef. It is the only mutating
// action a drifted pool accepts: scaling or deleting a worker there would mix
// two OS declarations.
func (s *Server) ReconcileProfile(ctx context.Context, name string) error {
	return s.updateUnlessBusy(ctx, name, "reconcile-profile",
		func(*infrav1.K8sWorkerPool) bool { return true },
		func(p *infrav1.K8sWorkerPool) error {
			if p.Spec.ProfileRef == "" {
				return fmt.Errorf("%w: the pool has no spec.profileRef", ErrInvalid)
			}
			if profileDriftReason(p) == "" {
				return fmt.Errorf("%w: every worker already matches the profile", ErrInvalid)
			}
			// The gate lives on the object, like scaleDown.allowLastWorker: the
			// page may not enable the action it is about to take.
			if !p.Spec.ProfileReconcile.Allow {
				return fmt.Errorf("%w: profile reconcile is disabled for this pool: set spec.profileReconcile.allow=true with kubectl", ErrInvalid)
			}
			if p.Annotations == nil {
				p.Annotations = map[string]string{}
			}
			// The value is the declaration the operator approved: the profile
			// name. The controller refuses it if spec.profileRef has changed
			// since, instead of applying the new declaration unconfirmed.
			p.Annotations[profileReconcileAnnotation] = p.Spec.ProfileRef
			return nil
		})
}

// ErrInvalid marks a request the sidecar refuses before it writes anything, as
// opposed to one the API server or the controller refuses.
var ErrInvalid = errors.New("invalid request")

// SetReplicas writes spec.replicas. Every gate the controller enforces -
// minReplicas, allowLastWorker, the last-worker and node-local-volume refusals,
// the drain - still applies, because this is the same object kubectl would edit.
func (s *Server) SetReplicas(ctx context.Context, name string, replicas int32) error {
	if replicas < 0 {
		return fmt.Errorf("%w: replicas must not be negative", ErrInvalid)
	}
	return s.update(ctx, name, fmt.Sprintf("replicas=%d", replicas), func(p *infrav1.K8sWorkerPool) error {
		p.Spec.Replicas = replicas
		return nil
	})
}

// SetFlavor changes the shape of the pool. Growing rolls one worker at a time;
// shrinking or naming another template replaces each worker in its own slot
// (0.9.0). Which of the two happens stays the controller's decision.
func (s *Server) SetFlavor(ctx context.Context, name string, f Flavor) error {
	if f.CPUs == 0 && f.MemoryMB == 0 && f.OSDiskGB == 0 {
		return fmt.Errorf("%w: nothing to change", ErrInvalid)
	}
	if f.CPUs < 0 || f.MemoryMB < 0 || f.OSDiskGB < 0 {
		return fmt.Errorf("%w: flavor values must not be negative", ErrInvalid)
	}
	action := fmt.Sprintf("flavor=cpus:%d,memoryMB:%d,osDiskGB:%d", f.CPUs, f.MemoryMB, f.OSDiskGB)
	return s.update(ctx, name, action, func(p *infrav1.K8sWorkerPool) error {
		if f.CPUs > 0 {
			p.Spec.Flavor.CPUs = f.CPUs
		}
		if f.MemoryMB > 0 {
			p.Spec.Flavor.MemoryMB = f.MemoryMB
		}
		if f.OSDiskGB > 0 {
			p.Spec.Flavor.OSDiskGB = f.OSDiskGB
		}
		return nil
	})
}

// DiskTarget is one disk the page wants to grow, addressed the way the
// controller and the platform address it.
type DiskTarget struct {
	BusNumber  int32 `json:"busNumber"`
	UnitNumber int32 `json:"unitNumber"`
	SizeGB     int32 `json:"sizeGB"`
}

// SetDisks grows the system disk and the data disks. A shrink is refused here as
// well as in the controller: vCD cannot shrink a disk, and the only way to get a
// smaller one is a new VM, which an operator has to ask for deliberately
// (delete the worker), never by accident.
func (s *Server) SetDisks(ctx context.Context, name string, osDiskGB int32, disks []DiskTarget) error {
	if osDiskGB <= 0 && len(disks) == 0 {
		return fmt.Errorf("%w: nothing to change", ErrInvalid)
	}
	parts := []string{}
	if osDiskGB > 0 {
		parts = append(parts, fmt.Sprintf("os=%d", osDiskGB))
	}
	for _, d := range disks {
		if d.SizeGB > 0 {
			parts = append(parts, fmt.Sprintf("unit%d=%d", d.UnitNumber, d.SizeGB))
		}
	}
	action := "disks=" + strings.Join(parts, ",")
	return s.update(ctx, name, action, func(p *infrav1.K8sWorkerPool) error {
		if osDiskGB > 0 {
			if osDiskGB < p.Spec.Flavor.OSDiskGB {
				return fmt.Errorf("%w: the OS disk is %d GB and a disk cannot shrink; replace the worker instead",
					ErrInvalid, p.Spec.Flavor.OSDiskGB)
			}
			p.Spec.Flavor.OSDiskGB = osDiskGB
		}
		for _, want := range disks {
			if want.SizeGB <= 0 {
				continue
			}
			idx := -1
			for i := range p.Spec.Flavor.Disks {
				if p.Spec.Flavor.Disks[i].UnitNumber == want.UnitNumber {
					idx = i
					break
				}
			}
			if idx < 0 {
				return fmt.Errorf("%w: the pool has no data disk at unit %d", ErrInvalid, want.UnitNumber)
			}
			cur := p.Spec.Flavor.Disks[idx].SizeGB
			if want.SizeGB < cur {
				where := p.Spec.Flavor.Disks[idx].Mount
				if where == "" {
					where = fmt.Sprintf("unit %d", want.UnitNumber)
				}
				return fmt.Errorf("%w: %s is %d GB and a disk cannot shrink; replace the worker instead",
					ErrInvalid, where, cur)
			}
			p.Spec.Flavor.Disks[idx].SizeGB = want.SizeGB
		}
		return nil
	})
}

// DeleteWorkers appends names to spec.scaleDown.deleteWorkers. An entry is
// processed like a scale-down and leaves the pool one worker smaller; the
// controller drops unknown names with a warning event.
func (s *Server) DeleteWorkers(ctx context.Context, name string, workers []string) error {
	if len(workers) == 0 {
		return fmt.Errorf("%w: no worker named", ErrInvalid)
	}
	action := "delete=" + strings.Join(workers, ",")
	return s.updateUnlessBusy(ctx, name, action, func(p *infrav1.K8sWorkerPool) bool {
		// Only workers that cannot be serving: a Ready one is a member of the
		// pool and removing it spends the drain budget, so it keeps the lock.
		return removableWhileBusy(p.Status.Nodes, workers)
	}, func(p *infrav1.K8sWorkerPool) error {
		for _, w := range workers {
			if w == "" || containsName(p.Spec.ScaleDown.DeleteWorkers, w) {
				continue
			}
			p.Spec.ScaleDown.DeleteWorkers = append(p.Spec.ScaleDown.DeleteWorkers, w)
		}
		return nil
	})
}

// SetCPUPerCore records how many vCPUs the pre-flight lets one physical core
// carry. It changes only the admission check: no worker is resized, none is
// removed, and a worker parked as Queued starts on the next pass if the new
// assumption now fits it.
//
// The range is the field's own (1..8). A platform that reports a quota instead
// of physical capacity ignores the value, and the controller is the only place
// that decides which is which, so a write here is never refused for it.
func (s *Server) SetCPUPerCore(ctx context.Context, name string, perCore int32) error {
	if perCore < 1 || perCore > 8 {
		return fmt.Errorf("%w: cpuPerCore must be between 1 and 8", ErrInvalid)
	}
	return s.update(ctx, name, fmt.Sprintf("cpuPerCore=%d", perCore), func(p *infrav1.K8sWorkerPool) error {
		v := perCore
		p.Spec.Capacity.CPUPerCore = &v
		return nil
	})
}

func containsName(list []string, name string) bool {
	for _, v := range list {
		if v == name {
			return true
		}
	}
	return false
}

// update reads, mutates and writes one pool, retrying a lost race with the
// controller's own status writes instead of failing the operator's click.
func (s *Server) update(ctx context.Context, name, action string, mutate func(*infrav1.K8sWorkerPool) error) error {
	return s.updateUnlessBusy(ctx, name, action, nil, mutate)
}

// updateUnlessBusy is update with a caller-decided exemption from the
// one-operation-at-a-time rule. It exists for removing a worker that is not
// serving: that takes a slot away rather than a member of the pool out of
// service, so it spends no drain budget and must stay possible while another
// operation is in flight - which is exactly when an operator needs it. A worker
// stuck in Provisioning used to lock every control, including the delete that
// would have freed it (2026-11-20).
func (s *Server) updateUnlessBusy(ctx context.Context, name, action string, exempt func(*infrav1.K8sWorkerPool) bool, mutate func(*infrav1.K8sWorkerPool) error) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		p := &infrav1.K8sWorkerPool{}
		if err := s.Client.Get(ctx, types.NamespacedName{Name: name}, p); err != nil {
			return err
		}
		// One operation at a time: a resize, a scale and a removal all drain
		// the same workers and share the same budget.
		if why := busyReason(p); why != "" && !(exempt != nil && exempt(p)) {
			return fmt.Errorf("%w: an operation is already in progress: %s", ErrInvalid, why)
		}
		// A pool with drifted workers refuses every mutating action but the
		// reconcile itself: adding, removing, resizing or deleting a worker
		// while the declarations differ would mix two OS configurations.
		if why := profileDriftReason(p); why != "" && action != "reconcile-profile" && action != "refresh-capacity" {
			return fmt.Errorf("%w: the pool is blocked by profile drift: %s", ErrInvalid, why)
		}
		before := p.DeepCopy()
		if err := mutate(p); err != nil {
			return err
		}
		// Any action asks for fresh numbers: the snapshot the page shows is up to
		// capacityStatusTTL old, and what the operator just changed is exactly what
		// they want to see reflected. It also means "set replicas" cannot leave the
		// pane a TTL behind the decision the controller just made.
		if p.Annotations == nil {
			p.Annotations = map[string]string{}
		}
		p.Annotations[infrav1.CapacityRefreshAnnotation] = time.Now().UTC().Format(time.RFC3339)
		if actor, ok := actorFrom(ctx); ok && actor.Username != "" {
			if p.Annotations == nil {
				p.Annotations = map[string]string{}
			}
			p.Annotations[lastActionAnnotation] = fmt.Sprintf("%s (%s) %s at %s",
				actor.Username, actor.Role, action, time.Now().UTC().Format(time.RFC3339))
		}
		// A merge patch carries only what changed. A full Update re-serialises
		// the whole object, and a zero value behind `omitempty` vanishes: a pool
		// with spec.scaleDown.minReplicas: 0 came back with the CRD default (1)
		// after any click, and that is InvalidSpec the moment allowLastWorker is
		// set (found live on 2026-11-20). A narrow patch also stops a click from
		// overwriting a spec field somebody else changed meanwhile.
		return s.Client.Patch(ctx, p, client.MergeFrom(before))
	})
}

// removableWhileBusy reports whether every named worker may be removed while
// another operation is in flight. An unknown name qualifies: the controller drops
// it with a warning event.
//
// Provisioning and Joining are deliberately excluded: both are a worker in
// flight, both are bounded by spec.provisioning.timeout (a VM without a Node, and
// a Node that never becomes Ready), and deleting a half-finished create from under
// the controller is not something a stray click should do. Failed, Missing and
// Queued are the states those budgets end in, so they are the way out of a worker
// that never came up.
func removableWhileBusy(nodes []infrav1.WorkerNodeStatus, names []string) bool {
	for _, name := range names {
		for i := range nodes {
			if !strings.EqualFold(nodes[i].Name, name) {
				continue
			}
			switch nodes[i].Phase {
			case infrav1.NodePhaseQueued, infrav1.NodePhaseFailed,
				infrav1.NodePhaseMissing, infrav1.NodePhaseDeleting:
			default:
				return false
			}
		}
	}
	return true
}

// RefreshCapacity asks the controller for a fresh capacity snapshot: the page
// writes an annotation the controller compares with the snapshot's own time. It
// is exempt from the one-operation-at-a-time rule - reading capacity harms
// nothing, and a running operation is when the numbers are wanted most.
func (s *Server) RefreshCapacity(ctx context.Context, name string) error {
	return s.updateUnlessBusy(ctx, name, "refresh-capacity",
		func(*infrav1.K8sWorkerPool) bool { return true },
		func(p *infrav1.K8sWorkerPool) error {
			if p.Annotations == nil {
				p.Annotations = map[string]string{}
			}
			p.Annotations[infrav1.CapacityRefreshAnnotation] = time.Now().UTC().Format(time.RFC3339)
			return nil
		})
}

// SetPreflight turns the capacity planner on or off. Off means the controller
// neither reads the platform's capacity nor parks a worker that does not fit, and
// takes no snapshot - the owner plans the resources by themselves, which the page
// says instead of showing numbers it no longer refreshes.
func (s *Server) SetPreflight(ctx context.Context, name string, enabled bool) error {
	return s.update(ctx, name, fmt.Sprintf("preflight=%t", enabled), func(p *infrav1.K8sWorkerPool) error {
		v := enabled
		p.Spec.Capacity.Preflight = &v
		return nil
	})
}

package controller

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1 "github.com/k8s-nodescale/vcd-k8s-node-controller/api/v1alpha1"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/cloud"
)

// driftedPool returns a pool that follows a profile and whose status says every
// worker was built from an older one.
func driftedPool(t *testing.T, r *WorkerPoolReconciler, pool *infrav1.K8sWorkerPool) *infrav1.K8sWorkerPool {
	t.Helper()
	cur := getPool(t, r, pool)
	for i := range cur.Status.Nodes {
		cur.Status.Nodes[i].Profile = "old-profile"
		cur.Status.Nodes[i].ProfileRevision = "0000000000000000"
	}
	if err := r.Status().Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	return cur
}

func requestProfileReconcile(t *testing.T, r *WorkerPoolReconciler, pool *infrav1.K8sWorkerPool) {
	t.Helper()
	cur := getPool(t, r, pool)
	if cur.Annotations == nil {
		cur.Annotations = map[string]string{}
	}
	// The value is the approved profile's name, exactly as the page writes it.
	cur.Annotations[ProfileReconcileAnnotation] = cur.Spec.ProfileRef
	if err := r.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
}

// The reconcile replaces every diverged worker, so it runs only when the pool
// itself allows it. A request made while the gate is closed is refused and
// dropped, not queued to fire later.
// The request names the declaration the operator approved. When spec.profileRef
// moves to another profile the request is dropped, not applied to the new one.
func TestProfileReconcileStopsWhenTheTargetChanged(t *testing.T) {
	ctx := context.Background()
	pool := testPool(2)
	pool.Spec.ProfileRef = "pool-profile"
	pool.Spec.ProfileReconcile.Allow = true
	fc := &fakeCloud{vms: []cloud.VM{workerVM(1, "192.168.100.7"), workerVM(2, "192.168.100.8")}}
	fk := &fakeKube{nodes: readyNodes("pool-wrk-01", "pool-wrk-02")}
	r := newTestReconciler(t, fc, fk, pool)
	if err := r.Create(ctx, &infrav1.K8sWorkerProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-profile"},
		Spec:       pool.Spec.Bootstrap,
	}); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, pool)
	driftedPool(t, r, pool)

	cur := getPool(t, r, pool)
	if cur.Annotations == nil {
		cur.Annotations = map[string]string{}
	}
	cur.Annotations[ProfileReconcileAnnotation] = "the-old-profile"
	if err := r.Update(ctx, cur); err != nil {
		t.Fatal(err)
	}
	fc.deleted = nil

	reconcileOnce(t, r, pool)

	if len(fc.deleted) != 0 {
		t.Fatalf("a request for another profile replaced workers: %v", fc.deleted)
	}
	cur = getPool(t, r, pool)
	if _, ok := cur.Annotations[ProfileReconcileAnnotation]; ok {
		t.Fatal("the stale request stayed on the pool")
	}
	var msg, reason string
	for _, c := range cur.Status.Conditions {
		if c.Type == "Ready" {
			reason, msg = c.Reason, c.Message
		}
	}
	if reason != "ProfileReconcileTargetChanged" || !strings.Contains(msg, "the-old-profile") || !strings.Contains(msg, "pool-profile") {
		t.Fatalf("Ready = %s %q, want ProfileReconcileTargetChanged naming both profiles", reason, msg)
	}

	// A request for the current profile runs.
	requestProfileReconcile(t, r, pool)
	reconcileOnce(t, r, pool)
	if len(fc.deleted) != 1 || fc.deleted[0] != "vm-pool-wrk-02" {
		t.Fatalf("deleted = %v, want [vm-pool-wrk-02]", fc.deleted)
	}
}

// The replacement order is the rollout's, not a second rule of its own.
func TestProfileReconcileFollowsTheRolloutOrder(t *testing.T) {
	ctx := context.Background()
	pool := testPool(3)
	pool.Spec.ProfileRef = "pool-profile"
	pool.Spec.ProfileReconcile.Allow = true
	pool.Spec.Rollout.Order = infrav1.RolloutOrderAscending
	fc := &fakeCloud{vms: []cloud.VM{
		workerVM(1, "192.168.100.7"), workerVM(2, "192.168.100.8"), workerVM(3, "192.168.100.9"),
	}}
	fk := &fakeKube{nodes: readyNodes("pool-wrk-01", "pool-wrk-02", "pool-wrk-03")}
	r := newTestReconciler(t, fc, fk, pool)
	if err := r.Create(ctx, &infrav1.K8sWorkerProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-profile"},
		Spec:       pool.Spec.Bootstrap,
	}); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, pool)
	driftedPool(t, r, pool)
	requestProfileReconcile(t, r, pool)
	fc.deleted = nil

	reconcileOnce(t, r, pool)

	if len(fc.deleted) != 1 || fc.deleted[0] != "vm-pool-wrk-01" {
		t.Fatalf("deleted = %v, want [vm-pool-wrk-01] with rollout.order=Ascending", fc.deleted)
	}
}

func TestProfileReconcileIsRefusedUntilAllowedOnTheObject(t *testing.T) {
	ctx := context.Background()
	pool := testPool(2)
	pool.Spec.ProfileRef = "pool-profile"
	fc := &fakeCloud{vms: []cloud.VM{workerVM(1, "192.168.100.7"), workerVM(2, "192.168.100.8")}}
	fk := &fakeKube{nodes: readyNodes("pool-wrk-01", "pool-wrk-02")}
	r := newTestReconciler(t, fc, fk, pool)
	if err := r.Create(ctx, &infrav1.K8sWorkerProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-profile"},
		Spec:       pool.Spec.Bootstrap,
	}); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, pool)

	cur := driftedPool(t, r, pool)
	// wrk-02 is Ready in the cluster while the status still says Provisioning:
	// the drift branch must publish the live phase, not freeze the stale one.
	n := nodeByName(cur, "pool-wrk-02")
	if n == nil {
		t.Fatal("pool-wrk-02 is missing")
	}
	n.Phase = infrav1.NodePhaseProvisioning
	n.K8sReady = false
	if err := r.Status().Update(ctx, cur); err != nil {
		t.Fatal(err)
	}
	requestProfileReconcile(t, r, pool)
	fc.deleted = nil

	reconcileOnce(t, r, pool)

	if len(fc.deleted) != 0 {
		t.Fatalf("a refused reconcile deleted VMs: %v", fc.deleted)
	}
	cur = getPool(t, r, pool)
	if _, ok := cur.Annotations[ProfileReconcileAnnotation]; ok {
		t.Fatal("the refused request stayed on the pool; it would fire when the gate opens")
	}
	if n := nodeByName(cur, "pool-wrk-02"); n == nil || n.Phase != infrav1.NodePhaseReady || !n.K8sReady {
		t.Logf("conditions: %+v", cur.Status.Conditions)
		t.Logf("nodes: %+v", cur.Status.Nodes)
		t.Fatalf("pool-wrk-02 = %#v, want Ready from the live Node", n)
	}
	drift := false
	for _, c := range cur.Status.Conditions {
		if c.Type == ProfileDriftCondition && c.Status == metav1.ConditionTrue {
			drift = true
			if c.Message == "" || !strings.Contains(c.Message, "profileReconcile.allow") {
				t.Fatalf("drift message = %q, want it to name the gate", c.Message)
			}
		}
	}
	if !drift {
		t.Fatalf("conditions = %+v, want ProfileDrift=True", cur.Status.Conditions)
	}

	// Allowed on the object: one worker is replaced, highest ordinal first.
	cur.Spec.ProfileReconcile.Allow = true
	if err := r.Update(ctx, cur); err != nil {
		t.Fatal(err)
	}
	requestProfileReconcile(t, r, pool)
	reconcileOnce(t, r, pool)

	if len(fc.deleted) != 1 || fc.deleted[0] != "vm-pool-wrk-02" {
		t.Fatalf("deleted = %v, want [vm-pool-wrk-02]", fc.deleted)
	}
	cur = getPool(t, r, pool)
	if n := nodeByName(cur, "pool-wrk-02"); n == nil || n.Phase != infrav1.NodePhaseProvisioning {
		t.Fatalf("pool-wrk-02 = %#v, want Provisioning on the new profile", n)
	}
	if n := nodeByName(cur, "pool-wrk-02"); n != nil && n.Profile != "pool-profile" {
		t.Fatalf("pool-wrk-02 profile = %q, want the current profile", n.Profile)
	}
}

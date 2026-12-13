package controller

import (
	"testing"

	infrav1 "github.com/k8s-nodescale/vcd-k8s-node-controller/api/v1alpha1"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/cloud"
)

// The CPU topology is part of the worker's shape: a different split of the same
// vCPU count is a different machine.
func TestCoresPerSocketIsPartOfTheShape(t *testing.T) {
	have := &infrav1.FlavorStatus{CPUs: 8, MemoryMB: 4096, CoresPerSocket: 4}
	want := &infrav1.FlavorStatus{CPUs: 8, MemoryMB: 4096, CoresPerSocket: 2}
	if d := compareFlavor(have, want); d != flavorTopology {
		t.Fatalf("compareFlavor = %s, want topology", d)
	}
	if !flavorTopology.needsRecreate() {
		t.Fatal("a topology change must be a recreate: the platform cannot reshape a running VM")
	}
	if flavorTopology.guarded() {
		t.Fatal("a topology change is not a data guard")
	}

	// vCD reports no topology at all. The spec value there is not an opinion
	// the platform can honour, so it must not turn into a rollout loop.
	vcd := &infrav1.FlavorStatus{CPUs: 8, MemoryMB: 4096}
	if d := compareFlavor(vcd, want); d != flavorEqual {
		t.Fatalf("vCD compareFlavor = %s, want equal (no observed value)", d)
	}
	if d := compareFlavor(have, vcd); d != flavorEqual {
		t.Fatalf("an unset spec topology = %s, want equal (no opinion)", d)
	}
}

// A worker created by the controller carries the topology the installation
// declared, the same value the Terraform module gives its own VMs.
func TestScaleUpCreatesTheWorkerWithTheDeclaredTopology(t *testing.T) {
	pool := testPool(1)
	pool.Spec.Flavor.CoresPerSocket = 4
	fc := &fakeCloud{}
	r := newTestReconciler(t, fc, &fakeKube{}, pool)

	reconcileOnce(t, r, pool)

	if len(fc.created) != 1 {
		t.Fatalf("created = %d workers, want 1", len(fc.created))
	}
	if fc.created[0].CoresPerSocket != 4 {
		t.Fatalf("created with coresPerSocket=%d, want 4", fc.created[0].CoresPerSocket)
	}
	got := getPool(t, r, pool)
	if n := nodeByName(got, "pool-wrk-01"); n == nil || n.Flavor == nil || n.Flavor.CoresPerSocket != 0 {
		// The fake platform reports no topology; flavorOf must pass that on as
		// "no opinion" rather than invent one.
		t.Fatalf("status flavor = %#v, want no observed topology before a Node exists", n)
	}
}

// flavorOf is the observed side: whatever the platform reports reaches the
// comparison, including the topology.
func TestFlavorOfCarriesTheReportedTopology(t *testing.T) {
	f := flavorOf(cloud.VM{CPU: 8, MemoryMB: 4096, CoresPerSocket: 4})
	if f.CoresPerSocket != 4 {
		t.Fatalf("flavorOf coresPerSocket = %d, want 4", f.CoresPerSocket)
	}
}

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

// The profile name/revision hash is computed from the spec JSON. Adding the
// optional users field must not change the revision of an existing
// single-account profile, which omits users entirely.
func TestLegacyProfileRevisionUnchangedByUsersField(t *testing.T) {
	legacy := infrav1.BootstrapConfig{
		OSUser:           "kuberadm",
		OSUserUID:        1002,
		OSUserGID:        1003,
		OSUserGecos:      "cluster admin",
		OSPasswordHash:   "$6$salt$hash",
		SSHAuthorizedKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5 test@example.com",
		NICName:          "ens192",
		DNS:              []string{"10.35.47.129"},
		K8sVersion:       "1.35.9-1.1",
		K8sMinorRepo:     "v1.35",
	}
	// Pinned from the revision function before BootstrapConfig.Users existed.
	const want = "c580b0603a7d9ad9"
	if got := profileRevision(legacy); got != want {
		t.Fatalf("legacy profile revision = %q, want %q", got, want)
	}

	withUsers := legacy
	withUsers.Users = []infrav1.LocalUserConfig{
		{Name: "kuberadm", UID: 1002, GID: 1003},
		{Name: "deploy", UID: 1004, GID: 1005},
	}
	if profileRevision(withUsers) == want {
		t.Fatal("adding a users list did not change the profile revision")
	}
}

// A profile's users list reaches every newly created worker as cloud-init
// users with the pinned ids, independent of the legacy fields on the pool.
func TestProfileUsersReconcileIntoWorkerBootstrap(t *testing.T) {
	ctx := context.Background()
	pool := testPool(1)
	pool.Spec.ProfileRef = "multi-user"
	pool.Spec.Bootstrap.OSUser = "pool-ignored"
	pool.Spec.Bootstrap.OSPasswordHash = "pool-hash"
	pool.Spec.Bootstrap.SSHAuthorizedKey = "ssh-ed25519 AAAA-POOL pool@example.com"
	fc := &fakeCloud{}
	fk := &fakeKube{nodes: readyNodes("pool-wrk-01")}
	r := newTestReconciler(t, fc, fk, pool)

	profile := &infrav1.K8sWorkerProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-user"},
		Spec: infrav1.BootstrapConfig{
			NICName:      "ens192",
			DNS:          []string{"192.0.2.53"},
			K8sVersion:   "1.35.9-1.1",
			K8sMinorRepo: "v1.35",
			Users: []infrav1.LocalUserConfig{
				{
					Name: "alice", UID: 1002, GID: 1003, Gecos: "cluster admin",
					Shell: "/bin/bash", PasswordHash: "$6$alice$hash",
					SSHAuthorizedKeys: []string{"ssh-ed25519 AAAA-ALICE alice@example.com"},
				},
				{
					Name: "bob", UID: 1004, GID: 1005, Shell: "/bin/sh",
					PasswordHash: "$6$bob$hash",
				},
			},
		},
	}
	if err := r.Create(ctx, profile); err != nil {
		t.Fatal(err)
	}

	reconcileOnce(t, r, pool)
	if len(fc.created) != 1 {
		t.Fatalf("created %d VMs, want 1", len(fc.created))
	}
	ud := fc.created[0].UserData
	for _, want := range []string{
		"name: alice",
		"uid: 1002",
		`gecos: "cluster admin"`,
		"name: bob",
		"uid: 1004",
		"shell: /bin/sh",
		"groupadd -g 1003 alice",
		"groupadd -g 1005 bob",
		"/etc/sudoers.d/alice",
		"/etc/sudoers.d/bob",
		"'alice:$6$alice$hash' 'bob:$6$bob$hash' | chpasswd -e",
		"add_access 'alice'",
		"add_access 'bob'",
	} {
		if !strings.Contains(ud, want) {
			t.Errorf("worker user-data lacks %q", want)
		}
	}
	for _, forbidden := range []string{"pool-ignored", "pool-hash", "AAAA-POOL"} {
		if strings.Contains(ud, forbidden) {
			t.Errorf("inline pool account field %q leaked into profile-built user-data", forbidden)
		}
	}

	got := getPool(t, r, pool)
	n := nodeByName(got, "pool-wrk-01")
	if n == nil {
		t.Fatal("pool-wrk-01 is missing from status")
	}
	if n.Profile != "multi-user" || n.ProfileRevision != profileRevision(profile.Spec) {
		t.Fatalf("worker profile record = %q/%q, want multi-user/%q", n.Profile, n.ProfileRevision, profileRevision(profile.Spec))
	}
}

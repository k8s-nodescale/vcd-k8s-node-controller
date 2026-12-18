package ipam

import (
	"fmt"
	"strings"
	"testing"
)

func basePlan() Plan {
	return Plan{
		CIDR:        "192.168.100.0/24",
		MNodeOffset: 4,
		WNodeOffset: 7,
		DVMOffset:   -3,
		KubeAPILB:   2,
		IngressLB:   3,
		MasterCount: 3,
		NodeCount:   200,
		Reserved:    []string{"192.168.100.100"},
	}
}

func TestAllocateSkipsReservedAndReusesFreed(t *testing.T) {
	a, err := New(basePlan(), Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"192.168.100.7", "192.168.100.8", "192.168.100.9"} {
		got, err := a.Allocate()
		if err != nil {
			t.Fatalf("allocate: %v", err)
		}
		if got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
	if err := a.Free("192.168.100.8"); err != nil {
		t.Fatal(err)
	}
	got, err := a.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if got != "192.168.100.8" {
		t.Fatalf("expected reuse of 192.168.100.8, got %s", got)
	}
}

func TestAllocateNeverReturnsReserved(t *testing.T) {
	a, err := New(basePlan(), Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	reserved := map[string]bool{
		"192.168.100.1":   true, // gateway
		"192.168.100.2":   true, // kubeapi LB
		"192.168.100.3":   true, // ingress LB
		"192.168.100.4":   true, // master 0
		"192.168.100.5":   true, // master 1
		"192.168.100.6":   true, // master 2
		"192.168.100.100": true, // explicit reservation
		"192.168.100.253": true, // dvm (-3)
		"192.168.100.255": true, // broadcast
		"192.168.100.0":   true, // network
	}
	for i := 0; i < 300; i++ {
		ip, err := a.Allocate()
		if err != nil {
			break // exhausted
		}
		if reserved[ip] {
			t.Fatalf("allocated reserved address %s", ip)
		}
	}
}

func TestLedgerPersistence(t *testing.T) {
	first, err := New(basePlan(), Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Allocate(); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Allocate(); err != nil {
		t.Fatal(err)
	}
	ledger := first.Ledger()

	second, err := New(basePlan(), ledger)
	if err != nil {
		t.Fatal(err)
	}
	got, err := second.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if got != "192.168.100.9" {
		t.Fatalf("expected 192.168.100.9 after restoring ledger, got %s", got)
	}
}

func TestOrdinalMatchesAllocationOrder(t *testing.T) {
	a, err := New(basePlan(), Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		want int
		ip   string
	}{{1, "192.168.100.7"}, {2, "192.168.100.8"}, {3, "192.168.100.9"}}
	for _, tc := range cases {
		want, ip := tc.want, tc.ip
		gotIP, err := a.Allocate()
		if err != nil {
			t.Fatal(err)
		}
		if gotIP != ip {
			t.Fatalf("allocated %s, want %s", gotIP, ip)
		}
		got, err := a.Ordinal(gotIP)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("Ordinal(%s) = %d, want %d", gotIP, got, want)
		}
	}
}

func TestAdoptPreventsDuplicateAllocation(t *testing.T) {
	a, err := New(basePlan(), Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	// A VM created in a previous reconcile exists in vCD but is missing from
	// the ledger: it must be adopted rather than handed out again.
	if err := a.Adopt("192.168.100.8"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"192.168.100.7", "192.168.100.9"} {
		got, err := a.Allocate()
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("allocated %s, want %s", got, want)
		}
	}
	ledger := a.Ledger()
	if ledger.NextIndex != 3 {
		t.Fatalf("NextIndex = %d, want 3", ledger.NextIndex)
	}
}

func TestAdoptRemovesAddressFromFreeList(t *testing.T) {
	a, err := New(basePlan(), Ledger{Used: []string{"192.168.100.7", "192.168.100.8"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Free("192.168.100.8"); err != nil {
		t.Fatal(err)
	}
	// The VM for .8 is still alive, so the reconciler adopts it again.
	if err := a.Adopt("192.168.100.8"); err != nil {
		t.Fatal(err)
	}
	ip, err := a.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if ip == "192.168.100.8" {
		t.Fatal("adopted address was handed out again")
	}
}

func TestAdoptRejectsAddressOutsidePlan(t *testing.T) {
	a, err := New(basePlan(), Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Adopt("10.0.0.5"); err == nil {
		t.Fatal("expected an error for an address outside the plan CIDR")
	}
}

// An address another machine already answers on is not free, even though the
// pool does not own it - and it must not appear in the ledger, which records
// only what this pool allocated.
func TestBlockKeepsForeignAddressesOutOfThePool(t *testing.T) {
	a, err := New(basePlan(), Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	// A master at .7 (the window start), and two values that are not addresses
	// in this prefix: they are ignored rather than failing the pass.
	a.Block("192.168.100.7", "not-an-ip", "10.0.0.5")

	got, err := a.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if got == "192.168.100.7" {
		t.Fatal("a blocked address was handed out")
	}
	for _, used := range a.Ledger().Used {
		if used == "192.168.100.7" {
			t.Fatal("a blocked address entered the ledger: the pool does not own it")
		}
	}

	// Block is what turns a wrong namePrefix into "no free IPs" instead of a
	// duplicate: with every address of the window blocked, allocation fails.
	var everything []string
	for off := 7; off <= 206; off++ {
		everything = append(everything, addrAtForTest(off))
	}
	a.Block(everything...)
	if _, err := a.Allocate(); err == nil {
		t.Fatal("allocation succeeded with the whole window blocked")
	}
}

func addrAtForTest(off int) string {
	return fmt.Sprintf("192.168.100.%d", off)
}

// A named deletion in the middle of the pool leaves a hole; the next worker
// must fill it - same address, same ordinal, same name - instead of appending
// past the highest worker.
func TestAllocateFillsTheHoleOfANamedDeletion(t *testing.T) {
	a, err := New(basePlan(), Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ { // wrk-01 .. wrk-05 on .7 .. .11
		if _, err := a.Allocate(); err != nil {
			t.Fatal(err)
		}
	}
	// named delete of wrk-03 (.9), the third of five
	if err := a.Free("192.168.100.9"); err != nil {
		t.Fatal(err)
	}
	got, err := a.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if got != "192.168.100.9" {
		t.Fatalf("allocated %s, want the hole 192.168.100.9 (wrk-03)", got)
	}
	ord, err := a.Ordinal(got)
	if err != nil {
		t.Fatal(err)
	}
	if ord != 3 {
		t.Fatalf("Ordinal(%s) = %d, want 3", got, ord)
	}
}

// Freeing several addresses in any order and scaling out must hand them back
// in numeric order: ".9" before ".10", not the lexicographic ".10" first.
func TestAllocateReusesFreedAddressesInNumericOrder(t *testing.T) {
	a, err := New(basePlan(), Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := a.Allocate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, ip := range []string{"192.168.100.10", "192.168.100.9", "192.168.100.11"} {
		if err := a.Free(ip); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"192.168.100.9", "192.168.100.10", "192.168.100.11"} {
		got, err := a.Allocate()
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("allocated %s, want %s", got, want)
		}
	}
}

func TestLedgerFreeIsSortedNumerically(t *testing.T) {
	a, err := New(basePlan(), Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := a.Allocate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, ip := range []string{"192.168.100.11", "192.168.100.9", "192.168.100.10"} {
		if err := a.Free(ip); err != nil {
			t.Fatal(err)
		}
	}
	got := a.Ledger().Free
	want := []string{"192.168.100.9", "192.168.100.10", "192.168.100.11"}
	if len(got) != len(want) {
		t.Fatalf("Free = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Free = %v, want %v", got, want)
		}
	}
}

func TestExplicitGatewayIsReserved(t *testing.T) {
	plan := basePlan()
	plan.Gateway = "192.168.100.254"
	a, err := New(plan, Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		ip, err := a.Allocate()
		if err != nil {
			break
		}
		if ip == "192.168.100.254" {
			t.Fatal("allocated the explicit gateway")
		}
	}
}

func TestValidateRejectsAnUnusableGateway(t *testing.T) {
	cases := []struct {
		name    string
		gateway string
		want    string
	}{
		{name: "outside the CIDR", gateway: "10.0.0.1", want: "outside"},
		{name: "network address", gateway: "192.168.100.0", want: "network or broadcast"},
		{name: "broadcast address", gateway: "192.168.100.255", want: "network or broadcast"},
		{name: "inside the worker window", gateway: "192.168.100.10", want: "inside the worker window"},
		{name: "not an address", gateway: "gateway", want: "not an IPv4"},
		{name: "IPv6", gateway: "2001:db8::1", want: "not an IPv4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := basePlan()
			plan.Gateway = tc.gateway
			err := Validate(plan)
			if err == nil {
				t.Fatalf("Validate accepted gateway %q", tc.gateway)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want it to contain %q", err, tc.want)
			}
		})
	}
}

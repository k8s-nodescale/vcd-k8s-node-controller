package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1 "github.com/k8s-nodescale/vcd-k8s-node-controller/api/v1alpha1"
)

// TestSettleDue pins the two follow-up reads after a scale step: one a minute
// after the worker count changed, one three minutes after it, and none after
// that. A snapshot already taken after a mark must not trigger that mark again,
// or a converged pool would keep reading the platform.
func TestSettleDue(t *testing.T) {
	changed := time.Date(2026, 11, 28, 16, 6, 0, 0, time.UTC)
	at := func(d time.Duration) metav1.Time { return metav1.Time{Time: changed.Add(d)} }
	snap := func(d time.Duration) *infrav1.CapacityStatus {
		return &infrav1.CapacityStatus{At: at(d), ObservedChangedAt: &metav1.Time{Time: changed}}
	}

	cases := []struct {
		name string
		cur  *infrav1.CapacityStatus
		now  time.Duration
		want bool
	}{
		{"no snapshot", nil, time.Minute, false},
		{"no scale step behind the snapshot", &infrav1.CapacityStatus{At: at(0)}, time.Minute, false},
		{"before the first mark", snap(0), 30 * time.Second, false},
		{"first mark", snap(0), 61 * time.Second, true},
		{"the first read already happened", snap(61 * time.Second), 90 * time.Second, false},
		{"second mark", snap(61 * time.Second), 3*time.Minute + time.Second, true},
		{"both reads already happened", snap(3*time.Minute + time.Second), 5 * time.Minute, false},
	}
	for _, c := range cases {
		if got := settleDue(c.cur, changed.Add(c.now)); got != c.want {
			t.Errorf("%s: settleDue = %v, want %v", c.name, got, c.want)
		}
	}
}

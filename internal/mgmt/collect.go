package mgmt

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/k8s-nodescale/vcd-k8s-node-controller/api/v1alpha1"
	"github.com/k8s-nodescale/vcd-k8s-node-controller/internal/ipam"
)

type Collector struct {
	Client         client.Client
	Metrics        MetricsAPI
	ExporterLabels string
	ExporterPort   int
	Timeout        time.Duration
	Refresh        time.Duration
	Now            func() time.Time

	mu   sync.Mutex
	last map[string]exporterSample
	snap []Pool
	at   time.Time
	err  error
}

func (c *Collector) CollectOnce(ctx context.Context) ([]Pool, error) {
	pools, err := c.collectPools(ctx)
	c.mu.Lock()
	c.at = c.now()
	c.err = err
	if err == nil {
		c.snap = pools
	}
	c.mu.Unlock()
	return pools, err
}

func (c *Collector) Snapshot() ([]Pool, time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snap, c.at, c.err
}

var logf = func(format string, args ...any) {}

func SetLogger(f func(format string, args ...any)) { logf = f }

func (c *Collector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Collector) Run(ctx context.Context) {
	period := c.Refresh
	if period <= 0 {
		period = 15 * time.Second
	}
	if _, err := c.CollectOnce(ctx); err != nil {
		logf("first collection failed: %v", err)
	}
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := c.CollectOnce(ctx); err != nil {
				logf("collection failed: %v", err)
			}
		}
	}
}

// collectPools is one pass: pools, nodes, pods, then the real usage.
func (c *Collector) collectPools(ctx context.Context) ([]Pool, error) {
	pools := &infrav1.K8sWorkerPoolList{}
	if err := c.Client.List(ctx, pools); err != nil {
		return nil, err
	}
	nodes := &corev1.NodeList{}
	if err := c.Client.List(ctx, nodes); err != nil {
		return nil, err
	}
	pods := &corev1.PodList{}
	if err := c.Client.List(ctx, pods); err != nil {
		return nil, err
	}

	byNode := make(map[string]*corev1.Node, len(nodes.Items))
	for i := range nodes.Items {
		byNode[strings.ToLower(nodes.Items[i].Name)] = &nodes.Items[i]
	}
	used := map[string]*nodeUsage{}
	for i := range pods.Items {
		addPod(used, &pods.Items[i])
	}

	// Volumes are the one thing a node cannot tell us about itself. A failure
	// to list them degrades the detail view, not the page.
	volumes := map[string][]Volume{}
	pvs := &corev1.PersistentVolumeList{}
	if err := c.Client.List(ctx, pvs); err == nil {
		for i := range pvs.Items {
			pv := &pvs.Items[i]
			if pv.Spec.ClaimRef == nil {
				continue
			}
			key := pv.Spec.ClaimRef.Namespace + "/" + pv.Spec.ClaimRef.Name
			v := Volume{Name: pv.Name, Claim: key, StorageClass: pv.Spec.StorageClassName}
			if q, ok := pv.Spec.Capacity[corev1.ResourceStorage]; ok {
				v.Capacity = q.String()
			}
			volumes[key] = append(volumes[key], v)
		}
	}

	exporters := c.exporterEndpoints(ctx)
	var real map[string]realUsage
	if c.Metrics != nil {
		real = c.metricsUsage(ctx)
	}

	spaces := buildAddressSpaces(pools.Items)
	out := make([]Pool, 0, len(pools.Items))
	for i := range pools.Items {
		view := c.poolView(ctx, &pools.Items[i], byNode, used, volumes, exporters, real)
		if sp, ok := spaces[pools.Items[i].Spec.IPPlan.CIDR]; ok {
			view.IPFree = sp.free
			view.IPSuggest = sp.suggest
			view.IPNoGap = len(sp.free) == 0
		}
		out = append(out, view)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// diskProgress reports the growth of one disk across the pool: how many workers
// already report the wanted size out of those that carry the disk, and the size
// they still come from. It returns nil when there is nothing in flight, which is
// what makes the page drop the line once every worker is there.
func diskProgress(p *infrav1.K8sWorkerPool, unit int32, want int32) *DiskProgress {
	if want <= 0 {
		return nil
	}
	var total, done int32
	var from int32
	for i := range p.Status.Nodes {
		n := &p.Status.Nodes[i]
		if n.Flavor == nil {
			continue
		}
		have := int32(0)
		if unit < 0 {
			have = n.Flavor.OSDiskGB
		} else {
			for _, d := range n.Flavor.Disks {
				if d.UnitNumber == unit {
					have = d.SizeGB
				}
			}
		}
		if have <= 0 {
			continue
		}
		total++
		if have == want {
			done++
			continue
		}
		if from == 0 {
			from = have
		}
	}
	if total == 0 || done == total || from == 0 {
		return nil
	}
	return &DiskProgress{From: from, Done: done, Total: total}
}

// ipWindow describes the part of the CIDR this pool may hand out:
// vmIPOffset+wNodeOffset for nodeCount addresses. The broadcast address is never
// in it.
func ipWindow(plan infrav1.IPPlan) (from, to string, size int32, declared bool) {
	prefix, err := netip.ParsePrefix(plan.CIDR)
	if err != nil || !prefix.Addr().Is4() {
		return "", "", 0, false
	}
	prefix = prefix.Masked()
	total := int64(1) << uint(32-prefix.Bits())
	start := int64(ipam.Shift(plan.WNodeOffset, plan.VMIPOffset))
	if start < 0 {
		start = 0
	}
	if start >= total-1 || plan.NodeCount < 1 {
		return "", "", 0, false
	}
	last := start + int64(plan.NodeCount) - 1
	if last > total-2 {
		last = total - 2
	}
	addr := func(off int64) string {
		b := prefix.Addr().As4()
		v := uint32(int64(binary.BigEndian.Uint32(b[:])) + off)
		var out [4]byte
		binary.BigEndian.PutUint32(out[:], v)
		return netip.AddrFrom4(out).String()
	}
	return addr(start), addr(last), int32(last - start + 1), true
}

// defaultWindow is the CRD default for spec.ipPlan.nodeCount: what a pool gets
// when the operator does not say otherwise, and therefore what the suggestion
// assumes.
const defaultWindow = 10

// minSuggest is the smallest gap the page will propose as a new pool: one free
// address is noise, not a suggestion.
const minSuggest = 2

// addressSpace is what is left of one CIDR after the windows of every pool on
// it: the gaps, and a suggestion for the next pool.
type addressSpace struct {
	free    []string
	suggest string
}

// buildAddressSpaces groups pools by CIDR and computes the gaps between their
// windows. It deliberately ignores the infrastructure addresses below the first
// window (gateway, VIPs, masters): those are never a candidate for a new pool.
func buildAddressSpaces(pools []infrav1.K8sWorkerPool) map[string]addressSpace {
	type span struct {
		pool       int
		start, end int64
	}
	byCIDR := map[string][]span{}
	totalOf := map[string]int64{}
	prefixOf := map[string]netip.Prefix{}

	for i := range pools {
		plan := pools[i].Spec.IPPlan
		prefix, err := netip.ParsePrefix(plan.CIDR)
		if err != nil || !prefix.Addr().Is4() || plan.NodeCount < 1 {
			continue
		}
		prefix = prefix.Masked()
		total := int64(1) << uint(32-prefix.Bits())
		start := int64(ipam.Shift(plan.WNodeOffset, plan.VMIPOffset))
		if start < 0 {
			start = 0
		}
		end := start + int64(plan.NodeCount) - 1
		if end > total-2 {
			end = total - 2
		}
		if end < start {
			continue
		}
		byCIDR[plan.CIDR] = append(byCIDR[plan.CIDR], span{pool: i, start: start, end: end})
		totalOf[plan.CIDR] = total
		prefixOf[plan.CIDR] = prefix
	}

	out := map[string]addressSpace{}
	for cidr, spans := range byCIDR {
		sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
		first := spans[0].start
		last := totalOf[cidr] - 2
		var gaps [][2]int64
		cursor := first
		for _, sp := range spans {
			if sp.start > cursor {
				gaps = append(gaps, [2]int64{cursor, sp.start - 1})
			}
			if sp.end+1 > cursor {
				cursor = sp.end + 1
			}
		}
		if cursor <= last {
			gaps = append(gaps, [2]int64{cursor, last})
		}

		addr := func(off int64) string {
			b := prefixOf[cidr].Addr().As4()
			v := uint32(int64(binary.BigEndian.Uint32(b[:])) + off)
			var o [4]byte
			binary.BigEndian.PutUint32(o[:], v)
			return netip.AddrFrom4(o).String()
		}
		sp := addressSpace{}
		for _, g := range gaps {
			// One spare address is an address, not a range: "a - a" reads like
			// a typo and hides that the gap is a single host.
			if g[0] == g[1] {
				sp.free = append(sp.free, addr(g[0]))
				continue
			}
			sp.free = append(sp.free, addr(g[0])+" - "+addr(g[1]))
		}
		// The first gap that holds a default-sized pool, otherwise the largest
		// one that can hold at least two workers: a suggestion that does not fit,
		// or that describes a single address, would be worse than none.
		best := -1
		bestSize := int64(0)
		for i, g := range gaps {
			size := g[1] - g[0] + 1
			if size >= defaultWindow {
				best = i
				break
			}
			if size >= minSuggest && size > bestSize {
				best, bestSize = i, size
			}
		}
		if best >= 0 {
			count := gaps[best][1] - gaps[best][0] + 1
			if count > defaultWindow {
				count = defaultWindow
			}
			sp.suggest = fmt.Sprintf("wNodeOffset %d, nodeCount %d", gaps[best][0], count)
		}
		out[cidr] = sp
	}
	return out
}

func (c *Collector) poolView(ctx context.Context, p *infrav1.K8sWorkerPool, byNode map[string]*corev1.Node,
	used map[string]*nodeUsage, volumes map[string][]Volume, exporters map[string]string, real map[string]realUsage) Pool {

	view := Pool{
		Name:            p.Name,
		Replicas:        p.Spec.Replicas,
		Observed:        p.Status.ObservedReplicas,
		Ready:           readyCount(p.Status.Nodes),
		Phase:           p.Status.Rollout.Phase,
		Activity:        activity(p),
		MinReplicas:     p.Spec.ScaleDown.MinReplicas,
		AllowLastWorker: p.Spec.ScaleDown.AllowLastWorker,
		DeleteWorkers:   append([]string(nil), p.Spec.ScaleDown.DeleteWorkers...),
		Flavor: Flavor{
			CPUs:           p.Spec.Flavor.CPUs,
			MemoryMB:       p.Spec.Flavor.MemoryMB,
			OSDiskGB:       p.Spec.Flavor.OSDiskGB,
			CoresPerSocket: p.Spec.Flavor.CoresPerSocket,
			Template:       p.Spec.Flavor.Template,
		},
		Nodes: []Node{},
	}
	for _, cond := range p.Status.Conditions {
		if cond.Type == "Ready" && cond.Status != "True" {
			view.Warning = cond.Message
			break
		}
	}
	view.Profile = p.Spec.ProfileRef
	if p.Spec.ProfileRef != "" {
		var prof infrav1.K8sWorkerProfile
		if err := c.Client.Get(ctx, types.NamespacedName{Name: p.Spec.ProfileRef}, &prof); err == nil {
			view.ProfileK8s = prof.Spec.K8sVersion
			if prof.Spec.Containerd != nil {
				view.ProfileContainerd = prof.Spec.Containerd.Version
				view.ProfilePause = prof.Spec.Containerd.SandboxImage
			}
		}
	}
	for _, cond := range p.Status.Conditions {
		if cond.Type == profileDriftCondition && cond.Status == "True" {
			view.ProfileDrift = true
			break
		}
	}
	view.AllowProfileReconcile = p.Spec.ProfileReconcile.Allow
	view.Busy = busyReason(p)
	view.Preflight = p.Spec.Capacity.Preflight == nil || *p.Spec.Capacity.Preflight

	from, to, size, declared := ipWindow(p.Spec.IPPlan)
	view.IPNetwork = p.Spec.IPPlan.CIDR
	view.IPWindowFrom = from
	view.IPWindowTo = to
	view.IPWindowSize = size
	view.IPWindowUsed = int32(len(p.Status.Ledger.Used))
	view.IPWindowDecl = declared

	if cap := p.Status.Capacity; cap != nil {
		view.Capacity = &Capacity{
			CapacityModel:     cap.CapacityModel,
			AllocationModel:   cap.AllocationModel,
			Datacenter:        cap.Datacenter,
			Cluster:           cap.Cluster,
			CPUMHz:            cap.CPUMHz,
			CPULimitMHz:       cap.CPULimitMHz,
			MemoryMB:          cap.MemoryMB,
			MemoryLimitMB:     cap.MemoryLimitMB,
			StorageName:       cap.StorageName,
			StorageMB:         cap.StorageMB,
			StorageLimitMB:    cap.StorageLimitMB,
			PodCIDR:           cap.PodCIDR,
			PodIPs:            cap.PodIPs,
			PodNodes:          cap.PodNodes,
			PodRemaining:      cap.PodRemainingNodes,
			PodBlocks:         cap.PodBlocks,
			PodBlocksUsed:     cap.PodBlocksUsed,
			PodBlockSize:      cap.PodBlockSize,
			PodUsablePerBlock: cap.PodUsablePerBlock,
			PodMaxPerNode:     cap.PodMaxPerNode,
			At:                cap.At.UTC().Format(time.RFC3339),

			OurCPUMHz:     cap.OurCPUMHz,
			OurMemoryMB:   cap.OurMemoryMB,
			CPUPerCore:    perCoreFor(p, cap),
			CPUMHzPerCore: cap.CPUMHzPerCore,

			Fit:     poolFit(p),
			CPU:     shareOf(cap.CPUMHz, cap.CPULimitMHz),
			Memory:  shareOf(cap.MemoryMB, cap.MemoryLimitMB),
			Storage: shareOf(cap.StorageMB, cap.StorageLimitMB),
		}
		for _, d := range cap.Datastores {
			view.Capacity.Datastores = append(view.Capacity.Datastores, Datastore{
				Name:       d.Name,
				Default:    d.Default,
				CapacityMB: d.CapacityMB,
				UsedMB:     d.UsedMB,
				Share:      shareOf(d.UsedMB, d.CapacityMB),
			})
		}
	}

	for _, d := range p.Spec.Flavor.Disks {
		view.Flavor.Disks = append(view.Flavor.Disks, FlavorDisk{
			BusNumber: d.BusNumber, UnitNumber: d.UnitNumber, Mount: d.Mount, SizeGB: d.SizeGB,
			Resize: diskProgress(p, d.UnitNumber, d.SizeGB),
		})
	}
	view.Flavor.OSResize = diskProgress(p, -1, p.Spec.Flavor.OSDiskGB)

	removing := map[string]bool{}
	for _, name := range p.Spec.ScaleDown.DeleteWorkers {
		removing[name] = true
	}

	for i := range p.Status.Nodes {
		n := &p.Status.Nodes[i]
		row := Node{
			Name:            n.Name,
			NodeName:        n.NodeName,
			Phase:           string(n.Phase),
			IP:              n.IP,
			ProviderID:      n.ProviderID,
			Deleting:        removing[n.Name],
			Profile:         n.Profile,
			ProfileMismatch: p.Spec.ProfileRef != "" && n.Profile != p.Spec.ProfileRef,
		}
		kn := byNode[strings.ToLower(nodeKey(n))]
		if kn != nil {
			row.Ready = isNodeReady(kn)
			row.Cordoned = kn.Spec.Unschedulable
			row.Allocatable = allocatableOf(kn)
			for _, t := range kn.Spec.Taints {
				row.Taints = append(row.Taints, formatTaint(t))
			}
		}
		if u := used[strings.ToLower(nodeKey(n))]; u != nil {
			row.Requests = u.requests
			row.Limits = u.limits
			names := make([]string, 0, len(u.statefulSets))
			for name := range u.statefulSets {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				row.StatefulSets = append(row.StatefulSets, StatefulSetOnNode{Name: name, Pods: u.statefulSets[name]})
			}
			keys := make([]string, 0, len(u.claims))
			for key := range u.claims {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			seen := map[string]bool{}
			for _, key := range keys {
				if len(volumes[key]) == 0 {
					// A claim whose PV this account cannot see (RBAC, or a
					// volume the API server does not bind) still holds data.
					row.PersistentVolumes = append(row.PersistentVolumes, Volume{Claim: key})
					continue
				}
				for _, v := range volumes[key] {
					if !seen[v.Name] {
						seen[v.Name] = true
						row.PersistentVolumes = append(row.PersistentVolumes, v)
					}
				}
			}
		}
		row.Requests.CPU = NewShare(row.Requests.Millicores, row.Allocatable.Millicores)
		row.Requests.Memory = NewShare(row.Requests.MemoryMB, row.Allocatable.MemoryMB)
		row.Limits.CPU = NewShare(row.Limits.Millicores, row.Allocatable.Millicores)
		row.Limits.Memory = NewShare(row.Limits.MemoryMB, row.Allocatable.MemoryMB)
		row.Real, row.RealSource, row.Disks = c.realUsage(ctx, kn, row.Allocatable, exporters, real)
		row.Disks = declaredDisks(p, statusNode(p, row.NodeName), row.Disks)
		view.Nodes = append(view.Nodes, row)
	}
	return view
}

// statusNode finds the pool's record for a Kubernetes node name.
func statusNode(pool *infrav1.K8sWorkerPool, nodeName string) *infrav1.WorkerNodeStatus {
	if nodeName == "" {
		return nil
	}
	for i := range pool.Status.Nodes {
		if pool.Status.Nodes[i].NodeName == nodeName || pool.Status.Nodes[i].Name == nodeName {
			return &pool.Status.Nodes[i]
		}
	}
	return nil
}

// declaredDisks fills in the size every worker disk is declared to have, for the
// columns no exporter answered. Those numbers belong to the controller: they
// come from the worker's own status.flavor, which the resize path updates, so a
// size is always known even where no exporter runs. A nil Percent keeps saying
// "no utilisation data" - it must never read as "zero used".
func declaredDisks(pool *infrav1.K8sWorkerPool, n *infrav1.WorkerNodeStatus, disks []Disk) []Disk {
	if n == nil || n.Flavor == nil || len(disks) == 0 {
		return disks
	}
	mounts := make(map[int32]string, len(pool.Spec.Flavor.Disks))
	for _, d := range pool.Spec.Flavor.Disks {
		mounts[d.UnitNumber] = d.Mount
	}
	sizes := make(map[string]float64, 3)
	if n.Flavor.OSDiskGB > 0 {
		sizes["/"] = float64(n.Flavor.OSDiskGB)
	}
	for _, d := range n.Flavor.Disks {
		if m := mounts[d.UnitNumber]; m != "" && d.SizeGB > 0 {
			sizes[m] = float64(d.SizeGB)
		}
	}
	for i := range disks {
		if disks[i].SizeGB > 0 {
			continue
		}
		if size, ok := sizes[disks[i].Mount]; ok {
			disks[i].SizeGB = size
		}
	}
	return disks
}

// shareOf is NewShare that returns a pointer, for the capacity view where a
// missing number is a dash and not a zero-valued struct.
func shareOf(used, limit int64) *Share {
	if limit <= 0 {
		return nil
	}
	sh := NewShare(used, limit)
	return &sh
}

// readyCount is what the pool reports as READY: the slots a Node backs.
func readyCount(nodes []infrav1.WorkerNodeStatus) int32 {
	var n int32
	for i := range nodes {
		if nodes[i].Phase == infrav1.NodePhaseReady {
			n++
		}
	}
	return n
}

// formatTaint is a taint the way kubectl describes it.
func formatTaint(t corev1.Taint) string {
	if t.Value == "" {
		return t.Key + ":" + string(t.Effect)
	}
	return t.Key + "=" + t.Value + ":" + string(t.Effect)
}

// nodeKey is the Kubernetes node name of a slot. The pool lowercases it when it
// creates the Node, but a slot adopted from an older run may only carry its own
// name, which is the same thing in lowercase.
func nodeKey(n *infrav1.WorkerNodeStatus) string {
	if n.NodeName != "" {
		return n.NodeName
	}
	return n.Name
}

func isNodeReady(n *corev1.Node) bool {
	for _, cond := range n.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

func allocatableOf(n *corev1.Node) Allocatable {
	return Allocatable{
		Millicores: n.Status.Allocatable.Cpu().MilliValue(),
		MemoryMB:   n.Status.Allocatable.Memory().Value() / (1 << 20),
	}
}

// nodeUsage is the requests and limits of everything scheduled on one node.
type nodeUsage struct {
	requests Usage
	limits   Usage
	// statefulSets counts the StatefulSet pods on the node, by name.
	statefulSets map[string]int32
	// claims are the PersistentVolumeClaims the node's pods mount, by
	// namespace/name.
	claims map[string]bool
}

// addPod adds one pod to its node. A finished pod holds nothing; an init
// container runs alone, so it raises the floor rather than adding to the sum.
func addPod(m map[string]*nodeUsage, p *corev1.Pod) {
	if p.Spec.NodeName == "" || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return
	}
	u := m[p.Spec.NodeName]
	if u == nil {
		u = &nodeUsage{}
		m[p.Spec.NodeName] = u
	}
	if u.statefulSets == nil {
		u.statefulSets = map[string]int32{}
		u.claims = map[string]bool{}
	}
	for i := range p.OwnerReferences {
		if p.OwnerReferences[i].Kind == "StatefulSet" {
			u.statefulSets[p.OwnerReferences[i].Name]++
		}
	}
	for i := range p.Spec.Volumes {
		if pvc := p.Spec.Volumes[i].PersistentVolumeClaim; pvc != nil {
			u.claims[p.Namespace+"/"+pvc.ClaimName] = true
		}
	}

	var reqCPU, reqMem, limCPU, limMem int64
	for i := range p.Spec.Containers {
		cnt := &p.Spec.Containers[i]
		reqCPU += cnt.Resources.Requests.Cpu().MilliValue()
		reqMem += cnt.Resources.Requests.Memory().Value() / (1 << 20)
		limCPU += cnt.Resources.Limits.Cpu().MilliValue()
		limMem += cnt.Resources.Limits.Memory().Value() / (1 << 20)
	}
	for i := range p.Spec.InitContainers {
		cnt := &p.Spec.InitContainers[i]
		if v := cnt.Resources.Requests.Cpu().MilliValue(); v > reqCPU {
			reqCPU = v
		}
		if v := cnt.Resources.Requests.Memory().Value() / (1 << 20); v > reqMem {
			reqMem = v
		}
		if v := cnt.Resources.Limits.Cpu().MilliValue(); v > limCPU {
			limCPU = v
		}
		if v := cnt.Resources.Limits.Memory().Value() / (1 << 20); v > limMem {
			limMem = v
		}
	}

	u.requests.Millicores += reqCPU
	u.requests.MemoryMB += reqMem
	u.requests.Pods++
	u.limits.Millicores += limCPU
	u.limits.MemoryMB += limMem
	u.limits.Pods++
}

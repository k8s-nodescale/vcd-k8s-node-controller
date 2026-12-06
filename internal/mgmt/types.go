// Package mgmt serves the optional management UI: pool state, per-node
// consumption and the four actions an operator needs, all expressed as edits to
// the K8sWorkerPool object so the behaviour is the one kubectl would get.
package mgmt

// Share is one cell of the table: a percentage of the node's allocatable
// capacity and the colour it is painted with. Percent is nil when no source
// could answer - the first sample of a rate, or no node-exporter and no
// metrics-server on that node - and the page shows a dash rather than a colour.
type Share struct {
	Percent *float64 `json:"percent,omitempty"`
	Level   string   `json:"level,omitempty"`
}

// Colours. The boundaries are the operator's: green below 80%, orange from 80%
// to 90%, red at 90% and above. Every column group (requests, limits, real) is
// coloured on its own, so a node can be green on requests and red on real
// utilisation - which is exactly the case worth looking at.
const (
	LevelOK   = "ok"
	LevelWarn = "warn"
	LevelHigh = "high"
)

// Level maps a share to a colour. An unknown share has no colour.
func Level(p *float64) string {
	if p == nil {
		return ""
	}
	switch {
	case *p >= 90:
		return LevelHigh
	case *p >= 80:
		return LevelWarn
	default:
		return LevelOK
	}
}

// NewShare turns a used/total pair into a cell. A total of zero means the node
// has not reported its capacity yet, which is not the same as zero usage.
func NewShare(used, total int64) Share {
	if total <= 0 {
		return Share{}
	}
	p := float64(used) / float64(total) * 100
	return Share{Percent: &p, Level: Level(&p)}
}

// Usage is one column group of the node table.
type Usage struct {
	Millicores int64 `json:"millicores"`
	MemoryMB   int64 `json:"memoryMB"`
	Pods       int32 `json:"pods,omitempty"`
	CPU        Share `json:"cpu"`
	Memory     Share `json:"memory"`
}

// Allocatable is the node's schedulable capacity: the denominator of every
// share, because that is what the scheduler compares a request with.
type Allocatable struct {
	Millicores int64 `json:"millicores"`
	MemoryMB   int64 `json:"memoryMB"`
}

// Node is one row of the table.
type Node struct {
	Name string `json:"name"`
	// Profile is the K8sWorkerProfile this worker was built from;
	// ProfileMismatch is true when it differs from the pool's current ref.
	Profile string `json:"profile,omitempty"`
	// +optional
	ProfileMismatch bool   `json:"profileMismatch,omitempty"`
	NodeName        string `json:"nodeName,omitempty"`
	Phase           string `json:"phase"`
	IP              string `json:"ip,omitempty"`
	ProviderID      string `json:"providerID,omitempty"`
	Ready           bool   `json:"ready"`
	// Cordoned is true when the Kubernetes Node is unschedulable, which is a
	// state a Ready worker is in during every rollout and whenever an operator
	// parks one.
	Cordoned    bool        `json:"cordoned,omitempty"`
	Allocatable Allocatable `json:"allocatable"`
	Requests    Usage       `json:"requests"`
	Limits      Usage       `json:"limits"`
	Real        Usage       `json:"real"`
	// RealSource names where Real came from: "node-exporter",
	// "metrics-server", or empty when neither answered.
	RealSource string `json:"realSource,omitempty"`
	// Deleting is true while the pool is already removing this worker, so the
	// page does not offer the action twice.
	Deleting bool `json:"deleting,omitempty"`

	// The facts that decide whether removing this worker is safe. They come
	// from the API server, not from the platform: a node knows nothing about
	// its volumes, and the platform knows nothing about taints.
	Taints            []string            `json:"taints,omitempty"`
	StatefulSets      []StatefulSetOnNode `json:"statefulSets,omitempty"`
	PersistentVolumes []Volume            `json:"persistentVolumes,omitempty"`

	// Disks is the storage a worker can fill, one entry per mount, always in
	// the same order so the columns line up.
	Disks []Disk `json:"disks,omitempty"`
}

// StatefulSetOnNode is how many pods of one StatefulSet run on a worker. A
// StatefulSet is the workload that notices a node leaving: its replicas are
// pinned to volumes, so they come back one at a time and only after the
// volume is free again.
type StatefulSetOnNode struct {
	Name string `json:"name"`
	Pods int32  `json:"pods"`
}

// Volume is one PersistentVolume bound to a claim that a pod on this node
// mounts. The claim is what has to be free before the pod can start elsewhere.
type Volume struct {
	Name         string `json:"name"`
	Claim        string `json:"claim,omitempty"`
	Capacity     string `json:"capacity,omitempty"`
	StorageClass string `json:"storageClass,omitempty"`
}

// Flavor is the shape the pool asks for.
type Flavor struct {
	CPUs     int32 `json:"cpus"`
	MemoryMB int32 `json:"memoryMB"`
	OSDiskGB int32 `json:"osDiskGB,omitempty"`
	// CoresPerSocket is the vSphere CPU topology spec.flavor declares; zero
	// means the platform default and is what vCD pools carry.
	CoresPerSocket int32  `json:"coresPerSocket,omitempty"`
	Template       string `json:"template,omitempty"`
	// Disks are the data disks of the pool's spec, by unit number. The page
	// edits their sizes, so it needs the current values and the identity the
	// controller uses.
	Disks []FlavorDisk `json:"disks,omitempty"`
	// OSResize is the same progress for the system disk.
	OSResize *DiskProgress `json:"osResize,omitempty"`
}

// FlavorDisk is one data disk of the pool's flavor.
type FlavorDisk struct {
	BusNumber  int32  `json:"busNumber"`
	UnitNumber int32  `json:"unitNumber"`
	Mount      string `json:"mount,omitempty"`
	SizeGB     int32  `json:"sizeGB"`
	// Resize is set while the workers are being brought to SizeGB; the page
	// shows it as "resizing 30 GB -> 40 GB (2 of 5)" next to the disk.
	Resize *DiskProgress `json:"resize,omitempty"`
}

// DiskProgress is how far a disk's growth has got: how many workers already
// report the wanted size, out of how many carry that disk at all, and the size
// they are coming from.
type DiskProgress struct {
	From  int32 `json:"from"`
	Done  int32 `json:"done"`
	Total int32 `json:"total"`
}

// Pool is everything the page needs about one pool.
type Pool struct {
	Name     string `json:"name"`
	Replicas int32  `json:"replicas"`
	Observed int32  `json:"observedReplicas"`
	Ready    int32  `json:"readyReplicas"`
	// Phase is status.rollout.phase: the rolling replacement of workers, which
	// stays Idle during a plain scale-out.
	Phase string `json:"phase,omitempty"`
	// Activity is what the pool is doing right now, in one word: the rollout
	// phase when a replacement is running, otherwise the step the newest
	// worker is at (Provisioning, Joining, Draining ...). See activity().
	Activity        string   `json:"activity,omitempty"`
	Message         string   `json:"message,omitempty"`
	MinReplicas     int32    `json:"minReplicas"`
	AllowLastWorker bool     `json:"allowLastWorker"`
	DeleteWorkers   []string `json:"deleteWorkers,omitempty"`
	Flavor          Flavor   `json:"flavor"`
	// Preflight is spec.capacity.preflight: whether the controller reads the
	// platform's capacity at all. Off means the owner plans the resources, and
	// the page says so instead of showing numbers nobody refreshes.
	Preflight bool      `json:"preflight"`
	Capacity  *Capacity `json:"capacity,omitempty"`
	// The address window the pool owns inside its CIDR. Two pools can share a
	// CIDR only if their windows do not overlap, so the page has to show where
	// this one starts and ends, not just the network.
	IPNetwork    string `json:"ipNetwork,omitempty"`
	IPWindowFrom string `json:"ipWindowFrom,omitempty"`
	IPWindowTo   string `json:"ipWindowTo,omitempty"`
	IPWindowSize int32  `json:"ipWindowSize,omitempty"`
	IPWindowUsed int32  `json:"ipWindowUsed,omitempty"`
	IPWindowDecl bool   `json:"ipWindowDeclared,omitempty"`
	// What is left of the network after every pool's window: the gaps, and the
	// first place a new pool can start with the default window. The page shows
	// it so an operator adding a pool does not have to do address arithmetic.
	IPFree    []string `json:"ipFree,omitempty"`
	IPSuggest string   `json:"ipSuggest,omitempty"`
	IPNoGap   bool     `json:"ipNoGap,omitempty"`
	Nodes     []Node   `json:"nodes"`
	// Warning carries the first condition message when the pool is not
	// converged, so the page can say why without the operator opening kubectl.
	Warning string `json:"warning,omitempty"`

	// Profile is spec.profileRef: the OS/runtime declaration the pool follows.
	// Empty means the pool still carries its own inline bootstrap.
	Profile string `json:"profile,omitempty"`
	// The profile's crucial parameters, so the page can show what the
	// referenced bundle means without repeating every field.
	ProfileK8s        string `json:"profileK8s,omitempty"`
	ProfileContainerd string `json:"profileContainerd,omitempty"`
	ProfilePause      string `json:"profilePause,omitempty"`
	// ProfileDrift is true while the pool holds workers built from another
	// profile. Scaling, healing and rollouts are blocked until an operator
	// starts the reconcile, so the page offers that action.
	ProfileDrift bool `json:"profileDrift,omitempty"`
	// AllowProfileReconcile is spec.profileReconcile.allow: whether the page
	// may start that reconcile. The page can read it but never change it.
	AllowProfileReconcile bool `json:"allowProfileReconcile,omitempty"`
	// Busy is set while an operation is in flight; the page disables every
	// action and says what is running.
	Busy string `json:"busy,omitempty"`
}

// Disk is one filesystem on a worker: the mount, how big it is and how full.
// The size comes from the filesystem, not from spec.flavor, because the OS
// disk is an LVM volume that is smaller than the disk vCD was given.
type Disk struct {
	Mount   string   `json:"mount"`
	SizeGB  float64  `json:"sizeGB,omitempty"`
	UsedGB  float64  `json:"usedGB,omitempty"`
	Percent *float64 `json:"percent,omitempty"`
	Level   string   `json:"level,omitempty"`
}

// Capacity is the platform snapshot the controller publishes in status: what
// the vDC counts as used, what it caps, and how much pod network is left. The
// percentages are computed here like every other share, so the page only paints.
type Capacity struct {
	// CapacityModel is the question the numbers answer: "physical" (host
	// capacity, measured usage, entitlement rule) or "quota" (a ceiling the
	// platform enforces by allocating). The page picks its arithmetic and its
	// switches by this, not by guessing from the values.
	CapacityModel string `json:"capacityModel,omitempty"`
	// AllocationModel is the platform's own name for how it allocates.
	AllocationModel   string `json:"allocationModel,omitempty"`
	Datacenter        string `json:"datacenter,omitempty"`
	Cluster           string `json:"cluster,omitempty"`
	CPUMHz            int64  `json:"cpuMHz,omitempty"`
	CPULimitMHz       int64  `json:"cpuLimitMHz,omitempty"`
	MemoryMB          int64  `json:"memoryMB,omitempty"`
	MemoryLimitMB     int64  `json:"memoryLimitMB,omitempty"`
	StorageName       string `json:"storageName,omitempty"`
	StorageMB         int64  `json:"storageMB,omitempty"`
	StorageLimitMB    int64  `json:"storageLimitMB,omitempty"`
	PodCIDR           string `json:"podCIDR,omitempty"`
	PodIPs            int64  `json:"podIPs,omitempty"`
	PodNodes          int32  `json:"podNodes,omitempty"`
	PodRemaining      int32  `json:"podRemainingNodes,omitempty"`
	PodBlocks         int32  `json:"podBlocks,omitempty"`
	PodBlocksUsed     int32  `json:"podBlocksUsed,omitempty"`
	PodBlockSize      int32  `json:"podBlockSize,omitempty"`
	PodUsablePerBlock int32  `json:"podUsablePerBlock,omitempty"`
	PodMaxPerNode     int32  `json:"podMaxPerNode,omitempty"`
	At                string `json:"at,omitempty"`
	// CPUPerCore is the overcommit assumption the pre-flight is using: how many
	// vCPUs it lets one physical core carry. 1 is a vCPU per core.
	CPUPerCore int32 `json:"cpuPerCore,omitempty"`
	// CPUMHzPerCore is the core speed the pre-flight charges a vCPU at. The page
	// needs it to charge a worker itself, so the assumption switch shows its
	// effect before any collection answers.
	CPUMHzPerCore int64 `json:"cpuMHzPerCore,omitempty"`
	// OurCPUMHz and OurMemoryMB are what this pool's workers are measured to
	// consume; the rest of the totals is everyone else's. Published on a
	// physical platform only, where the page subtracts it to get the
	// neighbours' load and charges our entitlement on top.
	OurCPUMHz   int64 `json:"ourCPU_MHz,omitempty"`
	OurMemoryMB int64 `json:"ourMemoryMB,omitempty"`
	// Fit is how many more workers of this pool's flavour still fit, per
	// dimension. The page shows the smallest and names the dimension.
	Fit *Fit `json:"fit,omitempty"`

	CPU     *Share `json:"cpu,omitempty"`
	Memory  *Share `json:"memory,omitempty"`
	Storage *Share `json:"storage,omitempty"`
	// Datastores is the storage inventory of the scope, shown next to the
	// single storage bar; empty where the platform has no such list.
	Datastores []Datastore `json:"datastores,omitempty"`
}

// Fit is how many more workers of one flavour the platform has room for, in the
// terms each dimension is actually limited by. A nil number means the dimension
// is not limited (or not measurable), which the page shows as unknown rather
// than as zero.
//
// The three numbers are not the same kind of promise: CPU can be oversubscribed
// by the assumption in Capacity.CPUPerCore, while memory and disk are the
// flavour's allocation in full, because overcommitting those is not a policy
// but a failure mode.
type Fit struct {
	CPU     *int32 `json:"cpu,omitempty"`
	Memory  *int32 `json:"memory,omitempty"`
	Storage *int32 `json:"storage,omitempty"`
	// The charge behind each number, so the page can explain it: MHz of CPU,
	// MB of memory and MB of provisioned disk one worker costs.
	CPUPerWorkerMHz   int64 `json:"cpuPerWorkerMHz,omitempty"`
	MemoryPerWorkerMB int64 `json:"memoryPerWorkerMB,omitempty"`
	DiskPerWorkerMB   int64 `json:"diskPerWorkerMB,omitempty"`
}

// Datastore is one datastore the pool's cluster offers: what it holds, what is
// written to it, and its own share, so the page only paints.
type Datastore struct {
	Name       string `json:"name"`
	Default    bool   `json:"default,omitempty"`
	CapacityMB int64  `json:"capacityMB,omitempty"`
	UsedMB     int64  `json:"usedMB,omitempty"`
	Share      *Share `json:"share,omitempty"`
}

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// NodePhase describes the lifecycle phase of a managed worker node.
// +kubebuilder:validation:Enum=Pending;Provisioning;Joining;Ready;Missing;Resizing;Queued;Draining;Deleting;Failed
type NodePhase string

const (
	NodePhasePending      NodePhase = "Pending"
	NodePhaseProvisioning NodePhase = "Provisioning"
	NodePhaseJoining      NodePhase = "Joining"
	NodePhaseReady        NodePhase = "Ready"
	NodePhaseDraining     NodePhase = "Draining"
	NodePhaseDeleting     NodePhase = "Deleting"
	NodePhaseFailed       NodePhase = "Failed"
	// NodePhaseMissing marks a slot whose VM is gone from vCD. The address
	// stays reserved and the name stays claimed; the pool reports the loss
	// instead of provisioning a replacement under a new name.
	NodePhaseMissing NodePhase = "Missing"
	// NodePhaseResizing marks a worker the rollout is taking through
	// cordon -> drain -> power off -> resize -> power on -> Ready.
	NodePhaseResizing NodePhase = "Resizing"
	// NodePhaseQueued marks a slot the capacity pre-flight refused to start:
	// the vDC has no room for the worker's CPU, memory or storage, so no VM
	// exists yet. The address and the name stay reserved and the slot is
	// retried on every pass until the vDC has room again.
	NodePhaseQueued NodePhase = "Queued"
)

// Reconciliation policies.
const (
	// ReconciliationNotify reports a worker that disappeared outside the
	// controller and keeps its slot reserved. It never creates a VM for it.
	ReconciliationNotify = "Notify"
	// ReconciliationAutoHeal recreates a missing worker into its own slot
	// (same name, same address) with bounded retries.
	ReconciliationAutoHeal = "AutoHeal"
)

// Rollout strategies and orders.
const (
	RolloutStrategyRolling = "Rolling"
	RolloutStrategyManual  = "Manual"

	RolloutOrderDescending = "Descending"
	RolloutOrderAscending  = "Ascending"

	// AnnotationDomain is both the API group and the prefix of every node
	// annotation the controller reads. Nothing provider-specific belongs in
	// this namespace: these annotations describe a Kubernetes node, not a VM.
	AnnotationDomain = "k8s-nodescale.github.io"

	// ResizeAnnotation opts a single worker into a Manual rollout:
	// kubectl annotate node <worker> k8s-nodescale.github.io/resize=allow
	ResizeAnnotation = AnnotationDomain + "/resize"

	// FinalizerName keeps the pool object alive until its workers are gone.
	// Without it "kubectl delete k8sworkerpool" removes the CR and leaves the
	// VMs, the Node objects and the ingress pool members behind with nothing
	// left to own them.
	FinalizerName = AnnotationDomain + "/workerpool-cleanup"

	// AllowPoolDeleteAnnotation is the break-glass switch for deleting a
	// K8sWorkerPool. Without it set to "true" on the pool, the cleanup
	// finalizer refuses to drain or delete any worker; the object stays in
	// Terminating and reports PoolDeletionBlocked. This prevents an accidental
	// "kubectl delete k8sworkerpool" from wiping a live production pool.
	AllowPoolDeleteAnnotation = AnnotationDomain + "/allow-pool-delete"
)

// Rollout phases reported in status.rollout.
const (
	RolloutPhaseIdle        = "Idle"
	RolloutPhaseProgressing = "Progressing"
	RolloutPhasePaused      = "Paused"
	RolloutPhaseFailed      = "Failed"
	// RolloutPhaseQueued means the rollout is waiting for vDC capacity: no
	// worker has been taken out of service, and the roll starts as soon as the
	// requested shape fits.
	RolloutPhaseQueued = "Queued"
)

// CapacityRefreshAnnotation is set by the management page to ask for a fresh
// capacity snapshot. The controller compares it with the snapshot's own time and
// re-reads the platform once; it is not a spec field because it is a request, not
// a desired state.
const CapacityRefreshAnnotation = "k8s-nodescale.github.io/capacity-refresh-at"

// K8sWorkerPoolSpec defines the desired worker pool.
//
// The address window is a hard ceiling, unlike the capacity estimate: a worker
// beyond it has no address to be given, and the controller can only fail trying.
// The rule is here rather than in the UI so kubectl is held to it too.
// +kubebuilder:validation:XValidation:rule="self.replicas <= self.ipPlan.nodeCount",message="spec.replicas cannot exceed spec.ipPlan.nodeCount: the pool's ip range has no address for the extra workers (raise nodeCount or lower replicas)"
type K8sWorkerPoolSpec struct {
	// Replicas is the desired number of worker nodes.
	// +kubebuilder:validation:Minimum=0
	Replicas int32 `json:"replicas"`

	// NamePrefix is the DNS-safe prefix used to build worker names (e.g. myorg-cluster-prod).
	NamePrefix string `json:"namePrefix"`

	// Bootstrap carries OS/cloud-init inputs used to render new worker user-data.
	Bootstrap BootstrapConfig `json:"bootstrap,omitempty"`

	// ProfileRef names a cluster-scoped K8sWorkerProfile that carries the
	// complete OS/runtime declaration for the workers of this pool. When set,
	// the profile replaces spec.bootstrap (which is then ignored) so several
	// pools cannot drift from one another field by field. Empty keeps the
	// inline spec.bootstrap behaviour for installations that have not adopted
	// a profile yet.
	// +optional
	ProfileRef string `json:"profileRef,omitempty"`

	// ProfileReconcile gates the operator-initiated replacement of workers
	// built from another profile. The zero value refuses it: replacing every
	// diverged worker is destructive, so it is allowed only by an explicit
	// change to this object (kubectl), never from the page.
	// +optional
	ProfileReconcile ProfileReconcilePolicy `json:"profileReconcile,omitempty"`

	// Flavor describes the compute and disk shape of a worker. It is the
	// source of truth for a rollout: a worker whose VM does not match it is a
	// resize candidate (see spec.rollout).
	Flavor NodeFlavor `json:"flavor"`

	// Provider names the platform that runs this pool's workers: vcd or
	// vsphere. It is optional, and empty means the platform this controller
	// installation serves - the normal case, because one installation serves
	// one platform. A non-empty value must match it: naming the other platform
	// is refused with InvalidSpec rather than silently ignored.
	// +kubebuilder:validation:Enum=vcd;vsphere
	// +optional
	Provider string `json:"provider,omitempty"`

	// VCD points at the target vCloud Director objects. Required on a vcd
	// installation, ignored otherwise.
	// +optional
	VCD *VCDRef `json:"vcd,omitempty"`

	// VSphere points at the vSphere objects one pool lives in. Required when
	// spec.provider is vsphere, ignored otherwise.
	// +optional
	VSphere *VSphereRef `json:"vsphere,omitempty"`

	// IPPlan mirrors the Terraform ip_plan variable so the controller
	// never collides with Terraform-managed infrastructure or reserved VIPs.
	IPPlan IPPlan `json:"ipPlan"`

	// Join controls how new nodes join the cluster.
	Join JoinConfig `json:"join,omitempty"`

	// IngressPool describes the load-balancer pool new workers join once Ready.
	IngressPool IngressPool `json:"ingressPool,omitempty"`

	// ScaleDown controls safe removal of workers.
	ScaleDown ScaleDownPolicy `json:"scaleDown,omitempty"`

	// Reconciliation controls what happens when a worker's VM disappears
	// outside the controller (deleted by hand in vCD, or lost with a vCD
	// failure). The default, Notify, keeps the slot reserved and reports it.
	// +optional
	Reconciliation ReconciliationPolicy `json:"reconciliation,omitempty"`

	// Rollout controls compute-spec changes (CPU, memory, system disk). The
	// default is Manual: workers are only changed when explicitly annotated;
	// Rolling is an operator choice, never the chart's default.
	// +optional
	Rollout RolloutPolicy `json:"rollout,omitempty"`

	// Provisioning bounds the window between "the VM exists" and "kubelet has
	// registered a Node". A worker that stays in that window longer is parked
	// as Failed so the pool reports it instead of waiting forever.
	// +optional
	Provisioning ProvisioningPolicy `json:"provisioning,omitempty"`

	// Capacity controls the pre-flight check against the vDC's free capacity.
	// The zero value keeps the check on.
	// +optional
	Capacity CapacityPolicy `json:"capacity,omitempty"`
}

// ProfileReconcilePolicy gates the operator-initiated profile reconcile: the
// replacement, one at a time, of every worker built from a profile other than
// spec.profileRef.
type ProfileReconcilePolicy struct {
	// Allow permits the page to start the reconcile. It is false by default and
	// can only be changed on the object itself (kubectl), the same way
	// scaleDown.allowLastWorker is: the action replaces every diverged worker.
	// +kubebuilder:default=false
	// +optional
	Allow bool `json:"allow,omitempty"`
}

// CapacityPolicy controls the pre-flight check against the vDC's capacity.
//
// Before a create or a resize the controller reads what the vDC has free and
// refuses to start work that cannot fit, parking the worker as Queued with
// reason NoResourceAvailable instead of letting vCD fail it halfway through a
// clone. The check is an estimate in the units vCD itself uses; vCD remains the
// authority, and a request it still refuses is reported as a create failure.
type CapacityPolicy struct {
	// Preflight refuses to start a create or a resize that cannot fit in the
	// vDC's free capacity. The default is on. Turn it off only on a tenant
	// whose reported capacity does not match what vCD enforces.
	// +kubebuilder:default=true
	// +optional
	Preflight *bool `json:"preflight,omitempty"`

	// CPUMHzPerCore converts a vCPU into the MHz the vDC rates CPU capacity
	// in. It is used only when the vDC does not report its own speed to the
	// controller account (the tenant view does not carry it, the admin view
	// does). The default, 2000, is the usual 2 GHz per vCPU.
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:default=2000
	// +optional
	CPUMHzPerCore int64 `json:"cpuMhzPerCore,omitempty"`

	// CPUPerCore is how many vCPUs the pre-flight lets one physical core carry,
	// where the platform reports physical capacity (vSphere: the hosts of the
	// pool's compute cluster). That number is a capacity the owner may choose to
	// overcommit, and this field is that choice: 1 charges a worker its whole
	// vCPU count in core speed, 2 charges half of it, and so on. It is ignored
	// where the platform reports a quota instead (vCD), because dividing a quota
	// would admit a request the platform then refuses - the failure the
	// pre-flight exists to prevent.
	//
	// It changes only when a create is considered to fit. It never changes the
	// size of a worker, never evicts one, and lowering it while workers are
	// Queued simply leaves them queued. An unset value is 1, which is the
	// pre-flight as it behaved before the field existed.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8
	// +optional
	CPUPerCore *int32 `json:"cpuPerCore,omitempty"`
}

// ProvisioningPolicy bounds how long a created VM may run without its Node.
type ProvisioningPolicy struct {
	// Timeout is how long a worker may sit in Provisioning with a VM but no
	// Kubernetes Node object. When it elapses the worker's phase becomes
	// Failed and the pool reports Ready=False/WorkerFailed; the VM is left
	// running for inspection, and a late registration still promotes the
	// worker to Ready. The default is 15m; a zero value means the default.
	// +kubebuilder:default="15m"
	// +optional
	Timeout metav1.Duration `json:"timeout,omitempty"`
}

// ReconciliationPolicy decides what the controller does with a worker whose VM
// is gone from vCD.
type ReconciliationPolicy struct {
	// Policy is Notify or AutoHeal.
	// +kubebuilder:validation:Enum=Notify;AutoHeal
	// +kubebuilder:default=Notify
	// +optional
	Policy string `json:"policy,omitempty"`

	// AutoHealRetries is how many recreations AutoHeal attempts for a slot
	// before parking it as Failed. Only used with policy AutoHeal.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	// +optional
	AutoHealRetries int32 `json:"autoHealRetries,omitempty"`

	// AutoHealBackoff is the minimum time between two AutoHeal attempts for
	// the same slot.
	// +kubebuilder:default="2m"
	// +optional
	AutoHealBackoff metav1.Duration `json:"autoHealBackoff,omitempty"`
}

// RolloutPolicy controls how spec.flavor changes are applied to existing workers.
type RolloutPolicy struct {
	// Strategy is Rolling (resize automatically) or Manual (only workers
	// annotated k8s-nodescale.github.io/resize=allow are resized). Manual is
	// the safe default for an existing cluster: adopting a pool or changing
	// flavor never touches running workers until an operator opts in.
	// +kubebuilder:validation:Enum=Rolling;Manual
	// +kubebuilder:default=Manual
	// +optional
	Strategy string `json:"strategy,omitempty"`

	// MaxUnavailable bounds how many workers may be out of service at once.
	// It is an upper bound only: PodDisruptionBudgets are the real brake.
	// +kubebuilder:default=1
	// +optional
	MaxUnavailable intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// Order picks which end of the pool is rolled first. Descending (the
	// default) resizes the highest ordinal first, so wrk-01 moves last.
	// +kubebuilder:validation:Enum=Descending;Ascending
	// +kubebuilder:default=Descending
	// +optional
	Order string `json:"order,omitempty"`

	// PauseOnFailure stops the rollout when a worker does not come back.
	// +kubebuilder:default=true
	// +optional
	PauseOnFailure *bool `json:"pauseOnFailure,omitempty"`

	// ReadyTimeout bounds how long a resized worker may take to become Ready.
	// +kubebuilder:default="10m"
	// +optional
	ReadyTimeout metav1.Duration `json:"readyTimeout,omitempty"`
}

// LocalUserConfig is one local login account carried by a worker profile.
// UID and GID are pinned so a controller-built worker creates the account with
// the same numeric ids as the worker the profile was discovered from,
// regardless of account creation order.
type LocalUserConfig struct {
	// Name is the local login name. Each name must be unique in users.
	Name string `json:"name"`

	// UID and GID pin the account's numeric ids. Zero lets cloud-init allocate
	// them; non-zero values must be unique across users.
	// +kubebuilder:validation:Minimum=0
	// +optional
	UID int32 `json:"uid,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	GID int32 `json:"gid,omitempty"`

	// Gecos is the account's display name (the GECOS field).
	// +optional
	Gecos string `json:"gecos,omitempty"`

	// Shell is the login shell. Empty uses /bin/bash.
	// +optional
	Shell string `json:"shell,omitempty"`

	// PasswordHash is the /etc/shadow hash installed for the account.
	// +optional
	PasswordHash string `json:"passwordHash,omitempty"`

	// SSHAuthorizedKeys are installed for the account, in order.
	// +optional
	SSHAuthorizedKeys []string `json:"sshAuthorizedKeys,omitempty"`
}

// BootstrapConfig carries the OS-level inputs for generated cloud-init.
type BootstrapConfig struct {
	OSUser         string `json:"osUser,omitempty"`
	OSPasswordHash string `json:"osPasswordHash,omitempty"`

	// Users is the complete list of local login accounts the worker must
	// carry. When non-empty it replaces the legacy single-account fields
	// (osUser, osUserUid, osUserGid, osUserGecos, osPasswordHash,
	// sshAuthorizedKey and sshAuthorizedKeysRef), which are then ignored by the
	// renderer. The legacy fields still describe the primary account for older
	// controllers, so a profile may set both. When empty, the legacy fields
	// describe the one account as before.
	// +optional
	Users []LocalUserConfig `json:"users,omitempty"`

	// OSUserUID and OSUserGID pin the account's numeric ids. Zero lets the
	// guest allocate the next free ones, which depends on the order in which
	// accounts are created - the Terraform path creates an extra account first,
	// so the same image produced uid 1003 there and 1002 here. Declaring both
	// values makes a worker identical whichever path built it.
	// +kubebuilder:validation:Minimum=0
	// +optional
	OSUserUID int32 `json:"osUserUid,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	OSUserGID int32 `json:"osUserGid,omitempty"`

	// OSUserGecos is the account's display name (the GECOS field). The
	// Terraform path passes vm_user_displayname; empty keeps the image's.
	// +optional
	OSUserGecos string `json:"osUserGecos,omitempty"`

	SSHAuthorizedKey string `json:"sshAuthorizedKey,omitempty"`

	// SSHAuthorizedKeysRef names a ConfigMap or Secret key holding public
	// keys, one per line. They are added to the inline sshAuthorizedKey, so an
	// operator can rotate a key in the store without editing the pool object;
	// blank lines and lines starting with # are ignored. The keys still travel
	// in the guest user-data (that is how cloud-init installs them), so this
	// keeps them out of a widely readable CR, not off the VM.
	// +optional
	SSHAuthorizedKeysRef *ConfigKeyRef `json:"sshAuthorizedKeysRef,omitempty"`

	// SSHAllowedSources are extra sshd AllowUsers patterns the worker admits,
	// e.g. "*@10.99.96.64/26". The images ship a restrictive AllowUsers line
	// (the Terraform baseline appends the same values from allowed_ssh_ips); a
	// worker that omits this list keeps the image's list, which may not include
	// the operator's network.
	// +optional
	SSHAllowedSources []string `json:"sshAllowedSources,omitempty"`

	// Timezone is the guest system time zone, e.g. Europe/Moscow. Empty keeps
	// the image default.
	// +optional
	Timezone string `json:"timezone,omitempty"`

	// SSSDConfigRef names a ConfigMap or Secret key holding the complete
	// /etc/sssd/sssd.conf content. When set, the guest installs sssd,
	// libnss-sss and libpam-sss, writes the config with mode 0600, enables
	// sss in nsswitch/PAM and enables/restarts sssd.
	// +optional
	SSSDConfigRef *ConfigKeyRef `json:"sssdConfigRef,omitempty"`

	// SudoersGroups are group names granted passwordless sudo in
	// /etc/sudoers.d/nodescale-groups. Names must not contain whitespace,
	// colons or control characters.
	// +optional
	SudoersGroups []string `json:"sudoersGroups,omitempty"`

	// AccessGroups are user/group names added to /etc/security/access.conf as
	// "+:<name>:ALL" before any active deny-all line.
	// +optional
	AccessGroups []string `json:"accessGroups,omitempty"`

	// NTPServers are the chrony sources written into the guest, each as
	// "server <host> iburst". Empty keeps the image's own configuration: the
	// Terraform baseline sets the same list per cluster (ntp.servers), so a
	// worker built by the controller should not silently use another source.
	// +optional
	NTPServers []string `json:"ntpServers,omitempty"`

	// CABundleRef names a ConfigMap or Secret key holding the PEM bundle to
	// trust in the guest. The bundle is usually environment policy shared by
	// every pool, so it is not a literal in the CR: an installation-wide
	// default lives in the bootstrap ConfigMap the chart renders, and this
	// field only overrides it for one pool.
	// +optional
	CABundleRef *ConfigKeyRef `json:"caBundleRef,omitempty"`

	// Sysctls are additional kernel parameters written to
	// /etc/sysctl.d/99-zzz-nodescale.conf (later files win, so a pool value
	// overrides the image's). The Kubernetes-required ones (bridge-nf-call,
	// ip_forward) are always written and do not belong here.
	// +optional
	Sysctls map[string]string `json:"sysctls,omitempty"`

	// KernelModules are loaded and persisted in
	// /etc/modules-load.d/nodescale.conf before the sysctls are applied: a
	// conntrack parameter silently does nothing without its module.
	// +optional
	KernelModules []string `json:"kernelModules,omitempty"`

	// Containerd carries the site-specific part of the container runtime
	// configuration. The controller generates the rest from the containerd
	// binary installed in the guest, so a worker does not depend on the image
	// shipping a prepared /etc/containerd/config.toml.
	// +optional
	Containerd *ContainerdConfig `json:"containerd,omitempty"`

	// Apt replaces the image's package sources with the environment's mirror.
	// The Terraform baseline does the same (apt.sources_list): an image whose
	// sources point at the public archive cannot install anything on a network
	// without internet access, and the first apt call fails the boot.
	// +optional
	Apt *AptConfig `json:"apt,omitempty"`

	NICName      string   `json:"nicName,omitempty"`
	DNS          []string `json:"dns,omitempty"`
	K8sVersion   string   `json:"k8sVersion,omitempty"`
	K8sMinorRepo string   `json:"k8sMinorRepo,omitempty"`

	// CriToolsVersion is the apt version of the cri-tools package (crictl), e.g.
	// 1.35.0-1.1. The Terraform baseline installs it from the same version
	// matrix as the Kubernetes packages; a worker without it has no crictl at
	// all. Empty installs whatever the Kubernetes apt source carries.
	// +optional
	CriToolsVersion string `json:"criToolsVersion,omitempty"`

	// K8sAptSource is the apt source line for the Kubernetes packages, e.g.
	// https://nexus.example.com/repository/k8s.core.stable.v1.28. Empty keeps
	// the public pkgs.k8s.io repository, which an isolated environment cannot
	// reach; the Terraform baseline writes the site's mirror instead, so a worker
	// the controller creates must write the same one.
	// +optional
	K8sAptSource string `json:"k8sAptSource,omitempty"`

	// K8sAptKeyURL is the keyring the source is signed with, e.g. the site's
	// hosted kubernetes-apt-keyring.gpg. The image may carry the source without
	// the key; without this the first apt-get update fails with NO_PUBKEY.
	// +optional
	K8sAptKeyURL string `json:"k8sAptKeyUrl,omitempty"`
}

// ConfigKeyRef names one key of a ConfigMap or a Secret.
type ConfigKeyRef struct {
	// Kind is ConfigMap (the default) or Secret. A CA bundle is public and
	// belongs in a ConfigMap; Secret is accepted for installs that keep all
	// their configuration in one store.
	// +kubebuilder:validation:Enum=ConfigMap;Secret
	// +optional
	Kind string `json:"kind,omitempty"`

	// Name is the object name.
	Name string `json:"name"`

	// Namespace defaults to the namespace of the K8sWorkerPool, and to the
	// controller's own namespace when the pool is cluster-scoped (which it is):
	// that is where the chart puts the objects an installation shares. A
	// reference from the installation-wide bootstrap ConfigMap always resolves
	// in the controller's namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Key is the data key holding the value.
	Key string `json:"key"`
}

// AptConfig is the package-source policy for a worker's guest. Only the mirror
// is required: the suites and components follow the release and the baseline
// unless a pool names its own.
type AptConfig struct {
	// Mirror is the URI written as the only active apt source, e.g.
	// https://nexus.example.com/repository/ubuntu-noble. It is used as given:
	// the path that carries the release name is not guessed. Empty keeps the
	// image's sources.
	// +optional
	Mirror string `json:"mirror,omitempty"`

	// Suites overrides the suites. Empty derives them from the guest's release
	// codename: <code>, <code>-updates, <code>-backports, <code>-security, the
	// set the Terraform baseline enables.
	// +optional
	Suites []string `json:"suites,omitempty"`

	// Components overrides the components. Empty uses
	// main universe restricted multiverse.
	// +optional
	Components []string `json:"components,omitempty"`
}

// ContainerdConfig is the environment-specific part of containerd's
// configuration. Everything else (the full 290-line document) is generated in
// the guest by `containerd config default`, so it matches the installed
// version instead of a copy taken from another cluster.
type ContainerdConfig struct {
	// Version is the apt version the guest must run, e.g. 1.7.12-0ubuntu4.
	// Empty accepts whatever the image carries. The Terraform baseline pins a
	// version for the cluster; a worker the controller creates must not keep
	// the image's newer runtime instead.
	// +optional
	Version string `json:"version,omitempty"`

	// SandboxImage is the pause image kubelet asks containerd for. Empty keeps
	// the binary default.
	// +optional
	SandboxImage string `json:"sandboxImage,omitempty"`

	// Mirrors maps a registry host to its endpoint list, e.g.
	// {"docker.io": ["http://mirror.example.com"]}. Empty means the worker
	// pulls from the registries directly, which only works where they are
	// reachable.
	// +optional
	Mirrors map[string][]string `json:"mirrors,omitempty"`

	// InsecureSkipVerify disables TLS verification for the mirror endpoints,
	// matching what the Ansible baseline sets for an http:// mirror. On
	// containerd 2.x this becomes a per-registry certs.d hosts.toml, where that
	// version keeps its TLS settings.
	// +optional
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`

	// ConfigRef, when set, is the complete config.toml for this pool: the
	// controller writes it verbatim and generates nothing. This is the escape
	// hatch for a site whose runtime configuration cannot be expressed as a
	// drop-in; it couples the pool to the containerd major version, which is
	// why it is not the default.
	// +optional
	ConfigRef *ConfigKeyRef `json:"configRef,omitempty"`
}

// NodeFlavor describes a worker VM shape.
type NodeFlavor struct {
	// +kubebuilder:validation:Minimum=1
	CPUs int32 `json:"cpus"`

	// +kubebuilder:validation:Minimum=512
	MemoryMB int32 `json:"memoryMB"`

	// OSDiskGB overrides the system disk (bus 0/unit 0) of the cloned
	// template. Zero keeps the template size. Terraform-created workers use
	// disks_config.osdisk.sizegb; without this field a cloned worker inherits
	// the catalog template disk (10 GB on Ubuntu-24.04-ENG-Server).
	// +kubebuilder:validation:Minimum=0
	// +optional
	OSDiskGB int32 `json:"osDiskGB,omitempty"`

	// CoresPerSocket is the CPU topology vSphere creates the worker with: how
	// many vCPUs share one socket. Zero keeps the platform default. The
	// installation decides the value - the Terraform module uses cpu/2 - so a
	// worker built by the controller gets the same topology as one built by
	// Terraform. vCD does not manage this field and ignores it.
	// +kubebuilder:validation:Minimum=0
	// +optional
	CoresPerSocket int32 `json:"coresPerSocket,omitempty"`

	// Template is the vCD catalog template name.
	Template string `json:"template,omitempty"`

	// Disks are additional data disks (mirrors Terraform diskw1/diskw2).
	Disks []DiskSpec `json:"disks,omitempty"`
}

// DiskSpec describes an internal disk attached to a worker VM.
type DiskSpec struct {
	SizeGB  int32  `json:"sizeGB"`
	Mount   string `json:"mount,omitempty"`
	BusType string `json:"busType,omitempty"`
	// BusNumber and UnitNumber are always written, zero included: a disk on
	// bus 1 unit 0 is not "a disk without a unit number", and a manifest that
	// omits it reads that way.
	BusNumber      int32  `json:"busNumber"`
	UnitNumber     int32  `json:"unitNumber"`
	StorageProfile string `json:"storageProfile,omitempty"`
}

// VCDRef identifies the vCloud Director placement.
type VCDRef struct {
	Org        string `json:"org"`
	VDC        string `json:"vdc"`
	VApp       string `json:"vapp"`
	OrgNetwork string `json:"orgNetwork"`
	Catalog    string `json:"catalog,omitempty"`
	CatalogOrg string `json:"catalogOrg,omitempty"`
}

// VSphereRef names the vSphere objects and the guest network one pool uses.
//
// The capacity pre-flight reads the same two objects the create uses: the
// compute cluster (the free CPU and memory of its hosts) and the datastore
// (its free space), so "the platform has room" means "the cluster this pool
// runs in has room", not "some host in the datacenter has room".
type VSphereRef struct {
	// Datacenter is the vCenter datacenter, e.g. MSK_Dev_DC. It is required:
	// the datacenter is part of where this pool lives, like the cluster and the
	// datastore, so it is read from the pool and never from the controller
	// configuration. There is deliberately no process-wide fallback, because
	// two places to name it is two places to disagree.
	Datacenter string `json:"datacenter"`

	// Cluster is the compute cluster the pool runs in. Its hosts are the
	// capacity of the pool: a worker is never placed on a host of another
	// cluster.
	Cluster string `json:"cluster"`

	// ResourcePool is the resource pool inside the cluster. Empty means the
	// root resource pool of the cluster.
	// +optional
	ResourcePool string `json:"resourcePool,omitempty"`

	// Folder is where the VMs of the pool are created. It must be at or
	// below the controller root (VSPHERE_FOLDER_ROOT) when that is set,
	// which keeps a pool inside the boundary vCenter grants it.
	Folder string `json:"folder"`

	// Datastore holds the worker disks and is the storage the capacity
	// pre-flight reads.
	Datastore string `json:"datastore"`

	// Network is the port group the worker NIC is attached to. The guest
	// address comes from spec.ipPlan.cidr; the interface name and the
	// resolvers come from spec.bootstrap.nicName and spec.bootstrap.dns, so
	// there is one place to change them.
	Network string `json:"network"`

	// Host pins every worker of the pool to one ESXi host of Cluster, by
	// name or inventory path. Empty lets vCenter place each clone within the
	// cluster, which is the normal case.
	//
	// A lab can require it: where each host has its own switch and the
	// worker port group exists on only one of them, vCenter's own placement
	// can put the clone on a host that cannot power it on ("No host is
	// compatible with the virtual machine"). The host is then part of
	// placement, exactly like the datastore and the network, so it is named
	// in the pool - the same host the Terraform tfvars names in
	// vsphere.esxi_host_name - and never in the controller's environment.
	// A host that does not belong to Cluster is refused.
	// +optional
	Host string `json:"host,omitempty"`
}

// IPPlan mirrors Terraform's ip_plan variable. It carries only the
// provider-neutral address plan.
//
// Every offset below is relative to the start of the VM range, and VMIPOffset
// says where that range starts inside the prefix:
//
//	address = prefix + vmIPOffset + offset
//
// The gateway (prefix+1) belongs to the subnet rather than to the range, so it
// is not shifted.
type IPPlan struct {
	CIDR string `json:"cidr"`

	// Gateway is the IPv4 default gateway the worker guests use. When empty
	// the controller keeps the historical derivation: the first host of CIDR
	// (network + 1). A cluster whose gateway is not that address - vSphere
	// Terraform places it at cidrhost(cidr, -2), for example - sets it here.
	// It must be a usable host address inside CIDR and outside the worker
	// window.
	// +optional
	Gateway string `json:"gateway,omitempty"`

	// VMIPOffset is Terraform's vm_ip_offset: how many addresses of the
	// subnet are skipped before the VM range begins. It exists for the case
	// where the cluster cannot sit at the start of a clean subnet. The
	// default of 0 keeps a plan that starts at the prefix.
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	VMIPOffset int `json:"vmIPOffset,omitempty"`

	// DVMOffset is the deployment VM (the Terraform bootstrap host) inside
	// the range. The controller reserves it so no worker is ever handed that
	// address; a deployment without a DVM leaves it at 0. It moved here from
	// spec.vcd because the offset belongs to the address plan, not to the
	// platform.
	// +optional
	DVMOffset int `json:"dvmOffset,omitempty"`

	MNodeOffset int `json:"mNodeOffset,omitempty"`
	WNodeOffset int `json:"wNodeOffset,omitempty"`
	KubeAPILB   int `json:"kubeapiLB,omitempty"`
	IngressLB   int `json:"ingressLB,omitempty"`

	// LBNodeOffset is Terraform's lb_node: the first load-balancer VM. The
	// reference Terraform runs two of them; LBNodeCount says how many.
	// +optional
	LBNodeOffset int `json:"lbNodeOffset,omitempty"`

	// LBNodeCount is how many load-balancer VMs follow LBNodeOffset. Zero and
	// one both mean "only the first": Terraform states the first host and not
	// the count, so the field exists to say "there are two" without writing a
	// hand-made reservation for the second.
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	LBNodeCount int32 `json:"lbNodeCount,omitempty"`

	MasterCount int32 `json:"masterCount,omitempty"`
	// NodeCount is how many worker addresses this pool may take: its window is
	// vmIPOffset+wNodeOffset .. vmIPOffset+wNodeOffset+nodeCount-1. Two pools
	// can share one CIDR as long as their windows do not overlap, and a pool
	// that outgrows its window fails instead of borrowing a neighbour's
	// address. The default is materialised into every pool by the API server,
	// so "not set" is not a hidden mode and zero is not a sentinel: an
	// operator who needs a larger pool says so.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	NodeCount int32    `json:"nodeCount"`
	Reserved  []string `json:"reserved,omitempty"`
}

// JoinConfig controls cluster join behaviour.
type JoinConfig struct {
	// Endpoint is the control-plane address, e.g. 192.168.100.2:6443.
	Endpoint string `json:"endpoint,omitempty"`

	// TokenTTL is how long the on-demand bootstrap token remains valid.
	TokenTTL metav1.Duration `json:"tokenTTL,omitempty"`

	// Labels applied to the Node after join.
	Labels map[string]string `json:"labels,omitempty"`

	// Taints applied to the Node after join (e.g. "key=value:NoSchedule").
	Taints []string `json:"taints,omitempty"`
}

// IngressPool describes the LB pool new workers are added to.
type IngressPool struct {
	// +kubebuilder:validation:Enum=nsxv;nsxt;""
	Type string `json:"type,omitempty"`
	Name string `json:"name,omitempty"`
	// Port is the node port the pool forwards to (not the virtual-server
	// port): NSX-V pool members point at the NodePort of the ingress
	// controller.
	Port int32 `json:"port,omitempty"`
	// Edge is the NSX-V edge gateway that owns the pool. NSX-V pools belong to
	// an edge gateway, so member removal needs it.
	Edge string `json:"edge,omitempty"`
}

// ScaleDownPolicy controls safe removal of workers.
type ScaleDownPolicy struct {
	// MinReplicas is the floor for the workers that can serve traffic. A
	// removal that would take a serving worker out and leave fewer than this
	// many is refused; writing off a slot whose VM is already gone takes
	// nothing out of service and is never refused by the floor. It defaults to
	// 1: emptying the pool has to be asked for with minReplicas: 0.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	//
	// No omitempty: 0 is a meaningful floor ("the pool may be emptied"), and a
	// field dropped from the payload would come back as the default 1 on the
	// next write.
	MinReplicas  int32           `json:"minReplicas"`
	DrainTimeout metav1.Duration `json:"drainTimeout,omitempty"`

	// DeleteWorkers names specific workers to remove, in order, regardless of
	// their position in the pool. An entry is processed like a scale-down:
	// cordon, ingress-pool removal, PDB-aware drain, volume-detach check, then
	// node and VM deletion. When the worker is gone the entry is removed from
	// this list and spec.replicas is decremented, so the worker is not
	// recreated. Unknown names are dropped with a warning event; naming a
	// worker that is already gone only aligns spec.replicas with reality.
	// +optional
	DeleteWorkers []string `json:"deleteWorkers,omitempty"`

	// Force skips the data-loss guard for node-local volumes (hostPath/local
	// PVs that would become unreadable). It never skips PDBs or the detach
	// check; a budget is bypassed only by the escalation described on
	// WaitForPDB. The same can be requested per node with the annotation
	// k8s-nodescale.github.io/force-delete=true.
	// +optional
	// +kubebuilder:default=false
	Force bool `json:"force,omitempty"`

	// WaitForPDB keeps the worker in Failed when drainTimeout is spent and a
	// PodDisruptionBudget still allows no disruption. By default the removal
	// escalates instead: the pods that are left are deleted through the API
	// (not the eviction API), so a single-replica workload whose
	// minAvailable equals its replica count cannot pin a worker the pool has
	// to remove. The event and the status message name every budget that was
	// bypassed. Set this where a PDB must never be overridden and a human
	// should decide.
	// +optional
	// +kubebuilder:default=false
	WaitForPDB bool `json:"waitForPDB,omitempty"`

	// AllowLastWorker permits a request that would leave the pool with zero
	// workers. Emptying the pool is a deliberate owner decision: every pod on
	// the last worker is evicted, and a budget that blocks the drain is
	// bypassed after drainTimeout unless waitForPDB asks for a human. It
	// requires minReplicas: 0; a spec that sets this flag with a higher floor
	// is rejected as InvalidSpec instead of accepting a flag that could never
	// be honoured. Two refusals survive the flag because they are not policy:
	// the worker this controller itself runs on, and a worker holding
	// node-local volumes.
	// +optional
	// +kubebuilder:default=false
	AllowLastWorker bool `json:"allowLastWorker,omitempty"`
}

// K8sWorkerPoolStatus is the observed state.
type K8sWorkerPoolStatus struct {
	ObservedReplicas int32              `json:"observedReplicas"`
	Ledger           IPLedger           `json:"ledger,omitempty"`
	Nodes            []WorkerNodeStatus `json:"nodes,omitempty"`
	Conditions       []metav1.Condition `json:"conditions,omitempty"`
	Rollout          RolloutStatus      `json:"rollout,omitempty"`

	// Capacity is the platform's own view of the vDC the pool lives in: what
	// is used and what the vDC caps, plus the pod subnet budget. The page
	// cannot ask vCD, and the controller is the only thing that talks to the
	// platform, so the numbers are published here. A nil Capacity means no
	// snapshot was taken yet.
	// +optional
	Capacity *CapacityStatus `json:"capacity,omitempty"`
}

// CapacityStatus is a snapshot of the platform capacity and the pod subnet,
// taken when a scale operation completed (and occasionally to catch drift).
type CapacityStatus struct {
	// CapacityModel is the question these numbers answer, so a reader knows
	// which rule produced them: "physical" is the hosts' own capacity with a
	// measured usage and an entitlement rule, "quota" is a ceiling the platform
	// enforces by allocating. Empty when the provider did not say.
	// +optional
	CapacityModel string `json:"capacityModel,omitempty"`
	// AllocationModel is the platform's own name for how it allocates, e.g.
	// vCD's AllocationPool. Informational.
	// +optional
	AllocationModel string `json:"allocationModel,omitempty"`
	// CPUMHz is what vCD counts as used and the ceiling it enforces.
	// +optional
	CPUMHz int64 `json:"cpuMHz,omitempty"`
	// +optional
	CPULimitMHz int64 `json:"cpuLimitMHz,omitempty"`
	// MemoryMB is the same pair for memory.
	// +optional
	MemoryMB int64 `json:"memoryMB,omitempty"`
	// +optional
	MemoryLimitMB int64 `json:"memoryLimitMB,omitempty"`
	// Storage names the storage profile the numbers belong to, so a bar is
	// never a sum of profiles with different limits.
	// +optional
	StorageName string `json:"storageName,omitempty"`
	// +optional
	StorageMB      int64 `json:"storageMB,omitempty"`
	StorageLimitMB int64 `json:"storageLimitMB,omitempty"`

	// CPUPerCore is the overcommit assumption the pre-flight is using, and
	// CPUMHzPerCore the core speed it charges a vCPU at. They are published so
	// the page explains the same arithmetic the gate applies, instead of
	// guessing it.
	// +optional
	CPUPerCore int32 `json:"cpuPerCore,omitempty"`
	// +optional
	CPUMHzPerCore int64 `json:"cpuMHzPerCore,omitempty"`
	// OurCPUMHz and OurMemoryMB are what this pool's own workers are measured to
	// consume, split out of the totals above. They are published on a physical
	// platform only (CapacityModel "physical"): there the totals cover everyone,
	// so the neighbours' load is total - ours, and the pool's entitlement is
	// charged on top of that. A quota is already only this pool's, so it has no
	// such split and leaves both zero.
	// +optional
	OurCPUMHz int64 `json:"ourCPU_MHz,omitempty"`
	// +optional
	OurMemoryMB int64 `json:"ourMemoryMB,omitempty"`
	// Datacenter and Cluster name the scope the numbers above are read from,
	// where the platform has one. On vSphere it is the compute cluster: its
	// hosts are the compute a pool may use and its datastores are the storage,
	// not the datacenter's. Empty on vCD, whose scope is the whole vDC.
	// +optional
	Datacenter string `json:"datacenter,omitempty"`
	// +optional
	Cluster string `json:"cluster,omitempty"`
	// Datastores is the storage the scope makes available, one entry per
	// datastore, the pool's own marked Default. It answers "what else is
	// there" next to the single bar, which can only show the one a worker is
	// written to.
	// +optional
	Datastores []DatastoreCapacity `json:"datastores,omitempty"`
	// PodCIDR is the cluster's pod network. Its address count sized against
	// the per-node allowance (110 pods, the kubelet default) is what decides
	// whether another node can be added at all.
	// +optional
	PodCIDR string `json:"podCIDR,omitempty"`
	// PodIPs is how many addresses the pod network holds.
	// +optional
	PodIPs int64 `json:"podIPs,omitempty"`
	// PodNodes is every node of the cluster, masters included: they run pods
	// and cost the same slice.
	// +optional
	PodNodes int32 `json:"podNodes,omitempty"`
	// PodRemainingNodes is how many more nodes the range can carry:
	// (PodIPs - PodNodes*110) / 110, floored at zero.
	// +optional
	PodRemainingNodes int32 `json:"podRemainingNodes,omitempty"`
	// PodBlocks and PodBlocksUsed are the CNI's own view: a range can have
	// addresses left and still have no block to hand out.
	// +optional
	PodBlocks int32 `json:"podBlocks,omitempty"`
	// +optional
	PodBlocksUsed int32 `json:"podBlocksUsed,omitempty"`
	// PodBlockSize and PodUsablePerBlock describe the CNI's block: a /26 is 64
	// addresses of which Calico keeps one, so 63 pods fit in a block.
	// +optional
	PodBlockSize int32 `json:"podBlockSize,omitempty"`
	// +optional
	PodUsablePerBlock int32 `json:"podUsablePerBlock,omitempty"`
	// PodMaxPerNode is the fullest block in the pool: what the nodes carry
	// today, which is what the low-density reading is sized from.
	// +optional
	PodMaxPerNode int32 `json:"podMaxPerNode,omitempty"`
	// At is when the snapshot was taken.
	// +optional
	At metav1.Time `json:"at,omitempty"`
	// ObservedReplicas is the pool size the snapshot was taken at, which is
	// what makes "refresh after a scale completed" decidable.
	// +optional
	ObservedReplicas int32 `json:"observedReplicas,omitempty"`
	// ObservedChangedAt is when the worker count last moved. The platform books
	// a deleted or created VM with a delay, so a snapshot taken in the same
	// pass can still describe the previous size; the controller retakes it at
	// fixed marks from here instead of waiting the whole TTL.
	// +optional
	ObservedChangedAt *metav1.Time `json:"observedChangedAt,omitempty"`
}

// DatastoreCapacity is one datastore of the scope, in the same units as the
// storage bar: what it holds and what is already written to it.
type DatastoreCapacity struct {
	Name string `json:"name"`
	// Default marks the datastore the pool names in spec.vsphere.datastore:
	// the one a clone is written to.
	// +optional
	Default bool `json:"default,omitempty"`
	// +optional
	CapacityMB int64 `json:"capacityMB,omitempty"`
	// +optional
	UsedMB int64 `json:"usedMB,omitempty"`
}

// IPLedger is the persistent IP allocation ledger.
type IPLedger struct {
	NextIndex int      `json:"nextIndex,omitempty"`
	Used      []string `json:"used,omitempty"`
	Free      []string `json:"free,omitempty"`
}

// WorkerNodeStatus describes a single managed worker.
type WorkerNodeStatus struct {
	// Name is the vCD VM name, e.g. KION-WEB-DEV-wrk-03: it keeps the case of
	// spec.namePrefix because that is how vCD stores it.
	Name string `json:"name"`
	// NodeName is the name of the Kubernetes Node object as kubelet registered
	// it, always lower case. Every Kubernetes call (cordon, drain, volume
	// detach wait, Node delete) must use this name: passing Name asks for an
	// object that does not exist and the call silently does nothing.
	// +optional
	NodeName string `json:"nodeName,omitempty"`
	IP       string `json:"ip,omitempty"`
	// ProviderID is the VM's identifier in the underlying platform, in the
	// form that platform owns (today: the vCD VM id, urn:vcloud:vm:...).
	// The controller only hands it back to the provider, so a second
	// platform needs no change to this field.
	// +optional
	ProviderID     string    `json:"providerID,omitempty"`
	Phase          NodePhase `json:"phase,omitempty"`
	CPU            int32     `json:"cpu,omitempty"`
	MemoryMB       int32     `json:"memoryMB,omitempty"`
	DiskGB         int32     `json:"diskGB,omitempty"`
	K8sReady       bool      `json:"k8sReady,omitempty"`
	KubeletVersion string    `json:"kubeletVersion,omitempty"`
	Message        string    `json:"message,omitempty"`

	// Profile is the K8sWorkerProfile this worker was built from, and
	// ProfileRevision the hash of that profile's spec at the time. A worker
	// whose pair differs from the pool's current profile is drifted: it keeps
	// running but the pool refuses to scale until an operator reconciles it.
	// +optional
	Profile string `json:"profile,omitempty"`
	// +optional
	ProfileRevision string `json:"profileRevision,omitempty"`

	// Flavor is what the VM actually runs with, read back from vCD. It is the
	// rollout's observed side: spec.flavor is the desired side.
	// +optional
	Flavor *FlavorStatus `json:"flavor,omitempty"`

	// DeleteStartedAt anchors the scaleDown.drainTimeout budget for a worker
	// that is being removed. It is cleared when the worker leaves status.
	// +optional
	DeleteStartedAt *metav1.Time `json:"deleteStartedAt,omitempty"`

	// HealAttempts counts AutoHeal attempts for a missing slot. It is reset
	// when the slot becomes Ready again.
	// +optional
	HealAttempts int32 `json:"healAttempts,omitempty"`

	// HealLastAttempt is when AutoHeal last acted on this slot.
	// +optional
	HealLastAttempt *metav1.Time `json:"healLastAttempt,omitempty"`

	// Resize tracks the rollout of this worker, when one is in progress.
	// +optional
	Resize *ResizeStatus `json:"resize,omitempty"`

	// BootstrapTokenID is the id of the bootstrap token this worker's guest was
	// given at create time: the half of "id.secret" that is not a credential by
	// itself. It lets the controller renew a slow install and revoke the token
	// once the Node is Ready without keeping the secret half in status.
	// +optional
	BootstrapTokenID string `json:"bootstrapTokenID,omitempty"`

	// ProvisioningStartedAt is when this worker entered Provisioning, i.e.
	// when the controller began waiting for kubelet to register a Node for an
	// existing VM. It anchors spec.provisioning.timeout and is cleared once
	// the Node exists. A worker adopted with a registered Node never gets it.
	// +optional
	ProvisioningStartedAt *metav1.Time `json:"provisioningStartedAt,omitempty"`
}

// FlavorStatus is what a worker actually runs with, as the platform reports
// it: the observed side of spec.flavor. The rollout compares the two and asks
// for work only where they differ.
type FlavorStatus struct {
	CPUs     int32 `json:"cpus,omitempty"`
	MemoryMB int32 `json:"memoryMB,omitempty"`
	OSDiskGB int32 `json:"osDiskGB,omitempty"`
	// CoresPerSocket is what the platform reports. Empty means "no opinion":
	// vCD never fills it, so a spec value there does not turn into work.
	// +optional
	CoresPerSocket int32 `json:"coresPerSocket,omitempty"`
	// Disks are the data disks, by unit number. They are compared with
	// spec.flavor.disks on every pass, so raising one is a rollout like any
	// other compute change and a reduction is a recreate.
	// +optional
	Disks []DiskStatus `json:"disks,omitempty"`
	// Template is the image the VM was cloned from, recorded on the VM when
	// the provider creates it. A worker the controller adopted (a Terraform
	// bootstrap worker) carries no such record, so this stays empty and means
	// "no opinion": an unknown image never turns adoption into a recreate.
	// +optional
	Template string `json:"template,omitempty"`
}

// DiskStatus is one data disk of a worker, as the platform reports it.
type DiskStatus struct {
	// BusNumber and UnitNumber address the disk on its controller. Both are
	// needed: the provider matches a spec disk to a platform disk by the pair,
	// and a missing bus number silently matches nothing.
	BusNumber  int32 `json:"busNumber"`
	UnitNumber int32 `json:"unitNumber"`
	SizeGB     int32 `json:"sizeGB"`
}

// ResizeStatus is the per-worker rollout state.
type ResizeStatus struct {
	// Phase is Cordoned, Stopped, Booting or Failed for a change applied in
	// place, and Cordoned, Deleting, Creating, Booting or Failed for a worker
	// that is replaced (Recreate).
	Phase     string       `json:"phase,omitempty"`
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// Recreate is set when spec.flavor cannot be reached in place - a shrink,
	// a mix of grow and shrink, or another template - so the worker is
	// replaced instead: drained, deleted and created again under the same
	// name at the same address.
	// +optional
	Recreate bool `json:"recreate,omitempty"`
	// DrainStartedAt is when the drain of this worker began. The roll spends
	// scaleDown.drainTimeout from here and then escalates the way a scale-down
	// does, so a PodDisruptionBudget with no possible disruption cannot pin a
	// compute change forever (I-21).
	DrainStartedAt *metav1.Time `json:"drainStartedAt,omitempty"`
	Message        string       `json:"message,omitempty"`
}

// RolloutStatus is the pool-wide rollout state.
type RolloutStatus struct {
	// Phase is Idle, Progressing, Paused, Queued or Failed.
	Phase string `json:"phase,omitempty"`
	// Message explains a roll that is not making progress, e.g. the capacity
	// it is waiting for.
	Message       string        `json:"message,omitempty"`
	TargetFlavor  *FlavorStatus `json:"targetFlavor,omitempty"`
	WorkersTotal  int32         `json:"workersTotal,omitempty"`
	WorkersDone   int32         `json:"workersDone,omitempty"`
	CurrentWorker string        `json:"currentWorker,omitempty"`
	LastError     string        `json:"lastError,omitempty"`
	StartedAt     *metav1.Time  `json:"startedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.observedReplicas
// +kubebuilder:resource:shortName=k8swp,scope=Cluster
// +kubebuilder:printcolumn:name="Desired",type=integer,JSONPath=`.spec.replicas`
// +kubebuilder:printcolumn:name="Observed",type=integer,JSONPath=`.status.observedReplicas`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Rollout",type=string,JSONPath=`.status.rollout.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// K8sWorkerPool is the Schema for the k8sworkerpools API.
type K8sWorkerPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   K8sWorkerPoolSpec   `json:"spec,omitempty"`
	Status K8sWorkerPoolStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// K8sWorkerPoolList contains a list of K8sWorkerPool.
type K8sWorkerPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []K8sWorkerPool `json:"items"`
}

func init() {
	SchemeBuilder.Register(&K8sWorkerPool{}, &K8sWorkerPoolList{})
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status

// K8sWorkerProfile is the complete OS/runtime declaration for the workers
// built from it. A pool references one by name (spec.profileRef) instead of
// carrying the same bundle inline, so several pools cannot drift from one
// another and one edit is one coordinated change.
//
// The spec is immutable: editing a profile in use would silently change the
// meaning of every worker already built from it. To change the policy, create
// a new profile and point the pool's spec.profileRef at it; existing workers
// are then reported as drifted and only an operator-started reconcile replaces
// them.
type K8sWorkerProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="K8sWorkerProfile spec is immutable: create a new profile and point spec.profileRef at it"
	Spec   BootstrapConfig        `json:"spec,omitempty"`
	Status K8sWorkerProfileStatus `json:"status,omitempty"`
}

// K8sWorkerProfileStatus is the observed state of a profile.
type K8sWorkerProfileStatus struct {
	// Revision is the hash of spec, so a worker (and the pool) can say which
	// exact declaration it was built from.
	// +optional
	Revision string `json:"revision,omitempty"`

	// Pools names the K8sWorkerPools that reference this profile.
	// +optional
	Pools []string `json:"pools,omitempty"`

	// Conditions carry anything the controller needs to say about the profile.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true

// K8sWorkerProfileList contains a list of K8sWorkerProfile.
type K8sWorkerProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []K8sWorkerProfile `json:"items"`
}

func init() {
	SchemeBuilder.Register(&K8sWorkerProfile{}, &K8sWorkerProfileList{})
}
